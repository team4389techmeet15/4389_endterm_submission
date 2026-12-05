package app

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"accesslayer/internal/egress"
	"accesslayer/internal/model/openai"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// Sign in with ChatGPT (OpenAI's ChatGPT plan usage for open-source and locally hosted
// apps). Endpoints, parameters and lifetimes follow
// developers.openai.com/siwc/token-sharing-open-source (sign-in and token reference) and
// auth.openai.com/.well-known/openid-configuration, checked 2026-11-26.
const (
	chatGPTDefaultIssuer = "https://auth.openai.com"
	chatGPTAuthorizePath = "/api/accounts/authorize"
	chatGPTTokenPath     = "/api/accounts/oauth/token"
	chatGPTJWKSPath      = "/.well-known/jwks.json"
	chatGPTResource      = "https://api.openai.com/v1"
	chatGPTDynamicClient = "dynamic_agent_client"
	chatGPTPlanScope     = "chatgpt.tokens.use.direct"
	// chatGPTAgentName is shown on OpenAI's consent screen. It names the app, not the team.
	chatGPTAgentName = "Verity"
	// chatGPTRefreshMargin refreshes an access token this long before it expires.
	chatGPTRefreshMargin = 2 * time.Minute
)

var chatGPTScopes = []string{"openid", "profile", "email", "offline_access", "resource.invoke", chatGPTPlanScope}

// chatGPTRedirectURI must stay byte-identical across the authorization request and the
// code exchange. It reuses the wallet bridge's fixed loopback listener (DA-14).
var chatGPTRedirectURI = walletbridge.ExpectedOrigin + walletbridge.ChatGPTCallbackPath

// chatGPTCredential is stored in the Keychain as the connection's API-key field. It never
// reaches the WebView: only its secret draft ID does.
type chatGPTCredential struct {
	Issuer       string   `json:"issuer"`
	Subject      string   `json:"subject"`
	Email        string   `json:"email,omitempty"`
	ClientID     string   `json:"client_id"`
	HostID       string   `json:"ext_agent_host_id"`
	IDToken      string   `json:"id_token"`
	AccessToken  string   `json:"access_token"`
	RefreshToken string   `json:"refresh_token"`
	ExpiresAtMs  int64    `json:"expires_at_ms"`
	Scopes       []string `json:"scopes"`
}

type pendingChatGPT struct {
	verifier      string
	nonce         string
	clientID      string
	hostID        string
	expectSubject string
	expiresAt     time.Time
	// completing is set once the browser callback arrives; see pendingOpenRouterOAuth.
	completing bool
}

// StartChatGPTSignInRequest optionally names an existing ChatGPT connection to sign in
// again. Without one, the sign-in registers this app for a new account.
type StartChatGPTSignInRequest struct {
	ConnectionID string `json:"connectionId,omitempty"`
}

// StartChatGPTSignInResponse reports the started browser sign-in.
type StartChatGPTSignInResponse struct {
	Started     bool   `json:"started"`
	State       string `json:"state"`
	ExpiresAtMs int64  `json:"expiresAtMs"`
	// AuthorizeURL is the sign-in page Verity opened, so the person can open it in
	// another browser or profile instead. It carries only public values (state, PKCE
	// challenge, nonce): the PKCE verifier, and the id_token_hint and login_hint of a
	// connection signing in again, never leave Go.
	AuthorizeURL string `json:"authorizeUrl"`
}

// ChatGPTSignInStateRequest names one sign-in attempt.
type ChatGPTSignInStateRequest struct {
	State string `json:"state"`
}

// ChatGPTCallbackParams are the query parameters the browser brings back.
type ChatGPTCallbackParams struct {
	State    string
	Code     string
	ClientID string
	Scope    string
	Error    string
}

func (a *API) chatGPTIssuer() string {
	if s := strings.TrimSpace(a.chatGPTIssuerURL); s != "" {
		return strings.TrimRight(s, "/")
	}
	return chatGPTDefaultIssuer
}

