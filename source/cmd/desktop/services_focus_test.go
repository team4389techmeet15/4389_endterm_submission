package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"accesslayer/internal/app"
	"accesslayer/internal/walletbridge"
)

type baseFocusTestShell struct{}

func (baseFocusTestShell) DataDir() (string, error) { return "", nil }
func (baseFocusTestShell) Platform() string         { return "test" }
func (baseFocusTestShell) AppVersion() string       { return "test" }
func (baseFocusTestShell) PickDocument(context.Context) (app.PickedDocument, bool, error) {
	return app.PickedDocument{}, false, nil
}
func (baseFocusTestShell) Confirm(context.Context, app.ConfirmRequest) (bool, error) {
	return false, nil
}
func (baseFocusTestShell) ReadSecret(context.Context, app.SecretPromptRequest) ([]byte, bool, error) {
	return nil, false, nil
}
func (baseFocusTestShell) ListBrowsers(context.Context) ([]app.BrowserInfo, error) { return nil, nil }
func (baseFocusTestShell) OpenExternalURL(context.Context, string) error           { return nil }
func (baseFocusTestShell) OpenBridgeURL(context.Context, string, string) error     { return nil }
func (baseFocusTestShell) Notify(app.Notice)                                       {}

type recordingFocusShell struct {
	baseFocusTestShell
	focused atomic.Int32
}

func (s *recordingFocusShell) FocusWindow() {
	s.focused.Add(1)
}

func TestBridgeCallbacksFocusWindowOnSuccessOnly(t *testing.T) {
	ctx := context.Background()
	shell := &recordingFocusShell{}
	var record atomic.Pointer[func(context.Context, walletbridge.Result) error]
	var oauthCB atomic.Pointer[func(context.Context, string, string) error]
	var chatgptCB atomic.Pointer[func(context.Context, app.ChatGPTCallbackParams) error]

	onResult, onOAuth, onChatGPT := newBridgeCallbacks(shell, &record, &oauthCB, &chatgptCB)

	// Uninitialized handlers return errors and must not focus the window.
	if err := onResult(ctx, walletbridge.Result{}); err == nil {
		t.Fatal("OnResult before handler ready: want error, got nil")
	}
	if err := onOAuth(ctx, "st", "cd"); err == nil {
		t.Fatal("OnOAuthCallback before handler ready: want error, got nil")
	}
	if err := onChatGPT(ctx, walletbridge.ChatGPTCallback{}); err == nil {
		t.Fatal("OnChatGPTCallback before handler ready: want error, got nil")
	}
	if got := shell.focused.Load(); got != 0 {
		t.Fatalf("FocusWindow called %d times when handlers not ready; want 0", got)
	}

	// Returning an error from OnResult, OnOAuthCallback, or OnChatGPTCallback must not focus.
	boom := errors.New("rejected")
	failResult := func(context.Context, walletbridge.Result) error { return boom }
	failOAuth := func(context.Context, string, string) error { return boom }
	failChatGPT := func(context.Context, app.ChatGPTCallbackParams) error { return boom }
	record.Store(&failResult)
	oauthCB.Store(&failOAuth)
	chatgptCB.Store(&failChatGPT)

	if err := onResult(ctx, walletbridge.Result{}); !errors.Is(err, boom) {
		t.Fatalf("OnResult error = %v; want %v", err, boom)
	}
	if err := onOAuth(ctx, "st", "cd"); !errors.Is(err, boom) {
		t.Fatalf("OnOAuthCallback error = %v; want %v", err, boom)
	}
	if err := onChatGPT(ctx, walletbridge.ChatGPTCallback{}); !errors.Is(err, boom) {
		t.Fatalf("OnChatGPTCallback error = %v; want %v", err, boom)
	}
	if got := shell.focused.Load(); got != 0 {
		t.Fatalf("FocusWindow called %d times on error; want 0", got)
	}

	// Succeeding in each callback must focus the window once per success.
	okResult := func(context.Context, walletbridge.Result) error { return nil }
	okOAuth := func(context.Context, string, string) error { return nil }
	okChatGPT := func(context.Context, app.ChatGPTCallbackParams) error { return nil }
	record.Store(&okResult)
	oauthCB.Store(&okOAuth)
	chatgptCB.Store(&okChatGPT)

	if err := onResult(ctx, walletbridge.Result{}); err != nil {
		t.Fatalf("OnResult unexpected error: %v", err)
	}
	if got := shell.focused.Load(); got != 1 {
		t.Fatalf("FocusWindow count after OnResult success = %d; want 1", got)
	}
	if err := onOAuth(ctx, "st", "cd"); err != nil {
		t.Fatalf("OnOAuthCallback unexpected error: %v", err)
	}
	if got := shell.focused.Load(); got != 2 {
		t.Fatalf("FocusWindow count after OnOAuthCallback success = %d; want 2", got)
	}
	if err := onChatGPT(ctx, walletbridge.ChatGPTCallback{State: "s", Code: "c"}); err != nil {
		t.Fatalf("OnChatGPTCallback unexpected error: %v", err)
	}
	if got := shell.focused.Load(); got != 3 {
		t.Fatalf("FocusWindow count after OnChatGPTCallback success = %d; want 3", got)
	}

	// Shells without FocusWindow() must still succeed without panicking.
	onResultNoFocus, _, _ := newBridgeCallbacks(baseFocusTestShell{}, &record, &oauthCB, &chatgptCB)
	if err := onResultNoFocus(ctx, walletbridge.Result{}); err != nil {
		t.Fatalf("OnResult without FocusWindow shell: %v", err)
	}
}
