package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

type mockPrompter struct {
	mu           sync.Mutex
	confirmAllow bool
	confirmReqs  []ConfirmRequest
	secretBytes  []byte
	secretOK     bool
	secretReqs   []SecretPromptRequest
	confirmDelay time.Duration
	// onConfirm runs while the dialog is "open", before it is answered.
	onConfirm func(ConfirmRequest)
	// confirmErr is returned instead of an answer, as when the app quits with the dialog open.
	confirmErr error
}

func (p *mockPrompter) Confirm(_ context.Context, req ConfirmRequest) (bool, error) {
	p.mu.Lock()
	p.confirmReqs = append(p.confirmReqs, req)
	allow := p.confirmAllow
	delay := p.confirmDelay
	hook := p.onConfirm
	p.mu.Unlock()
	if hook != nil {
		hook(req)
	}
	if delay > 0 {
		time.Sleep(delay)
	}
	p.mu.Lock()
	err := p.confirmErr
	p.mu.Unlock()
	if err != nil {
		return false, err
	}
	return allow, nil
}

func (p *mockPrompter) ReadSecret(_ context.Context, req SecretPromptRequest) ([]byte, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.secretReqs = append(p.secretReqs, req)
	if !p.secretOK {
		return nil, false, nil
	}
	cp := make([]byte, len(p.secretBytes))
	copy(cp, p.secretBytes)
	return cp, true, nil
}

func (p *mockPrompter) lastConfirm() ConfirmRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.confirmReqs[len(p.confirmReqs)-1]
}

type mockBrowser struct {
	mu           sync.Mutex
	browsers     []BrowserInfo
	openedLinks  []string
	openedBridge []string
}

func (b *mockBrowser) ListBrowsers(context.Context) ([]BrowserInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]BrowserInfo, len(b.browsers))
	copy(out, b.browsers)
	return out, nil
}

func (b *mockBrowser) OpenExternalURL(_ context.Context, rawURL string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.openedLinks = append(b.openedLinks, rawURL)
	return nil
}

func (b *mockBrowser) OpenBridgeURL(_ context.Context, bundleID, bridgeURL string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.openedBridge = append(b.openedBridge, bundleID+"|"+bridgeURL)
	return nil
}

type recordingNotifier struct {
	mu      sync.Mutex
	notices []Notice
	doneCh  chan ChatDoneNotice
}

func newRecordingNotifier() *recordingNotifier {
	return &recordingNotifier{doneCh: make(chan ChatDoneNotice, 32)}
}

func (n *recordingNotifier) Notify(notice Notice) {
	n.mu.Lock()
	n.notices = append(n.notices, notice)
	n.mu.Unlock()
	if notice.Kind == "chat.done" {
		if done, ok := notice.Payload.(ChatDoneNotice); ok {
			n.doneCh <- done
		}
	}
}

func (n *recordingNotifier) waitDone(t *testing.T) ChatDoneNotice {
	t.Helper()
	select {
	case d := <-n.doneCh:
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for chat.done notice")
		return ChatDoneNotice{}
	}
}

func (n *recordingNotifier) allDeltas() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var sb strings.Builder
	for _, item := range n.notices {
		if item.Kind == "chat.delta" {
			if d, ok := item.Payload.(ChatDeltaNotice); ok {
				sb.WriteString(d.Delta)
			}
		}
	}
	return sb.String()
}

type mockChainReader struct {
	probeHits   atomic.Int32
	balanceHits atomic.Int32
}

func (m *mockChainReader) ProbeRPC(_ context.Context, ep *egress.RPCEndpoint, expected core.ChainID) (RPCProbeResult, error) {
	m.probeHits.Add(1)
	return RPCProbeResult{
		ChainID:       expected,
		BlockNumber:   42,
		BlockHash:     "0x" + strings.Repeat("a", 64),
		BlockTimeUnix: 1760000000,
		EIP1898OK:     true,
	}, nil
}

func (m *mockChainReader) ReadBalance(_ context.Context, ep *egress.RPCEndpoint, expected core.ChainID, addr core.Address) (BalanceResult, error) {
	m.balanceHits.Add(1)
	return BalanceResult{
		Address:       addr.Checksum(),
		ChainID:       expected,
		Wei:           "1500000000000000000",
		FormattedETH:  "1.5",
		BlockNumber:   42,
		BlockHash:     "0x" + strings.Repeat("a", 64),
		BlockTimeUnix: 1760000000,
		HeaderAgeSec:  1,
		SourceLabel:   "RPC-reported",
	}, nil
}

