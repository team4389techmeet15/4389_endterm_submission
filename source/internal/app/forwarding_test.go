package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

// activateDraft tests and activates draft and returns the saved connection.
func activateDraft(t *testing.T, h *testHarness, draft ModelDraftRequest) ModelConnectionView {
	t.Helper()
	ctx := context.Background()
	res, err := h.api.TestModelDraft(ctx, draft)
	if err != nil {
		t.Fatalf("TestModelDraft: %v", err)
	}
	draft.DraftID, draft.Revision = res.DraftID, res.Revision
	out, err := h.api.ActivateModel(ctx, draft)
	if err != nil || !out.Activated || out.Connection == nil {
		t.Fatalf("ActivateModel = %+v, %v", out, err)
	}
	return *out.Connection
}

func TestForwardingEndpointRequiresTheDetector(t *testing.T) {
	for _, tc := range []struct {
		name     string
		forwards bool
		wantCode string
	}{
		{"marked", true, "detector_unavailable"},
		{"unmarked", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			h := newTestHarness(t)
			llama := newFakeLlama(t, replyWith(`{"tool":"reply","args":{"text":"OK"}}`))
			streamOn := true
			activateDraft(t, h, ModelDraftRequest{
				Preset: "llama-server", BaseURL: llama.srv.URL + "/v1", ModelID: "qwen-test",
				StreamEnabled: &streamOn, SetDefault: true, ForwardsRemote: tc.forwards,
			})
			conv := newConversation(t, h)
			_, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: conv, Text: "Tell Alice hello", RequestID: "r1"})
			if tc.wantCode != "" {
				if apiCode(err) != tc.wantCode {
					t.Fatalf("SendChat: err=%v, want %s", err, tc.wantCode)
				}
				if n := len(llama.requests()); n != 0 {
					t.Fatalf("%d chat requests reached the endpoint without the detector", n)
				}
				return
			}
			if err != nil {
				t.Fatalf("SendChat to a local server without the detector: %v", err)
			}
			h.notifier.waitDone(t)
		})
	}
}

func TestForwardingIsFixedAfterAdd(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	srv := newLoopbackModelServer(t)
	base := srv.URL + "/v1"

	marked := activateDraft(t, h, ModelDraftRequest{Preset: "llama-server", BaseURL: base, ModelID: "qwen-test", ForwardsRemote: true})
	if !marked.ForwardsRemote || !marked.IsHosted {
		t.Fatalf("marked connection view = %+v, want forwardsRemote and isHosted", marked)
	}
	plain := activateDraft(t, h, ModelDraftRequest{Preset: "llama-server", BaseURL: base, ModelID: "qwen-test"})
	if plain.ForwardsRemote || plain.IsHosted {
		t.Fatalf("unmarked connection view = %+v", plain)
	}

	// Re-saving a marked connection with the mark keeps it.
	resaved := activateDraft(t, h, ModelDraftRequest{
		ConnectionID: marked.ID, Label: "Gateway", Preset: "llama-server", BaseURL: base, ModelID: "other-model", ForwardsRemote: true,
	})
	if !resaved.ForwardsRemote || !resaved.IsHosted || resaved.ModelID != "other-model" {
		t.Fatalf("re-saved marked connection = %+v", resaved)
	}

	// A request that changes the mark is refused, in either direction.
	for _, tc := range []struct {
		id       string
		forwards bool
	}{
		{marked.ID, false},
		{plain.ID, true},
	} {
		draft := ModelDraftRequest{ConnectionID: tc.id, Preset: "llama-server", BaseURL: base, ModelID: "qwen-test", ForwardsRemote: tc.forwards}
		res, err := h.api.TestModelDraft(ctx, draft)
		if err != nil {
			t.Fatal(err)
		}
		draft.DraftID, draft.Revision = res.DraftID, res.Revision
		confirms := len(h.prompter.confirmReqs)
		if _, err := h.api.ActivateModel(ctx, draft); apiCode(err) != "invalid_params" {
			t.Fatalf("changing the mark of %s to %t: err=%v, want invalid_params", tc.id, tc.forwards, err)
		}
		if len(h.prompter.confirmReqs) != confirms {
			t.Fatalf("a refused mark change still asked for activation")
		}
	}

	for id, want := range map[string]bool{marked.ID: true, plain.ID: false} {
		mc, err := h.store.GetModelConnection(ctx, id)
		if err != nil || mc.ForwardsRemote != want {
			t.Fatalf("stored %s = %+v %v, want forwardsRemote %t", id, mc, err, want)
		}
	}
}

