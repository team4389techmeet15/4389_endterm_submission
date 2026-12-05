package app

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

// fakeIssuer stands in for auth.openai.com: a JWKS endpoint and a token endpoint that
// signs ID tokens with a test RSA key.
type fakeIssuer struct {
	t   *testing.T
	srv *httptest.Server
	key *rsa.PrivateKey

	mu         sync.Mutex
	forms      []url.Values
	scope      string
	noRefresh  bool
	nonce      string
	clientID   string
	subject    string
	refreshN   int
	failStatus int
	// When gate is set, the token endpoint signals entered and then blocks until gate
	// is closed, so a test can poll while the code exchange is still running.
	gate    chan struct{}
	entered chan struct{}
}

func newFakeIssuer(t *testing.T) *fakeIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIssuer{t: t, key: key, scope: "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct", subject: "user-123"}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeIssuer) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == chatGPTJWKSPath:
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(f.key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(f.key.E)).Bytes()),
		}}})
	case r.Method == http.MethodPost && r.URL.Path == chatGPTTokenPath:
		if ct := r.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
			http.Error(w, "want form body, got "+ct, http.StatusBadRequest)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.forms = append(f.forms, r.PostForm)
		failStatus := f.failStatus
		gate, entered := f.gate, f.entered
		f.mu.Unlock()
		if gate != nil {
			entered <- struct{}{}
			<-gate
		}
		if failStatus != 0 {
			w.WriteHeader(failStatus)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		f.mu.Lock()
		f.refreshN++
		n := f.refreshN
		f.mu.Unlock()
		resp := map[string]any{
			"access_token": "access-" + string(rune('a'+n)),
			"id_token":     f.idToken(r.PostForm.Get("client_id")),
			"expires_in":   3600,
			"scope":        f.scope,
			"token_type":   "Bearer",
		}
		if !f.noRefresh {
			resp["refresh_token"] = "refresh-" + string(rune('a'+n))
		}
		_ = json.NewEncoder(w).Encode(resp)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeIssuer) idToken(aud string) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"k1"}`))
	claims, _ := json.Marshal(map[string]any{
		"iss": f.srv.URL, "sub": f.subject, "aud": aud, "exp": time.UnixMilli(1760000000000).Add(time.Hour).Unix(),
		"nonce": f.nonce, "email": "person@example.test",
	})
	payload := base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(header + "." + payload))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, digest[:])
	if err != nil {
		f.t.Fatal(err)
	}
	return header + "." + payload + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func startChatGPT(t *testing.T, h *testHarness, f *fakeIssuer) (StartChatGPTSignInResponse, url.Values) {
	t.Helper()
	h.api.chatGPTIssuerURL = f.srv.URL
	before := len(h.browser.openedLinks)
	start, err := h.api.StartChatGPTSignIn(context.Background(), StartChatGPTSignInRequest{})
	if err != nil {
		t.Fatalf("StartChatGPTSignIn: %v", err)
	}
	if start.AuthorizeURL != h.browser.openedLinks[before] {
		t.Fatalf("AuthorizeURL = %q, want the opened link %q", start.AuthorizeURL, h.browser.openedLinks[before])
	}
	u, err := url.Parse(h.browser.openedLinks[before])
	if err != nil {
		t.Fatal(err)
	}
	if u.Query().Has("code_verifier") {
		t.Fatal("authorize URL must not carry the PKCE verifier")
	}
	f.nonce = u.Query().Get("nonce")
	return start, u.Query()
}

func TestChatGPTSignInRegistersAndStoresIssuedClient(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	f := newFakeIssuer(t)
	start, q := startChatGPT(t, h, f)

	want := map[string]string{
		"client_id":             chatGPTDynamicClient,
		"agent_name_hint":       chatGPTAgentName,
		"response_type":         "code",
		"redirect_uri":          "http://127.0.0.1:42871/auth/callback",
		"scope":                 "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct",
		"resource":              "https://api.openai.com/v1",
		"code_challenge_method": "S256",
		"state":                 start.State,
	}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("authorize %s = %q, want %q", k, q.Get(k), v)
		}
	}
	if !strings.HasPrefix(q.Get("ext_agent_host_id"), "urn:uuid:") || q.Get("nonce") == "" || q.Get("code_challenge") == "" {
		t.Fatalf("missing host id, nonce or challenge: %v", q)
	}

	cb := NewChatGPTCallbackHandler(h.api)
	if err := cb(ctx, ChatGPTCallbackParams{State: start.State, Code: "code-1", ClientID: "oaiapp_issued"}); err != nil {
		t.Fatalf("callback: %v", err)
	}
	form := f.forms[0]
	for k, v := range map[string]string{
		"grant_type": "authorization_code", "client_id": "oaiapp_issued", "code": "code-1",
		"redirect_uri": "http://127.0.0.1:42871/auth/callback", "resource": "https://api.openai.com/v1",
	} {
		if form.Get(k) != v {
			t.Errorf("token form %s = %q, want %q", k, form.Get(k), v)
		}
	}
	sum := sha256.Sum256([]byte(form.Get("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != q.Get("code_challenge") {
		t.Fatal("code_verifier does not match the code_challenge")
	}

	res, err := h.api.PollChatGPTSignIn(ctx, ChatGPTSignInStateRequest{State: start.State})
	if err != nil || !res.Confirmed || res.SecretDraftID == "" {
		t.Fatalf("poll: %+v %v", res, err)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "access-") || strings.Contains(string(raw), "refresh-") {
		t.Fatalf("token leaked into the WebView response: %s", raw)
	}
	h.api.draftMu.Lock()
	cred := h.api.secretDrafts[res.SecretDraftID].secret.Bytes()
	h.api.draftMu.Unlock()
	var c chatGPTCredential
	if err := json.Unmarshal(cred, &c); err != nil {
		t.Fatal(err)
	}
	if c.ClientID != "oaiapp_issued" || c.Subject != "user-123" || c.RefreshToken == "" || c.HostID != q.Get("ext_agent_host_id") {
		t.Fatalf("unexpected stored credential: %+v", c)
	}
	if b, err := chatGPTDraftBearer(cred); err != nil || string(b) != c.AccessToken {
		t.Fatalf("draft bearer = %q, %v", b, err)
	}
}

func TestChatGPTSignInRejections(t *testing.T) {
	cases := map[string]struct {
		setup    func(f *fakeIssuer)
		cb       func(state string) ChatGPTCallbackParams
		wantCode string
	}{
		"declined": {
			cb:       func(s string) ChatGPTCallbackParams { return ChatGPTCallbackParams{State: s, Error: "access_denied"} },
			wantCode: "chatgpt_access_denied",
		},
		"registration without issued client id": {
			cb:       func(s string) ChatGPTCallbackParams { return ChatGPTCallbackParams{State: s, Code: "c"} },
			wantCode: "oauth_exchange_failed",
		},
		"dynamic client echoed back": {
			cb: func(s string) ChatGPTCallbackParams {
				return ChatGPTCallbackParams{State: s, Code: "c", ClientID: chatGPTDynamicClient}
			},
			wantCode: "oauth_exchange_failed",
		},
		"plan scope not granted": {
			setup: func(f *fakeIssuer) { f.scope = "openid profile email offline_access" },
			cb: func(s string) ChatGPTCallbackParams {
				return ChatGPTCallbackParams{State: s, Code: "c", ClientID: "oaiapp_x"}
			},
			wantCode: "chatgpt_plan_scope_missing",
		},
		"no refresh token": {
			setup: func(f *fakeIssuer) { f.noRefresh = true },
			cb: func(s string) ChatGPTCallbackParams {
				return ChatGPTCallbackParams{State: s, Code: "c", ClientID: "oaiapp_x"}
			},
			wantCode: "chatgpt_plan_scope_missing",
		},
		"wrong nonce": {
			setup: func(f *fakeIssuer) {},
			cb: func(s string) ChatGPTCallbackParams {
				return ChatGPTCallbackParams{State: s, Code: "c", ClientID: "oaiapp_x"}
			},
			wantCode: "oauth_exchange_failed",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			h := newTestHarness(t)
			f := newFakeIssuer(t)
			start, _ := startChatGPT(t, h, f)
			if tc.setup != nil {
				tc.setup(f)
			}
			if name == "wrong nonce" {
				f.nonce = "not-the-nonce"
			}
			if err := NewChatGPTCallbackHandler(h.api)(ctx, tc.cb(start.State)); err == nil {
				t.Fatal("callback should fail")
			}
			_, err := h.api.PollChatGPTSignIn(ctx, ChatGPTSignInStateRequest{State: start.State})
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Code != tc.wantCode {
				t.Fatalf("poll error = %v, want %s", err, tc.wantCode)
			}
		})
	}
}

// saveChatGPTConnection stores a ChatGPT connection the way ActivateModel does.
func saveChatGPTConnection(t *testing.T, h *testHarness, cred chatGPTCredential) store.ModelConnection {
	t.Helper()
	ctx := context.Background()
	credJSON, _ := json.Marshal(cred)
	blob, _ := json.Marshal(modelSecretBlob{BaseURL: "https://api.openai.com/v1", APIKey: string(credJSON)})
	mc := store.ModelConnection{
		ID: "conn_chatgpt", Label: "ChatGPT", Adapter: "openai", Preset: "chatgpt",
		SafeOrigin: "https://api.openai.com", URLInKeychain: true, ModelID: "gpt-test",
		AuthKind: store.AuthAPIKey, CreatedAtMs: 1, UpdatedAtMs: 1,
	}
	_, err := h.api.coordinator.CommitWithSecret(ctx, secrets.Take(blob),
		func(ref string) error { mc.SecretRef = ref; return h.store.UpsertModelConnection(ctx, mc, true) },
		func() (map[string]struct{}, error) { return h.store.ReferencedSecretRefs(ctx) })
	if err != nil {
		t.Fatalf("save connection: %v", err)
	}
	return mc
}

func TestChatGPTConnectionBearerRefreshesAndPersistsRotation(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	f := newFakeIssuer(t)
	h.api.chatGPTIssuerURL = f.srv.URL
	now := h.api.clock()

	fresh := chatGPTCredential{ClientID: "oaiapp_x", AccessToken: "still-valid", RefreshToken: "r0", ExpiresAtMs: now.Add(time.Hour).UnixMilli(), Scopes: chatGPTScopes}
	mc := saveChatGPTConnection(t, h, fresh)
	_, raw, err := h.api.resolveConnectionSecrets(ctx, mc)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := h.api.chatGPTConnectionBearer(ctx, mc, "https://api.openai.com/v1", raw); err != nil || string(b) != "still-valid" {
		t.Fatalf("valid token should be used as is: %q %v", b, err)
	}
	if len(f.forms) != 0 {
		t.Fatal("no refresh expected for a valid token")
	}

	expiring := fresh
	expiring.AccessToken, expiring.ExpiresAtMs = "old", now.Add(time.Minute).UnixMilli()
	mc = saveChatGPTConnection(t, h, expiring)
	_, raw, _ = h.api.resolveConnectionSecrets(ctx, mc)
	b, err := h.api.chatGPTConnectionBearer(ctx, mc, "https://api.openai.com/v1", raw)
	if err != nil || !strings.HasPrefix(string(b), "access-") {
		t.Fatalf("refresh: %q %v", b, err)
	}
	if form := f.forms[0]; form.Get("grant_type") != "refresh_token" || form.Get("refresh_token") != "r0" || form.Get("client_id") != "oaiapp_x" {
		t.Fatalf("unexpected refresh form: %v", form)
	}
	saved, err := h.store.GetModelConnection(ctx, mc.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, savedRaw, err := h.api.resolveConnectionSecrets(ctx, saved)
	if err != nil {
		t.Fatal(err)
	}
	var c chatGPTCredential
	_ = json.Unmarshal(savedRaw, &c)
	if c.RefreshToken == "r0" || c.RefreshToken == "" || c.AccessToken != string(b) {
		t.Fatalf("rotated refresh token was not saved: %+v", c)
	}
	if saved.SecretRef == mc.SecretRef {
		t.Fatal("refresh must write a new Keychain item")
	}

	// A revoked refresh token asks for a new sign-in.
	f.failStatus = http.StatusBadRequest
	expiring.RefreshToken = "revoked"
	mc = saveChatGPTConnection(t, h, expiring)
	_, raw, _ = h.api.resolveConnectionSecrets(ctx, mc)
	_, err = h.api.chatGPTConnectionBearer(ctx, mc, "https://api.openai.com/v1", raw)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "chatgpt_reauth_required" {
		t.Fatalf("want chatgpt_reauth_required, got %v", err)
	}
}

// A turn that waited for another turn's refresh and then finds the saved credential about
// to expire as well (after the Mac slept, say) refreshes it under the lock it holds. It
// used to call itself and lock the mutex again, which hung every later turn (VHA-026).
func TestChatGPTConnectionBearerRefreshesAReloadedExpiringCredentialWithoutDeadlock(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	f := newFakeIssuer(t)
	h.api.chatGPTIssuerURL = f.srv.URL
	now := h.api.clock()

	stale := chatGPTCredential{ClientID: "oaiapp_x", AccessToken: "old", RefreshToken: "r0", ExpiresAtMs: now.Add(time.Minute).UnixMilli(), Scopes: chatGPTScopes}
	staleConn := saveChatGPTConnection(t, h, stale)
	_, staleRaw, err := h.api.resolveConnectionSecrets(ctx, staleConn)
	if err != nil {
		t.Fatal(err)
	}
	// Another turn saved a newer credential, which is itself about to expire.
	newer := stale
	newer.AccessToken, newer.RefreshToken = "newer-but-expiring", "r1"
	saveChatGPTConnection(t, h, newer)

	type result struct {
		bearer []byte
		err    error
	}
	done := make(chan result, 1)
	go func() {
		b, err := h.api.chatGPTConnectionBearer(ctx, staleConn, "https://api.openai.com/v1", staleRaw)
		done <- result{b, err}
	}()
	var got result
	select {
	case got = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("chatGPTConnectionBearer deadlocked on a reloaded expiring credential")
	}
	if got.err != nil || !strings.HasPrefix(string(got.bearer), "access-") {
		t.Fatalf("bearer = %q, %v; want a refreshed access token", got.bearer, got.err)
	}
	f.mu.Lock()
	forms := append([]url.Values(nil), f.forms...)
	f.mu.Unlock()
	if len(forms) != 1 || forms[0].Get("refresh_token") != "r1" {
		t.Fatalf("refresh forms = %v, want one refresh with the reloaded token r1", forms)
	}

	// The mutex is free again: a later turn is not blocked.
	locked := make(chan struct{})
	go func() {
		h.api.chatgptRefreshMu.Lock()
		h.api.chatgptRefreshMu.Unlock()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh mutex is still held")
	}
}

// Concurrent turns that all find the token expiring refresh it once; the others use the
// rotated credential that the first one saved.
func TestChatGPTConnectionBearerConcurrentRefreshesOnce(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	f := newFakeIssuer(t)
	h.api.chatGPTIssuerURL = f.srv.URL
	now := h.api.clock()

	expiring := chatGPTCredential{ClientID: "oaiapp_x", AccessToken: "old", RefreshToken: "r0", ExpiresAtMs: now.Add(time.Minute).UnixMilli(), Scopes: chatGPTScopes}
	mc := saveChatGPTConnection(t, h, expiring)
	_, raw, err := h.api.resolveConnectionSecrets(ctx, mc)
	if err != nil {
		t.Fatal(err)
	}
	const turns = 4
	errs := make(chan error, turns)
	for i := 0; i < turns; i++ {
		go func() {
			b, err := h.api.chatGPTConnectionBearer(ctx, mc, "https://api.openai.com/v1", append([]byte(nil), raw...))
			if err == nil && !strings.HasPrefix(string(b), "access-") {
				err = fmt.Errorf("bearer %q", b)
			}
			errs <- err
		}()
	}
	for i := 0; i < turns; i++ {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("concurrent refresh deadlocked")
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.forms) != 1 {
		t.Fatalf("refreshes = %d, want 1", len(f.forms))
	}
}

// The callback page returns before the token exchange finishes. Polls during the
// exchange must report "in progress", not oauth_expired (regression: the pending entry
// used to be deleted before the exchange ran).
func TestChatGPTPollDuringExchangeStaysPending(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	f := newFakeIssuer(t)
	start, _ := startChatGPT(t, h, f)
	f.gate, f.entered = make(chan struct{}), make(chan struct{}, 1)

	cb := NewChatGPTCallbackHandler(h.api)
	done := make(chan error, 1)
	go func() {
		done <- cb(ctx, ChatGPTCallbackParams{State: start.State, Code: "code-1", ClientID: "oaiapp_issued"})
	}()
	<-f.entered

	res, err := h.api.PollChatGPTSignIn(ctx, ChatGPTSignInStateRequest{State: start.State})
	if err != nil || res.Confirmed {
		t.Fatalf("poll during exchange = %+v, %v; want in progress", res, err)
	}
	if err := cb(ctx, ChatGPTCallbackParams{State: start.State, Code: "code-2", ClientID: "oaiapp_issued"}); err == nil {
		t.Fatal("a repeated callback for a flow being completed must be rejected")
	}

	close(f.gate)
	if err := <-done; err != nil {
		t.Fatalf("callback: %v", err)
	}
	res, err = h.api.PollChatGPTSignIn(ctx, ChatGPTSignInStateRequest{State: start.State})
	if err != nil || !res.Confirmed || res.SecretDraftID == "" {
		t.Fatalf("poll after exchange = %+v, %v", res, err)
	}
}

// Canceling while the exchange runs drops the result and wipes its draft.
func TestChatGPTCancelDuringExchangeWipesDraft(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	f := newFakeIssuer(t)
	start, _ := startChatGPT(t, h, f)
	f.gate, f.entered = make(chan struct{}), make(chan struct{}, 1)

	done := make(chan error, 1)
	go func() {
		done <- NewChatGPTCallbackHandler(h.api)(ctx, ChatGPTCallbackParams{State: start.State, Code: "code-1", ClientID: "oaiapp_issued"})
	}()
	<-f.entered
	if _, err := h.api.CancelChatGPTSignIn(ctx, ChatGPTSignInStateRequest{State: start.State}); err != nil {
		t.Fatal(err)
	}
	close(f.gate)
	if err := <-done; err == nil {
		t.Fatal("callback should report the canceled flow")
	}
	var apiErr *APIError
	if _, err := h.api.PollChatGPTSignIn(ctx, ChatGPTSignInStateRequest{State: start.State}); !errors.As(err, &apiErr) || apiErr.Code != "oauth_expired" {
		t.Fatalf("poll after cancel = %v, want oauth_expired", err)
	}
	h.api.draftMu.Lock()
	n := len(h.api.secretDrafts)
	h.api.draftMu.Unlock()
	if n != 0 {
		t.Fatalf("%d secret drafts left after cancel, want 0", n)
	}
}

// Signing in again to a saved connection sends the Keychain ID token and email as hints to
// the browser that Go opens, but the link returned to the WebView carries neither (TOB-20).
func TestChatGPTSignInAgainKeepsHintsOutOfTheWebView(t *testing.T) {
	h := newTestHarness(t)
	f := newFakeIssuer(t)
	h.api.chatGPTIssuerURL = f.srv.URL
	mc := saveChatGPTConnection(t, h, chatGPTCredential{ClientID: "oaiapp_x", AccessToken: "a", RefreshToken: "r", IDToken: "stored.id.token", Email: "user@example.org", Scopes: chatGPTScopes})
	before := len(h.browser.openedLinks)
	start, err := h.api.StartChatGPTSignIn(context.Background(), StartChatGPTSignInRequest{ConnectionID: mc.ID})
	if err != nil {
		t.Fatal(err)
	}
	opened, err := url.Parse(h.browser.openedLinks[before])
	if err != nil || opened.Query().Get("id_token_hint") != "stored.id.token" || opened.Query().Get("login_hint") != "user@example.org" {
		t.Fatalf("opened link lost its hints: %v %v", opened, err)
	}
	shown, err := url.Parse(start.AuthorizeURL)
	if err != nil || shown.Query().Has("id_token_hint") || shown.Query().Has("login_hint") || strings.Contains(start.AuthorizeURL, "user%40example.org") {
		t.Fatalf("WebView link carries Keychain hints: %q", start.AuthorizeURL)
	}
	if shown.Query().Get("state") != opened.Query().Get("state") {
		t.Fatal("the shown link is not the same sign-in attempt")
	}
}
