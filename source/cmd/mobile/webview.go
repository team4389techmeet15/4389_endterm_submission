package main

import (
	"io/fs"
	"net/http"
	"path"
	"strings"
)

// The locked web view, the same as desktop's (DA-03, DA-04, cmd/desktop/shell_darwin.m): the
// page is served only from accesslayer://app under a strict CSP, the app bundle runs in an
// isolated content world whose raw HTML sinks are locked first, and WebRTC is removed in both
// worlds. The strings live in Go so the iOS and Android shells use the same ones.

// strictCSP is the Content-Security-Policy of every accesslayer://app response.
const strictCSP = `default-src 'none'; script-src 'none'; style-src 'self'; img-src 'self'; font-src 'self'; connect-src 'none'; frame-src 'none'; object-src 'none'; base-uri 'none'; form-action 'none'; require-trusted-types-for 'script'; trusted-types 'none'`

// sinkLockScript runs first in the app world and locks raw HTML sinks and string-to-code.
const sinkLockScript = `(() => {  const deny = (name) => function () { throw new TypeError(name + ' is disabled in Access Layer'); };  const lockSetter = (proto, prop) => {    const d = proto && Object.getOwnPropertyDescriptor(proto, prop);    if (d && d.configurable) Object.defineProperty(proto, prop, { get: d.get, set: deny(prop), configurable: false });  };  const lockValue = (obj, prop, value) => {    if (obj && prop in obj) Object.defineProperty(obj, prop, { value, writable: false, configurable: false });  };  const lockMethod = (obj, prop) => lockValue(obj, prop, deny(prop));  lockSetter(Element.prototype, 'outerHTML');  lockSetter(ShadowRoot.prototype, 'innerHTML');  lockSetter(HTMLIFrameElement.prototype, 'srcdoc');  lockMethod(Element.prototype, 'insertAdjacentHTML');  lockMethod(Element.prototype, 'setHTMLUnsafe');  lockMethod(ShadowRoot.prototype, 'setHTMLUnsafe');  lockMethod(Document, 'parseHTMLUnsafe');  lockMethod(Document.prototype, 'write');  lockMethod(Document.prototype, 'writeln');  lockMethod(Document.prototype, 'execCommand');  lockMethod(Range.prototype, 'createContextualFragment');  lockMethod(DOMParser.prototype, 'parseFromString');  const unsafeAttr = (name) => { const n = String(name).toLowerCase(); return n.startsWith('on') || n === 'srcdoc'; };  const setAttr = Element.prototype.setAttribute;  const setAttrNS = Element.prototype.setAttributeNS;  lockValue(Element.prototype, 'setAttribute', function (name, value) {    if (unsafeAttr(name)) throw new TypeError('setAttribute(' + name + ') is disabled in Access Layer');    return setAttr.call(this, name, value);  });  lockValue(Element.prototype, 'setAttributeNS', function (ns, name, value) {    if (unsafeAttr(String(name).split(':').pop())) throw new TypeError('setAttributeNS(' + name + ') is disabled in Access Layer');    return setAttrNS.call(this, ns, name, value);  });  const frameTags = new Set(['iframe', 'frame', 'object', 'embed']);  const createEl = Document.prototype.createElement;  const createElNS = Document.prototype.createElementNS;  lockValue(Document.prototype, 'createElement', function (tag, opts) {    if (frameTags.has(String(tag).toLowerCase())) throw new TypeError('<' + tag + '> is disabled in Access Layer');    return createEl.call(this, tag, opts);  });  lockValue(Document.prototype, 'createElementNS', function (ns, tag, opts) {    if (frameTags.has(String(tag).split(':').pop().toLowerCase())) throw new TypeError('<' + tag + '> is disabled in Access Layer');    return createElNS.call(this, ns, tag, opts);  });  lockValue(window, 'eval', deny('eval'));  const ctors = [function () {}, async function () {}, function* () {}, async function* () {}].map((f) => f.constructor);  for (const C of ctors) {    const blocked = deny(C.name || 'Function');    lockValue(C.prototype, 'constructor', blocked);  }  lockValue(window, 'Function', deny('Function'));  for (const t of ['setTimeout', 'setInterval']) {    const orig = window[t];    lockValue(window, t, function (handler, ...rest) {      if (typeof handler !== 'function') throw new TypeError(t + ' with a string is disabled in Access Layer');      return orig.call(window, handler, ...rest);    });  }  lockSetter(Element.prototype, 'innerHTML');})();`

// webRTCLockScript removes the WebRTC constructors in both worlds.
const webRTCLockScript = `(() => {  for (const name of ['RTCPeerConnection', 'webkitRTCPeerConnection', 'RTCSessionDescription', 'RTCIceCandidate', 'RTCDataChannel']) {    if (name in window) Object.defineProperty(window, name, { value: function () { throw new TypeError(name + ' is disabled in Access Layer'); }, writable: false, configurable: false });  }})();`

// sinkProbeScript returns true only when a raw HTML sink throws TypeError.
const sinkProbeScript = `try { document.createElement('div').innerHTML = '<b></b>'; return false; } catch (e) { return e instanceof TypeError; }`

// maxIPCRequestBytes bounds one web view message, as on desktop.
const maxIPCRequestBytes = 256 * 1024

// allowedOrigin reports whether a script message comes from the app's own main frame.
func allowedOrigin(mainFrame bool, protocol, host string, port int) bool {
	return mainFrame && protocol == "accesslayer" && host == "app" && port == 0
}

var assetMIMEs = map[string]string{
	".html":  "text/html; charset=utf-8",
	".js":    "text/javascript; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".svg":   "image/svg+xml",
	".png":   "image/png",
	".ico":   "image/x-icon",
	".woff2": "font/woff2",
	".json":  "application/json; charset=utf-8",
}

// serveAsset resolves a path of the embedded frontend with the same rules as desktop's
// ServeAsset: no traversal, no NUL or backslash, and a MIME allow-list.
func serveAsset(assets fs.FS, rawPath string) (body []byte, mime string, status int) {
	const plain = "text/plain; charset=utf-8"
	if assets == nil {
		return nil, plain, http.StatusNotFound
	}
	if strings.ContainsAny(rawPath, "\\\x00") || strings.Contains(rawPath, "..") {
		return nil, plain, http.StatusBadRequest
	}
	if rawPath == "" || rawPath == "/" {
		rawPath = "/index.html"
	}
	if !strings.HasPrefix(rawPath, "/") {
		return nil, plain, http.StatusBadRequest
	}
	clean := path.Clean(rawPath)
	mime, ok := assetMIMEs[strings.ToLower(path.Ext(clean))]
	if !ok {
		return nil, plain, http.StatusNotFound
	}
	data, err := fs.ReadFile(assets, strings.TrimPrefix(clean, "/"))
	if err != nil {
		return nil, plain, http.StatusNotFound
	}
	return data, mime, http.StatusOK
}
