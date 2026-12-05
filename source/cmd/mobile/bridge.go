package main

/*
#include <stdint.h>
#include <stdlib.h>

// Callbacks the native shell registers once, before al_mobile_start. Each receives bytes the
// shell must copy before it returns; Go frees them afterwards. They may be called on any
// thread.
typedef struct {
	void (*reply)(uint64_t id, const char *body, size_t len);
	void (*notify)(const char *body, size_t len);
	void (*confirm)(uint64_t id, const char *req, size_t len);
	void (*read_secret)(uint64_t id, const char *req, size_t len);
	int (*open_url)(const char *url);
	void (*pick_document)(uint64_t id);
	void (*voice_command)(uint64_t id, const char *req, size_t len);
} al_mobile_callbacks;

static al_mobile_callbacks al_cb;

static void al_set_callbacks(al_mobile_callbacks cb) { al_cb = cb; }
static int al_callbacks_ready(void) {
	return al_cb.reply && al_cb.notify && al_cb.confirm && al_cb.read_secret && al_cb.open_url && al_cb.pick_document;
}
static void al_call_reply(uint64_t id, const char *b, size_t n) { al_cb.reply(id, b, n); }
static void al_call_notify(const char *b, size_t n) { al_cb.notify(b, n); }
static void al_call_confirm(uint64_t id, const char *b, size_t n) { al_cb.confirm(id, b, n); }
static void al_call_read_secret(uint64_t id, const char *b, size_t n) { al_cb.read_secret(id, b, n); }
static int al_call_open_url(const char *u) { return al_cb.open_url(u); }
static void al_call_pick_document(uint64_t id) { al_cb.pick_document(id); }
static void al_call_voice_command(uint64_t id, const char *b, size_t n) { if (al_cb.voice_command) al_cb.voice_command(id, b, n); }
*/
import "C"

import (
	"unsafe"

	"accesslayer/frontend"
	"accesslayer/internal/app"
)

// cNative is the native interface over the registered C callbacks.
type cNative struct{}

func withBytes(b []byte, f func(*C.char, C.size_t)) {
	if len(b) == 0 {
		f(nil, 0)
		return
	}
	p := C.CBytes(b)
	defer C.free(p)
	f((*C.char)(p), C.size_t(len(b)))
}

func (cNative) reply(id uint64, body []byte) {
	withBytes(body, func(p *C.char, n C.size_t) { C.al_call_reply(C.uint64_t(id), p, n) })
}

func (cNative) notify(body []byte) {
	withBytes(body, func(p *C.char, n C.size_t) { C.al_call_notify(p, n) })
}

func (cNative) confirm(id uint64, req []byte) {
	withBytes(req, func(p *C.char, n C.size_t) { C.al_call_confirm(C.uint64_t(id), p, n) })
}

func (cNative) readSecret(id uint64, req []byte) {
	withBytes(req, func(p *C.char, n C.size_t) { C.al_call_read_secret(C.uint64_t(id), p, n) })
}

func (cNative) pickDocument(id uint64) { C.al_call_pick_document(C.uint64_t(id)) }

func (cNative) openURL(rawURL string) bool {
	cs := C.CString(rawURL)
	defer C.free(unsafe.Pointer(cs))
	return C.al_call_open_url(cs) != 0
}

//export al_mobile_set_callbacks
func al_mobile_set_callbacks(cb C.al_mobile_callbacks) {
	C.al_set_callbacks(cb)
}

// al_mobile_start starts the core. walletConnectProjectID is the build's WalletConnect
// project ID, or empty. It returns NULL on success, or an error message the caller frees
// with al_mobile_free.
//
//export al_mobile_start
func al_mobile_start(dataDir, platform, version, walletConnectProjectID *C.char) *C.char {
	if C.al_callbacks_ready() == 0 {
		return C.CString("register the callbacks before starting the core")
	}
	if err := start(cNative{}, C.GoString(dataDir), C.GoString(platform), C.GoString(version), C.GoString(walletConnectProjectID)); err != nil {
		return C.CString(err.Error())
	}
	return nil
}

//export al_mobile_stop
func al_mobile_stop() { stop() }

//export al_mobile_open_payment_link
func al_mobile_open_payment_link(raw *C.char, n C.size_t) {
	if raw == nil || n == 0 || n > app.MaxPaymentLinkBytes {
		openPaymentLink("")
		return
	}
	openPaymentLink(string(C.GoBytes(unsafe.Pointer(raw), C.int(n))))
}

// al_mobile_foreground tells the core the app is in the foreground again, so a wallet
// request that waits gets its relay socket back.
//
//export al_mobile_foreground
func al_mobile_foreground() {
	if c := current(); c != nil {
		c.wallet.wake()
	}
}

