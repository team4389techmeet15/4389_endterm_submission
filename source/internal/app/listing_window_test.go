package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// Activation keeps the context window a models listing states for the chosen model, but never
// raises a smaller window that a refusal stated for the connection and model.
func TestActivationKeepsTheListingWindowUnlessASmallerOneIsKnown(t *testing.T) {
	h := newTestHarness(t)
	ctx := t.Context()
	var listed atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = fmt.Fprintf(w, `{"data":[{"id":"model-w","context_length":%d}]}`, listed.Load())
		case "/v1/chat/completions":
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"OK"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	streamOff := false
	activate := func(connID string, window int64) string {
		t.Helper()
		listed.Store(window)
		req := ModelDraftRequest{ConnectionID: connID, Label: "Local W", Preset: "llama-server", BaseURL: srv.URL + "/v1",
			ModelID: "model-w", AuthKind: "none", StreamEnabled: &streamOff}
		if p, err := h.api.ProbeModelDraft(ctx, req); err != nil || !p.OK {
			t.Fatalf("ProbeModelDraft = %+v, %v", p, err)
		}
		tRes, err := h.api.TestModelDraft(ctx, req)
		if err != nil || !tRes.OK {
			t.Fatalf("TestModelDraft = %+v, %v", tRes, err)
		}
		req.DraftID, req.Revision = tRes.DraftID, tRes.Revision
		aRes, err := h.api.ActivateModel(ctx, req)
		if err != nil || !aRes.Activated {
			t.Fatalf("ActivateModel = %+v, %v", aRes, err)
		}
		return aRes.Connection.ID
	}
	conn := activate("", 32768)
	if w := h.api.contextWindow(conn, "model-w"); w != 32768 {
		t.Fatalf("window after activation = %d", w)
	}
	// A refusal states a smaller window; activating the same connection again keeps it.
	h.api.rememberContextWindow(conn, "model-w", 16000)
	if again := activate(conn, 32768); again != conn {
		t.Fatalf("activation made connection %s, want %s", again, conn)
	}
	if w := h.api.contextWindow(conn, "model-w"); w != 16000 {
		t.Fatalf("a listing raised the stated window to %d", w)
	}
	activate(conn, 8192)
	if w := h.api.contextWindow(conn, "model-w"); w != 8192 {
		t.Fatalf("a smaller listing window = %d, want 8192", w)
	}
}