// The tested draft carries the mark, so a draft tested without it cannot be activated with
// it, or the other way round.
func TestForwardingIsBoundToTheTestedDraft(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	srv := newLoopbackModelServer(t)
	for _, tested := range []bool{false, true} {
		draft := ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1", ModelID: "qwen-test", ForwardsRemote: tested}
		res, err := h.api.TestModelDraft(ctx, draft)
		if err != nil {
			t.Fatal(err)
		}
		draft.DraftID, draft.Revision, draft.ForwardsRemote = res.DraftID, res.Revision, !tested
		if _, err := h.api.ActivateModel(ctx, draft); apiCode(err) != "stale_draft" {
			t.Fatalf("tested with mark %t, activated with %t: err=%v, want stale_draft", tested, !tested, err)
		}
	}
	if models, _ := h.store.ListModelConnections(ctx); len(models) != 0 {
		t.Fatalf("a draft activated with a different mark was saved: %+v", models)
	}
}

func TestForwardingStreamingOffByDefault(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	srv := newLoopbackModelServer(t)
	base := srv.URL + "/v1"
	streamOn := true
	for _, tc := range []struct {
		name     string
		forwards bool
		stream   *bool
		want     bool
	}{
		{"marked default", true, nil, false},
		{"unmarked default", false, nil, true},
		{"marked, turned on", true, &streamOn, true},
	} {
		view := activateDraft(t, h, ModelDraftRequest{Preset: "llama-server", BaseURL: base, ModelID: "qwen-test", ForwardsRemote: tc.forwards, StreamEnabled: tc.stream})
		mc, err := h.store.GetModelConnection(ctx, view.ID)
		if err != nil || view.StreamEnabled != tc.want || mc.StreamEnabled != tc.want {
			t.Fatalf("%s: view stream %t, stored %+v %v, want %t", tc.name, view.StreamEnabled, mc, err, tc.want)
		}
	}
}

