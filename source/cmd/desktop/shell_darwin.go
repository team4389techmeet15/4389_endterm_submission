//go:build darwin

package main

/*
#cgo darwin CFLAGS: -fobjc-arc -Wno-deprecated-declarations
#cgo darwin LDFLAGS: -framework Cocoa -framework WebKit -framework Foundation -framework UniformTypeIdentifiers
#include <stdlib.h>
#include "shell_darwin.h"
*/
import "C"

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"sync"
	"sync/atomic"
	"unsafe"

	"accesslayer/internal/app"
	"accesslayer/internal/docread"
)

const (
	appVersionString = "0.1.0"
	maxConcurrentIPC = 32
)

type darwinShell struct {
	assets fs.FS
	router *app.Router
	// lifetime is cancelled when the app terminates; IPC requests derive from it.
	lifetime context.Context

	// promptSlot admits one native dialog at a time; later prompts wait their turn.
	promptSlot chan struct{}
	// ipcSlots bounds in-flight IPC worker goroutines as defense-in-depth.
	ipcSlots chan struct{}
	// trustedTypes reports the sink probe: 0 not yet run, 1 page Trusted Types enforced and
	// app world locked, 2 app world locked but page Trusted Types missing, -1 app world unlocked.
	trustedTypes atomic.Int32
	// webContentRestarts counts WebContent process crashes recovered by a native reload.
	webContentRestarts atomic.Int32

	nextPromptID atomic.Uint64
	mu           sync.Mutex
	confirms     map[uint64]chan int
	picks        map[uint64]chan pickReply
	secrets      map[uint64]chan secretPromptReply
	evals        map[uint64]chan evalJSReply

	pageLoadedOnce sync.Once
	pageLoadedCh   chan struct{}
	terminateFn    func()
	// trustedTypesMissingFn runs when the page-world probe finds Trusted Types unenforced.
	trustedTypesMissingFn func()
}

type secretPromptReply struct {
	secret    []byte
	confirmed bool
}

type evalJSReply struct {
	ok     bool
	result string
}

var (
	shellMu     sync.RWMutex
	activeShell *darwinShell
)

func newDarwinShell(assets fs.FS) *darwinShell {
	return &darwinShell{
		assets:       assets,
		confirms:     make(map[uint64]chan int),
		picks:        make(map[uint64]chan pickReply),
		secrets:      make(map[uint64]chan secretPromptReply),
		evals:        make(map[uint64]chan evalJSReply),
		lifetime:     context.Background(),
		promptSlot:   make(chan struct{}, 1),
		ipcSlots:     make(chan struct{}, maxConcurrentIPC),
		pageLoadedCh: make(chan struct{}),
	}
}

func setActiveShell(s *darwinShell) {
	shellMu.Lock()
	activeShell = s
	shellMu.Unlock()
}

func getActiveShell() *darwinShell {
	shellMu.RLock()
	s := activeShell
	shellMu.RUnlock()
	return s
}

// Host implementation.

func (s *darwinShell) DataDir() (string, error) {
	var cPath *C.char
	var cErr *C.char
	ok := C.al_data_dir(&cPath, &cErr)
	defer func() {
		if cPath != nil {
			C.free(unsafe.Pointer(cPath))
		}
		if cErr != nil {
			C.free(unsafe.Pointer(cErr))
		}
	}()
	if ok == 0 {
		if cErr != nil {
			return "", errors.New(C.GoString(cErr))
		}
		return "", errors.New("data directory unavailable")
	}
	return C.GoString(cPath), nil
}

func (s *darwinShell) Platform() string {
	return "darwin"
}

func (s *darwinShell) AppVersion() string {
	return appVersionString
}

// Notifier implementation.

func (s *darwinShell) Notify(notice app.Notice) {
	raw, err := json.Marshal(notice)
	if err != nil || len(raw) == 0 {
		return
	}
	cBuf := C.CBytes(raw)
	defer C.free(cBuf)
	C.al_push_notice((*C.char)(cBuf), C.size_t(len(raw)))
}

