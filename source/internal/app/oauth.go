package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
	"accesslayer/internal/walletbridge"
)

const (
	openRouterDefaultAuthBase = "https://openrouter.ai"
	openRouterOAuthKeysPath   = "/api/v1/auth/keys"
)

type pendingOpenRouterOAuth struct {
	state        string
	codeVerifier string
	expiresAt    time.Time
	// completing is set once the browser callback arrives. The entry stays until the
	// code exchange finishes, so polls keep seeing the flow as in progress.
	completing bool
}

// openRouterOAuthResult is the outcome of one callback, kept until the WebView polls it,
// the user cancels, or it expires. A failed exchange keeps errCode so the poll can report
// the real cause instead of "expired".
type openRouterOAuthResult struct {
	res       CaptureSecretResponse
	errCode   string
	errMsg    string
	expiresAt time.Time
}

// StartOpenRouterOAuthRequest is the empty request payload for StartOpenRouterOAuth.
type StartOpenRouterOAuthRequest struct{}

// StartOpenRouterOAuthResponse reports the started OpenRouter PKCE browser flow.
type StartOpenRouterOAuthResponse struct {
	Started     bool   `json:"started"`
	State       string `json:"state"`
	ExpiresAtMs int64  `json:"expiresAtMs"`
}

// PollOpenRouterOAuthRequest polls completion of an active OpenRouter PKCE flow.
type PollOpenRouterOAuthRequest struct {
	State string `json:"state"`
}

// CancelOpenRouterOAuthRequest cancels an active OpenRouter PKCE flow.
type CancelOpenRouterOAuthRequest struct {
	State string `json:"state"`
}

// CancelOpenRouterOAuthResponse reports whether a flow was found and canceled.
type CancelOpenRouterOAuthResponse struct {
	Canceled bool `json:"canceled"`
}

func (a *API) openRouterBaseURL() string {
	if strings.TrimSpace(a.openRouterAuthBaseURL) != "" {
		return strings.TrimRight(a.openRouterAuthBaseURL, "/")
	}
	return openRouterDefaultAuthBase
}

// purgeExpiredOAuthLocked drops expired pending flows and unpolled results.
// The caller holds a.oauthMu.
func (a *API) purgeExpiredOAuthLocked(now time.Time) {
	for k, p := range a.oauthPending {
		if !p.completing && !now.Before(p.expiresAt) {
			delete(a.oauthPending, k)
		}
	}
	for k, r := range a.oauthResults {
		if !now.Before(r.expiresAt) {
			delete(a.oauthResults, k)
		}
	}
}

// StartOpenRouterOAuth generates a PKCE verifier/challenge and launches the OpenRouter
// authorization URL in the system browser, targeting the loopback callback on 127.0.0.1:42871.
func (a *API) StartOpenRouterOAuth(ctx context.Context, _ StartOpenRouterOAuthRequest) (StartOpenRouterOAuthResponse, error) {
	if err := a.requireStore(); err != nil {
		return StartOpenRouterOAuthResponse{}, err
	}
	if a.browser == nil {
		return StartOpenRouterOAuthResponse{}, NewError("browser_unavailable", "system browser launcher is unavailable")
	}

	var verifierRaw [32]byte
	if _, err := rand.Read(verifierRaw[:]); err != nil {
		return StartOpenRouterOAuthResponse{}, NewError("internal_error", "failed to generate PKCE verifier")
	}
	codeVerifier := base64.RawURLEncoding.EncodeToString(verifierRaw[:])
	sum := sha256.Sum256([]byte(codeVerifier))
	codeChallenge := base64.RawURLEncoding.EncodeToString(sum[:])

	var stateRaw [16]byte
	if _, err := rand.Read(stateRaw[:]); err != nil {
		return StartOpenRouterOAuthResponse{}, NewError("internal_error", "failed to generate OAuth state")
	}
	state := hex.EncodeToString(stateRaw[:])

	now := a.clock()
	exp := now.Add(draftTTL)

	a.oauthMu.Lock()
	if a.oauthPending == nil {
		a.oauthPending = make(map[string]*pendingOpenRouterOAuth)
	}
	if a.oauthResults == nil {
		a.oauthResults = make(map[string]openRouterOAuthResult)
	}
	a.purgeExpiredOAuthLocked(now)
	a.oauthPending[state] = &pendingOpenRouterOAuth{
		state:        state,
		codeVerifier: codeVerifier,
		expiresAt:    exp,
	}
	a.oauthMu.Unlock()

	// The state travels in the callback path, not its query, so OpenRouter can add
	// ?code=... to the callback URL without changing how the state is read.
	callbackURL := walletbridge.ExpectedOrigin + walletbridge.OpenRouterOAuthPathPrefix + state
	authURL := a.openRouterBaseURL() + "/auth?callback_url=" + url.QueryEscape(callbackURL) +
		"&code_challenge=" + url.QueryEscape(codeChallenge) +
		"&code_challenge_method=S256"

	if err := a.browser.OpenExternalURL(ctx, authURL); err != nil {
		a.oauthMu.Lock()
		delete(a.oauthPending, state)
		a.oauthMu.Unlock()
		return StartOpenRouterOAuthResponse{}, NewError("browser_launch_failed", "failed to open OpenRouter sign-in in browser")
	}

	return StartOpenRouterOAuthResponse{
		Started:     true,
		State:       state,
		ExpiresAtMs: exp.UnixMilli(),
	}, nil
}