type mockInputGuard struct {
	blockSubstr string
}

func (g *mockInputGuard) CheckUserInput(_ context.Context, text string) (GuardDecision, error) {
	if g.blockSubstr != "" && strings.Contains(text, g.blockSubstr) {
		return GuardDecision{
			Blocked:  true,
			Category: "synthetic_secret",
			Message:  "blocked synthetic secret",
		}, nil
	}
	return GuardDecision{}, nil
}

func (g *mockInputGuard) SanitizeOutput(text string) string {
	return text
}

type testHarness struct {
	api      *API
	store    *store.Store
	secrets  *secrets.MemoryStore
	prompter *mockPrompter
	browser  *mockBrowser
	notifier *recordingNotifier
	chain    *mockChainReader
	guard    *mockInputGuard
	// payments is the in-process chain and simulator of the simulate and draft tools.
	payments *fakePaymentChain
	// dataDir holds the store, so a test can reopen it as a restart does.
	dataDir string
	nowMu   sync.Mutex
	now     time.Time
}

func newTestHarness(t *testing.T) *testHarness {
	t.Helper()
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	mem := secrets.NewMemoryStore()
	prompter := &mockPrompter{confirmAllow: true, secretOK: true}
	browser := &mockBrowser{
		browsers: []BrowserInfo{
			{BundleID: "com.google.Chrome", DisplayName: "Google Chrome", IsDefault: true},
			{BundleID: "com.apple.Safari", DisplayName: "Safari"},
		},
	}
	notifier := newRecordingNotifier()
	chain := &mockChainReader{}
	guard := &mockInputGuard{blockSubstr: "FORBIDDEN-SEED-PHRASE"}

	h := &testHarness{
		store:    st,
		secrets:  mem,
		prompter: prompter,
		browser:  browser,
		notifier: notifier,
		chain:    chain,
		guard:    guard,
		dataDir:  dataDir,
		now:      time.UnixMilli(1760000000000),
	}

	h.api = New(Dependencies{
		Host:        stubHost{dataDir: t.TempDir(), platform: "darwin", version: "0.1.0"},
		Prompter:    prompter,
		Browser:     browser,
		Notifier:    notifier,
		Store:       st,
		Secrets:     mem,
		ChainReader: chain,
		InputGuard:  guard,
		Clock:       h.clock,
	})
	t.Cleanup(func() { ShutdownAPI(h.api) })
	h.payments = newFakePaymentChain(t)
	h.api.paymentChain = h.payments.open
	return h
}

func (h *testHarness) clock() time.Time {
	h.nowMu.Lock()
	defer h.nowMu.Unlock()
	return h.now
}

func (h *testHarness) advance(d time.Duration) {
	h.nowMu.Lock()
	h.now = h.now.Add(d)
	h.nowMu.Unlock()
}

