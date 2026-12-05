package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func newLoopbackModelServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen-test"}]}`))
		case "/v1/chat/completions":
			var body struct {
				Stream         bool            `json:"stream"`
				ResponseFormat json.RawMessage `json:"response_format"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			content := "OK"
			if len(body.ResponseFormat) > 0 {
				content = `{"tool":"reply","args":{"text":"OK"}}`
			}
			if body.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				payload, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": content}}}})
				_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
				return
			}
			payload, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"content": content}}}})
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestActivateModelRequiresCompletionTestNotOnlyProbe(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	srv := newLoopbackModelServer(t)
	req := ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1", ModelID: "qwen-test"}

	probe, err := h.api.ProbeModelDraft(ctx, req)
	if err != nil || !probe.OK {
		t.Fatalf("ProbeModelDraft = %+v, %v", probe, err)
	}
	req.DraftID, req.Revision = probe.DraftID, probe.Revision
	if _, err := h.api.ActivateModel(ctx, req); apiCode(err) != "draft_expired" {
		t.Fatalf("activate after probe only: err=%v, want draft_expired", err)
	}

	test, err := h.api.TestModelDraft(ctx, req)
	if err != nil || test.DraftID != probe.DraftID || test.Revision != probe.Revision {
		t.Fatalf("TestModelDraft = %+v, %v (want same Go-issued draft and revision)", test, err)
	}
	if res, err := h.api.ActivateModel(ctx, req); err != nil || !res.Activated {
		t.Fatalf("activate after test: %+v, %v", res, err)
	}
	if _, err := h.api.ActivateModel(ctx, req); apiCode(err) != "draft_expired" {
		t.Fatalf("second activation of a consumed draft: err=%v, want draft_expired", err)
	}
}

func TestTestedDraftBindsIssuerRevisionAndExpiry(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	srv := newLoopbackModelServer(t)
	req := ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1", ModelID: "qwen-test"}

	req.DraftID = "mdraft_chosen_by_webview"
	test, err := h.api.TestModelDraft(ctx, req)
	if err != nil || test.DraftID == req.DraftID {
		t.Fatalf("TestModelDraft = %+v, %v (draft ID must be Go-issued)", test, err)
	}
	req.DraftID, req.Revision = test.DraftID, test.Revision

	// A second, different candidate tested under the same draft ID replaces the first revision.
	other := req
	other.ModelID = "other-model"
	retest, err := h.api.TestModelDraft(ctx, other)
	if err != nil || retest.DraftID != req.DraftID || retest.Revision == req.Revision {
		t.Fatalf("retest = %+v, %v", retest, err)
	}
	if _, err := h.api.ActivateModel(ctx, req); apiCode(err) != "draft_expired" {
		t.Fatalf("activate superseded revision: err=%v, want draft_expired", err)
	}

	other.Revision = retest.Revision
	h.advance(draftTTL + time.Second)
	if _, err := h.api.ActivateModel(ctx, other); apiCode(err) != "draft_expired" {
		t.Fatalf("activate after TTL: err=%v, want draft_expired", err)
	}
}

func apiCode(err error) string {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Code
	}
	return ""
}

func TestModelIDsNeverCarryFilesystemPaths(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"/Users/someone/models/qwen.gguf"}]}`))
	}))
	t.Cleanup(srv.Close)
	probe, err := h.api.ProbeModelDraft(ctx, ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1"})
	if err != nil || len(probe.DiscoveredModels) != 1 || probe.DiscoveredModels[0] != "qwen.gguf" {
		t.Fatalf("probe = %+v, %v (want qwen.gguf)", probe, err)
	}
	_, err = h.api.TestModelDraft(ctx, ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1", ModelID: "/Users/someone/models/qwen.gguf"})
	if apiCode(err) != "invalid_params" {
		t.Fatalf("path model ID: err=%v, want invalid_params", err)
	}
}

// DA-06: a dialog left open past the draft TTL must not activate the expired draft.
func TestActivationRechecksExpiryAfterTheDialog(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	srv := newLoopbackModelServer(t)
	draft := ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1", ModelID: "qwen-test"}
	res, err := h.api.TestModelDraft(ctx, draft)
	if err != nil {
		t.Fatal(err)
	}
	draft.DraftID, draft.Revision = res.DraftID, res.Revision
	h.prompter.onConfirm = func(ConfirmRequest) { h.advance(draftTTL + time.Second) }
	if _, err := h.api.ActivateModel(ctx, draft); apiCode(err) != "draft_expired" {
		t.Fatalf("model activation after a long dialog: err=%v, want draft_expired", err)
	}
	if models, _ := h.store.ListModelConnections(ctx); len(models) != 0 {
		t.Fatalf("expired draft was saved: %d connections", len(models))
	}

	h.prompter.onConfirm = nil
	h.prompter.secretBytes = []byte("http://127.0.0.1:8545")
	capRes, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "rpc_url"})
	if err != nil {
		t.Fatal(err)
	}
	rpcReq := RPCDraftRequest{ChainID: 31337, RPCURLSecretDraftID: capRes.SecretDraftID}
	tested, err := h.api.TestRPCDraft(ctx, rpcReq)
	if err != nil {
		t.Fatal(err)
	}
	rpcReq.DraftID, rpcReq.Revision = tested.DraftID, tested.Revision
	h.prompter.onConfirm = func(ConfirmRequest) { h.advance(draftTTL + time.Second) }
	if _, err := h.api.ActivateRPC(ctx, rpcReq); apiCode(err) != "draft_expired" {
		t.Fatalf("RPC activation after a long dialog: err=%v, want draft_expired", err)
	}
	if rpcs, _ := h.store.ListRPCProfiles(ctx); len(rpcs) != 0 {
		t.Fatalf("expired RPC draft was saved: %d profiles", len(rpcs))
	}
}