// StartChatGPTSignIn opens OpenAI's sign-in page in the system browser.
func (a *API) StartChatGPTSignIn(ctx context.Context, req StartChatGPTSignInRequest) (StartChatGPTSignInResponse, error) {
	if err := a.requireStore(); err != nil {
		return StartChatGPTSignInResponse{}, err
	}
	if a.browser == nil {
		return StartChatGPTSignInResponse{}, NewError("browser_unavailable", "system browser launcher is unavailable")
	}

	p := &pendingChatGPT{clientID: chatGPTDynamicClient}
	var idTokenHint, loginHint string
	// Reuse this host's ID, and the issued client ID when signing in to the same
	// connection again, from the credentials already in the Keychain.
	if existing, err := a.existingChatGPTCredentials(ctx); err == nil {
		for id, cred := range existing {
			if p.hostID == "" {
				p.hostID = cred.HostID
			}
			if id == strings.TrimSpace(req.ConnectionID) {
				p.hostID = cred.HostID
				p.clientID = cred.ClientID
				p.expectSubject = cred.Subject
				idTokenHint = cred.IDToken
				loginHint = cred.Email
			}
		}
	} else if strings.TrimSpace(req.ConnectionID) != "" {
		return StartChatGPTSignInResponse{}, err
	}
	if p.hostID == "" {
		p.hostID = "urn:uuid:" + randomUUID()
	}

	verifier := randomB64(32)
	sum := sha256.Sum256([]byte(verifier))
	p.verifier = verifier
	p.nonce = randomB64(24)
	state := randomB64(24)
	now := a.clock()
	p.expiresAt = now.Add(draftTTL)

	q := url.Values{}
	q.Set("client_id", p.clientID)
	if p.clientID == chatGPTDynamicClient {
		q.Set("agent_name_hint", chatGPTAgentName)
	}
	q.Set("ext_agent_host_id", p.hostID)
	q.Set("response_type", "code")
	q.Set("redirect_uri", chatGPTRedirectURI)
	q.Set("scope", strings.Join(chatGPTScopes, " "))
	q.Set("resource", chatGPTResource)
	q.Set("state", state)
	q.Set("nonce", p.nonce)
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
	q.Set("code_challenge_method", "S256")
	// The WebView gets the link without the Keychain hints: the ID token and email stay in Go
	// and go only to the browser that Go opens (DA-06, R4).
	shownURL := a.chatGPTIssuer() + chatGPTAuthorizePath + "?" + q.Encode()
	if idTokenHint != "" {
		q.Set("id_token_hint", idTokenHint)
	}
	if loginHint != "" {
		q.Set("login_hint", loginHint)
	}

	a.oauthMu.Lock()
	if a.chatgptPending == nil {
		a.chatgptPending = make(map[string]*pendingChatGPT)
	}
	if a.oauthResults == nil {
		a.oauthResults = make(map[string]openRouterOAuthResult)
	}
	a.purgeExpiredOAuthLocked(now)
	for k, v := range a.chatgptPending {
		if !v.completing && !now.Before(v.expiresAt) {
			delete(a.chatgptPending, k)
		}
	}
	a.chatgptPending[state] = p
	a.oauthMu.Unlock()

	authorizeURL := a.chatGPTIssuer() + chatGPTAuthorizePath + "?" + q.Encode()
	if err := a.browser.OpenExternalURL(ctx, authorizeURL); err != nil {
		a.oauthMu.Lock()
		delete(a.chatgptPending, state)
		a.oauthMu.Unlock()
		return StartChatGPTSignInResponse{}, NewError("browser_launch_failed", "failed to open ChatGPT sign-in in browser")
	}
	return StartChatGPTSignInResponse{Started: true, State: state, ExpiresAtMs: p.expiresAt.UnixMilli(), AuthorizeURL: shownURL}, nil
}

// PollChatGPTSignIn returns the secret draft once the callback has finished.
func (a *API) PollChatGPTSignIn(_ context.Context, req ChatGPTSignInStateRequest) (CaptureSecretResponse, error) {
	state := strings.TrimSpace(req.State)
	if state == "" {
		return CaptureSecretResponse{}, NewError("invalid_params", "missing sign-in state")
	}
	now := a.clock()
	a.oauthMu.Lock()
	defer a.oauthMu.Unlock()
	if r, ok := a.oauthResults[state]; ok {
		delete(a.oauthResults, state)
		if r.errCode != "" {
			return CaptureSecretResponse{}, NewError(r.errCode, r.errMsg)
		}
		return r.res, nil
	}
	if p, ok := a.chatgptPending[state]; ok && (p.completing || now.Before(p.expiresAt)) {
		return CaptureSecretResponse{Kind: string(secretKindModelAPIKey)}, nil
	}
	delete(a.chatgptPending, state)
	return CaptureSecretResponse{}, NewError("oauth_expired", "ChatGPT sign-in expired or was not found")
}