func TestModelDraftBindingConfirmationDenialAndConcurrentActivation(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)

	var serverHits atomic.Int32
	apiKey := "sk-draft-canary-55555555"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = fmt.Fprintf(w, `{"data":[{"id":"qwen-test"},{"id":"leak-%s"}]}`, apiKey)
		case "/v1/chat/completions":
			if r.Header.Get("Authorization") != "Bearer "+apiKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"OK"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Capture API key via native prompter; WebView gets only opaque secretDraftId.
	h.prompter.secretBytes = []byte(apiKey)
	capRes, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "model_api_key"})
	if err != nil || !capRes.Confirmed || capRes.SecretDraftID == "" {
		t.Fatalf("CaptureSecret = %+v, %v", capRes, err)
	}
	if strings.Contains(capRes.SecretDraftID, apiKey) {
		t.Fatal("raw API key leaked in secretDraftId")
	}

	// Declined test confirmation sends ZERO outbound requests!
	h.prompter.confirmAllow = false
	_, err = h.api.ProbeModelDraft(ctx, ModelDraftRequest{
		Preset:              "llama-server",
		BaseURL:             srv.URL + "/v1",
		AuthKind:            "api_key",
		APIKeySecretDraftID: capRes.SecretDraftID,
	})
	if err == nil || serverHits.Load() != 0 {
		t.Fatalf("declined probe must send zero traffic: err=%v hits=%d", err, serverHits.Load())
	}

	// Approve probe -> discovery echoes of API key are redacted.
	h.prompter.confirmAllow = true
	probeRes, err := h.api.ProbeModelDraft(ctx, ModelDraftRequest{
		Preset:              "llama-server",
		BaseURL:             srv.URL + "/v1",
		AuthKind:            "api_key",
		APIKeySecretDraftID: capRes.SecretDraftID,
	})
	if err != nil || !probeRes.OK {
		t.Fatalf("ProbeModelDraft = %+v, %v", probeRes, err)
	}
	for _, m := range probeRes.DiscoveredModels {
		if strings.Contains(m, apiKey) {
			t.Fatalf("API key leaked in ProbeModelDraft discoveredModels: %q", m)
		}
	}

	// Run TestModelDraft to obtain verified (draftId, revision).
	draftReq := ModelDraftRequest{
		DraftID:             probeRes.DraftID,
		Label:               "My Keyed Model",
		Preset:              "llama-server",
		BaseURL:             srv.URL + "/v1",
		ModelID:             "qwen-test",
		AuthKind:            "api_key",
		APIKeySecretDraftID: capRes.SecretDraftID,
		SetDefault:          true,
	}
	testRes, err := h.api.TestModelDraft(ctx, draftReq)
	if err != nil || !testRes.OK {
		t.Fatalf("TestModelDraft = %+v, %v", testRes, err)
	}

	// Modifying ModelID after TestModelDraft must fail with stale_draft!
	tampered := draftReq
	tampered.Revision = testRes.Revision
	tampered.ModelID = "different-model"
	if _, err := h.api.ActivateModel(ctx, tampered); err == nil || !strings.Contains(err.Error(), "stale_draft") {
		t.Fatalf("expected stale_draft on modified field, got %v", err)
	}

	// Declined ActivateModel leaves active state untouched and keeps draft usable.
	h.prompter.confirmAllow = false
	activateReq := draftReq
	activateReq.Revision = testRes.Revision
	declinedRes, err := h.api.ActivateModel(ctx, activateReq)
	if err != nil || declinedRes.Activated {
		t.Fatalf("declined ActivateModel = %+v, %v", declinedRes, err)
	}
	if st, _ := h.api.GetSettings(ctx, GetSettingsRequest{}); len(st.Models) != 0 {
		t.Fatalf("declined ActivateModel mutated settings: %+v", st.Models)
	}

	// Concurrent ActivateModel on the exact same (draftId, revision): exactly ONE succeeds and ONE fails!
	h.prompter.confirmAllow = true
	h.prompter.confirmDelay = 25 * time.Millisecond
	var wg sync.WaitGroup
	var okCount, errCount atomic.Int32
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, aErr := h.api.ActivateModel(ctx, activateReq)
			if aErr == nil && res.Activated {
				okCount.Add(1)
			} else {
				errCount.Add(1)
			}
		}()
	}
	wg.Wait()
	h.prompter.confirmDelay = 0
	if okCount.Load() != 1 || errCount.Load() != 1 {
		t.Fatalf("concurrent ActivateModel: ok=%d err=%d, want 1 and 1", okCount.Load(), errCount.Load())
	}

	// Draft expiry test: advancing clock past draftTTL invalidates secret & verified drafts.
	cap2, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "model_api_key"})
	if err != nil {
		t.Fatal(err)
	}
	h.advance(draftTTL + time.Second)
	if _, err := h.api.ProbeModelDraft(ctx, ModelDraftRequest{
		Preset:              "llama-server",
		BaseURL:             srv.URL + "/v1",
		AuthKind:            "api_key",
		APIKeySecretDraftID: cap2.SecretDraftID,
	}); err == nil || !strings.Contains(err.Error(), "draft_expired") {
		t.Fatalf("expected draft_expired after TTL, got %v", err)
	}

	// Unauthenticated remote PublicHTTPS ProbeModelDraft must require native confirmation (zero silent remote egress).
	h.prompter.confirmAllow = false
	if _, err := h.api.ProbeModelDraft(ctx, ModelDraftRequest{
		Preset:   "llama-server",
		BaseURL:  "https://example.invalid/v1",
		AuthKind: "none",
	}); err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("expected unauthenticated remote probe to require confirmation and fail canceled when declined, got %v", err)
	}
	h.prompter.confirmAllow = true

	// Nonexistent ProfileID in ActivateRPC must return not_found.
	h.prompter.secretBytes = []byte("http://127.0.0.1:8545")
	rpcCapBad, _ := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "rpc_url"})
	if _, err := h.api.ActivateRPC(ctx, RPCDraftRequest{
		DraftID:             "rdraft_1",
		Revision:            "rev",
		ProfileID:           "rpc_does_not_exist",
		ChainID:             uint64(core.Anvil),
		RPCURLSecretDraftID: rpcCapBad.SecretDraftID,
	}); err == nil || !strings.Contains(err.Error(), "not_found") {
		t.Fatalf("ActivateRPC unknown ProfileID err = %v, want not_found", err)
	}
}