// PollOpenRouterOAuth returns the CaptureSecretResponse once the OpenRouter PKCE callback
// has exchanged the authorization code for an API key inside Go (never exposing the key to WebView).
func (a *API) PollOpenRouterOAuth(_ context.Context, req PollOpenRouterOAuthRequest) (CaptureSecretResponse, error) {
	state := strings.TrimSpace(req.State)
	if state == "" {
		return CaptureSecretResponse{}, NewError("invalid_params", "missing OAuth state")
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
	if pending, ok := a.oauthPending[state]; ok && (pending.completing || now.Before(pending.expiresAt)) {
		return CaptureSecretResponse{Confirmed: false, Kind: string(secretKindModelAPIKey), HasSecret: false}, nil
	}
	delete(a.oauthPending, state)
	return CaptureSecretResponse{}, NewError("oauth_expired", "OpenRouter sign-in expired or was not found")
}

// CancelOpenRouterOAuth forgets an active flow. A callback that arrives later is rejected,
// and a key draft that already arrived but was never polled is wiped.
func (a *API) CancelOpenRouterOAuth(_ context.Context, req CancelOpenRouterOAuthRequest) (CancelOpenRouterOAuthResponse, error) {
	state := strings.TrimSpace(req.State)
	if state == "" {
		return CancelOpenRouterOAuthResponse{}, NewError("invalid_params", "missing OAuth state")
	}
	a.oauthMu.Lock()
	_, pending := a.oauthPending[state]
	r, done := a.oauthResults[state]
	delete(a.oauthPending, state)
	delete(a.oauthResults, state)
	a.oauthMu.Unlock()

	if done && r.res.SecretDraftID != "" {
		a.discardSecretDraft(r.res.SecretDraftID)
	}
	return CancelOpenRouterOAuthResponse{Canceled: pending || done}, nil
}

func (a *API) discardSecretDraft(id string) {
	a.draftMu.Lock()
	defer a.draftMu.Unlock()
	if sd, ok := a.secretDrafts[id]; ok {
		if sd.secret != nil {
			sd.secret.Zero()
		}
		delete(a.secretDrafts, id)
	}
}

// NewOpenRouterOAuthHandler returns the loopback callback handler wired into walletbridge.Config.
// It is a package function so *API's exported methods stay aligned with api_methods.golden (DA-03).
func NewOpenRouterOAuthHandler(api *API) func(ctx context.Context, state, code string) error {
	return func(ctx context.Context, state, code string) error {
		if api == nil {
			return errors.New("app is not initialized")
		}
		return api.handleOpenRouterOAuthCallback(ctx, state, code)
	}
}

func (a *API) handleOpenRouterOAuthCallback(ctx context.Context, state, code string) error {
	now := a.clock()
	a.oauthMu.Lock()
	pending, ok := a.oauthPending[state]
	switch {
	case !ok || pending.completing:
		// Unknown state, or a repeated callback for a flow already being completed.
		ok = false
	case !now.Before(pending.expiresAt):
		delete(a.oauthPending, state)
		ok = false
	default:
		// Keep the entry while the code is exchanged: PollOpenRouterOAuth must keep
		// reporting "in progress", not oauth_expired, until the result is recorded.
		pending.completing = true
	}
	a.oauthMu.Unlock()
	if !ok {
		return errors.New("invalid or expired OAuth state")
	}

	// From here the state is consumed. Record any failure so the WebView poll reports
	// the real cause instead of oauth_expired.
	res, err := a.exchangeOpenRouterCode(ctx, pending.codeVerifier, code)
	result := openRouterOAuthResult{res: res, expiresAt: a.clock().Add(draftTTL)}
	if err != nil {
		result.errCode = "oauth_exchange_failed"
		result.errMsg = "OpenRouter sign-in could not be completed. Try again, or enter an API key."
	}
	if !a.finishOAuthLocked(func() bool {
		cur, still := a.oauthPending[state]
		delete(a.oauthPending, state)
		return still && cur == pending
	}, state, result) {
		return errors.New("OAuth flow was canceled")
	}
	return err
}

// finishOAuthLocked records a finished browser sign-in for its poll. stillWanted runs
// under oauthMu, removes the pending entry and reports whether it was still there. When
// the person canceled during the exchange, the result is dropped and its draft wiped.
func (a *API) finishOAuthLocked(stillWanted func() bool, state string, result openRouterOAuthResult) bool {
	a.oauthMu.Lock()
	wanted := stillWanted()
	if wanted {
		if a.oauthResults == nil {
			a.oauthResults = make(map[string]openRouterOAuthResult)
		}
		a.oauthResults[state] = result
	}
	a.oauthMu.Unlock()
	if !wanted && result.res.SecretDraftID != "" {
		a.discardSecretDraft(result.res.SecretDraftID)
	}
	return wanted
}

func (a *API) exchangeOpenRouterCode(ctx context.Context, codeVerifier, code string) (CaptureSecretResponse, error) {
	if err := a.requireStore(); err != nil {
		return CaptureSecretResponse{}, err
	}
	tor, err := a.torForOAuth(ctx, a.openRouterBaseURL())
	if err != nil {
		return CaptureSecretResponse{}, err
	}

	ep, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{
		BaseURL:          a.openRouterBaseURL(),
		DestinationLabel: a.openRouterBaseURL(),
		AllowedRoutes: []egress.Route{
			{Method: http.MethodPost, Path: openRouterOAuthKeysPath},
		},
		Journal:  a.journal,
		TorSOCKS: tor,
	})
	if err != nil {
		return CaptureSecretResponse{}, err
	}
	defer ep.Close()

	body, err := json.Marshal(struct {
		Code                string `json:"code"`
		CodeVerifier        string `json:"code_verifier"`
		CodeChallengeMethod string `json:"code_challenge_method"`
	}{
		Code:                code,
		CodeVerifier:        codeVerifier,
		CodeChallengeMethod: "S256",
	})
	if err != nil {
		return CaptureSecretResponse{}, err
	}

	exCtx, cancel := context.WithTimeout(ctx, probeRequestTimeout)
	defer cancel()
	resp, err := ep.Do(exCtx, http.MethodPost, openRouterOAuthKeysPath, body, "application/json")
	if err != nil {
		return CaptureSecretResponse{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return CaptureSecretResponse{}, errors.New("openrouter rejected OAuth code exchange")
	}

	var parsed struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		return CaptureSecretResponse{}, err
	}
	trimmed := strings.TrimSpace(parsed.Key)
	if trimmed == "" {
		return CaptureSecretResponse{}, errors.New("openrouter returned empty API key")
	}
	rawKey := []byte(trimmed)
	for _, b := range rawKey {
		if b < 0x20 || b == 0x7f {
			secrets.Wipe(rawKey)
			return CaptureSecretResponse{}, errors.New("openrouter returned invalid key bytes")
		}
	}

	id, err := newOpaqueID("sec_")
	if err != nil {
		secrets.Wipe(rawKey)
		return CaptureSecretResponse{}, err
	}
	exp := a.clock().Add(draftTTL)
	sec := secrets.Take(rawKey)

	a.draftMu.Lock()
	a.purgeExpiredDraftsLocked(a.clock())
	a.secretDrafts[id] = &capturedSecretDraft{
		id:        id,
		kind:      secretKindModelAPIKey,
		secret:    sec,
		expiresAt: exp,
	}
	a.draftMu.Unlock()

	return CaptureSecretResponse{
		Confirmed:     true,
		SecretDraftID: id,
		Kind:          string(secretKindModelAPIKey),
		HasSecret:     true,
		ExpiresAtMs:   exp.UnixMilli(),
	}, nil
}

// torForOAuth is the Tor address for a sign-in token exchange with baseURL, taken
// through the same route as every other egress site (tor_route.go).
func (a *API) torForOAuth(ctx context.Context, baseURL string) (string, error) {
	dest, err := egress.ValidateModelBaseURL(baseURL)
	if err != nil {
		return "", mapEgressAPIError(err)
	}
	return a.torFor(ctx, a.snapshotAtUse(ctx), dest.Class)
}