// CancelChatGPTSignIn forgets an attempt and wipes a credential that arrived unpolled.
func (a *API) CancelChatGPTSignIn(_ context.Context, req ChatGPTSignInStateRequest) (CancelOpenRouterOAuthResponse, error) {
	state := strings.TrimSpace(req.State)
	if state == "" {
		return CancelOpenRouterOAuthResponse{}, NewError("invalid_params", "missing sign-in state")
	}
	a.oauthMu.Lock()
	_, pending := a.chatgptPending[state]
	r, done := a.oauthResults[state]
	delete(a.chatgptPending, state)
	delete(a.oauthResults, state)
	a.oauthMu.Unlock()
	if done && r.res.SecretDraftID != "" {
		a.discardSecretDraft(r.res.SecretDraftID)
	}
	return CancelOpenRouterOAuthResponse{Canceled: pending || done}, nil
}

// NewChatGPTCallbackHandler returns the loopback callback handler for walletbridge.
func NewChatGPTCallbackHandler(api *API) func(ctx context.Context, p ChatGPTCallbackParams) error {
	return func(ctx context.Context, p ChatGPTCallbackParams) error {
		if api == nil {
			return errors.New("app is not initialized")
		}
		return api.handleChatGPTCallback(ctx, p)
	}
}

func (a *API) handleChatGPTCallback(ctx context.Context, p ChatGPTCallbackParams) error {
	now := a.clock()
	a.oauthMu.Lock()
	pending, ok := a.chatgptPending[p.State]
	switch {
	case !ok || pending.completing:
		ok = false
	case !now.Before(pending.expiresAt):
		delete(a.chatgptPending, p.State)
		ok = false
	default:
		// The token exchange and JWKS fetch take seconds. Keep the entry so
		// PollChatGPTSignIn reports "in progress" instead of oauth_expired meanwhile.
		pending.completing = true
	}
	a.oauthMu.Unlock()
	if !ok {
		return errors.New("invalid or expired sign-in state")
	}

	res, code, err := a.completeChatGPTSignIn(ctx, pending, p)
	result := openRouterOAuthResult{res: res, expiresAt: a.clock().Add(draftTTL)}
	if err != nil {
		result.errCode = code
		result.errMsg = chatGPTErrorMessage(code)
	}
	if !a.finishOAuthLocked(func() bool {
		cur, still := a.chatgptPending[p.State]
		delete(a.chatgptPending, p.State)
		return still && cur == pending
	}, p.State, result) {
		return errors.New("sign-in was canceled")
	}
	return err
}

func chatGPTErrorMessage(code string) string {
	switch code {
	case "chatgpt_access_denied":
		return "ChatGPT sign-in was declined."
	case "chatgpt_plan_scope_missing":
		return "ChatGPT plan use was not authorized for Verity. Sign in again and allow plan use, or use an API key."
	case "chatgpt_identity_mismatch":
		return "You signed in to a different ChatGPT account than this connection uses."
	default:
		return "ChatGPT sign-in could not be completed. Try again, or use an API key."
	}
}