func TestForwardingActivationDialogText(t *testing.T) {
	h := newTestHarness(t)
	srv := newLoopbackModelServer(t)
	for _, tc := range []struct {
		forwards bool
		prefix   string
	}{
		{true, forwardingScopeText},
		{false, "Messages stay on this Mac."},
	} {
		activateDraft(t, h, ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1", ModelID: "qwen-test", ForwardsRemote: tc.forwards})
		if got := h.prompter.lastConfirm(); got.Title != "Activate this model?" || !strings.HasPrefix(got.Message, tc.prefix+" ") {
			t.Fatalf("forwards %t: activation dialog %q / %q, want message prefix %q", tc.forwards, got.Title, got.Message, tc.prefix)
		}
	}
	if !strings.HasPrefix(forwardingScopeText, "Messages in chats that use it go to a local endpoint that forwards them to a remote provider") {
		t.Fatalf("forwardingScopeText = %q", forwardingScopeText)
	}
}

// The first check of a local server needs no dialog. A marked one does, as a hosted one does,
// and its probe and test answers say it is hosted.
func TestForwardingProbeAndTestNeedApproval(t *testing.T) {
	ctx := context.Background()
	for _, forwards := range []bool{false, true} {
		h := newTestHarness(t)
		srv := newLoopbackModelServer(t)
		draft := ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1", ModelID: "qwen-test", ForwardsRemote: forwards}
		probe, err := h.api.ProbeModelDraft(ctx, draft)
		if err != nil {
			t.Fatal(err)
		}
		test, err := h.api.TestModelDraft(ctx, draft)
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if forwards {
			want = 2
		}
		if n := len(h.prompter.confirmReqs); n != want || probe.IsHosted != forwards || test.IsHosted != forwards {
			t.Fatalf("forwards %t: %d dialogs, probe hosted %t, test hosted %t; want %d dialogs", forwards, n, probe.IsHosted, test.IsHosted, want)
		}
	}
}

// The mark describes a loopback server. A remote endpoint is hosted already, so the mark is
// dropped for it.
func TestForwardingMarkOnlyAppliesToLoopback(t *testing.T) {
	h := newTestHarness(t)
	for _, tc := range []struct {
		url  string
		want bool
	}{
		{"http://127.0.0.1:4000/v1", true},
		{"http://[::1]:4000/v1", true},
		{"https://llm.example.net/v1", false},
	} {
		cand, err := h.api.resolveModelCandidate(ModelDraftRequest{Preset: "llama-server", BaseURL: tc.url, ModelID: "m", ForwardsRemote: true}, true)
		if err != nil {
			t.Fatal(err)
		}
		if cand.forwardsRemote != tc.want || !modelIsRemote(cand.forwardsRemote, cand.canonicalBaseURL) {
			t.Fatalf("%s: forwardsRemote %t, want %t, and remote", tc.url, cand.forwardsRemote, tc.want)
		}
	}
	for url, want := range map[string]bool{
		"http://127.0.0.1:8080/v1":   false,
		"http://[::1]:8080/v1":       false,
		"https://llm.example.net/v1": true,
	} {
		if got := modelIsRemote(false, url); got != want {
			t.Fatalf("modelIsRemote(false, %s) = %t, want %t", url, got, want)
		}
	}
}

// Every site of the conversation view that has the connection follows its mark.
func TestConversationViewMarksForwardingAsHosted(t *testing.T) {
	h := newTestHarness(t)
	const base = "http://127.0.0.1:4000/v1"
	const label = "http://127.0.0.1:4000 · remote-model"
	fp := computeDestinationFingerprint("openai", base, "remote-model")
	resolved := func(store.ModelConnection) (string, error) { return base, nil }
	locked := func(store.ModelConnection) (string, error) { return "", errors.New("keychain locked") }

	for _, tc := range []struct {
		name         string
		conv         store.Conversation
		resolve      func(store.ModelConnection) (string, error)
		wantReadOnly bool
	}{
		{"unbound", store.Conversation{ID: "c1"}, resolved, false},
		{"bound", store.Conversation{ID: "c2", DestinationFingerprint: fp, DestinationLabel: label}, resolved, false},
		{"keychain locked", store.Conversation{ID: "c3", DestinationFingerprint: fp, DestinationLabel: label}, locked, true},
		{"destination changed", store.Conversation{ID: "c4", DestinationFingerprint: "stale", DestinationLabel: label}, resolved, true},
	} {
		for _, forwards := range []bool{true, false} {
			mc := store.ModelConnection{
				ID: "mdl_x", Adapter: "openai", Preset: "custom", SafeOrigin: "http://127.0.0.1:4000",
				BaseURL: base, ModelID: "remote-model", AuthKind: store.AuthNone, ForwardsRemote: forwards,
			}
			conv := tc.conv
			if conv.DestinationFingerprint != "" {
				conv.OriginalConnectionID = mc.ID
			}
			view := h.api.buildConversationView(conv, mc.ID, map[string]store.ModelConnection{mc.ID: mc}, tc.resolve)
			if view.IsHosted != forwards || view.ReadOnly != tc.wantReadOnly {
				t.Fatalf("%s, forwards %t: isHosted %t, readOnly %t (%s); want isHosted %t, readOnly %t",
					tc.name, forwards, view.IsHosted, view.ReadOnly, view.ReadOnlyReason, forwards, tc.wantReadOnly)
			}
		}
	}

	// With the connection removed, only the stored label is left, and it reads as local.
	view := h.api.buildConversationView(store.Conversation{ID: "c5", OriginalConnectionID: "gone", DestinationFingerprint: fp, DestinationLabel: label}, "", nil, resolved)
	if view.IsHosted || !view.ReadOnly {
		t.Fatalf("removed connection view = %+v", view)
	}

	// The same through the API: an unbound chat, then the bound one.
	ctx := context.Background()
	llama := newFakeLlama(t, replyWith(`{"tool":"reply","args":{"text":"OK"}}`))
	streamOn := true
	activateDraft(t, h, ModelDraftRequest{
		Preset: "llama-server", BaseURL: llama.srv.URL + "/v1", ModelID: "qwen-test",
		StreamEnabled: &streamOn, SetDefault: true, ForwardsRemote: true,
	})
	h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{}}
	conv := newConversation(t, h)
	check := func(stage string) {
		t.Helper()
		list, err := h.api.ListConversations(ctx, ListConversationsRequest{})
		if err != nil || len(list.Conversations) != 1 || !list.Conversations[0].IsHosted {
			t.Fatalf("%s: ListConversations = %+v %v, want one hosted chat", stage, list, err)
		}
		got, err := h.api.GetConversation(ctx, GetConversationRequest{ConversationID: conv})
		if err != nil || !got.Conversation.IsHosted || got.Conversation.ReadOnly {
			t.Fatalf("%s: GetConversation = %+v %v, want hosted and writable", stage, got.Conversation, err)
		}
	}
	check("unbound")
	sendAndWait(t, h, conv, "hello", "r1")
	check("bound")
}

