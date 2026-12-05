// The iOS shell of Access Layer (Proposal, docs/design/mobile.md). It is a thin host for the
// Go core (cmd/mobile): one locked WKWebView shows the same frontend as desktop, every
// message goes to the core's router, and the core's dialogs are native alerts. The web view
// rules match the macOS shell (cmd/desktop/shell_darwin.m, DA-03 and DA-04): a
// non-persistent data store, the accesslayer://app scheme only, a strict CSP, the app bundle
// in an isolated content world with its raw HTML sinks locked, and no WebRTC.

import AVFoundation
import Speech
import PhotosUI
import UIKit
import UniformTypeIdentifiers
import WebKit

private let appWorld = WKContentWorld.world(name: "accesslayer-app")

/// Reads one security string of the core (cmd/mobile, al_mobile_string).
private func coreString(_ which: Int32) -> String {
    guard let p = al_mobile_string(which) else { return "" }
    defer { al_mobile_free(UnsafeMutableRawPointer(p)) }
    return String(cString: p)
}

/// Copies bytes the core passes to a callback; the core frees them after the call returns.
private func copyBytes(_ p: UnsafePointer<CChar>?, _ n: Int) -> Data {
    guard let p, n > 0 else { return Data() }
    return Data(bytes: p, count: n)
}

// Capture speech locally and return transcripts through the core's voice safeguard.
private final class MobileVoice {
    static let shared = MobileVoice()
    private let audio = AVAudioEngine()
    private var recognizer: SFSpeechRecognizer?
    private var request: SFSpeechAudioBufferRecognitionRequest?
    private var task: SFSpeechRecognitionTask?
    private var session: UInt64 = 0
    private var generation: UInt64 = 0
    private var tapped = false
    private var timeout: DispatchWorkItem?

    private func reply(_ id: UInt64, _ value: [String: Any]) {
        guard let data = try? JSONSerialization.data(withJSONObject: value) else { return }
        data.withUnsafeBytes { raw in
            al_mobile_answer_voice(id, UnsafeMutablePointer(mutating: raw.bindMemory(to: CChar.self).baseAddress), data.count)
        }
    }

    private func event(_ type: String, state: String? = nil, text: String? = nil, message: String? = nil) {
        var value: [String: Any] = ["type": type, "engine": "apple-en-US", "session": session]
        if let state { value["state"] = state }
        if let text { value["text"] = String(text.prefix(2000)) }
        if let message { value["message"] = message }
        guard let data = try? JSONSerialization.data(withJSONObject: value) else { return }
        data.withUnsafeBytes { raw in
            al_mobile_voice_event(UnsafeMutablePointer(mutating: raw.bindMemory(to: CChar.self).baseAddress), data.count)
        }
    }

    func command(_ id: UInt64, _ data: Data) {
        let value = (try? JSONSerialization.jsonObject(with: data)) as? [String: String] ?? [:]
        switch value["action"] {
        case "status":
            let recognizer = SFSpeechRecognizer(locale: Locale(identifier: "en-US"))
            let available = recognizer?.supportsOnDeviceRecognition == true && recognizer?.isAvailable == true
                && SFSpeechRecognizer.authorizationStatus() != .denied && SFSpeechRecognizer.authorizationStatus() != .restricted
                && AVAudioSession.sharedInstance().recordPermission != .denied
            reply(id, ["engines": [["id": "apple-en-US", "label": "On-device English", "live": true, "available": available,
                "reason": available ? "" : "Enable microphone and speech permissions in Settings. On-device English recognition must be available."]]])
        case "start":
            guard value["engine"] == "apple-en-US", request == nil else { reply(id, ["error": "Voice input is already active or the engine is unknown."]); return }
            generation += 1
            let current = generation
            SFSpeechRecognizer.requestAuthorization { [weak self] permission in
                DispatchQueue.main.async {
                    guard let self, current == self.generation else { self?.reply(id, ["error": "Voice input was canceled."]); return }
                    guard permission == .authorized else { self.reply(id, ["error": "Speech permission is required. Enable it in Settings."]); return }
                    AVAudioSession.sharedInstance().requestRecordPermission { [weak self] granted in
                        DispatchQueue.main.async {
                            guard let self, current == self.generation else { self?.reply(id, ["error": "Voice input was canceled."]); return }
                            guard granted else { self.reply(id, ["error": "Microphone permission is required. Enable it in Settings."]); return }
                            self.start(id)
                        }
                    }
                }
            }
        case "stop":
            if request != nil {
                stopAudio(); request?.endAudio(); event("state", state: "transcribing")
                scheduleTimeout(seconds: 10)
            }
            reply(id, [:])
        case "cancel":
            cancel(); reply(id, [:])
        default: reply(id, ["error": "Unknown voice command."])
        }
    }

