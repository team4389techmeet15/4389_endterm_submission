// Voice engine "apple-new-en-US" (DA-60): Apple's SpeechAnalyzer with the
// SpeechTranscriber module (macOS 26+). No hints and no custom model, on purpose, so it can be
// compared with the older API. Audio stays on this Mac; the model is Apple's on-device model,
// which macOS downloads once on first use.
//
// scripts/build-voice-newapi-lib.sh compiles this file into a static library. The Objective-C
// voice code (voice_darwin.m) calls the @_cdecl functions below when built with the
// "speechanalyzer" tag. Events go back as JSON through the C callback the caller passes in.
import AVFoundation
import Foundation
import Speech

public typealias ALVoiceEmit = @convention(c) (UnsafePointer<CChar>?, Int) -> Void

private func send(_ emit: ALVoiceEmit, _ event: [String: Any]) {
    guard let data = try? JSONSerialization.data(withJSONObject: event) else { return }
    data.withUnsafeBytes { raw in
        emit(raw.baseAddress?.assumingMemoryBound(to: CChar.self), data.count)
    }
}

@available(macOS 26, *)
private actor NewAPIVoice {
    static let shared = NewAPIVoice()

    private var audio: AVAudioEngine?
    private var input: AsyncStream<AnalyzerInput>.Continuation?
    private var analyzer: SpeechAnalyzer?
    private var results: Task<Void, Never>?
    private var session: UInt64 = 0
    private var engineID = ""
    private var emit: ALVoiceEmit?
    private var stopTime: Date?

    private func event(_ fields: [String: Any], for s: UInt64) {
        guard let emit, s == session else { return }
        var e = fields
        e["engine"] = engineID
        e["session"] = s
        send(emit, e)
    }

    private var announced = false

    fileprivate func announceListening(for s: UInt64) {
        guard s == session, audio != nil, !announced else { return }
        announced = true
        event(["type": "state", "state": "listening"], for: s)
    }

    private func fail(_ message: String, for s: UInt64) {
        event(["type": "error", "message": message], for: s)
        event(["type": "state", "state": "idle"], for: s)
        teardown()
    }

    private func teardown() {
        audio?.inputNode.removeTap(onBus: 0)
        audio?.stop()
        audio = nil
        input?.finish()
        input = nil
        analyzer = nil
    }

    func start(engine: String, session s: UInt64, emit: ALVoiceEmit) async {
        teardown()
        results?.cancel()
        engineID = engine
        session = s
        self.emit = emit
        stopTime = nil
        do {
            guard SpeechTranscriber.isAvailable else {
                throw VoiceError("The new Apple speech API is not available on this Mac.")
            }
            guard let locale = await SpeechTranscriber.supportedLocale(equivalentTo: Locale(identifier: "en_US")) else {
                throw VoiceError("The new Apple speech API does not support English (US) on this Mac.")
            }
            // Progressive: volatile results while speaking, then final results.
            let transcriber = SpeechTranscriber(locale: locale, preset: .progressiveTranscription)
            if let request = try await AssetInventory.assetInstallationRequest(supporting: [transcriber]) {
                event(["type": "partial", "text": "Downloading Apple's speech model…"], for: s)
                try await request.downloadAndInstall()
            }
            guard let format = await SpeechAnalyzer.bestAvailableAudioFormat(compatibleWith: [transcriber]) else {
                throw VoiceError("No audio format is available for the new Apple speech API.")
            }
            // Start the microphone before the model loads and buffer its audio in the stream, so
            // the first word is not cut off. Loading the model first lost the start of "Send"
            // with real voices, and the fragment came back as a stray digit ("70.005").
            let (stream, continuation) = AsyncStream<AnalyzerInput>.makeStream()
            input = continuation
            let audio = AVAudioEngine()
            let node = audio.inputNode
            let micFormat = node.outputFormat(forBus: 0)
            guard micFormat.sampleRate > 0, let converter = AVAudioConverter(from: micFormat, to: format) else {
                throw VoiceError("No microphone input was found.")
            }
            let heard = TapFlag()
            node.installTap(onBus: 0, bufferSize: 4096, format: micFormat) { [weak self] buffer, _ in
                if !heard.isSet, hasSignal(buffer) {
                    heard.isSet = true
                    Task { await self?.announceListening(for: s) }
                }
                let capacity = AVAudioFrameCount(Double(buffer.frameLength) * format.sampleRate / micFormat.sampleRate) + 64
                guard let out = AVAudioPCMBuffer(pcmFormat: format, frameCapacity: capacity) else { return }
                var fed = false
                var err: NSError?
                converter.convert(to: out, error: &err) { _, status in
                    if fed {
                        status.pointee = .noDataNow
                        return nil
                    }
                    fed = true
                    status.pointee = .haveData
                    return buffer
                }
                if out.frameLength > 0 {
                    continuation.yield(AnalyzerInput(buffer: out))
                }
            }
            audio.prepare()
            try audio.start()
            self.audio = audio
            announced = false
            // "listening" waits for the first buffer with sound, or two seconds. A Bluetooth
            // headset (AirPods) delivers silence while it switches to its microphone profile;
            // showing "listening" at start made the first words fall into that gap.
            Task { [weak self] in
                try? await Task.sleep(for: .seconds(2))
                await self?.announceListening(for: s)
            }

            let analyzer = SpeechAnalyzer(modules: [transcriber])
            try await analyzer.prepareToAnalyze(in: format)
            self.analyzer = analyzer
            results = Task { [weak self] in
                var finalized = ""
                do {
                    for try await r in transcriber.results {
                        let text = String(r.text.characters)
                        if r.isFinal {
                            finalized += text
                            await self?.event(["type": "partial", "text": finalized], for: s)
                        } else {
                            await self?.event(["type": "partial", "text": finalized + text], for: s)
                        }
                    }
                    await self?.finish(text: finalized, for: s)
                } catch {
                    await self?.fail(error.localizedDescription, for: s)
                }
            }
            // Reads the audio buffered since the microphone started, then follows it live.
            try await analyzer.start(inputSequence: stream)
        } catch {
            fail((error as? VoiceError)?.message ?? error.localizedDescription, for: s)
        }
    }

    private func finish(text: String, for s: UInt64) {
        let ms = stopTime.map { Int(Date().timeIntervalSince($0) * 1000) } ?? 0
        event(["type": "final", "text": text.trimmingCharacters(in: .whitespacesAndNewlines), "elapsedMs": ms], for: s)
        event(["type": "state", "state": "idle"], for: s)
        teardown()
    }

    func stop() async {
        guard audio != nil else { return }
        let s = session
        audio?.inputNode.removeTap(onBus: 0)
        audio?.stop()
        audio = nil
        input?.finish()
        input = nil
        stopTime = Date()
        event(["type": "state", "state": "transcribing"], for: s)
        // The user may stop while the model is still loading; the buffered audio is kept, so
        // wait for the analyzer (start() continues while this actor method is suspended).
        var waited = 0
        while analyzer == nil && s == session && waited < 200 {
            try? await Task.sleep(nanoseconds: 50_000_000)
            waited += 1
        }
        guard s == session, let analyzer else { return }
        do {
            try await analyzer.finalizeAndFinishThroughEndOfInput()
        } catch {
            fail(error.localizedDescription, for: s)
        }
    }

    func cancel() async {
        let s = session
        let analyzer = self.analyzer
        event(["type": "state", "state": "idle"], for: s)
        session &+= 1  // drop every later event of the cancelled session
        results?.cancel()
        teardown()
        await analyzer?.cancelAndFinishNow()
    }
}