// A hosted model sees a balance as an [AMT_N] reference with no digits, never the
// exact value. A marked connection is hosted.
func TestForwardingChainReadsAreRoundedAsHosted(t *testing.T) {
	for _, forwards := range []bool{false, true} {
		ctx := core.WithRef(t.Context(), "forwarding-balance-test")
		h := newTestHarness(t)
		if forwards {
			h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{}}
		}
		header := loadRPCFixtureJSON(t, "anvil-amsterdam-block.json")
		node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     json.RawMessage
				Method string
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var result any
			switch req.Method {
			case "eth_chainId":
				result = "0x7a69"
			case "eth_getBlockByNumber":
				result = header
			case "eth_getBalance":
				result = "0x1d7d843dc3b48000" // 2.125 ETH
			case "eth_getCode":
				result = "0x"
			default:
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}))
		t.Cleanup(node.Close)
		p := store.RPCProfile{ID: "anvil", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: node.URL, SecretRef: "00000000000000000000000000000001"}
		url := secrets.New([]byte(node.URL))
		if err := h.secrets.Put(ctx, p.SecretRef, url); err != nil {
			t.Fatal(err)
		}
		url.Zero()
		if err := h.store.UpsertRPCProfile(ctx, p, true); err != nil {
			t.Fatal(err)
		}
		if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}); err != nil {
			t.Fatal(err)
		}

		var calls atomic.Int32
		llama := newFakeLlama(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
			if calls.Add(1) == 1 {
				writeSSE(w, `{"tool":"`+chainBalanceTool+`","args":{"account":"[MY_WALLET]"}}`)
				return
			}
			writeSSE(w, `{"tool":"reply","args":{"text":"OK"}}`)
		})
		streamOn := true
		h.api.jsonWire = true
		activateDraft(t, h, ModelDraftRequest{
			Preset: "llama-server", BaseURL: llama.srv.URL + "/v1", ModelID: "qwen-test",
			StreamEnabled: &streamOn, SetDefault: true, ForwardsRemote: forwards,
		})
		sendAndWait(t, h, newConversation(t, h), "What is my balance?", "r1")
		reqs := llama.requests()
		if len(reqs) < 2 {
			t.Fatalf("forwards %t: %d model requests, want the balance read and a reply", forwards, len(reqs))
		}
		seen := reqs[1]
		exact := strings.Contains(seen, "2.125")
		masked := regexp.MustCompile(`\[AMT_[0-9]+\] ETH`).MatchString(seen)
		hasRoundedHint := strings.Contains(seen, "~2 ETH")
		if forwards != masked || forwards == exact || hasRoundedHint {
			t.Fatalf("forwards %t: the model saw exact %t, masked %t, roundedHint %t:\n%s", forwards, exact, masked, hasRoundedHint, seen)
		}
	}
}