    private func start(_ id: UInt64) {
        guard let recognizer = SFSpeechRecognizer(locale: Locale(identifier: "en-US")), recognizer.isAvailable,
              recognizer.supportsOnDeviceRecognition else { reply(id, ["error": "On-device English recognition is unavailable."]); return }
        session += 1
        let current = session
        self.recognizer = recognizer
        let request = SFSpeechAudioBufferRecognitionRequest()
        request.requiresOnDeviceRecognition = true
        request.shouldReportPartialResults = true
        request.contextualStrings = ["Ethereum", "ETH", "USDC", "Sepolia", "Verity"]
        self.request = request
        do {
            let audioSession = AVAudioSession.sharedInstance()
            try audioSession.setCategory(.record, mode: .measurement, options: .duckOthers)
            try audioSession.setActive(true)
            let input = audio.inputNode
            let format = input.outputFormat(forBus: 0)
            guard format.sampleRate > 0, format.channelCount > 0 else { throw NSError(domain: "Voice", code: 1) }
            input.installTap(onBus: 0, bufferSize: 1024, format: format) { buffer, _ in request.append(buffer) }
            tapped = true
            task = recognizer.recognitionTask(with: request) { [weak self] result, error in
                DispatchQueue.main.async {
                    guard let self, self.session == current, self.request != nil else { return }
                    if let result {
                        self.event(result.isFinal ? "final" : "partial", text: result.bestTranscription.formattedString)
                        if result.isFinal { self.finish(); return }
                    }
                    if error != nil { self.event("error", message: "Voice recognition stopped. Please try again."); self.finish() }
                }
            }
            audio.prepare(); try audio.start()
            event("state", state: "listening")
            scheduleTimeout(seconds: 60)
            reply(id, [:])
        } catch {
            finish(); reply(id, ["error": "The microphone could not start. Close other audio apps and try again."])
        }
    }

    private func scheduleTimeout(seconds: Double) {
        timeout?.cancel()
        let work = DispatchWorkItem { [weak self] in
            guard let self, self.request != nil else { return }
            self.event("error", message: "Voice input timed out. Please try a shorter message."); self.finish()
        }
        timeout = work
        DispatchQueue.main.asyncAfter(deadline: .now() + seconds, execute: work)
    }

    private func stopAudio() {
        audio.stop()
        if tapped { audio.inputNode.removeTap(onBus: 0); tapped = false }
        try? AVAudioSession.sharedInstance().setActive(false, options: .notifyOthersOnDeactivation)
    }

    private func finish() {
        timeout?.cancel(); timeout = nil
        stopAudio(); request?.endAudio(); request = nil
        let old = task; task = nil; old?.cancel(); recognizer = nil
        event("state", state: "idle")
    }

    func cancel() { generation += 1; finish() }
}

final class ShellController: UIViewController, WKScriptMessageHandlerWithReply, WKURLSchemeHandler, WKNavigationDelegate {
    static weak var shared: ShellController?

    private var webView: WKWebView!
    private var pendingReplies: [UInt64: (Any?, String?) -> Void] = [:]
    private var nextReplyID: UInt64 = 1
    private let csp = coreString(1)

    override func viewDidLoad() {
        super.viewDidLoad()
        view.backgroundColor = UIColor(red: 14 / 255, green: 14 / 255, blue: 16 / 255, alpha: 1)
        ShellController.shared = self
        buildWebView()
    }