// Prompter implementation.

// acquirePrompt waits for the single native dialog slot.
func (s *darwinShell) acquirePrompt(ctx context.Context) error {
	select {
	case s.promptSlot <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *darwinShell) releasePrompt() { <-s.promptSlot }

// Confirm shows one native confirmation. All text comes from internal/app, which builds it
// from Go constants and validated values; the WebView never supplies dialog text.
func (s *darwinShell) Confirm(ctx context.Context, req app.ConfirmRequest) (bool, error) {
	choice, err := s.confirm(ctx, req, "")
	return choice == 1, err
}

func (s *darwinShell) ConfirmX402Payment(ctx context.Context, req app.ConfirmRequest) (app.X402PaymentChoice, error) {
	choice, err := s.confirm(ctx, req, "Allow future payments")
	return app.X402PaymentChoice(choice), err
}

func (s *darwinShell) confirm(ctx context.Context, req app.ConfirmRequest, alternative string) (int, error) {
	if err := s.acquirePrompt(ctx); err != nil {
		return 0, err
	}
	defer s.releasePrompt()
	id := s.nextPromptID.Add(1)
	ch := make(chan int, 1)
	s.mu.Lock()
	s.confirms[id] = ch
	s.mu.Unlock()

	cTitle := C.CString(req.Title)
	cMsg := C.CString(req.Message)
	cDetail := C.CString(req.Detail)
	cConfirm := C.CString(req.ConfirmLabel)
	cCancel := C.CString(req.CancelLabel)
	cAlternative := C.CString(alternative)
	defer func() {
		// The detail of a Sensitive dialog is a secret such as a recovery phrase: every C
		// copy is wiped before it is freed (VHA-021). The native side makes its own copies.
		for _, p := range []*C.char{cTitle, cMsg, cDetail, cConfirm, cCancel, cAlternative} {
			C.al_free_cstring_wiped(p)
		}
	}()

	destructive := C.int(0)
	if req.Destructive {
		destructive = 1
	}
	sensitive := C.int(0)
	if req.Sensitive {
		sensitive = 1
	}
	C.al_confirm_dialog(C.uint64_t(id), cTitle, cMsg, cDetail, cConfirm, cCancel, cAlternative, destructive, sensitive)

	select {
	case confirmed := <-ch:
		return confirmed, nil
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.confirms, id)
		s.mu.Unlock()
		C.al_dismiss_dialog(C.uint64_t(id))
		return 0, ctx.Err()
	}
}

func (s *darwinShell) ReadSecret(ctx context.Context, req app.SecretPromptRequest) ([]byte, bool, error) {
	if err := s.acquirePrompt(ctx); err != nil {
		return nil, false, err
	}
	defer s.releasePrompt()
	id := s.nextPromptID.Add(1)
	ch := make(chan secretPromptReply, 1)
	s.mu.Lock()
	s.secrets[id] = ch
	s.mu.Unlock()

	cTitle := C.CString(req.Title)
	cMsg := C.CString(req.Message)
	cPlaceholder := C.CString(req.Placeholder)
	cConfirm := C.CString(req.ConfirmLabel)
	cCancel := C.CString(req.CancelLabel)
	defer func() {
		C.free(unsafe.Pointer(cTitle))
		C.free(unsafe.Pointer(cMsg))
		C.free(unsafe.Pointer(cPlaceholder))
		C.free(unsafe.Pointer(cConfirm))
		C.free(unsafe.Pointer(cCancel))
	}()

	C.al_secret_dialog(C.uint64_t(id), cTitle, cMsg, cPlaceholder, cConfirm, cCancel)

	select {
	case rep := <-ch:
		return rep.secret, rep.confirmed, nil
	case <-ctx.Done():
		// Delete and drain under s.mu so a racing alGoSecretDone either never sends
		// or has already sent into ch and gets wiped here before returning.
		s.mu.Lock()
		delete(s.secrets, id)
		select {
		case rep := <-ch:
			for i := range rep.secret {
				rep.secret[i] = 0
			}
		default:
		}
		s.mu.Unlock()
		C.al_dismiss_dialog(C.uint64_t(id))
		return nil, false, ctx.Err()
	}
}