// al_mobile_dispatch sends one web view message to the router. The reply comes through the
// reply callback with the same id. The payload is copied before this returns.
//
//export al_mobile_dispatch
func al_mobile_dispatch(id C.uint64_t, payload *C.char, n C.size_t) {
	c := current()
	if c == nil {
		cNative{}.reply(uint64(id), []byte(`{"ok":false,"error":{"code":"internal_error","message":"application router unavailable"}}`))
		return
	}
	if n == 0 || n > maxIPCRequestBytes {
		c.native.reply(uint64(id), []byte(`{"ok":false,"error":{"code":"payload_too_large","message":"request size out of bounds"}}`))
		return
	}
	c.dispatch(uint64(id), C.GoBytes(unsafe.Pointer(payload), C.int(n)))
}

//export al_mobile_answer_confirm
func al_mobile_answer_confirm(id C.uint64_t, ok C.int) {
	if c := current(); c != nil {
		c.answerConfirm(uint64(id), ok != 0)
	}
}

// al_mobile_answer_secret hands Go the secret the user typed. Go copies it; the shell wipes
// its own copy.
//
//export al_mobile_answer_secret
func al_mobile_answer_secret(id C.uint64_t, value *C.char, n C.size_t, confirmed C.int) {
	var v []byte
	if n > 0 && value != nil {
		v = C.GoBytes(unsafe.Pointer(value), C.int(n))
	}
	if c := current(); c != nil {
		c.answerSecret(uint64(id), v, confirmed != 0)
	}
}

// al_mobile_answer_document hands Go the file the user picked: its name without a folder
// and its bytes, or picked 0 when the user cancelled. Go copies both.
//
//export al_mobile_answer_document
func al_mobile_answer_document(id C.uint64_t, name *C.char, data *C.char, n C.size_t, picked C.int) {
	var doc app.PickedDocument
	if picked != 0 && name != nil {
		doc.Name = C.GoString(name)
	}
	if picked != 0 && n > 0 && n <= C.size_t(maxPickedBytes) && data != nil {
		doc.Data = C.GoBytes(unsafe.Pointer(data), C.int(n))
	}
	if c := current(); c != nil {
		c.answerDocument(uint64(id), doc, picked != 0)
	}
}

// al_mobile_asset serves one accesslayer://app path. The caller frees *body and *mime.
//
//export al_mobile_asset
func al_mobile_asset(rawPath *C.char, body **C.char, n *C.size_t, mime **C.char) C.int {
	data, m, status := serveAsset(frontend.Dist(), C.GoString(rawPath))
	*body, *n = nil, 0
	if len(data) > 0 {
		*body = (*C.char)(C.CBytes(data))
		*n = C.size_t(len(data))
	}
	*mime = C.CString(m)
	return C.int(status)
}

// al_mobile_string returns one of the web view's security strings: 1 the CSP, 2 the sink
// lock, 3 the WebRTC lock, 4 the sink probe. The caller frees it.
//
//export al_mobile_string
func al_mobile_string(which C.int) *C.char {
	switch which {
	case 1:
		return C.CString(strictCSP)
	case 2:
		return C.CString(sinkLockScript)
	case 3:
		return C.CString(webRTCLockScript)
	case 4:
		return C.CString(sinkProbeScript)
	}
	return nil
}

// al_mobile_allowed_origin reports whether a script message comes from the app's main frame.
//
//export al_mobile_allowed_origin
func al_mobile_allowed_origin(mainFrame C.int, protocol, host *C.char, port C.long) C.int {
	if allowedOrigin(mainFrame != 0, C.GoString(protocol), C.GoString(host), int(port)) {
		return 1
	}
	return 0
}

//export al_mobile_max_ipc_bytes
func al_mobile_max_ipc_bytes() C.size_t { return maxIPCRequestBytes }

//export al_mobile_free
func al_mobile_free(p unsafe.Pointer) { C.free(p) }

func main() {}

func (cNative) voiceCommand(id uint64, body []byte) {
	withBytes(body, func(p *C.char, n C.size_t) { C.al_call_voice_command(C.uint64_t(id), p, n) })
}

//export al_mobile_answer_voice
func al_mobile_answer_voice(id C.uint64_t, body *C.char, n C.size_t) {
	if c := current(); c != nil && c.voice != nil && n <= 8192 {
		c.voice.answer(uint64(id), C.GoBytes(unsafe.Pointer(body), C.int(n)))
	}
}

//export al_mobile_voice_event
func al_mobile_voice_event(body *C.char, n C.size_t) {
	if c := current(); c != nil && c.voice != nil && n <= 32768 {
		c.voice.event(C.GoBytes(unsafe.Pointer(body), C.int(n)))
	}
}