    private func buildWebView() {
        let config = WKWebViewConfiguration()
        config.websiteDataStore = .nonPersistent()
        config.preferences.javaScriptCanOpenWindowsAutomatically = false
        config.preferences.isFraudulentWebsiteWarningEnabled = false
        config.defaultWebpagePreferences.allowsContentJavaScript = true
        config.setURLSchemeHandler(self, forURLScheme: "accesslayer")

        let ucc = WKUserContentController()
        ucc.addUserScript(WKUserScript(source: coreString(2), injectionTime: .atDocumentStart, forMainFrameOnly: false, in: appWorld))
        guard let bundle = loadAsset("/app.js").flatMap({ String(data: $0.body, encoding: .utf8) }), !bundle.isEmpty else {
            showFatal("The app bundle is missing from this build.")
            return
        }
        ucc.addUserScript(WKUserScript(source: bundle, injectionTime: .atDocumentEnd, forMainFrameOnly: true, in: appWorld))
        ucc.addScriptMessageHandler(self, contentWorld: appWorld, name: "api")
        let webRTCLock = coreString(3)
        for world in [WKContentWorld.page, appWorld] {
            ucc.addUserScript(WKUserScript(source: webRTCLock, injectionTime: .atDocumentStart, forMainFrameOnly: false, in: world))
        }
        config.userContentController = ucc

        let rules = #"[{"trigger":{"url-filter":".*"},"action":{"type":"block"}},{"trigger":{"url-filter":"^accesslayer://app/"},"action":{"type":"ignore-previous-rules"}}]"#
        WKContentRuleListStore.default().compileContentRuleList(forIdentifier: "accesslayer-network", encodedContentRuleList: rules) { [weak self] list, error in
            guard let self else { return }
            guard let list, error == nil else {
                self.showFatal("The network lock of the app could not be set up.")
                return
            }
            config.userContentController.add(list)
            let wv = WKWebView(frame: self.view.bounds, configuration: config)
            wv.autoresizingMask = [.flexibleWidth, .flexibleHeight]
            wv.navigationDelegate = self
            wv.isOpaque = false
            wv.backgroundColor = self.view.backgroundColor
            wv.scrollView.contentInsetAdjustmentBehavior = .never
            wv.scrollView.bounces = false
            self.view.addSubview(wv)
            self.webView = wv
            wv.load(URLRequest(url: URL(string: "accesslayer://app/index.html")!, cachePolicy: .reloadIgnoringLocalCacheData))
        }
    }

    // MARK: Assets

    private struct Asset { let body: Data; let mime: String; let status: Int }

    private func loadAsset(_ path: String) -> Asset? {
        var body: UnsafeMutablePointer<CChar>?
        var n: Int = 0
        var mime: UnsafeMutablePointer<CChar>?
        let status = path.withCString { al_mobile_asset(UnsafeMutablePointer(mutating: $0), &body, &n, &mime) }
        defer {
            if let body { al_mobile_free(UnsafeMutableRawPointer(body)) }
            if let mime { al_mobile_free(UnsafeMutableRawPointer(mime)) }
        }
        let data = body.map { Data(bytes: $0, count: n) } ?? Data()
        return Asset(body: data, mime: mime.map { String(cString: $0) } ?? "text/plain; charset=utf-8", status: Int(status))
    }

    func webView(_ webView: WKWebView, start task: WKURLSchemeTask) {
        guard let url = task.request.url, url.scheme == "accesslayer", url.host == "app",
              url.port == nil, url.user == nil, url.password == nil else {
            task.didFailWithError(URLError(.unsupportedURL))
            return
        }
        var headers = [
            "X-Content-Type-Options": "nosniff",
            "Cache-Control": "no-store",
            "Referrer-Policy": "no-referrer",
            "Content-Security-Policy": csp,
        ]
        let path = url.path.isEmpty ? "/index.html" : url.path
        let asset = (task.request.httpMethod ?? "GET") == "GET" && !path.contains("\0")
            ? loadAsset(path) : Asset(body: Data(), mime: "text/plain; charset=utf-8", status: 405)
        let a = asset ?? Asset(body: Data(), mime: "text/plain; charset=utf-8", status: 404)
        headers["Content-Type"] = a.mime
        let resp = HTTPURLResponse(url: url, statusCode: a.status, httpVersion: "HTTP/1.1", headerFields: headers)!
        task.didReceive(resp)
        task.didReceive(a.body)
        task.didFinish()
    }

    func webView(_ webView: WKWebView, stop task: WKURLSchemeTask) {}

    // MARK: Navigation: only the app's own start page loads in the web view.