func (a *API) completeChatGPTSignIn(ctx context.Context, p *pendingChatGPT, cb ChatGPTCallbackParams) (CaptureSecretResponse, string, error) {
	if cb.Error != "" {
		return CaptureSecretResponse{}, "chatgpt_access_denied", errors.New("sign-in declined")
	}
	clientID := p.clientID
	issued := strings.TrimSpace(cb.ClientID)
	if clientID == chatGPTDynamicClient {
		// A new registration must return the issued client ID; never keep the
		// registration entrypoint as the connection's client ID.
		if issued == "" || issued == chatGPTDynamicClient {
			return CaptureSecretResponse{}, "oauth_exchange_failed", errors.New("registration returned no client ID")
		}
		clientID = issued
	} else if issued != "" && issued != clientID {
		return CaptureSecretResponse{}, "oauth_exchange_failed", errors.New("callback returned a different client ID")
	}
	if cb.Code == "" {
		return CaptureSecretResponse{}, "oauth_exchange_failed", errors.New("missing authorization code")
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", clientID)
	form.Set("code", cb.Code)
	form.Set("code_verifier", p.verifier)
	form.Set("redirect_uri", chatGPTRedirectURI)
	form.Set("resource", chatGPTResource)
	tok, err := a.chatGPTTokenRequest(ctx, form)
	if err != nil {
		return CaptureSecretResponse{}, "oauth_exchange_failed", err
	}
	if !slices.Contains(tok.scopes(), chatGPTPlanScope) || tok.RefreshToken == "" {
		tok.wipe()
		return CaptureSecretResponse{}, "chatgpt_plan_scope_missing", errors.New("plan scope or refresh token missing")
	}
	claims, err := a.verifyChatGPTIDToken(ctx, tok.IDToken, clientID, p.nonce)
	if err != nil {
		tok.wipe()
		return CaptureSecretResponse{}, "oauth_exchange_failed", err
	}
	if p.expectSubject != "" && claims.Subject != p.expectSubject {
		tok.wipe()
		return CaptureSecretResponse{}, "chatgpt_identity_mismatch", errors.New("identity mismatch")
	}

	cred := chatGPTCredential{
		Issuer:       a.chatGPTIssuer(),
		Subject:      claims.Subject,
		Email:        claims.Email,
		ClientID:     clientID,
		HostID:       p.hostID,
		IDToken:      tok.IDToken,
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		ExpiresAtMs:  a.clock().Add(time.Duration(tok.ExpiresIn) * time.Second).UnixMilli(),
		Scopes:       tok.scopes(),
	}
	raw, err := json.Marshal(cred)
	tok.wipe()
	if err != nil {
		return CaptureSecretResponse{}, "oauth_exchange_failed", err
	}
	id, err := newOpaqueID("sec_")
	if err != nil {
		secrets.Wipe(raw)
		return CaptureSecretResponse{}, "oauth_exchange_failed", err
	}
	exp := a.clock().Add(draftTTL)
	a.draftMu.Lock()
	a.purgeExpiredDraftsLocked(a.clock())
	a.secretDrafts[id] = &capturedSecretDraft{id: id, kind: secretKindModelAPIKey, secret: secrets.Take(raw), expiresAt: exp}
	a.draftMu.Unlock()
	return CaptureSecretResponse{
		Confirmed:     true,
		SecretDraftID: id,
		Kind:          string(secretKindModelAPIKey),
		HasSecret:     true,
		ExpiresAtMs:   exp.UnixMilli(),
	}, "", nil
}

type chatGPTTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
}

func (t *chatGPTTokenResponse) scopes() []string { return strings.Fields(t.Scope) }

func (t *chatGPTTokenResponse) wipe() {
	t.AccessToken, t.RefreshToken, t.IDToken = "", "", ""
}

// chatGPTEndpoint is a capability-bound egress handle to the issuer (DA-12), routed
// through Tor when the person configured it.
func (a *API) chatGPTEndpoint(ctx context.Context) (*egress.ModelEndpoint, error) {
	issuer := a.chatGPTIssuer()
	tor, err := a.torForOAuth(ctx, issuer)
	if err != nil {
		return nil, err
	}
	return egress.NewModelEndpoint(egress.ModelEndpointConfig{
		BaseURL:          issuer,
		DestinationLabel: issuer,
		AllowedRoutes: []egress.Route{
			{Method: http.MethodPost, Path: chatGPTTokenPath},
			{Method: http.MethodGet, Path: chatGPTJWKSPath},
		},
		// The token endpoint takes form-encoded bodies. Extra headers are applied
		// last, so this replaces egress's default JSON content type.
		ExtraHeaders: map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
		Journal:      a.journal,
		TorSOCKS:     tor,
	})
}

func (a *API) chatGPTTokenRequest(ctx context.Context, form url.Values) (*chatGPTTokenResponse, error) {
	ep, err := a.chatGPTEndpoint(ctx)
	if err != nil {
		return nil, err
	}
	defer ep.Close()
	reqCtx, cancel := context.WithTimeout(ctx, probeRequestTimeout)
	defer cancel()
	body := []byte(form.Encode())
	defer secrets.Wipe(body)
	resp, err := ep.Do(reqCtx, http.MethodPost, chatGPTTokenPath, body, "application/json")
	if err != nil {
		return nil, err
	}
	defer secrets.Wipe(resp.Body)
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(resp.Body, &e)
		if e.Error == "invalid_grant" {
			return nil, errChatGPTReauth
		}
		return nil, fmt.Errorf("token endpoint returned HTTP %d", resp.StatusCode)
	}
	var tok chatGPTTokenResponse
	if err := json.Unmarshal(resp.Body, &tok); err != nil {
		return nil, err
	}
	if tok.AccessToken == "" || tok.ExpiresIn <= 0 {
		return nil, errors.New("token endpoint returned no access token")
	}
	return &tok, nil
}