private struct VoiceError: Error {
    let message: String
    init(_ m: String) { message = m }
}

/// Returns 1 when SpeechTranscriber can run on this Mac.
@_cdecl("al_newapi_available")
public func alNewAPIAvailable() -> Int32 {
    if #available(macOS 26, *) {
        return SpeechTranscriber.isAvailable ? 1 : 0
    }
    return 0
}

@_cdecl("al_newapi_start")
public func alNewAPIStart(_ engine: UnsafePointer<CChar>, _ session: UInt64, _ emit: ALVoiceEmit) -> Int32 {
    guard #available(macOS 26, *) else { return 0 }
    let id = String(cString: engine)
    Task { await NewAPIVoice.shared.start(engine: id, session: session, emit: emit) }
    return 1
}

@_cdecl("al_newapi_stop")
public func alNewAPIStop() {
    guard #available(macOS 26, *) else { return }
    Task { await NewAPIVoice.shared.stop() }
}

@_cdecl("al_newapi_cancel")
public func alNewAPICancel() {
    guard #available(macOS 26, *) else { return }
    Task { await NewAPIVoice.shared.cancel() }
}

// Set and read only on the audio tap's thread, which delivers buffers one at a time.
private final class TapFlag: @unchecked Sendable {
    var isSet = false
}

// True when the buffer holds any non-zero sample. A live microphone always has some noise;
// exact zeros mean the device is not delivering audio yet.
private func hasSignal(_ buffer: AVAudioPCMBuffer) -> Bool {
    guard buffer.frameLength > 0 else { return false }
    guard let samples = buffer.floatChannelData?[0] else { return true }
    for i in 0..<Int(buffer.frameLength) where samples[i] != 0 {
        return true
    }
    return false
}
