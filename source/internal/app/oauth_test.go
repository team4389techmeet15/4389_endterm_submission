package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestOpenRouterOAuthPKCEStateAndExchange(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)

	const secretKey = "sk-or-v1-pkce-canary-998877"
	var seenChallenge string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != openRouterOAuthKeysPath || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Code                string `json:"code"`
			CodeVerifier        string `json:"code_verifier"`
			CodeChallengeMethod string `json:"code_challenge_method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if req.Code != "auth_code_123" || req.CodeChallengeMethod != "S256" || len(req.CodeVerifier) < 32 {
			http.Error(w, "invalid pkce", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"key": secretKey})
	}))
	defer srv.Close()

	h.api.openRouterAuthBaseURL = srv.URL

	startRes, err := h.api.StartOpenRouterOAuth(ctx, StartOpenRouterOAuthRequest{})
	if err != nil {
		t.Fatalf("StartOpenRouterOAuth: %v", err)
	}
	if !startRes.Started || startRes.State == "" {
		t.Fatalf("unexpected startRes: %+v", startRes)
	}
	if len(h.browser.openedLinks) != 1 {
		t.Fatalf("expected 1 opened browser URL, got %d", len(h.browser.openedLinks))
	}
	u, err := url.Parse(h.browser.openedLinks[0])
	if err != nil {
		t.Fatalf("parse opened URL: %v", err)
	}
	cb, err := url.Parse(u.Query().Get("callback_url"))
	if err != nil || cb.Path != "/oauth/openrouter/"+startRes.State || cb.RawQuery != "" {
		t.Fatalf("callback_url must carry the state in its path and have no query, got %q", u.Query().Get("callback_url"))
	}
	seenChallenge = u.Query().Get("code_challenge")
	if seenChallenge == "" || u.Query().Get("code_challenge_method") != "S256" {
		t.Fatalf("missing PKCE query params in %q", h.browser.openedLinks[0])
	}

	pendingRes, err := h.api.PollOpenRouterOAuth(ctx, PollOpenRouterOAuthRequest{State: startRes.State})
	if err != nil || pendingRes.Confirmed {
		t.Fatalf("expected unconfirmed pending poll, got %+v, err=%v", pendingRes, err)
	}

	handler := NewOpenRouterOAuthHandler(h.api)
	if err := handler(ctx, "wrong-state", "auth_code_123"); err == nil {
		t.Fatal("expected wrong state to fail")
	}
	if err := handler(ctx, startRes.State, "auth_code_123"); err != nil {
		t.Fatalf("callback exchange failed: %v", err)
	}

	doneRes, err := h.api.PollOpenRouterOAuth(ctx, PollOpenRouterOAuthRequest{State: startRes.State})
	if err != nil {
		t.Fatalf("PollOpenRouterOAuth: %v", err)
	}
	if !doneRes.Confirmed || doneRes.SecretDraftID == "" || !doneRes.HasSecret {
		t.Fatalf("unexpected completed poll: %+v", doneRes)
	}
	rawJSON, _ := json.Marshal(doneRes)
	if strings.Contains(string(rawJSON), secretKey) {
		t.Fatalf("raw API key leaked into WebView poll response: %s", rawJSON)
	}
}

func newOpenRouterTestServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status != http.StatusOK {
			http.Error(w, "rejected", status)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"key": "sk-or-v1-test-canary"})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestOpenRouterOAuthExchangeFailureIsReportedToPoll(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	h.api.openRouterAuthBaseURL = newOpenRouterTestServer(t, http.StatusBadRequest).URL

	start, err := h.api.StartOpenRouterOAuth(ctx, StartOpenRouterOAuthRequest{})
	if err != nil {
		t.Fatalf("StartOpenRouterOAuth: %v", err)
	}
	if err := NewOpenRouterOAuthHandler(h.api)(ctx, start.State, "bad_code"); err == nil {
		t.Fatal("expected exchange to fail")
	}
	_, err = h.api.PollOpenRouterOAuth(ctx, PollOpenRouterOAuthRequest{State: start.State})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "oauth_exchange_failed" {
		t.Fatalf("poll error = %v, want oauth_exchange_failed", err)
	}
}

func TestCancelOpenRouterOAuthWipesUnpolledDraft(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	h.api.openRouterAuthBaseURL = newOpenRouterTestServer(t, http.StatusOK).URL

	// Cancel before the callback: the late callback is rejected.
	first, err := h.api.StartOpenRouterOAuth(ctx, StartOpenRouterOAuthRequest{})
	if err != nil {
		t.Fatalf("StartOpenRouterOAuth: %v", err)
	}
	if res, err := h.api.CancelOpenRouterOAuth(ctx, CancelOpenRouterOAuthRequest{State: first.State}); err != nil || !res.Canceled {
		t.Fatalf("cancel pending: %+v, %v", res, err)
	}
	if err := NewOpenRouterOAuthHandler(h.api)(ctx, first.State, "code"); err == nil {
		t.Fatal("callback after cancel must be rejected")
	}

	// Cancel after the callback but before the poll: the minted draft is wiped.
	second, err := h.api.StartOpenRouterOAuth(ctx, StartOpenRouterOAuthRequest{})
	if err != nil {
		t.Fatalf("StartOpenRouterOAuth: %v", err)
	}
	if err := NewOpenRouterOAuthHandler(h.api)(ctx, second.State, "code"); err != nil {
		t.Fatalf("callback: %v", err)
	}
	h.api.oauthMu.Lock()
	draftID := h.api.oauthResults[second.State].res.SecretDraftID
	h.api.oauthMu.Unlock()
	if draftID == "" {
		t.Fatal("expected a draft after the callback")
	}
	if res, err := h.api.CancelOpenRouterOAuth(ctx, CancelOpenRouterOAuthRequest{State: second.State}); err != nil || !res.Canceled {
		t.Fatalf("cancel done: %+v, %v", res, err)
	}
	h.api.draftMu.Lock()
	_, still := h.api.secretDrafts[draftID]
	h.api.draftMu.Unlock()
	if still {
		t.Fatal("canceled sign-in left its key draft behind")
	}
}

// Polls while the code exchange runs must report "in progress", not oauth_expired.
func TestOpenRouterOAuthPollDuringExchangeStaysPending(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	entered, gate := make(chan struct{}, 1), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-gate
		_ = json.NewEncoder(w).Encode(map[string]string{"key": "sk-or-v1-synthetic-key-for-tests"})
	}))
	defer srv.Close()
	h.api.openRouterAuthBaseURL = srv.URL

	start, err := h.api.StartOpenRouterOAuth(ctx, StartOpenRouterOAuthRequest{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- NewOpenRouterOAuthHandler(h.api)(ctx, start.State, "auth_code_123") }()
	<-entered

	res, err := h.api.PollOpenRouterOAuth(ctx, PollOpenRouterOAuthRequest{State: start.State})
	if err != nil || res.Confirmed {
		t.Fatalf("poll during exchange = %+v, %v; want in progress", res, err)
	}
	close(gate)
	if err := <-done; err != nil {
		t.Fatalf("callback: %v", err)
	}
	res, err = h.api.PollOpenRouterOAuth(ctx, PollOpenRouterOAuthRequest{State: start.State})
	if err != nil || !res.Confirmed {
		t.Fatalf("poll after exchange = %+v, %v", res, err)
	}
}