    func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction, decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
        if let url = action.request.url, url.scheme == "accesslayer", url.host == "app", url.query == nil,
           ["", "/", "/index.html"].contains(url.path) {
            decisionHandler(.allow)
            return
        }
        decisionHandler(.cancel)
    }

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        // The bundle may talk to the core only after its raw HTML sinks are proven locked.
        webView.callAsyncJavaScript(coreString(4), arguments: [:], in: nil, in: appWorld) { [weak self] result in
            if case .success(let v) = result, (v as? Bool) == true { return }
            self?.showFatal("The app's page lock did not run, so the app stopped.")
        }
    }

    // MARK: Messages from the page

    func userContentController(_ ucc: WKUserContentController, didReceive message: WKScriptMessage, replyHandler: @escaping (Any?, String?) -> Void) {
        let origin = message.frameInfo.securityOrigin
        let allowed = origin.protocol.withCString { proto in
            origin.host.withCString { host in
                al_mobile_allowed_origin(message.frameInfo.isMainFrame ? 1 : 0, UnsafeMutablePointer(mutating: proto), UnsafeMutablePointer(mutating: host), origin.port)
            }
        }
        guard allowed == 1 else {
            replyHandler(nil, "forbidden origin or frame")
            return
        }
        guard let body = message.body as? String, let data = body.data(using: .utf8),
              data.count > 0, data.count <= Int(al_mobile_max_ipc_bytes()) else {
            replyHandler(nil, "IPC payload must be a JSON string within the size limit")
            return
        }
        let id = nextReplyID
        nextReplyID += 1
        pendingReplies[id] = replyHandler
        data.withUnsafeBytes { raw in
            al_mobile_dispatch(id, UnsafeMutablePointer(mutating: raw.bindMemory(to: CChar.self).baseAddress), data.count)
        }
    }

    // MARK: Callbacks from the core (main thread)

    func deliverReply(_ id: UInt64, _ data: Data) {
        guard let handler = pendingReplies.removeValue(forKey: id) else { return }
        handler(String(data: data, encoding: .utf8) ?? #"{"ok":false,"error":{"code":"internal_error","message":"invalid utf8"}}"#, nil)
    }

    func deliverNotice(_ data: Data) {
        guard let webView, let notice = try? JSONSerialization.jsonObject(with: data) else { return }
        let script = "if (typeof window.__alReceiveNotice === 'function') { window.__alReceiveNotice(notice); } else { (window.__alPendingNotices = window.__alPendingNotices || []).push(notice); }"
        webView.callAsyncJavaScript(script, arguments: ["notice": notice], in: nil, in: appWorld, completionHandler: nil)
    }

    func presentConfirm(_ id: UInt64, _ data: Data) {
        let req = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any] ?? [:]
        let message = [req["message"] as? String, req["detail"] as? String].compactMap { $0 }.filter { !$0.isEmpty }.joined(separator: "\n\n")
        let alert = UIAlertController(title: req["title"] as? String, message: message, preferredStyle: .alert)
        alert.addAction(UIAlertAction(title: (req["cancelLabel"] as? String).nonEmpty ?? "Cancel", style: .cancel) { _ in
            al_mobile_answer_confirm(id, 0)
        })
        let destructive = (req["destructive"] as? Bool) == true
        alert.addAction(UIAlertAction(title: (req["confirmLabel"] as? String).nonEmpty ?? "OK", style: destructive ? .destructive : .default) { _ in
            al_mobile_answer_confirm(id, 1)
        })
        present(alert)
    }

    func presentSecret(_ id: UInt64, _ data: Data) {
        let req = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any] ?? [:]
        let alert = UIAlertController(title: req["title"] as? String, message: req["message"] as? String, preferredStyle: .alert)
        alert.addTextField { field in
            field.isSecureTextEntry = true
            field.placeholder = req["placeholder"] as? String
            field.autocorrectionType = .no
            field.autocapitalizationType = .none
            field.textContentType = .oneTimeCode
        }
        alert.addAction(UIAlertAction(title: (req["cancelLabel"] as? String).nonEmpty ?? "Cancel", style: .cancel) { _ in
            al_mobile_answer_secret(id, nil, 0, 0)
        })
        alert.addAction(UIAlertAction(title: (req["confirmLabel"] as? String).nonEmpty ?? "OK", style: .default) { [weak alert] _ in
            var bytes = Array((alert?.textFields?.first?.text ?? "").utf8)
            alert?.textFields?.first?.text = ""
            bytes.withUnsafeMutableBufferPointer { buf in
                buf.withMemoryRebound(to: CChar.self) { al_mobile_answer_secret(id, $0.baseAddress, buf.count, 1) }
            }
            // Go has its own copy now; wipe this one.
            for i in bytes.indices { bytes[i] = 0 }
        })
        present(alert)
    }

    private func present(_ controller: UIViewController) {
        var top: UIViewController = self
        while let next = top.presentedViewController { top = next }
        top.present(controller, animated: true)
    }

    // The document picker for an attachment: a PDF or an image from Files, or a photo. The
    // shell reads the bytes and hands them to Go, which never opens a path.
    private var picker: DocumentPick?

    func presentDocumentPicker(_ id: UInt64) {
        let pick = DocumentPick(id: id) { [weak self] in self?.picker = nil }
        picker = pick
        let sheet = UIAlertController(title: "Attach a document", message: nil, preferredStyle: .actionSheet)
        sheet.addAction(UIAlertAction(title: "Choose File", style: .default) { [weak self] _ in
            let files = UIDocumentPickerViewController(forOpeningContentTypes: [.pdf, .image], asCopy: true)
            files.delegate = pick
            self?.present(files)
        })
        sheet.addAction(UIAlertAction(title: "Photo Library", style: .default) { [weak self] _ in
            var config = PHPickerConfiguration()
            config.filter = .images
            config.selectionLimit = 1
            let photos = PHPickerViewController(configuration: config)
            photos.delegate = pick
            self?.present(photos)
        })
        sheet.addAction(UIAlertAction(title: "Cancel", style: .cancel) { _ in pick.answer(nil, nil) })
        sheet.popoverPresentationController?.sourceView = view
        present(sheet)
    }

    private func showFatal(_ text: String) {
        webView?.removeFromSuperview()
        let label = UILabel(frame: view.bounds.insetBy(dx: 24, dy: 24))
        label.autoresizingMask = [.flexibleWidth, .flexibleHeight]
        label.numberOfLines = 0
        label.textAlignment = .center
        label.text = text
        view.addSubview(label)
    }
}