// BrowserLauncher implementation.

func (s *darwinShell) ListBrowsers(ctx context.Context) ([]app.BrowserInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var cJSON *C.char
	var cLen C.size_t
	var cErr *C.char
	ok := C.al_list_browsers(&cJSON, &cLen, &cErr)
	defer func() {
		if cJSON != nil {
			C.free(unsafe.Pointer(cJSON))
		}
		if cErr != nil {
			C.free(unsafe.Pointer(cErr))
		}
	}()
	if ok == 0 {
		if cErr != nil {
			return nil, errors.New(C.GoString(cErr))
		}
		return nil, errors.New("failed to enumerate browsers")
	}
	raw := C.GoBytes(unsafe.Pointer(cJSON), C.int(cLen))
	var browsers []app.BrowserInfo
	if err := json.Unmarshal(raw, &browsers); err != nil {
		return nil, err
	}
	return browsers, nil
}

func (s *darwinShell) OpenExternalURL(ctx context.Context, rawURL string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cURL := C.CString(rawURL)
	defer C.free(unsafe.Pointer(cURL))
	var cErr *C.char
	ok := C.al_open_external_url(cURL, &cErr)
	if cErr != nil {
		defer C.free(unsafe.Pointer(cErr))
	}
	if ok == 0 {
		if cErr != nil {
			return errors.New(C.GoString(cErr))
		}
		return errors.New("failed to open external URL")
	}
	return nil
}

func (s *darwinShell) OpenBridgeURL(ctx context.Context, bundleID string, bridgeURL string) error {
	return s.openBridgeURL(ctx, bundleID, bridgeURL, true)
}

func (s *darwinShell) openBridgeURL(ctx context.Context, bundleID string, bridgeURL string, activate bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cBid := C.CString(bundleID)
	cURL := C.CString(bridgeURL)
	defer func() {
		C.free(unsafe.Pointer(cBid))
		C.free(unsafe.Pointer(cURL))
	}()
	act := C.int(0)
	if activate {
		act = 1
	}
	var cErr *C.char
	ok := C.al_open_bridge_url(cBid, cURL, act, &cErr)
	if cErr != nil {
		defer C.free(unsafe.Pointer(cErr))
	}
	if ok == 0 {
		if cErr != nil {
			return errors.New(C.GoString(cErr))
		}
		return errors.New("failed to launch wallet browser")
	}
	return nil
}

// OpenEnginePage loads the background Railgun engine page in a hidden web view (DA-54).
func (s *darwinShell) OpenEnginePage(ctx context.Context, engineURL string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cURL := C.CString(engineURL)
	defer C.free(unsafe.Pointer(cURL))
	var cErr *C.char
	ok := C.al_open_engine_page(cURL, &cErr)
	if cErr != nil {
		defer C.free(unsafe.Pointer(cErr))
	}
	if ok == 0 {
		if cErr != nil {
			return errors.New(C.GoString(cErr))
		}
		return errors.New("failed to open the engine page")
	}
	return nil
}

// CloseEnginePage removes the hidden engine web view.
func (s *darwinShell) CloseEnginePage() {
	C.al_close_engine_page()
}

var _ app.EngineHost = (*darwinShell)(nil)

func (s *darwinShell) Run(title, initialURL string, devMode bool, devPort int, hiddenWindow bool) {
	cTitle := C.CString(title)
	cURL := C.CString(initialURL)
	defer func() {
		C.free(unsafe.Pointer(cTitle))
		C.free(unsafe.Pointer(cURL))
	}()
	dm := C.int(0)
	if devMode {
		dm = 1
	}
	hw := C.int(0)
	if hiddenWindow {
		hw = 1
	}
	C.al_run_app(cTitle, cURL, dm, C.int(devPort), hw)
}