func TestConversationPinningKeyRotationFreezeAndIsolation(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)

	currentKey := "sk-rotate-v1-11111111"
	var mu sync.Mutex
	var lastAuth string
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		expectedKey := currentKey
		lastAuth = r.Header.Get("Authorization")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer "+expectedKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"reply-A"}}]}`))
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(raw), `"response_format"`) {
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"{\"tool\":\"reply\",\"args\":{\"text\":\"reply-B\"}}"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"reply-B"}}]}`))
	}))
	defer srvB.Close()

	activateKeyed := func(connID, baseURL, modelID, key string, setDefault bool) ModelConnectionView {
		h.prompter.secretBytes = []byte(key)
		capRes, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "model_api_key"})
		if err != nil {
			t.Fatal(err)
		}
		streamOff := false
		req := ModelDraftRequest{
			ConnectionID:        connID,
			Label:               "Conn " + modelID,
			Preset:              "llama-server",
			BaseURL:             baseURL,
			ModelID:             modelID,
			AuthKind:            "api_key",
			APIKeySecretDraftID: capRes.SecretDraftID,
			StreamEnabled:       &streamOff,
			SetDefault:          setDefault,
		}
		tRes, err := h.api.TestModelDraft(ctx, req)
		if err != nil {
			t.Fatalf("TestModelDraft: %v", err)
		}
		req.DraftID = tRes.DraftID
		req.Revision = tRes.Revision
		aRes, err := h.api.ActivateModel(ctx, req)
		if err != nil || !aRes.Activated {
			t.Fatalf("ActivateModel: %+v, %v", aRes, err)
		}
		return *aRes.Connection
	}

	// Activate connection A (keyed) as default, and anonymous local connection B.
	connA := activateKeyed("", srvA.URL+"/v1", "model-a", currentKey, true)

	streamOff := false
	reqB := ModelDraftRequest{
		Label:         "Local B",
		Preset:        "llama-server",
		BaseURL:       srvB.URL + "/v1",
		ModelID:       "model-b",
		AuthKind:      "none",
		StreamEnabled: &streamOff,
		SetDefault:    false,
	}
	tB, err := h.api.TestModelDraft(ctx, reqB)
	if err != nil {
		t.Fatal(err)
	}
	reqB.DraftID = tB.DraftID
	reqB.Revision = tB.Revision
	aB, err := h.api.ActivateModel(ctx, reqB)
	if err != nil {
		t.Fatal(err)
	}
	connB := *aB.Connection

	// Start conversation 1 on default (connA) and send turn 1.
	c1, err := h.api.CreateConversation(ctx, CreateConversationRequest{Name: "Thread 1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: c1.Conversation.ID, Text: "turn 1", RequestID: "r1"}); err != nil {
		t.Fatal(err)
	}
	if d := h.notifier.waitDone(t); d.Status != "complete" {
		t.Fatalf("turn 1 done = %+v", d)
	}

	// Switch default to connB -> affects ONLY new conversations; c1 still sends to connA!
	if _, err := h.api.SetDefaultModel(ctx, SetDefaultModelRequest{ConnectionID: connB.ID}); err != nil {
		t.Fatal(err)
	}
	c2, err := h.api.CreateConversation(ctx, CreateConversationRequest{Name: "Thread 2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: c2.Conversation.ID, Text: "on B", RequestID: "r2"}); err != nil {
		t.Fatal(err)
	}
	if d := h.notifier.waitDone(t); d.Status != "complete" {
		t.Fatalf("c2 turn done = %+v", d)
	}
	gotC2, _ := h.api.GetConversation(ctx, GetConversationRequest{ConversationID: c2.Conversation.ID})
	if len(gotC2.Messages) != 2 || gotC2.Messages[1].Text != "reply-B" {
		t.Fatalf("expected c2 to use connB, got %+v", gotC2.Messages)
	}

	// Rotate API key on connA at the SAME baseURL + modelID -> c1 stays sendable (DA-11)!
	mu.Lock()
	currentKey = "sk-rotate-v2-22222222"
	mu.Unlock()
	_ = activateKeyed(connA.ID, srvA.URL+"/v1", "model-a", currentKey, false)

	if _, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: c1.Conversation.ID, Text: "after rotation", RequestID: "r3"}); err != nil {
		t.Fatalf("conversation should remain sendable after key rotation: %v", err)
	}
	if d := h.notifier.waitDone(t); d.Status != "complete" {
		t.Fatalf("after rotation done = %+v", d)
	}
	mu.Lock()
	usedAuth := lastAuth
	mu.Unlock()
	if usedAuth != "Bearer sk-rotate-v2-22222222" {
		t.Fatalf("expected rotated key to be used, got %q", usedAuth)
	}

	// Edit modelID on connA -> c1 freezes read-only while history stays readable!
	_ = activateKeyed(connA.ID, srvA.URL+"/v1", "model-a-v2", currentKey, false)
	gotC1, err := h.api.GetConversation(ctx, GetConversationRequest{ConversationID: c1.Conversation.ID})
	if err != nil || !gotC1.Conversation.ReadOnly || len(gotC1.Messages) != 4 {
		t.Fatalf("expected c1 read-only with 4 messages preserved, got %+v err=%v", gotC1, err)
	}
	if _, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: c1.Conversation.ID, Text: "should fail"}); err == nil || !strings.Contains(err.Error(), "conversation_read_only") {
		t.Fatalf("expected conversation_read_only after model change, got %v", err)
	}

	// Removing connB leaves c2 readable and read-only!
	if rem, err := h.api.RemoveModel(ctx, RemoveModelRequest{ConnectionID: connB.ID}); err != nil || !rem.Removed {
		t.Fatalf("RemoveModel = %+v, %v", rem, err)
	}
	gotC2After, err := h.api.GetConversation(ctx, GetConversationRequest{ConversationID: c2.Conversation.ID})
	if err != nil || !gotC2After.Conversation.ReadOnly || len(gotC2After.Messages) != 2 {
		t.Fatalf("expected c2 read-only after connection removal, got %+v err=%v", gotC2After, err)
	}
	if _, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: c2.Conversation.ID, Text: "should fail"}); err == nil || !strings.Contains(err.Error(), "conversation_read_only") {
		t.Fatalf("expected conversation_read_only after connection removal, got %v", err)
	}
}

func TestChatStreamingStopSplitKeyRedactionIdempotencyAndGuard(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)

	apiKey := "sk-stream-echo-canary-987654"
	var mode atomic.Int32 // 0 = normal split-key echo, 1 = truncated no-[DONE], 2 = hang for StopChat
	streamStarted := make(chan struct{}, 4)
	var bodyMu sync.Mutex
	var lastStreamBody string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var reqBody map[string]any
		_ = json.Unmarshal(raw, &reqBody)
		isStream, _ := reqBody["stream"].(bool)
		if isStream {
			bodyMu.Lock()
			lastStreamBody = string(raw)
			bodyMu.Unlock()
		}
		if !isStream {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"OK"}}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		switch mode.Load() {
		case 0:
			// Echo configured API key across split SSE chunks + educational example address.
			chunks := []string{
				": ping comment\n\n",
				`data: {"choices":[{"delta":{"content":"Key sk-stream-"}}]}` + "\n\n",
				`data: {"choices":[{"delta":{"content":"echo-canary-"}}]}` + "\n\n",
				`data: {"choices":[{"delta":{"content":"987654 addr 0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"}}]}` + "\n\n",
				"data: [DONE]\n\n",
			}
			for _, ch := range chunks {
				_, _ = w.Write([]byte(ch))
				flusher.Flush()
			}
		case 1:
			_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"cut off"}}]}` + "\n\n"))
			flusher.Flush()
		case 2:
			_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"waiting..."}}]}` + "\n\n"))
			flusher.Flush()
			streamStarted <- struct{}{}
			<-r.Context().Done()
		}
	}))
	defer srv.Close()

	h.prompter.secretBytes = []byte(apiKey)
	capRes, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "model_api_key"})
	if err != nil {
		t.Fatal(err)
	}
	streamOn := true
	draft := ModelDraftRequest{
		Label:               "Stream Model",
		Preset:              "llama-server",
		BaseURL:             srv.URL + "/v1",
		ModelID:             "qwen-stream",
		AuthKind:            "api_key",
		APIKeySecretDraftID: capRes.SecretDraftID,
		StreamEnabled:       &streamOn,
		SetDefault:          true,
	}
	tRes, err := h.api.TestModelDraft(ctx, draft)
	if err != nil {
		t.Fatal(err)
	}
	draft.DraftID = tRes.DraftID
	draft.Revision = tRes.Revision
	if _, err := h.api.ActivateModel(ctx, draft); err != nil {
		t.Fatal(err)
	}

	conv, err := h.api.CreateConversation(ctx, CreateConversationRequest{Name: "Stream Test"})
	if err != nil {
		t.Fatal(err)
	}
	convID := conv.Conversation.ID

	// 1. InputGuard blocks user input BEFORE persistence or egress.
	if _, err := h.api.SendChat(ctx, SendChatRequest{
		ConversationID: convID,
		Text:           "my FORBIDDEN-SEED-PHRASE here",
		RequestID:      "blocked-req",
	}); err == nil || !strings.Contains(err.Error(), "input_blocked") {
		t.Fatalf("expected input_blocked, got %v", err)
	}
	if got, _ := h.api.GetConversation(ctx, GetConversationRequest{ConversationID: convID}); len(got.Messages) != 0 {
		t.Fatalf("blocked user input must not persist: %+v", got.Messages)
	}

	// 2. Streaming split-chunk API-key echo is redacted from BOTH WebView notices and SQLite!
	send1, err := h.api.SendChat(ctx, SendChatRequest{
		ConversationID: convID,
		Text:           "turn one",
		RequestID:      "idemp-1",
	})
	if err != nil || send1.Deduplicated {
		t.Fatalf("SendChat 1 = %+v, %v", send1, err)
	}
	done1 := h.notifier.waitDone(t)
	if done1.Status != "complete" {
		t.Fatalf("turn 1 status = %+v", done1)
	}
	allDeltas := h.notifier.allDeltas()
	if strings.Contains(allDeltas, apiKey) || strings.Contains(allDeltas, "echo-canary") {
		t.Fatalf("API key leaked into WebView chat.delta notices: %q", allDeltas)
	}
	gotConv, _ := h.api.GetConversation(ctx, GetConversationRequest{ConversationID: convID})
	if len(gotConv.Messages) != 2 || strings.Contains(gotConv.Messages[1].Text, apiKey) ||
		!strings.Contains(gotConv.Messages[1].Text, "[REDACTED_SECRET]") {
		t.Fatalf("SQLite message not properly redacted: %+v", gotConv.Messages)
	}

	// 3. Duplicate requestId returns deduplicated=true without sending a new turn.
	dup, err := h.api.SendChat(ctx, SendChatRequest{
		ConversationID: convID,
		Text:           "turn one retry",
		RequestID:      "idemp-1",
	})
	if err != nil || !dup.Deduplicated || dup.TurnID != send1.TurnID {
		t.Fatalf("duplicate send = %+v, %v", dup, err)
	}

	// 4. Interrupted stream (missing [DONE]) marks status=interrupted, and turn 1's reply replays
	// on turn 2 with the address it contained as the handle the reply screen issued.
	mode.Store(1)
	if _, err := h.api.SendChat(ctx, SendChatRequest{
		ConversationID: convID,
		Text:           "turn two",
		RequestID:      "idemp-2",
	}); err != nil {
		t.Fatal(err)
	}
	done2 := h.notifier.waitDone(t)
	if done2.Status != "interrupted" {
		t.Fatalf("expected interrupted status on EOF without [DONE], got %+v", done2)
	}
	bodyMu.Lock()
	turn2Body := lastStreamBody
	bodyMu.Unlock()
	if strings.Contains(strings.ToLower(turn2Body), "5aaeb6053f3e94c9b9a09f33669435e7ef1beaed") || !strings.Contains(turn2Body, "[EXT_ADDR_1]") {
		t.Fatalf("turn 2 request must replay turn 1's address as [EXT_ADDR_1], never the literal: %s", turn2Body)
	}

	// 5. StopChat cancels an in-flight streaming turn cleanly with status=stopped.
	mode.Store(2)
	if _, err := h.api.SendChat(ctx, SendChatRequest{
		ConversationID: convID,
		Text:           "turn three",
		RequestID:      "idemp-3",
	}); err != nil {
		t.Fatal(err)
	}
	<-streamStarted
	stopRes, err := h.api.StopChat(ctx, StopChatRequest{ConversationID: convID})
	if err != nil || !stopRes.Stopped {
		t.Fatalf("StopChat = %+v, %v", stopRes, err)
	}
	done3 := h.notifier.waitDone(t)
	if done3.Status != "stopped" {
		t.Fatalf("expected stopped status after StopChat, got %+v", done3)
	}
}

func TestOpenExternalLinkValidationIDNAndConfirmation(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)

	// Reject non-HTTPS, userinfo, control chars, embedded space, Unicode line sep, bidi override, empty DNS labels, and >2048 bytes.
	bad := []string{
		"",
		"http://example.com",
		"javascript:alert(1)",
		"data:text/html,<h1>hi</h1>",
		"https://user:pass@example.com/path",
		"https://example.com/\nline",
		"https://example.com/has space",
		"https://example.com/\u2028line-sep",
		"https://example.com/\u202eevil",
		"https://example..com/docs",
		"https://.example.com/docs",
		"https://example.com/" + strings.Repeat("a", 2048),
	}
	for _, raw := range bad {
		if _, err := h.api.OpenExternalLink(ctx, OpenExternalLinkRequest{URL: raw}); err == nil {
			t.Fatalf("OpenExternalLink(%q) unexpectedly succeeded", raw)
		}
	}
	if len(h.browser.openedLinks) != 0 {
		t.Fatal("browser was invoked for rejected link")
	}

	// Unicode IDN host shows both punycode (xn--) and Unicode host in confirmation dialog; Cancel opens nothing.
	h.prompter.confirmAllow = false
	resDeclined, err := h.api.OpenExternalLink(ctx, OpenExternalLinkRequest{URL: "https://bücher.example/docs?page=1"})
	if err != nil || resDeclined.Opened {
		t.Fatalf("declined IDN link = %+v, %v", resDeclined, err)
	}
	if len(h.browser.openedLinks) != 0 {
		t.Fatal("declined OpenExternalLink opened browser")
	}
	lastConfirm := h.prompter.lastConfirm()
	if !strings.Contains(lastConfirm.Detail, "xn--bcher-kva.example") || !strings.Contains(lastConfirm.Detail, "bücher.example") {
		t.Fatalf("IDN confirmation detail missing punycode and Unicode hosts: %q", lastConfirm.Detail)
	}

	// Approving opens the exact displayed canonical URL.
	h.prompter.confirmAllow = true
	resOK, err := h.api.OpenExternalLink(ctx, OpenExternalLinkRequest{URL: "https://bücher.example/docs?page=1"})
	if err != nil || !resOK.Opened || resOK.CanonicalURL != "https://xn--bcher-kva.example/docs?page=1" {
		t.Fatalf("approved IDN link = %+v, %v", resOK, err)
	}
	if len(h.browser.openedLinks) != 1 || h.browser.openedLinks[0] != resOK.CanonicalURL {
		t.Fatalf("openedLinks = %v, want [%q]", h.browser.openedLinks, resOK.CanonicalURL)
	}
}

func TestWalletWatchOnlyRPCAndKeychainUnlockRetry(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)

	// SetWatchAddress rejects bad mixed-case checksum and stores canonical EIP-55.
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: "0x5aaeb6053F3E94C9b9A09f33669435E7Ef1BeAed"}); err == nil || !strings.Contains(err.Error(), "invalid_checksum") {
		t.Fatalf("bad checksum err = %v", err)
	}
	wRes, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: "0x5aaeb6053f3e94c9b9a09f33669435e7ef1beaed"})
	if err != nil || wRes.Wallet.Address != "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed" || wRes.Wallet.Source != "watch_only" {
		t.Fatalf("SetWatchAddress = %+v, %v", wRes, err)
	}

	// SwitchWalletNetwork hard-refuses Mainnet (1).
	if _, err := h.api.SwitchWalletNetwork(ctx, SwitchWalletNetworkRequest{ChainID: uint64(core.Mainnet)}); err == nil || !strings.Contains(err.Error(), "mainnet_refused") {
		t.Fatalf("mainnet switch err = %v", err)
	}

	// Capture RPC URL and test + activate + ReadBalance via injected ChainReader.
	h.prompter.secretBytes = []byte("http://127.0.0.1:8545")
	rpcCap, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "rpc_url"})
	if err != nil || rpcCap.SafeOrigin != "http://127.0.0.1:8545" {
		t.Fatalf("CaptureSecret rpc_url = %+v, %v", rpcCap, err)
	}
	// Mainnet RPC profile is refused before touching ChainReader or Prompter.
	if _, err := h.api.TestRPCDraft(ctx, RPCDraftRequest{
		ChainID:             uint64(core.Mainnet),
		RPCURLSecretDraftID: rpcCap.SecretDraftID,
	}); err == nil || !strings.Contains(err.Error(), "mainnet_refused") {
		t.Fatalf("mainnet TestRPCDraft err = %v", err)
	}

	tRPC, err := h.api.TestRPCDraft(ctx, RPCDraftRequest{
		ChainID:             uint64(core.Anvil),
		RPCURLSecretDraftID: rpcCap.SecretDraftID,
	})
	if err != nil || !tRPC.OK {
		t.Fatalf("TestRPCDraft = %+v, %v", tRPC, err)
	}
	aRPC, err := h.api.ActivateRPC(ctx, RPCDraftRequest{
		DraftID:             tRPC.DraftID,
		Revision:            tRPC.Revision,
		Label:               "Local Anvil",
		ChainID:             uint64(core.Anvil),
		RPCURLSecretDraftID: rpcCap.SecretDraftID,
		SetActive:           true,
	})
	if err != nil || !aRPC.Activated || aRPC.Profile == nil {
		t.Fatalf("ActivateRPC = %+v, %v", aRPC, err)
	}

	bal, err := h.api.ReadBalance(ctx, ReadBalanceRequest{})
	if err != nil || bal.Balance.FormattedETH != "1.5" || bal.Balance.ProfileLabel != "Local Anvil" {
		t.Fatalf("ReadBalance = %+v, %v", bal, err)
	}

	// Keychain locked surfaces explicit status in GetSettings and recovers on RetryKeychainUnlock.
	h.secrets.SetForcedError(secrets.ErrLocked)
	if _, err := h.api.ReadBalance(ctx, ReadBalanceRequest{}); err == nil || !strings.Contains(err.Error(), "keychain_locked") {
		t.Fatalf("locked ReadBalance err = %v", err)
	}
	stLocked, _ := h.api.GetSettings(ctx, GetSettingsRequest{})
	if stLocked.KeychainStatus != KeychainLocked {
		t.Fatalf("KeychainStatus = %q, want locked", stLocked.KeychainStatus)
	}
	h.secrets.SetForcedError(nil)
	retryRes, err := h.api.RetryKeychainUnlock(ctx, RetryKeychainUnlockRequest{})
	if err != nil || retryRes.KeychainStatus != KeychainOK {
		t.Fatalf("RetryKeychainUnlock = %+v, %v", retryRes, err)
	}

	// SetWalletBrowser validates installed browsers.
	if _, err := h.api.SetWalletBrowser(ctx, SetWalletBrowserRequest{BundleID: "com.apple.Terminal"}); err == nil {
		t.Fatal("expected non-browser bundle to be rejected")
	}
	if bRes, err := h.api.SetWalletBrowser(ctx, SetWalletBrowserRequest{BundleID: "com.google.Chrome"}); err != nil || bRes.WalletBrowserBundleID != "com.google.Chrome" {
		t.Fatalf("SetWalletBrowser = %+v, %v", bRes, err)
	}

	// ForgetWallet clears wallet state and returns extension disconnect guidance.
	fRes, err := h.api.ForgetWallet(ctx, ForgetWalletRequest{})
	if err != nil || !fRes.Forgotten || !strings.Contains(fRes.ExtensionGuidance, "127.0.0.1:42871") {
		t.Fatalf("ForgetWallet = %+v, %v", fRes, err)
	}
	wsAfter, _ := h.api.GetWalletState(ctx, GetWalletStateRequest{})
	if wsAfter.Connected {
		t.Fatal("wallet should be cleared after ForgetWallet")
	}
}
