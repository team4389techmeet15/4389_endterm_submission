package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/turn"
)

func TestProbeReportsKeyAcceptedOnlyWhenAKeyWasSent(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	srv := newLoopbackModelServer(t)
	probe, err := h.api.ProbeModelDraft(ctx, ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1"})
	if err != nil {
		t.Fatal(err)
	}
	if probe.AuthVerified || probe.SafeStatus != "Server reachable" {
		t.Fatalf("keyless probe = authVerified %v, status %q; want false, %q", probe.AuthVerified, probe.SafeStatus, "Server reachable")
	}

	h.prompter.secretBytes = []byte("sk-probe-key-123456")
	capRes, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "model_api_key"})
	if err != nil {
		t.Fatal(err)
	}
	keyed, err := h.api.ProbeModelDraft(ctx, ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1", AuthKind: "api_key", APIKeySecretDraftID: capRes.SecretDraftID})
	if err != nil {
		t.Fatal(err)
	}
	if !keyed.AuthVerified || keyed.SafeStatus != "Server reachable with your key" {
		t.Fatalf("keyed probe = authVerified %v, status %q", keyed.AuthVerified, keyed.SafeStatus)
	}
}

// Check connection after Send test prompt must not throw away the passed test.
func TestProbeAfterTestKeepsActivationAvailable(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	srv := newLoopbackModelServer(t)
	req := ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1", ModelID: "qwen-test"}
	test, err := h.api.TestModelDraft(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.DraftID, req.Revision = test.DraftID, test.Revision
	if _, err := h.api.ProbeModelDraft(ctx, req); err != nil {
		t.Fatal(err)
	}
	if res, err := h.api.ActivateModel(ctx, req); err != nil || !res.Activated {
		t.Fatalf("activate after test then probe: %+v, %v", res, err)
	}
}

func TestDefaultNamesCarryNoOriginOrLocality(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	activateLoopbackModel(t, h, newLoopbackModelServer(t))
	settings, err := h.api.GetSettings(ctx, GetSettingsRequest{})
	if err != nil || len(settings.Models) != 1 {
		t.Fatalf("settings = %+v, %v", settings, err)
	}
	if got := settings.Models[0].Label; got != "llama-server" {
		t.Fatalf("default model label = %q, want llama-server", got)
	}

	h.prompter.secretBytes = []byte("http://127.0.0.1:8545")
	capRes, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "rpc_url"})
	if err != nil {
		t.Fatal(err)
	}
	req := RPCDraftRequest{ChainID: 31337, RPCURLSecretDraftID: capRes.SecretDraftID}
	tested, err := h.api.TestRPCDraft(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.DraftID, req.Revision = tested.DraftID, tested.Revision
	res, err := h.api.ActivateRPC(ctx, req)
	if err != nil || !res.Activated {
		t.Fatalf("ActivateRPC = %+v, %v", res, err)
	}
	if res.Profile.Label != "Anvil" {
		t.Fatalf("default RPC label = %q, want Anvil", res.Profile.Label)
	}
}

// A failed turn replays with the fixed failed line, so a resend does not put two user
// messages in a row and the model can tell that the first one went unanswered.
func TestReplayEndsATurnTheModelNeverAnsweredWithTheFailedLine(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	var fail atomic.Bool
	var mu sync.Mutex
	var lastUserTexts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/v1/chat/completions" {
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen-test"}]}`))
			return
		}
		var body struct {
			Messages       []struct{ Role, Content string } `json:"messages"`
			ResponseFormat json.RawMessage                  `json:"response_format"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		lastUserTexts = nil
		for _, m := range body.Messages {
			// The system prompt leads every request; this test is about replayed turns.
			if m.Role == "system" {
				continue
			}
			lastUserTexts = append(lastUserTexts, m.Role+":"+m.Content)
		}
		mu.Unlock()
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if len(body.ResponseFormat) > 0 {
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"{\"tool\":\"reply\",\"args\":{\"text\":\"OK\"}}"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"OK"}}]}`))
	}))
	t.Cleanup(srv.Close)
	draft := ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1", ModelID: "qwen-test", StreamEnabled: new(bool), SetDefault: true}
	res, err := h.api.TestModelDraft(ctx, draft)
	if err != nil {
		t.Fatal(err)
	}
	draft.DraftID, draft.Revision = res.DraftID, res.Revision
	if _, err := h.api.ActivateModel(ctx, draft); err != nil {
		t.Fatal(err)
	}
	conv, err := h.api.CreateConversation(ctx, CreateConversationRequest{})
	if err != nil {
		t.Fatal(err)
	}
	send := func(text, reqID string) ChatDoneNotice {
		if _, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: conv.Conversation.ID, Text: text, RequestID: reqID}); err != nil {
			t.Fatal(err)
		}
		return h.notifier.waitDone(t)
	}
	if d := send("first question", "r1"); d.Status != "complete" {
		t.Fatalf("turn 1: %+v", d)
	}
	fail.Store(true)
	if d := send("hello again", "r2"); d.Status != "error" {
		t.Fatalf("turn 2 should fail: %+v", d)
	}
	fail.Store(false)
	if d := send("hello again", "r3"); d.Status != "complete" {
		t.Fatalf("turn 3: %+v", d)
	}
	mu.Lock()
	got := strings.Join(lastUserTexts, " | ")
	mu.Unlock()
	turns := turnsOf(t, h.store, conv.Conversation.ID)
	want := "user:first question\n\n" + turns[0].Environment + " | assistant:OK | user:hello again\n\n" + turns[1].Environment +
		" | assistant:" + turn.EndedFailed + " | user:hello again\n\n" + turns[2].Environment
	if got != want {
		t.Fatalf("replayed to model:\n got %s\nwant %s", got, want)
	}
}