func (s *darwinShell) Terminate() {
	C.al_stop_app()
}

func (s *darwinShell) FocusWindow() {
	C.al_shell_focus_window()
}

//export alGoServeAsset
func alGoServeAsset(cPath *C.char, outBody **C.char, outLen *C.size_t, outMime **C.char, outStatus *C.int) {
	s := getActiveShell()
	if s == nil {
		*outStatus = 500
		*outMime = C.CString("text/plain; charset=utf-8")
		return
	}
	pathStr := ""
	if cPath != nil {
		pathStr = C.GoString(cPath)
	}
	body, mime, status := ServeAsset(s.assets, pathStr)
	*outStatus = C.int(status)
	*outMime = C.CString(mime)
	if len(body) > 0 {
		*outBody = (*C.char)(C.CBytes(body))
		*outLen = C.size_t(len(body))
	} else {
		*outBody = nil
		*outLen = 0
	}
}

//export alGoDispatchIPC
func alGoDispatchIPC(replyID C.uint64_t, payload *C.char, payloadLen C.size_t) {
	s := getActiveShell()
	if s == nil || s.router == nil {
		errResp := []byte(`{"ok":false,"error":{"code":"internal_error","message":"application router unavailable"}}`)
		buf := C.CBytes(errResp)
		C.al_ipc_reply(replyID, (*C.char)(buf), C.size_t(len(errResp)))
		C.free(buf)
		return
	}
	// Copy payload bytes synchronously before returning to Objective-C.
	reqBytes := C.GoBytes(unsafe.Pointer(payload), C.int(payloadLen))
	select {
	case s.ipcSlots <- struct{}{}:
	default:
		busyResp := []byte(`{"ok":false,"error":{"code":"too_many_requests","message":"too many concurrent requests"}}`)
		buf := C.CBytes(busyResp)
		C.al_ipc_reply(replyID, (*C.char)(buf), C.size_t(len(busyResp)))
		C.free(buf)
		return
	}
	go func(id C.uint64_t, raw []byte) {
		defer func() { <-s.ipcSlots }()
		resp := s.router.Dispatch(s.lifetime, raw)
		buf := C.CBytes(resp)
		C.al_ipc_reply(id, (*C.char)(buf), C.size_t(len(resp)))
		C.free(buf)
	}(replyID, reqBytes)
}

type pickReply struct {
	status int
	doc    app.PickedDocument
}

// PickDocument shows the native file panel as a sheet and returns the chosen file's bytes.
func (s *darwinShell) PickDocument(ctx context.Context) (app.PickedDocument, bool, error) {
	if err := s.acquirePrompt(ctx); err != nil {
		return app.PickedDocument{}, false, err
	}
	defer s.releasePrompt()
	id := s.nextPromptID.Add(1)
	ch := make(chan pickReply, 1)
	s.mu.Lock()
	s.picks[id] = ch
	s.mu.Unlock()
	C.al_pick_document(C.uint64_t(id), C.size_t(docread.MaxBytes))
	select {
	case r := <-ch:
		switch r.status {
		case 1:
			return r.doc, true, nil
		case -1:
			return app.PickedDocument{}, false, app.NewError("document_too_large", "The file is larger than 20 MB.")
		}
		return app.PickedDocument{}, false, nil
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.picks, id)
		s.mu.Unlock()
		return app.PickedDocument{}, false, ctx.Err()
	}
}

//export alGoPickDone
func alGoPickDone(reqID C.uint64_t, status C.int, name *C.char, data unsafe.Pointer, n C.size_t) {
	s := getActiveShell()
	if s == nil {
		return
	}
	s.mu.Lock()
	ch, ok := s.picks[uint64(reqID)]
	delete(s.picks, uint64(reqID))
	s.mu.Unlock()
	if !ok {
		return
	}
	r := pickReply{status: int(status)}
	if status == 1 {
		r.doc = app.PickedDocument{Name: C.GoString(name), Data: C.GoBytes(data, C.int(n))}
	}
	ch <- r
}