var errChatGPTReauth = errors.New("chatgpt: sign in again")

type chatGPTIDClaims struct {
	Issuer   string          `json:"iss"`
	Subject  string          `json:"sub"`
	Audience json.RawMessage `json:"aud"`
	Expiry   int64           `json:"exp"`
	Nonce    string          `json:"nonce"`
	Email    string          `json:"email"`
}

// verifyChatGPTIDToken checks the ID token's RS256 signature against the issuer's
// published keys, then issuer, audience, expiry and nonce.
func (a *API) verifyChatGPTIDToken(ctx context.Context, idToken, clientID, nonce string) (*chatGPTIDClaims, error) {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return nil, errors.New("id token is not a JWT")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodeJWTPart(parts[0], &header); err != nil || header.Alg != "RS256" {
		return nil, errors.New("id token must use RS256")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("id token signature is not base64url")
	}
	key, err := a.chatGPTSigningKey(ctx, header.Kid)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig); err != nil {
		return nil, errors.New("id token signature is invalid")
	}
	var c chatGPTIDClaims
	if err := decodeJWTPart(parts[1], &c); err != nil {
		return nil, errors.New("id token claims are not JSON")
	}
	if c.Issuer != a.chatGPTIssuer() {
		return nil, errors.New("id token issuer mismatch")
	}
	if !audienceContains(c.Audience, clientID) {
		return nil, errors.New("id token audience mismatch")
	}
	if c.Expiry <= a.clock().Unix() {
		return nil, errors.New("id token expired")
	}
	if c.Nonce == "" || c.Nonce != nonce {
		return nil, errors.New("id token nonce mismatch")
	}
	if c.Subject == "" {
		return nil, errors.New("id token has no subject")
	}
	return &c, nil
}

func (a *API) chatGPTSigningKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	ep, err := a.chatGPTEndpoint(ctx)
	if err != nil {
		return nil, err
	}
	defer ep.Close()
	reqCtx, cancel := context.WithTimeout(ctx, probeRequestTimeout)
	defer cancel()
	resp, err := ep.Do(reqCtx, http.MethodGet, chatGPTJWKSPath, nil, "application/json")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("jwks returned HTTP %d", resp.StatusCode)
	}
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(resp.Body, &set); err != nil {
		return nil, err
	}
	for _, k := range set.Keys {
		if k.Kty != "RSA" || (kid != "" && k.Kid != kid) {
			continue
		}
		n, errN := base64.RawURLEncoding.DecodeString(k.N)
		e, errE := base64.RawURLEncoding.DecodeString(k.E)
		if errN != nil || errE != nil || len(e) == 0 || len(e) > 4 {
			continue
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		if pub.N.BitLen() < 2048 {
			continue
		}
		return pub, nil
	}
	return nil, errors.New("no matching signing key")
}

func decodeJWTPart(part string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func audienceContains(raw json.RawMessage, want string) bool {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return one == want
	}
	var many []string
	if json.Unmarshal(raw, &many) == nil {
		return slices.Contains(many, want)
	}
	return false
}

// existingChatGPTCredentials reads the stored credentials of every ChatGPT connection.
func (a *API) existingChatGPTCredentials(ctx context.Context) (map[string]chatGPTCredential, error) {
	conns, err := a.store.ListModelConnections(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]chatGPTCredential)
	for _, mc := range conns {
		if !openai.IsChatGPTPlan(mc.Preset) || mc.SecretRef == "" {
			continue
		}
		_, raw, err := a.resolveConnectionSecrets(ctx, mc)
		if err != nil {
			return nil, err
		}
		var cred chatGPTCredential
		jErr := json.Unmarshal(raw, &cred)
		secrets.Wipe(raw)
		if jErr == nil {
			out[mc.ID] = cred
		}
	}
	return out, nil
}

// chatGPTDraftBearer returns the access token inside a freshly signed-in credential, for
// probing and testing a draft before activation.
func chatGPTDraftBearer(raw []byte) ([]byte, error) {
	var cred chatGPTCredential
	if err := json.Unmarshal(raw, &cred); err != nil || cred.AccessToken == "" {
		return nil, NewError("invalid_params", "ChatGPT connections need Sign in with ChatGPT, not an API key")
	}
	return []byte(cred.AccessToken), nil
}