func TestConversationStartedFlagAndWalletNoticePerSource(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	activateLoopbackModel(t, h, newLoopbackModelServer(t))
	conv, err := h.api.CreateConversation(ctx, CreateConversationRequest{})
	if err != nil || conv.Conversation.Started {
		t.Fatalf("new conversation started=%v, err=%v", conv.Conversation.Started, err)
	}
	if _, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: conv.Conversation.ID, Text: "hi", RequestID: "r1"}); err != nil {
		t.Fatal(err)
	}
	h.notifier.waitDone(t)
	got, err := h.api.GetConversation(ctx, GetConversationRequest{ConversationID: conv.Conversation.ID})
	if err != nil || !got.Conversation.Started {
		t.Fatalf("after first send started=%v, err=%v", got.Conversation.Started, err)
	}

	view, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: "0x52908400098527886e0f7030069857d2e4169ee7"})
	if err != nil || view.Wallet.UnverifiedNotice != watchOnlyWalletNotice {
		t.Fatalf("watch-only notice = %q, err %v", view.Wallet.UnverifiedNotice, err)
	}
	addr, _ := core.ParseAddress("0x52908400098527886E0F7030069857D2E4169EE7")
	if err := NewBridgeRecorder(h.api)(ctx, WalletBridgeResult{OperationID: "op", Kind: "connect", Status: "ok", Address: &addr, ChainID: 11155111}); err != nil {
		t.Fatal(err)
	}
	ws, _ := h.api.GetWalletState(ctx, GetWalletStateRequest{})
	if ws.UnverifiedNotice != bridgeWalletNotice {
		t.Fatalf("bridge notice = %q", ws.UnverifiedNotice)
	}
}

func TestWalletResultThatCannotBeSavedIsReportedAsAnError(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	addr, _ := core.ParseAddress("0x52908400098527886E0F7030069857D2E4169EE7")
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := NewBridgeRecorder(h.api)(ctx, WalletBridgeResult{OperationID: "op", Kind: "connect", Status: "ok", Address: &addr, ChainID: 11155111}); err == nil {
		t.Fatal("recorder returned nil although the save failed")
	}
	h.notifier.mu.Lock()
	defer h.notifier.mu.Unlock()
	var got *WalletResultNotice
	for _, n := range h.notifier.notices {
		if r, ok := n.Payload.(WalletResultNotice); ok && n.Kind == "wallet.result" {
			got = &r
		}
	}
	if got == nil || got.Status != "error" || got.ErrorCode != "wallet_save_failed" {
		t.Fatalf("wallet.result = %+v, want status error, code wallet_save_failed", got)
	}
}

// A retry of a send whose reply was lost must find the running turn, not fail as busy or
// start a second turn.
func TestRetryOfSameRequestDuringRunningTurnIsDeduplicated(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	release := make(chan struct{})
	var hold atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/chat/completions" && hold.Load() {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
		if r.URL.Path == "/v1/chat/completions" {
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"OK"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"qwen-test"}]}`))
	}))
	t.Cleanup(srv.Close)
	draft := ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1", ModelID: "qwen-test", StreamEnabled: new(bool), SetDefault: true}
	res, err := h.api.TestModelDraft(ctx, draft)
	if err != nil {
		t.Fatal(err)
	}
	draft.DraftID, draft.Revision = res.DraftID, res.Revision
	if _, err := h.api.ActivateModel(ctx, draft); err != nil {
		t.Fatal(err)
	}
	conv, err := h.api.CreateConversation(ctx, CreateConversationRequest{})
	if err != nil {
		t.Fatal(err)
	}
	hold.Store(true)
	first, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: conv.Conversation.ID, Text: "hi", RequestID: "same"})
	if err != nil {
		t.Fatal(err)
	}
	retry, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: conv.Conversation.ID, Text: "hi", RequestID: "same"})
	if err != nil || !retry.Deduplicated || retry.TurnID != first.TurnID {
		t.Fatalf("retry during running turn = %+v, %v; want the same turn, deduplicated", retry, err)
	}
	close(release)
	h.notifier.waitDone(t)
}

// A probe after a passed test keeps the test usable but must not push its expiry out (DA-06).
func TestProbeDoesNotExtendACompletionTestsExpiry(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	srv := newLoopbackModelServer(t)
	req := ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1", ModelID: "qwen-test"}
	test, err := h.api.TestModelDraft(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	req.DraftID, req.Revision = test.DraftID, test.Revision
	h.advance(draftTTL - time.Second)
	if _, err := h.api.ProbeModelDraft(ctx, req); err != nil {
		t.Fatal(err)
	}
	h.advance(2 * time.Second)
	if _, err := h.api.ActivateModel(ctx, req); apiCode(err) != "draft_expired" {
		t.Fatalf("activation past the test's own expiry: err=%v, want draft_expired", err)
	}
}
