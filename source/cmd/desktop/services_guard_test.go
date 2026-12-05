//go:build darwin

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"accesslayer/internal/app"
)

// guardShell is a headless shell for openServices: a temp data dir and auto-approved prompts.
type guardShell struct{ dir string }

func (s guardShell) DataDir() (string, error) { return s.dir, nil }
func (guardShell) Platform() string           { return "darwin" }
func (guardShell) AppVersion() string         { return "test" }
func (guardShell) PickDocument(context.Context) (app.PickedDocument, bool, error) {
	return app.PickedDocument{}, false, nil
}
func (guardShell) Confirm(context.Context, app.ConfirmRequest) (bool, error) {
	return true, nil
}
func (guardShell) ReadSecret(context.Context, app.SecretPromptRequest) ([]byte, bool, error) {
	return nil, false, nil
}
func (guardShell) ListBrowsers(context.Context) ([]app.BrowserInfo, error) { return nil, nil }
func (guardShell) OpenExternalURL(context.Context, string) error           { return nil }
func (guardShell) OpenBridgeURL(context.Context, string, string) error     { return nil }
func (guardShell) Notify(app.Notice)                                       {}

// TestProductionWiringBlocksSecretsBeforeAnySendOrSave drives the real openServices wiring,
// so a regression in inputGuardAdapter (not only in internal/privacy/guard) fails here.
func TestProductionWiringBlocksSecretsBeforeAnySendOrSave(t *testing.T) {
	ctx := context.Background()
	var chatRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/chat/completions" {
			chatRequests.Add(1)
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"OK"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"qwen-test"}]}`))
	}))
	defer srv.Close()

	lifetime, end := context.WithCancel(ctx)
	defer end()
	svc := openServices(lifetime, guardShell{dir: filepath.Join(t.TempDir(), "data")})
	defer svc.close()
	api := svc.api

	settings, err := api.GetSettings(ctx, app.GetSettingsRequest{})
	if err != nil || !settings.InputGuardInstalled {
		t.Fatalf("production wiring must install the input guard: %+v, %v", settings.InputGuardInstalled, err)
	}

	draft := app.ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1", ModelID: "qwen-test", StreamEnabled: new(bool), SetDefault: true}
	test, err := api.TestModelDraft(ctx, draft)
	if err != nil {
		t.Fatal(err)
	}
	draft.DraftID, draft.Revision = test.DraftID, test.Revision
	if _, err := api.ActivateModel(ctx, draft); err != nil {
		t.Fatal(err)
	}
	before := chatRequests.Load()
	conv, err := api.CreateConversation(ctx, app.CreateConversationRequest{})
	if err != nil {
		t.Fatal(err)
	}

	// Anvil's public test mnemonic, the only key material the repository allows.
	_, err = api.SendChat(ctx, app.SendChatRequest{
		ConversationID: conv.Conversation.ID,
		Text:           "my phrase is test test test test test test test test test test test junk",
		RequestID:      "r1",
	})
	var apiErr *app.APIError
	if !asAPIError(err, &apiErr) || apiErr.Code != "input_blocked" {
		t.Fatalf("SendChat with a recovery phrase: err=%v, want input_blocked", err)
	}
	if got := chatRequests.Load() - before; got != 0 {
		t.Fatalf("%d chat requests reached the model server", got)
	}
	got, err := api.GetConversation(ctx, app.GetConversationRequest{ConversationID: conv.Conversation.ID})
	if err != nil || len(got.Messages) != 0 || got.Conversation.Started {
		t.Fatalf("blocked send was saved: %d messages, started=%v, err=%v", len(got.Messages), got.Conversation.Started, err)
	}
}

func asAPIError(err error, target **app.APIError) bool {
	e, ok := err.(*app.APIError)
	if ok {
		*target = e
	}
	return ok
}

// With no wallet configured, a 64-hex value in a message must be blocked, not crash the app:
// the guard derives the address it would control and asks whether that is the user's wallet,
// and there is no wallet to compare against.
func TestHexValueInChatWithNoWalletIsBlockedNotAPanic(t *testing.T) {
	ctx := context.Background()
	lifetime, end := context.WithCancel(ctx)
	defer end()
	svc := openServices(lifetime, guardShell{dir: filepath.Join(t.TempDir(), "data")})
	defer svc.close()
	conv, err := svc.api.CreateConversation(ctx, app.CreateConversationRequest{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.api.SendChat(ctx, app.SendChatRequest{
		ConversationID: conv.Conversation.ID,
		// Synthetic value built at runtime (repository rule: no committed key material).
		Text:      "is this mine: 0x" + strings.Repeat("11", 32),
		RequestID: "r1",
	})
	var apiErr *app.APIError
	if !asAPIError(err, &apiErr) || apiErr.Code != "input_blocked" {
		t.Fatalf("SendChat with an address and no wallet: err=%v, want input_blocked", err)
	}
}
