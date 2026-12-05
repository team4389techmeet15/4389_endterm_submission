package walletbridge

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestOpenRouterOAuthCallbackRoutingAndPages(t *testing.T) {
	var gotState, gotCode string
	fail := false
	b := newTestInProcessBridge(t, Config{
		OnOAuthCallback: func(_ context.Context, state, code string) error {
			gotState, gotCode = state, code
			if fail {
				return errors.New("exchange failed")
			}
			return nil
		},
	})

	// The state is read from the path, and a provider-appended ?code= is accepted.
	rec := doHandlerReq(b, http.MethodGet, OpenRouterOAuthPathPrefix+"abc123?code=xyz", ExpectedHost, "", "", "", "")
	if rec.Code != http.StatusOK || gotState != "abc123" || gotCode != "xyz" {
		t.Fatalf("success: code=%d state=%q code=%q body=%s", rec.Code, gotState, gotCode, rec.Body)
	}
	assertSecurityHeaders(t, rec.Header())
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("success Content-Type = %q, want text/html", ct)
	}

	fail = true
	rec = doHandlerReq(b, http.MethodGet, OpenRouterOAuthPathPrefix+"abc123?code=xyz", ExpectedHost, "", "", "", "")
	if rec.Code != http.StatusBadRequest || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") ||
		!strings.Contains(rec.Body.String(), "Sign-in failed") {
		t.Fatalf("failure should render an HTML page: code=%d ct=%q body=%s", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
	}

	for _, path := range []string{
		OpenRouterOAuthPathPrefix + "?code=xyz",        // missing state
		OpenRouterOAuthPathPrefix + "abc123",           // missing code
		OpenRouterOAuthPathPrefix + "a%3Cb?code=xyz",   // state with a disallowed character
		OpenRouterOAuthPathPrefix + "abc/def?code=xyz", // nested path
	} {
		rec = doHandlerReq(b, http.MethodGet, path, ExpectedHost, "", "", "", "")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: code=%d, want 400", path, rec.Code)
		}
	}

	rec = doHandlerReq(b, http.MethodGet, OpenRouterOAuthPathPrefix+"abc123?code=xyz", "localhost:42871", "", "", "", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong Host: code=%d, want 403", rec.Code)
	}
}

func TestChatGPTCallbackRoute(t *testing.T) {
	var got ChatGPTCallback
	b := newTestInProcessBridge(t, Config{
		OnChatGPTCallback: func(_ context.Context, cb ChatGPTCallback) error { got = cb; return nil },
	})
	rec := doHandlerReq(b, http.MethodGet, ChatGPTCallbackPath+"?code=c1&state=s_1&client_id=oaiapp_x&scope=openid+chatgpt.tokens.use.direct", ExpectedHost, "", "", "", "")
	if rec.Code != http.StatusOK || got.Code != "c1" || got.State != "s_1" || got.ClientID != "oaiapp_x" || got.Scope != "openid chatgpt.tokens.use.direct" {
		t.Fatalf("code=%d got=%+v body=%s", rec.Code, got, rec.Body)
	}
	assertSecurityHeaders(t, rec.Header())

	for _, q := range []string{
		"?state=s_1",                   // neither code nor error
		"?code=c1",                     // no state
		"?code=c1&state=s_1&state=s_2", // repeated state
		"?code=c1&code=c2&state=s_1",   // repeated code
		"?code=c1&state=bad%20state",   // invalid state characters
	} {
		if rec := doHandlerReq(b, http.MethodGet, ChatGPTCallbackPath+q, ExpectedHost, "", "", "", ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: code=%d, want 400", q, rec.Code)
		}
	}
	// A declined sign-in still reaches the app so the poll can report it.
	rec = doHandlerReq(b, http.MethodGet, ChatGPTCallbackPath+"?error=access_denied&state=s_2", ExpectedHost, "", "", "", "")
	if rec.Code != http.StatusOK || got.Error != "access_denied" {
		t.Fatalf("declined: code=%d got=%+v", rec.Code, got)
	}
}