private extension Optional where Wrapped == String {
    var nonEmpty: String? { (self?.isEmpty ?? true) ? nil : self }
}

// MARK: C callbacks. They copy the bytes, then hop to the main thread.

private let callbacks = al_mobile_callbacks(
    reply: { id, body, n in
        let data = copyBytes(body, n)
        DispatchQueue.main.async { ShellController.shared?.deliverReply(id, data) }
    },
    notify: { body, n in
        let data = copyBytes(body, n)
        DispatchQueue.main.async { ShellController.shared?.deliverNotice(data) }
    },
    confirm: { id, req, n in
        let data = copyBytes(req, n)
        DispatchQueue.main.async {
            guard let shell = ShellController.shared else { al_mobile_answer_confirm(id, 0); return }
            shell.presentConfirm(id, data)
        }
    },
    read_secret: { id, req, n in
        let data = copyBytes(req, n)
        DispatchQueue.main.async {
            guard let shell = ShellController.shared else { al_mobile_answer_secret(id, nil, 0, 0); return }
            shell.presentSecret(id, data)
        }
    },
    open_url: { raw in
        // https links, and the wallet apps' links that the core builds (cmd/mobile/wallet.go).
        let allowed: Set<String> = ["https", "wc", "metamask", "rainbow", "trust"]
        guard let raw, let url = URL(string: String(cString: raw)), let scheme = url.scheme, allowed.contains(scheme) else { return 0 }
        DispatchQueue.main.async { UIApplication.shared.open(url) }
        return 1
    },
    pick_document: { id in
        DispatchQueue.main.async {
            guard let shell = ShellController.shared else { al_mobile_answer_document(id, nil, nil, 0, 0); return }
            shell.presentDocumentPicker(id)
        }
    },
    voice_command: { id, req, n in
        let data = copyBytes(req, n)
        DispatchQueue.main.async { MobileVoice.shared.command(id, data) }
    }
)

/// One document pick. It answers Go exactly once.
final class DocumentPick: NSObject, UIDocumentPickerDelegate, PHPickerViewControllerDelegate {
    private let id: UInt64
    private let done: () -> Void
    private var answered = false
    // The largest file handed to Go (cmd/mobile, maxPickedBytes).
    private let maxBytes = 32 << 20

    init(id: UInt64, done: @escaping () -> Void) {
        self.id = id
        self.done = done
    }

    func answer(_ name: String?, _ data: Data?) {
        guard !answered else { return }
        answered = true
        if let name, let data, data.count <= maxBytes {
            name.withCString { cname in
                data.withUnsafeBytes { raw in
                    al_mobile_answer_document(id, UnsafeMutablePointer(mutating: cname), UnsafeMutablePointer(mutating: raw.bindMemory(to: CChar.self).baseAddress), raw.count, 1)
                }
            }
        } else {
            al_mobile_answer_document(id, nil, nil, 0, 0)
        }
        done()
    }