//export alGoConfirmDone
func alGoConfirmDone(reqID C.uint64_t, confirmed C.int) {
	s := getActiveShell()
	if s == nil {
		return
	}
	s.mu.Lock()
	ch, ok := s.confirms[uint64(reqID)]
	delete(s.confirms, uint64(reqID))
	s.mu.Unlock()
	if ok {
		ch <- int(confirmed)
	}
}

//export alGoSecretDone
func alGoSecretDone(reqID C.uint64_t, confirmed C.int, raw *C.char, rawLen C.size_t) {
	s := getActiveShell()
	if s == nil {
		return
	}
	var secretCopy []byte
	if confirmed != 0 && raw != nil && rawLen > 0 {
		secretCopy = C.GoBytes(unsafe.Pointer(raw), C.int(rawLen))
	}
	s.mu.Lock()
	ch, ok := s.secrets[uint64(reqID)]
	if ok {
		delete(s.secrets, uint64(reqID))
		// ch has buffer capacity 1, so sending under s.mu never blocks and eliminates
		// any race between ReadSecret's cancel-drain and delivery.
		ch <- secretPromptReply{secret: secretCopy, confirmed: confirmed != 0}
	}
	s.mu.Unlock()
	if !ok {
		for i := range secretCopy {
			secretCopy[i] = 0
		}
	}
}

//export alGoTrustedTypesResult
func alGoTrustedTypesResult(enforced C.int) {
	s := getActiveShell()
	if s == nil {
		return
	}
	switch enforced {
	case 1, 2:
		s.trustedTypes.Store(int32(enforced))
	default:
		s.trustedTypes.Store(-1)
		if s.trustedTypesMissingFn != nil {
			s.trustedTypesMissingFn()
		}
	}
}

//export alGoWebContentCrashLoop
func alGoWebContentCrashLoop() {
	if s := getActiveShell(); s != nil {
		s.fatal(
			"Access Layer stopped reloading its window",
			"The window's content process crashed more than three times in a minute. Quit and open Access Layer again.",
		)
	}
}

//export alGoBundleUnavailable
func alGoBundleUnavailable() {
	if s := getActiveShell(); s != nil {
		s.fatal(
			"Access Layer cannot start",
			"The app's interface files are missing or damaged. Reinstall Access Layer.",
		)
	}
}

//export alGoNetworkBlockListFailed
func alGoNetworkBlockListFailed() {
	if s := getActiveShell(); s != nil {
		s.fatal(
			"Access Layer cannot start",
			"Access Layer could not install its network block list, so it will not load its window. Quit and open it again. If this keeps happening, update macOS.",
		)
	}
}

//export alGoOnWebContentRestart
func alGoOnWebContentRestart() {
	// The page reloads and re-fetches all state through app.API; no Go state needs resending.
	if s := getActiveShell(); s != nil {
		s.webContentRestarts.Add(1)
	}
}

func (s *darwinShell) fatal(title, message string) {
	cTitle := C.CString(title)
	cMsg := C.CString(message)
	defer func() {
		C.free(unsafe.Pointer(cTitle))
		C.free(unsafe.Pointer(cMsg))
	}()
	C.al_fatal_alert(cTitle, cMsg)
}

//export alGoOnAppWillTerminate
func alGoOnAppWillTerminate() {
	s := getActiveShell()
	if s != nil && s.terminateFn != nil {
		s.terminateFn()
	}
}

func validateOriginForTest(isMainFrame bool, protocol, host string, port int, devMode bool, devPort int) bool {
	cProto := C.CString(protocol)
	cHost := C.CString(host)
	defer func() {
		C.free(unsafe.Pointer(cProto))
		C.free(unsafe.Pointer(cHost))
	}()
	mf := C.int(0)
	if isMainFrame {
		mf = 1
	}
	dm := C.int(0)
	if devMode {
		dm = 1
	}
	return C.al_validate_script_origin(mf, cProto, cHost, C.long(port), dm, C.int(devPort)) != 0
}