// chatGPTConnectionBearer returns a valid access token for a saved connection. When the
// token is about to expire it refreshes it, and saves the rotated refresh token to the
// Keychain before returning, since each refresh replaces the refresh token.
func (a *API) chatGPTConnectionBearer(ctx context.Context, mc store.ModelConnection, baseURL string, raw []byte) ([]byte, error) {
	var cred chatGPTCredential
	if err := json.Unmarshal(raw, &cred); err != nil || cred.AccessToken == "" {
		return nil, NewError("chatgpt_reauth_required", "This ChatGPT connection needs Sign in with ChatGPT again.")
	}
	if time.UnixMilli(cred.ExpiresAtMs).Sub(a.clock()) > chatGPTRefreshMargin {
		return []byte(cred.AccessToken), nil
	}

	// One refresh at a time: a second concurrent refresh would present a refresh token
	// the first one already replaced. Everything below runs under the lock and never calls
	// back into this function, which would lock it again and hang every later turn
	// (VHA-026).
	a.chatgptRefreshMu.Lock()
	defer a.chatgptRefreshMu.Unlock()
	current, err := a.store.GetModelConnection(ctx, mc.ID)
	if err != nil {
		return nil, err
	}
	if current.SecretRef != mc.SecretRef {
		// Another turn refreshed while this one waited; use its saved credential. After a
		// long sleep that credential may be about to expire too: then it is refreshed here.
		_, fresh, err := a.resolveConnectionSecrets(ctx, current)
		if err != nil {
			return nil, err
		}
		var reloaded chatGPTCredential
		jErr := json.Unmarshal(fresh, &reloaded)
		secrets.Wipe(fresh)
		if jErr != nil || reloaded.AccessToken == "" {
			return nil, NewError("chatgpt_reauth_required", "This ChatGPT connection needs Sign in with ChatGPT again.")
		}
		if time.UnixMilli(reloaded.ExpiresAtMs).Sub(a.clock()) > chatGPTRefreshMargin {
			return []byte(reloaded.AccessToken), nil
		}
		cred = reloaded
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", cred.ClientID)
	form.Set("refresh_token", cred.RefreshToken)
	tok, err := a.chatGPTTokenRequest(ctx, form)
	if err != nil {
		if errors.Is(err, errChatGPTReauth) {
			return nil, NewError("chatgpt_reauth_required", "This ChatGPT sign-in expired. Add ChatGPT again in Settings, Models, then start a new chat.")
		}
		return nil, NewError("model_unreachable", "Could not refresh the ChatGPT sign-in. Check your connection and try again.")
	}
	defer tok.wipe()
	if tok.RefreshToken == "" {
		return nil, NewError("chatgpt_reauth_required", "ChatGPT did not return a new refresh token. Sign in with ChatGPT again.")
	}
	cred.AccessToken = tok.AccessToken
	cred.RefreshToken = tok.RefreshToken
	if tok.IDToken != "" {
		cred.IDToken = tok.IDToken
	}
	if s := tok.scopes(); len(s) > 0 {
		cred.Scopes = s
	}
	cred.ExpiresAtMs = a.clock().Add(time.Duration(tok.ExpiresIn) * time.Second).UnixMilli()
	if !slices.Contains(cred.Scopes, chatGPTPlanScope) {
		return nil, NewError("chatgpt_reauth_required", chatGPTErrorMessage("chatgpt_plan_scope_missing"))
	}

	credJSON, err := json.Marshal(cred)
	if err != nil {
		return nil, err
	}
	blob, err := json.Marshal(modelSecretBlob{BaseURL: baseURL, APIKey: string(credJSON)})
	secrets.Wipe(credJSON)
	if err != nil {
		return nil, err
	}
	newSecret := secrets.Take(blob)
	defer newSecret.Zero()
	_, err = a.coordinator.CommitWithSecret(ctx, newSecret,
		func(secretRef string) error {
			updated := current
			updated.SecretRef = secretRef
			updated.UpdatedAtMs = a.clock().UnixMilli()
			return a.store.UpsertModelConnection(ctx, updated, false)
		},
		func() (map[string]struct{}, error) { return a.store.ReferencedSecretRefs(ctx) },
	)
	if err != nil {
		a.updateKeychainStatus(err)
		return nil, mapKeychainAPIError(err)
	}
	return []byte(cred.AccessToken), nil
}

func randomB64(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func randomUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