    func documentPicker(_ controller: UIDocumentPickerViewController, didPickDocumentsAt urls: [URL]) {
        guard let url = urls.first else { answer(nil, nil); return }
        let data = try? Data(contentsOf: url, options: .mappedIfSafe)
        answer(url.lastPathComponent, data)
        try? FileManager.default.removeItem(at: url)
    }

    func documentPickerWasCancelled(_ controller: UIDocumentPickerViewController) {
        answer(nil, nil)
    }

    func picker(_ picker: PHPickerViewController, didFinishPicking results: [PHPickerResult]) {
        picker.dismiss(animated: true)
        guard let provider = results.first?.itemProvider else { answer(nil, nil); return }
        provider.loadDataRepresentation(forTypeIdentifier: UTType.image.identifier) { [weak self] data, _ in
            DispatchQueue.main.async { self?.answer("photo.jpg", data) }
        }
    }
}

final class AppDelegate: UIResponder, UIApplicationDelegate {
    var window: UIWindow?

    func application(_ application: UIApplication, didFinishLaunchingWithOptions launchOptions: [UIApplication.LaunchOptionsKey: Any]?) -> Bool {
        al_mobile_set_callbacks(callbacks)
        let support = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
            .appendingPathComponent("AccessLayer", isDirectory: true)
        let version = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "0"
        // The WalletConnect project ID comes from the WALLETCONNECT_PROJECT_ID build setting.
        let projectID = Bundle.main.object(forInfoDictionaryKey: "ALWalletConnectProjectID") as? String ?? ""
        let err = support.path.withCString { dir in
            "ios".withCString { platform in
                version.withCString { v in
                    projectID.withCString { wc in
                        al_mobile_start(UnsafeMutablePointer(mutating: dir), UnsafeMutablePointer(mutating: platform), UnsafeMutablePointer(mutating: v), UnsafeMutablePointer(mutating: wc))
                    }
                }
            }
        }
        if let err {
            NSLog("Access Layer core did not start: %@", String(cString: err))
            al_mobile_free(UnsafeMutableRawPointer(err))
        }
        return true
    }

    // Apps built with the iOS 27 SDK must use the scene life cycle; SceneDelegate owns the window.
    func application(_ application: UIApplication, configurationForConnecting connectingSceneSession: UISceneSession, options: UIScene.ConnectionOptions) -> UISceneConfiguration {
        let config = UISceneConfiguration(name: nil, sessionRole: connectingSceneSession.role)
        config.delegateClass = SceneDelegate.self
        return config
    }

    func applicationWillTerminate(_ application: UIApplication) {
        al_mobile_stop()
    }
}

final class SceneDelegate: UIResponder, UIWindowSceneDelegate {
    var window: UIWindow?

    func scene(_ scene: UIScene, willConnectTo session: UISceneSession, options connectionOptions: UIScene.ConnectionOptions) {
        guard let windowScene = scene as? UIWindowScene else { return }
        let window = UIWindow(windowScene: windowScene)
        window.rootViewController = ShellController()
        window.makeKeyAndVisible()
        self.window = window
        for context in connectionOptions.urlContexts { openPaymentLink(context.url) }
    }

    func scene(_ scene: UIScene, openURLContexts URLContexts: Set<UIOpenURLContext>) {
        for context in URLContexts { openPaymentLink(context.url) }
    }

    // Hands incoming payment links to Go for validation and queueing.
    private func openPaymentLink(_ url: URL) {
        guard url.scheme == "accesslayer" else { return }
        let data = Data(url.absoluteString.utf8)
        guard !data.isEmpty else { return }
        data.withUnsafeBytes { raw in
            al_mobile_open_payment_link(UnsafeMutablePointer(mutating: raw.bindMemory(to: CChar.self).baseAddress), data.count)
        }
    }

    // The user comes back from the wallet app: a request that waits needs its relay socket.
    func sceneDidEnterBackground(_ scene: UIScene) { MobileVoice.shared.cancel() }

    func sceneDidBecomeActive(_ scene: UIScene) {
        al_mobile_foreground()
    }
}

UIApplicationMain(CommandLine.argc, CommandLine.unsafeArgv, nil, NSStringFromClass(AppDelegate.self))
