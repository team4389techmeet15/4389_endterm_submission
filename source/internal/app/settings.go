package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/model"
	"accesslayer/internal/model/openai"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
)

const (
	probeRequestTimeout = 30 * time.Second
	testRequestTimeout  = 45 * time.Second
	rpcRequestTimeout   = 30 * time.Second
)

type modelSecretBlob struct {
	BaseURL string `json:"baseUrl"`
	APIKey  string `json:"apiKey,omitempty"`
}

func (a *API) requireStore() error {
	if a.store == nil {
		msg := a.storageUnavailable
		if msg == "" {
			msg = "Local storage is not initialized."
		}
		return NewError("storage_unavailable", msg)
	}
	return nil
}

func (a *API) requirePrompter() error {
	if a.prompter == nil {
		return NewError("unavailable", "native confirmation prompter is unavailable")
	}
	return nil
}

func (a *API) updateKeychainStatus(err error) {
	a.kcMu.Lock()
	defer a.kcMu.Unlock()
	switch {
	case err == nil:
		a.kcStatus = KeychainOK
		a.kcMessage = ""
	case errors.Is(err, secrets.ErrLocked):
		a.kcStatus = KeychainLocked
		a.kcMessage = "macOS Keychain is locked. Unlock your Keychain and retry."
	case errors.Is(err, secrets.ErrUserDenied):
		a.kcStatus = KeychainDenied
		a.kcMessage = "Keychain access was declined. Click Retry Keychain Unlock to allow access."
	case errors.Is(err, secrets.ErrUnavailable):
		a.kcStatus = KeychainUnavailable
		a.kcMessage = "macOS Keychain is unavailable."
	}
}

func (a *API) getKeychainStatus() (KeychainStatus, string) {
	a.kcMu.RLock()
	defer a.kcMu.RUnlock()
	if a.kcStatus == "" {
		if a.secrets == nil {
			return KeychainUnavailable, "Keychain backend is not configured."
		}
		return KeychainOK, ""
	}
	return a.kcStatus, a.kcMessage
}

func mapKeychainAPIError(err error) *APIError {
	switch {
	case errors.Is(err, secrets.ErrLocked):
		return NewError("keychain_locked", "macOS Keychain is locked; unlock it and retry")
	case errors.Is(err, secrets.ErrUserDenied):
		return NewError("keychain_denied", "Keychain access was declined")
	case errors.Is(err, secrets.ErrNotFound):
		return NewError("credential_missing", "stored credential was not found in Keychain")
	default:
		return NewError("keychain_unavailable", "OS Keychain operation failed")
	}
}

func sanitizeSingleLineText(raw string, maxBytes int) string {
	s := strings.TrimSpace(raw)
	if s == "" || !utf8.ValidString(s) {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if len(cleaned) <= maxBytes {
		return cleaned
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(cleaned[cut]) {
		cut--
	}
	return cleaned[:cut]
}

// GetSettings returns safe application settings, profiles, presets, and Keychain state.
func (a *API) GetSettings(ctx context.Context, _ GetSettingsRequest) (SettingsView, error) {
	if err := a.requireStore(); err != nil {
		return SettingsView{}, err
	}
	st, err := a.store.GetSettings(ctx)
	if err != nil {
		return SettingsView{}, err
	}
	models, err := a.store.ListModelConnections(ctx)
	if err != nil {
		return SettingsView{}, err
	}
	rpcs, err := a.store.ListRPCProfiles(ctx)
	if err != nil {
		return SettingsView{}, err
	}

	modelViews := make([]ModelConnectionView, 0, len(models))
	for _, mc := range models {
		modelViews = append(modelViews, toModelConnectionView(mc, st.DefaultModelID))
	}
	rpcViews := make([]RPCProfileView, 0, len(rpcs))
	for _, rp := range rpcs {
		rpcViews = append(rpcViews, toRPCProfileView(rp, st.ActiveRPCID))
	}

	kcStatus, kcMsg := a.getKeychainStatus()
	return SettingsView{
		SettingsVersion:       st.SettingsVersion,
		DefaultModelID:        st.DefaultModelID,
		ActiveRPCID:           st.ActiveRPCID,
		WalletBrowserBundleID: st.WalletBrowserBundleID,
		KeychainStatus:        kcStatus,
		KeychainMessage:       kcMsg,
		Models:                modelViews,
		RPCs:                  rpcViews,
		Presets:               openai.Presets(),
		InputGuardInstalled:   a.inputGuard != nil,
		ChainReaderInstalled:  a.chainReader != nil,
	}, nil
}

func toModelConnectionView(mc store.ModelConnection, defaultID string) ModelConnectionView {
	return ModelConnectionView{
		ID:             mc.ID,
		Label:          mc.Label,
		Adapter:        mc.Adapter,
		Preset:         mc.Preset,
		SafeOrigin:     mc.SafeOrigin,
		ModelID:        mc.ModelID,
		AuthKind:       string(mc.AuthKind),
		HasCredential:  mc.SecretRef != "",
		URLInKeychain:  mc.URLInKeychain,
		StreamEnabled:  mc.StreamEnabled,
		ForwardsRemote: mc.ForwardsRemote,
		IsHosted:       modelIsRemote(mc.ForwardsRemote, mc.SafeOrigin),
		IsDefault:      mc.ID != "" && mc.ID == defaultID,
		CreatedAtMs:    mc.CreatedAtMs,
		UpdatedAtMs:    mc.UpdatedAtMs,
	}
}

func toRPCProfileView(rp store.RPCProfile, activeID string) RPCProfileView {
	return RPCProfileView{
		ID:          rp.ID,
		Label:       rp.Label,
		ChainID:     uint64(rp.ChainID),
		ChainName:   rp.ChainID.Name(),
		SafeOrigin:  rp.SafeOrigin,
		IsActive:    rp.ID != "" && rp.ID == activeID,
		CreatedAtMs: rp.CreatedAtMs,
		UpdatedAtMs: rp.UpdatedAtMs,
	}
}

func isHostedOrigin(safeOrigin string) bool {
	s := strings.TrimSpace(safeOrigin)
	if s == "" {
		return false
	}
	if openai.RelaysToHostedProvider(s) {
		return true
	}
	for _, prefix := range []string{"http://127.0.0.1", "http://[::1]"} {
		if strings.HasPrefix(s, prefix) {
			rest := s[len(prefix):]
			if rest == "" || rest[0] == ':' || rest[0] == '/' || rest[0] == ' ' {
				return false
			}
		}
	}
	return true
}

// ListBrowsers returns installed HTTP/HTTPS browsers enumerated natively via NSWorkspace.
func (a *API) ListBrowsers(ctx context.Context, _ ListBrowsersRequest) (ListBrowsersResponse, error) {
	if a.browser == nil {
		return ListBrowsersResponse{Browsers: []BrowserInfo{}}, nil
	}
	browsers, err := a.browser.ListBrowsers(ctx)
	if err != nil {
		return ListBrowsersResponse{}, NewError("browser_unavailable", "failed to enumerate installed browsers")
	}
	if browsers == nil {
		browsers = []BrowserInfo{}
	}
	return ListBrowsersResponse{Browsers: browsers}, nil
}

// SetWalletBrowser validates bundleId against installed browsers and saves the preference.
func (a *API) SetWalletBrowser(ctx context.Context, req SetWalletBrowserRequest) (SetWalletBrowserResponse, error) {
	if err := a.requireStore(); err != nil {
		return SetWalletBrowserResponse{}, err
	}
	bundleID := strings.TrimSpace(req.BundleID)
	if bundleID != "" {
		if a.browser == nil {
			return SetWalletBrowserResponse{}, NewError("browser_unavailable", "browser launcher is unavailable")
		}
		installed, err := a.browser.ListBrowsers(ctx)
		if err != nil {
			return SetWalletBrowserResponse{}, NewError("browser_unavailable", "failed to verify installed browsers")
		}
		found := false
		for _, b := range installed {
			if b.BundleID == bundleID {
				found = true
				break
			}
		}
		if !found {
			return SetWalletBrowserResponse{}, NewError("invalid_params", "selected browser is not installed")
		}
	}
	if err := a.store.SetWalletBrowser(ctx, bundleID, a.clock().UnixMilli()); err != nil {
		return SetWalletBrowserResponse{}, err
	}
	return SetWalletBrowserResponse{WalletBrowserBundleID: bundleID}, nil
}

// CaptureSecret prompts the user via native NSSecureTextField and stores the secret
// strictly in expiring Go memory under an opaque secretDraftId (DA-06).
func (a *API) CaptureSecret(ctx context.Context, req CaptureSecretRequest) (CaptureSecretResponse, error) {
	if err := a.requirePrompter(); err != nil {
		return CaptureSecretResponse{}, err
	}
	kind := secretDraftKind(strings.TrimSpace(req.Kind))
	var prompt SecretPromptRequest
	switch kind {
	case secretKindModelAPIKey:
		prompt = SecretPromptRequest{
			Title:        "Enter your API key",
			Message:      "The Access Layer window never sees the key. It is held in memory for the test and stored in the macOS Keychain when you activate the connection.",
			Placeholder:  "sk-...",
			ConfirmLabel: "Use Key",
			CancelLabel:  "Cancel",
		}
	case secretKindModelBaseURL:
		prompt = SecretPromptRequest{
			Title:        "Enter the endpoint URL",
			Message:      "Use this when the URL itself contains a key. Access Layer shows only its origin, and stores the full URL in the macOS Keychain when you activate the connection.",
			Placeholder:  "https://provider.example/v1",
			ConfirmLabel: "Use URL",
			CancelLabel:  "Cancel",
		}
	case secretKindForkSource:
		prompt = SecretPromptRequest{
			Title:        "Enter archive RPC URL",
			Message:      "Use an Ethereum mainnet archive endpoint. Access Layer stores the full URL in the macOS Keychain and shows only its origin.",
			Placeholder:  "https://provider.example/archive",
			ConfirmLabel: "Use URL",
			CancelLabel:  "Cancel",
		}
	case secretKindRPCURL:
		prompt = SecretPromptRequest{
			Title:        "Enter your RPC URL",
			Message:      "A Sepolia endpoint or a local Anvil node. RPC URLs often contain an API key, so Access Layer shows only the origin and stores the full URL in the macOS Keychain when you activate it.",
			Placeholder:  "https://... or http://127.0.0.1:8545",
			ConfirmLabel: "Use URL",
			CancelLabel:  "Cancel",
		}
	default:
		return CaptureSecretResponse{}, NewError("invalid_params", "unsupported secret capture kind")
	}

	raw, confirmed, err := a.prompter.ReadSecret(ctx, prompt)
	if err != nil {
		secrets.Wipe(raw)
		return CaptureSecretResponse{}, NewError("prompt_failed", "native secret capture failed")
	}
	if !confirmed {
		secrets.Wipe(raw)
		return CaptureSecretResponse{Confirmed: false, Kind: string(kind), HasSecret: false}, nil
	}

	trimmedView := bytes.TrimSpace(raw)
	trimmed := make([]byte, len(trimmedView))
	copy(trimmed, trimmedView)
	secrets.Wipe(raw)
	if len(trimmed) == 0 {
		secrets.Wipe(trimmed)
		return CaptureSecretResponse{}, NewError("invalid_params", "captured secret cannot be empty")
	}
	for _, b := range trimmed {
		if b < 0x20 || b == 0x7f {
			secrets.Wipe(trimmed)
			return CaptureSecretResponse{}, NewError("invalid_params", "captured secret contains invalid control characters")
		}
	}

	var safeOrigin, canonicalURL string
	var class egress.DestinationClass
	switch kind {
	case secretKindModelBaseURL:
		parsed, pErr := egress.ValidateModelBaseURL(string(trimmed))
		if pErr != nil {
			secrets.Wipe(trimmed)
			return CaptureSecretResponse{}, NewError("invalid_url", "invalid model base URL (use literal 127.0.0.1/[::1] HTTP or public HTTPS without userinfo/query/fragment)")
		}
		safeOrigin = parsed.SafeOrigin
		canonicalURL = parsed.CanonicalURL
		class = parsed.Class
	case secretKindRPCURL, secretKindForkSource:
		parsed, pErr := egress.ValidateRPCURL(string(trimmed))
		if pErr != nil {
			secrets.Wipe(trimmed)
			return CaptureSecretResponse{}, NewError("invalid_url", "invalid RPC URL (use literal 127.0.0.1/[::1] HTTP or public HTTPS without userinfo/fragment)")
		}
		// Refused here, before the address is held as a draft, so it is never tested or stored.
		if kind == secretKindForkSource && parsed.Class != egress.ClassPublicHTTPS {
			secrets.Wipe(trimmed)
			return CaptureSecretResponse{}, NewError("invalid_url", "The archive RPC URL must use public HTTPS.")
		}
		if kind == secretKindRPCURL && mainnetHost(parsed.SafeOrigin) {
			secrets.Wipe(trimmed)
			return CaptureSecretResponse{}, NewError("mainnet_refused", "This address is for Ethereum mainnet. Use a Sepolia address or a local test network.")
		}
		safeOrigin = parsed.SafeOrigin
		canonicalURL = parsed.CanonicalURL
		class = parsed.Class
	}

	id, err := newOpaqueID("sec_")
	if err != nil {
		secrets.Wipe(trimmed)
		return CaptureSecretResponse{}, err
	}
	now := a.clock()
	exp := now.Add(draftTTL)
	sec := secrets.Take(trimmed)

	a.draftMu.Lock()
	a.purgeExpiredDraftsLocked(now)
	a.secretDrafts[id] = &capturedSecretDraft{
		id:           id,
		kind:         kind,
		secret:       sec,
		safeOrigin:   safeOrigin,
		canonicalURL: canonicalURL,
		class:        class,
		expiresAt:    exp,
	}
	a.draftMu.Unlock()

	return CaptureSecretResponse{
		Confirmed:     true,
		SecretDraftID: id,
		Kind:          string(kind),
		HasSecret:     true,
		SafeOrigin:    safeOrigin,
		ExpiresAtMs:   exp.UnixMilli(),
	}, nil
}

type resolvedModelCandidate struct {
	connectionID        string
	preset              string
	label               string
	canonicalBaseURL    string
	safeOrigin          string
	class               egress.DestinationClass
	urlInKeychain       bool
	urlSecretDraftID    string
	modelID             string
	authKind            store.AuthKind
	apiKeySecretDraftID string
	apiKeyBytes         []byte
	streamEnabled       bool
	forwardsRemote      bool
}

func (c *resolvedModelCandidate) wipe() {
	secrets.Wipe(c.apiKeyBytes)
	c.apiKeyBytes = nil
}

// resolveModelCandidate validates a model draft strictly from candidate inputs with ZERO
// fallback to active/saved credentials (DA-06 rule 3).
func (a *API) resolveModelCandidate(req ModelDraftRequest, requireModelID bool) (*resolvedModelCandidate, error) {
	presetID := strings.ToLower(strings.TrimSpace(req.Preset))
	if presetID == "" {
		presetID = "custom"
	}
	preset, ok := openai.PresetByID(presetID)
	if !ok {
		return nil, NewError("invalid_params", "unknown model preset")
	}

	authKind := store.AuthKind(strings.TrimSpace(req.AuthKind))
	if authKind == "" {
		if preset.DefaultAuthRequired {
			authKind = store.AuthAPIKey
		} else {
			authKind = store.AuthNone
		}
	}
	if authKind != store.AuthNone && authKind != store.AuthAPIKey {
		return nil, NewError("invalid_params", "authKind must be 'none' or 'api_key'")
	}

	rawModelID := strings.TrimSpace(req.ModelID)
	if rawModelID != "" && !utf8.ValidString(rawModelID) {
		return nil, NewError("invalid_params", "modelId contains invalid UTF-8")
	}
	modelID := sanitizeSingleLineText(rawModelID, 160)
	if rawModelID != "" && modelID != rawModelID {
		return nil, NewError("invalid_params", "modelId contains disallowed control characters or exceeds 160 bytes")
	}
	if requireModelID && modelID == "" {
		return nil, NewError("invalid_params", "modelId is required")
	}
	if openai.LooksLikeFilesystemPath(modelID) {
		return nil, NewError("invalid_params", "Enter the model's name, not a file path. For llama-server, use the file name or the --alias value.")
	}

	now := a.clock()
	a.draftMu.Lock()
	a.purgeExpiredDraftsLocked(now)

	var canonicalBaseURL, safeOrigin string
	var class egress.DestinationClass
	urlInKeychain := false

	if req.URLSecretDraftID != "" {
		sd, ok := a.secretDrafts[req.URLSecretDraftID]
		if !ok || sd.kind != secretKindModelBaseURL {
			a.draftMu.Unlock()
			return nil, NewError("draft_expired", "captured model URL expired or missing; capture it again")
		}
		canonicalBaseURL = sd.canonicalURL
		safeOrigin = sd.safeOrigin
		class = sd.class
		urlInKeychain = true
	} else {
		rawBase := strings.TrimSpace(req.BaseURL)
		if rawBase == "" {
			rawBase = preset.DefaultBaseURL
		}
		parsed, err := egress.ValidateModelBaseURL(rawBase)
		if err != nil {
			a.draftMu.Unlock()
			return nil, NewError("invalid_url", "invalid model base URL")
		}
		canonicalBaseURL = parsed.CanonicalURL
		safeOrigin = parsed.SafeOrigin
		class = parsed.Class
	}

	var apiKeyBytes []byte
	if authKind == store.AuthAPIKey {
		// Never fall back to active credentials on probe/test/new capture (DA-06).
		if req.APIKeySecretDraftID == "" {
			a.draftMu.Unlock()
			return nil, NewError("credential_required", "API key must be captured via native secure entry")
		}
		sd, ok := a.secretDrafts[req.APIKeySecretDraftID]
		if !ok || sd.kind != secretKindModelAPIKey {
			a.draftMu.Unlock()
			return nil, NewError("draft_expired", "captured API key expired or missing; capture it again")
		}
		apiKeyBytes = sd.secret.Bytes()
		urlInKeychain = true
	}
	a.draftMu.Unlock()

	forwardsRemote := req.ForwardsRemote && class == egress.ClassLoopbackHTTP
	streamEnabled := !modelIsRemote(forwardsRemote, canonicalBaseURL) // DA-10: ON by default for local, OFF for remote.
	if req.StreamEnabled != nil {
		streamEnabled = *req.StreamEnabled
	}

	label := sanitizeSingleLineText(req.Label, 80)
	if label == "" {
		label = preset.DisplayName
	}

	return &resolvedModelCandidate{
		connectionID:        strings.TrimSpace(req.ConnectionID),
		preset:              preset.ID,
		label:               label,
		canonicalBaseURL:    canonicalBaseURL,
		safeOrigin:          safeOrigin,
		class:               class,
		urlInKeychain:       urlInKeychain,
		urlSecretDraftID:    req.URLSecretDraftID,
		modelID:             modelID,
		authKind:            authKind,
		apiKeySecretDraftID: req.APIKeySecretDraftID,
		apiKeyBytes:         apiKeyBytes,
		streamEnabled:       streamEnabled,
		forwardsRemote:      forwardsRemote,
	}, nil
}

// modelTestPrompt is the synthetic prompt TestModelDraft sends, named in its approval dialog.
const modelTestPrompt = "Reply with OK."

func (a *API) requiresModelTestApproval(ctx context.Context, cand *resolvedModelCandidate, setDefault bool) (bool, error) {
	if cand.authKind == store.AuthAPIKey ||
		cand.urlInKeychain ||
		modelIsRemote(cand.forwardsRemote, cand.canonicalBaseURL) ||
		cand.connectionID != "" ||
		setDefault {
		return true, nil
	}
	// Replacement probe/test when any model is already configured also requires approval (DA-06).
	existing, err := a.store.ListModelConnections(ctx)
	if err != nil {
		return true, err
	}
	return len(existing) > 0, nil
}

// bearer returns the credential sent to the provider. For a ChatGPT sign-in draft that
// is the access token inside the captured credential, not the whole credential.
func (c *resolvedModelCandidate) bearer() ([]byte, error) {
	if openai.IsChatGPTPlan(c.preset) {
		return chatGPTDraftBearer(c.apiKeyBytes)
	}
	return c.apiKeyBytes, nil
}

// hosted is modelIsRemote for a candidate: whether its messages can leave this computer.
func (c *resolvedModelCandidate) hosted() bool {
	return modelIsRemote(c.forwardsRemote, c.canonicalBaseURL)
}

func (c *resolvedModelCandidate) revision() string {
	rev := computeModelDraftRevision(
		c.connectionID, c.preset, c.canonicalBaseURL, c.modelID,
		string(c.authKind), c.apiKeySecretDraftID, c.urlSecretDraftID,
	)
	if c.forwardsRemote {
		// A forwarding endpoint must be activated as it was tested.
		rev = computeModelDraftRevision(rev, "forwards_remote", "", "", "", "", "")
	}
	return rev
}

// approveModelTraffic shows the DA-06 test approval when the candidate needs one.
// Declining returns "canceled" before any network traffic.
func (a *API) approveModelTraffic(ctx context.Context, cand *resolvedModelCandidate, setDefault bool, req ConfirmRequest) error {
	needsConfirm, err := a.requiresModelTestApproval(ctx, cand, setDefault)
	if err != nil {
		return err
	}
	if !needsConfirm {
		return nil
	}
	if err := a.requirePrompter(); err != nil {
		return err
	}
	confirmed, err := a.prompter.Confirm(ctx, req)
	if err != nil {
		return NewError("prompt_failed", "confirmation dialog failed")
	}
	if !confirmed {
		return NewError("canceled", "request canceled")
	}
	return nil
}

// ProbeModelDraft verifies reachability/authentication for a model draft and returns a
// Go-owned short-lived (draftId, revision) binding. Remote, credentialed, or replacement probes require native confirmation.
func (a *API) ProbeModelDraft(ctx context.Context, req ModelDraftRequest) (ProbeModelDraftResponse, error) {
	if err := a.requireStore(); err != nil {
		return ProbeModelDraftResponse{}, err
	}
	cand, err := a.resolveModelCandidate(req, false)
	if err != nil {
		return ProbeModelDraftResponse{}, err
	}
	defer cand.wipe()

	routes := openai.ResolveRoutes(cand.preset, cand.canonicalBaseURL)
	routeSummary := fmt.Sprintf("GET %s", routes.AuthProbePath)
	if routes.AuthProbePath != routes.ModelsPath {
		routeSummary = fmt.Sprintf("GET %s, GET %s", routes.AuthProbePath, routes.ModelsPath)
	}
	if err := a.approveModelTraffic(ctx, cand, req.SetDefault, ConfirmRequest{
		Title:        "Check this model server?",
		Message:      "Access Layer will ask the server which models it offers.",
		Detail:       fmt.Sprintf("Server: %s\nRequests: %s", cand.safeOrigin, routeSummary),
		ConfirmLabel: "Check",
		CancelLabel:  "Cancel",
	}); err != nil {
		return ProbeModelDraftResponse{}, err
	}

	bearer, err := cand.bearer()
	if err != nil {
		return ProbeModelDraftResponse{}, err
	}
	ep, err := a.buildModelEndpoint(ctx, cand.preset, cand.canonicalBaseURL, cand.safeOrigin, bearer, cand.forwardsRemote)
	if err != nil {
		return ProbeModelDraftResponse{}, mapEgressAPIError(err)
	}
	defer ep.Close()

	redactor := a.buildModelRedactor(bearer, cand.canonicalBaseURL, cand.urlInKeychain)
	probeCtx, cancel := context.WithTimeout(ctx, probeRequestTimeout)
	defer cancel()
	probeRes, err := a.modelAdapter.Probe(probeCtx, ep, cand.preset, cand.canonicalBaseURL, redactor)
	if err != nil {
		return ProbeModelDraftResponse{}, mapModelAPIError(err)
	}

	rev := cand.revision()
	draftID, exp, err := a.recordTestedDraft(a.modelDrafts, "mdraft_", req.DraftID, rev, false)
	if err != nil {
		return ProbeModelDraftResponse{}, err
	}
	// The listing states each model's context window; activation keeps the chosen model's
	// (conversation_context.go plans compaction with it).
	for id, n := range probeRes.ContextWindows {
		a.probedWindows.Store(cand.canonicalBaseURL+"\x00"+id, n)
	}
	return ProbeModelDraftResponse{
		DraftID:          draftID,
		Revision:         rev,
		SafeOrigin:       cand.safeOrigin,
		IsHosted:         modelIsRemote(cand.forwardsRemote, cand.canonicalBaseURL),
		OK:               probeRes.OK,
		AuthVerified:     probeRes.AuthVerified,
		SafeStatus:       probeRes.SafeStatus,
		DiscoveredModels: probeRes.DiscoveredModels,

		DiscoveredModelsTruncated: probeRes.ModelsTruncated,
		ExpiresAtMs:               exp.UnixMilli(),
	}, nil
}

// TestModelDraft runs a bounded synthetic completion check bound strictly to the exact candidate
// fields and candidate secretDraftId (zero fallback to active credentials).
func (a *API) TestModelDraft(ctx context.Context, req ModelDraftRequest) (TestModelDraftResponse, error) {
	if err := a.requireStore(); err != nil {
		return TestModelDraftResponse{}, err
	}
	cand, err := a.resolveModelCandidate(req, true)
	if err != nil {
		return TestModelDraftResponse{}, err
	}
	defer cand.wipe()

	routes := openai.ResolveRoutes(cand.preset, cand.canonicalBaseURL)
	if err := a.approveModelTraffic(ctx, cand, req.SetDefault, ConfirmRequest{
		Title:        "Send a test prompt?",
		Message:      "Access Layer will send \u201c" + modelTestPrompt + "\u201d to confirm the model answers.",
		Detail:       fmt.Sprintf("Server: %s\nModel: %s\nRequest: POST %s", cand.safeOrigin, cand.modelID, routes.ChatPath),
		ConfirmLabel: "Send Test",
		CancelLabel:  "Cancel",
	}); err != nil {
		return TestModelDraftResponse{}, err
	}

	bearer, err := cand.bearer()
	if err != nil {
		return TestModelDraftResponse{}, err
	}
	ep, err := a.buildModelEndpoint(ctx, cand.preset, cand.canonicalBaseURL, cand.safeOrigin, bearer, cand.forwardsRemote)
	if err != nil {
		return TestModelDraftResponse{}, mapEgressAPIError(err)
	}
	defer ep.Close()

	redactor := a.buildModelRedactor(bearer, cand.canonicalBaseURL, cand.urlInKeychain)
	// A local server answers one request at a time, so the test waits for running turns.
	release, err := a.engine.AcquireLocal(ctx, localModelKey(cand.canonicalBaseURL))
	if err != nil {
		return TestModelDraftResponse{}, NewError("canceled", "request was canceled")
	}
	defer release()
	testCtx, cancel := context.WithTimeout(ctx, testRequestTimeout)
	defer cancel()
	// The test prompt offers no tools, so the wire does not matter. The zero profile sends no
	// retry, so the one request the approval dialog names is the only one.
	out, err := a.modelAdapter.Step(testCtx, ep, cand.preset, cand.canonicalBaseURL, model.Profile{}, model.Request{
		ModelID:        cand.modelID,
		History:        []model.Message{{Role: model.RoleUser, Text: modelTestPrompt}},
		MaxOutputBytes: 4096,
	}, nil, redactor)
	if err != nil {
		return TestModelDraftResponse{}, mapModelAPIError(err)
	}
	if out.Stopped {
		return TestModelDraftResponse{}, NewError("canceled", "request was canceled")
	}

	rev := cand.revision()
	draftID, exp, err := a.recordTestedDraft(a.modelDrafts, "mdraft_", req.DraftID, rev, true)
	if err != nil {
		return TestModelDraftResponse{}, err
	}
	return TestModelDraftResponse{
		DraftID:     draftID,
		Revision:    rev,
		SafeOrigin:  cand.safeOrigin,
		ModelID:     cand.modelID,
		IsHosted:    modelIsRemote(cand.forwardsRemote, cand.canonicalBaseURL),
		OK:          true,
		SafeStatus:  "Model completion verified",
		ExpiresAtMs: exp.UnixMilli(),
	}, nil
}

// ActivateModel persists a verified model draft under flock + Keychain coordination after
// explicit native confirmation displaying canonical origin + model (DA-06, DA-08).
func (a *API) ActivateModel(ctx context.Context, req ModelDraftRequest) (ActivateModelResponse, error) {
	if err := a.requireStore(); err != nil {
		return ActivateModelResponse{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return ActivateModelResponse{}, err
	}
	draftID := strings.TrimSpace(req.DraftID)
	revision := strings.TrimSpace(req.Revision)
	if draftID == "" || revision == "" {
		return ActivateModelResponse{}, NewError("invalid_params", "draftId and revision from TestModelDraft are required")
	}

	// Serialize activations so two concurrent ActivateModel calls on the same draft cannot race.
	a.activateMu.Lock()
	defer a.activateMu.Unlock()

	cand, err := a.resolveModelCandidate(req, true)
	if err != nil {
		return ActivateModelResponse{}, err
	}
	defer cand.wipe()

	var hadExistingSecret bool
	var existingCreatedAt int64
	if cand.connectionID != "" {
		existing, gErr := a.store.GetModelConnection(ctx, cand.connectionID)
		if gErr != nil {
			return ActivateModelResponse{}, NewError("not_found", "model connection not found")
		}
		// resolveModelCandidate already requires a freshly captured key for api_key auth,
		// so a base-URL change can never reuse the stored credential (DA-06 rule 4).
		hadExistingSecret = existing.SecretRef != ""
		existingCreatedAt = existing.CreatedAtMs
		if existing.ForwardsRemote != cand.forwardsRemote {
			// Earlier conversations replay to the endpoint, so their treatment cannot change.
			return ActivateModelResponse{}, NewError("invalid_params", "Whether a connection forwards to a remote provider is fixed when it is added. Add a new connection instead.")
		}
	}

	if revision != cand.revision() {
		return ActivateModelResponse{}, NewError("stale_draft", "draft fields changed after verification; re-run model test")
	}

	stBefore, err := a.store.GetSettings(ctx)
	if err != nil {
		return ActivateModelResponse{}, err
	}
	setDefault := req.SetDefault || stBefore.DefaultModelID == ""

	preNow := a.clock()
	a.draftMu.Lock()
	a.purgeExpiredDraftsLocked(preNow)
	validDraft := testedDraftLiveLocked(a.modelDrafts, draftID, revision, true)
	a.draftMu.Unlock()
	if !validDraft {
		return ActivateModelResponse{}, NewError("draft_expired", "model draft must be tested and unexpired before activation")
	}

	scopeText := "Messages stay on this Mac."
	switch {
	case cand.forwardsRemote:
		scopeText = forwardingScopeText
	case modelIsRemote(false, cand.canonicalBaseURL):
		scopeText = "Messages in chats that use it are sent to this hosted provider."
	}
	defaultNote := "It is saved without becoming the default."
	if setDefault {
		if stBefore.DefaultModelID != "" && stBefore.DefaultModelID != cand.connectionID {
			defaultNote = "It replaces the current default for new chats."
		} else {
			defaultNote = "It becomes the default for new chats."
		}
	}

	confirmed, cErr := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:        "Activate this model?",
		Message:      scopeText + " " + defaultNote,
		Detail:       fmt.Sprintf("Server: %s\nModel: %s", cand.safeOrigin, cand.modelID),
		ConfirmLabel: "Activate",
		CancelLabel:  "Cancel",
	})
	if cErr != nil {
		return ActivateModelResponse{}, NewError("prompt_failed", "confirmation dialog failed")
	}
	if !confirmed {
		return ActivateModelResponse{Activated: false}, nil
	}

	// Re-check fresh clock AFTER Confirm so dialogs left open past draftTTL cannot activate expired drafts or secrets.
	confirmNow := a.clock()
	a.draftMu.Lock()
	a.purgeExpiredDraftsLocked(confirmNow)
	if !testedDraftLiveLocked(a.modelDrafts, draftID, revision, true) {
		a.draftMu.Unlock()
		return ActivateModelResponse{}, NewError("draft_expired", "model draft expired before activation")
	}
	if !a.secretDraftLiveLocked(cand.apiKeySecretDraftID, secretKindModelAPIKey) ||
		!a.secretDraftLiveLocked(cand.urlSecretDraftID, secretKindModelBaseURL) {
		a.draftMu.Unlock()
		return ActivateModelResponse{}, NewError("draft_expired", "captured secret expired before activation")
	}
	delete(a.modelDrafts, draftID)
	a.draftMu.Unlock()

	connID := cand.connectionID
	createdAt := confirmNow.UnixMilli()
	if connID == "" {
		connID, err = newOpaqueID("mdl_")
		if err != nil {
			return ActivateModelResponse{}, err
		}
	} else if existingCreatedAt > 0 {
		createdAt = existingCreatedAt
	}

	var newSecret *secrets.Secret
	if cand.urlInKeychain || cand.authKind == store.AuthAPIKey {
		blobBytes, mErr := json.Marshal(modelSecretBlob{
			BaseURL: cand.canonicalBaseURL,
			APIKey:  string(cand.apiKeyBytes),
		})
		if mErr != nil {
			return ActivateModelResponse{}, mErr
		}
		newSecret = secrets.Take(blobBytes)
		defer newSecret.Zero()
	}

	var saved store.ModelConnection
	commitModelDB := func(secretRef string) error {
		mc := store.ModelConnection{
			ID:             connID,
			Label:          cand.label,
			Adapter:        "openai",
			Preset:         cand.preset,
			SafeOrigin:     cand.safeOrigin,
			URLInKeychain:  newSecret != nil,
			ModelID:        cand.modelID,
			AuthKind:       cand.authKind,
			SecretRef:      secretRef,
			StreamEnabled:  cand.streamEnabled,
			ForwardsRemote: cand.forwardsRemote,
			CreatedAtMs:    createdAt,
			UpdatedAtMs:    confirmNow.UnixMilli(),
		}
		if !mc.URLInKeychain {
			mc.BaseURL = cand.canonicalBaseURL
		}
		if err := a.store.UpsertModelConnection(ctx, mc, setDefault); err != nil {
			return err
		}
		saved = mc
		return nil
	}

	if newSecret == nil && hadExistingSecret {
		// Downgrading an existing keyed connection to authKind=none must prune its old Keychain credential under flock.
		err = a.coordinator.MutateAndPrune(
			ctx,
			func() error { return commitModelDB("") },
			func() (map[string]struct{}, error) { return a.store.ReferencedSecretRefs(ctx) },
			true,
		)
	} else {
		_, err = a.coordinator.CommitWithSecret(
			ctx,
			newSecret,
			commitModelDB,
			func() (map[string]struct{}, error) { return a.store.ReferencedSecretRefs(ctx) },
		)
	}
	if err != nil {
		if newSecret != nil {
			a.updateKeychainStatus(err)
			if errors.Is(err, secrets.ErrLocked) || errors.Is(err, secrets.ErrUserDenied) || errors.Is(err, secrets.ErrUnavailable) {
				return ActivateModelResponse{}, mapKeychainAPIError(err)
			}
		}
		return ActivateModelResponse{}, err
	}
	if newSecret != nil {
		a.updateKeychainStatus(nil)
	}

	// A listing's window never raises a window already known for the connection and model:
	// a refusal may have stated a smaller one that the prompt must fit.
	if n, ok := a.probedWindows.Load(cand.canonicalBaseURL + "\x00" + saved.ModelID); ok {
		if known := a.contextWindow(saved.ID, saved.ModelID); known == 0 || n.(int) < known {
			a.rememberContextWindow(saved.ID, saved.ModelID, n.(int))
		}
	}

	// Zero and retire used secret drafts.
	a.consumeSecretDraft(cand.apiKeySecretDraftID)
	a.consumeSecretDraft(cand.urlSecretDraftID)

	stAfter, err := a.store.GetSettings(ctx)
	if err != nil {
		return ActivateModelResponse{}, err
	}
	view := toModelConnectionView(saved, stAfter.DefaultModelID)
	a.ensureHostedDetector(ctx)
	return ActivateModelResponse{
		Activated:  true,
		Connection: &view,
	}, nil
}

func (a *API) consumeSecretDraft(id string) {
	if id == "" {
		return
	}
	a.draftMu.Lock()
	if sd, ok := a.secretDrafts[id]; ok {
		if sd.secret != nil {
			sd.secret.Zero()
		}
		delete(a.secretDrafts, id)
	}
	a.draftMu.Unlock()
}

// SetDefaultModel switches settings.default_model_id after native confirmation.
// Affects only new conversations; existing conversations stay pinned (DA-11).
func (a *API) SetDefaultModel(ctx context.Context, req SetDefaultModelRequest) (SetDefaultModelResponse, error) {
	if err := a.requireStore(); err != nil {
		return SetDefaultModelResponse{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return SetDefaultModelResponse{}, err
	}
	connID := strings.TrimSpace(req.ConnectionID)
	mc, err := a.store.GetModelConnection(ctx, connID)
	if err != nil {
		return SetDefaultModelResponse{}, NewError("not_found", "model connection not found")
	}

	confirmed, cErr := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:        "Change the default model?",
		Message:      "New chats will use this model. Existing chats keep the model they started with.",
		Detail:       fmt.Sprintf("Server: %s\nModel: %s", mc.SafeOrigin, mc.ModelID),
		ConfirmLabel: "Make Default",
		CancelLabel:  "Cancel",
	})
	if cErr != nil {
		return SetDefaultModelResponse{}, NewError("prompt_failed", "confirmation dialog failed")
	}
	if !confirmed {
		st, sErr := a.store.GetSettings(ctx)
		if sErr != nil {
			return SetDefaultModelResponse{}, sErr
		}
		return SetDefaultModelResponse{Updated: false, DefaultModelID: st.DefaultModelID}, nil
	}

	if err := a.store.SetDefaultModel(ctx, mc.ID, a.clock().UnixMilli()); err != nil {
		return SetDefaultModelResponse{}, err
	}
	a.ensureHostedDetector(ctx)
	return SetDefaultModelResponse{Updated: true, DefaultModelID: mc.ID}, nil
}

// UpdateModelOptions edits only non-destination metadata (label and streamEnabled) (DA-06,
// DA-10). It sends nothing to the model.
func (a *API) UpdateModelOptions(ctx context.Context, req UpdateModelOptionsRequest) (UpdateModelOptionsResponse, error) {
	if err := a.requireStore(); err != nil {
		return UpdateModelOptionsResponse{}, err
	}
	connID := strings.TrimSpace(req.ConnectionID)
	label := sanitizeSingleLineText(req.Label, 80)
	if connID == "" || label == "" {
		return UpdateModelOptionsResponse{}, NewError("invalid_params", "connectionId and non-empty label (<= 80 bytes) are required")
	}
	if err := a.store.UpdateModelOptions(ctx, connID, label, req.StreamEnabled, a.clock().UnixMilli()); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return UpdateModelOptionsResponse{}, NewError("not_found", "model connection not found")
		}
		return UpdateModelOptionsResponse{}, err
	}
	mc, err := a.store.GetModelConnection(ctx, connID)
	if err != nil {
		return UpdateModelOptionsResponse{}, err
	}
	st, err := a.store.GetSettings(ctx)
	if err != nil {
		return UpdateModelOptionsResponse{}, err
	}
	return UpdateModelOptionsResponse{
		Connection: toModelConnectionView(mc, st.DefaultModelID),
	}, nil
}

// RemoveModel deletes a model connection and prunes its Keychain credential under flock
// after explicit native confirmation (DA-06, DA-08). Preserves conversation history as read-only (DA-11).
func (a *API) RemoveModel(ctx context.Context, req RemoveModelRequest) (RemoveModelResponse, error) {
	if err := a.requireStore(); err != nil {
		return RemoveModelResponse{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return RemoveModelResponse{}, err
	}
	connID := strings.TrimSpace(req.ConnectionID)
	mc, err := a.store.GetModelConnection(ctx, connID)
	if err != nil {
		return RemoveModelResponse{}, NewError("not_found", "model connection not found")
	}

	removeNote := "Its conversations stay readable but can no longer be continued."
	if mc.SecretRef != "" {
		removeNote += " Its stored key is deleted from the macOS Keychain."
	}
	detail := fmt.Sprintf("Server: %s\nModel: %s", mc.SafeOrigin, mc.ModelID)
	confirmed, cErr := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:        "Remove this model?",
		Message:      removeNote,
		Detail:       detail,
		ConfirmLabel: "Remove",
		CancelLabel:  "Cancel",
		Destructive:  true,
	})
	if cErr != nil {
		return RemoveModelResponse{}, NewError("prompt_failed", "confirmation dialog failed")
	}
	if !confirmed {
		return RemoveModelResponse{Removed: false}, nil
	}

	touchKeychain := mc.SecretRef != ""
	err = a.coordinator.MutateAndPrune(
		ctx,
		func() error { return a.store.DeleteModelConnection(ctx, mc.ID) },
		func() (map[string]struct{}, error) { return a.store.ReferencedSecretRefs(ctx) },
		touchKeychain,
	)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return RemoveModelResponse{}, NewError("not_found", "model connection not found")
		}
		return RemoveModelResponse{}, err
	}
	return RemoveModelResponse{Removed: true}, nil
}

// TestRPCDraft verifies a candidate RPC profile (chain table only, mainnets refused)
// via ChainReader after native confirmation displaying chain + safeOrigin (DA-06, DA-13).
func (a *API) TestRPCDraft(ctx context.Context, req RPCDraftRequest) (TestRPCDraftResponse, error) {
	if err := a.requireStore(); err != nil {
		return TestRPCDraftResponse{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return TestRPCDraftResponse{}, err
	}
	chainID := core.ChainID(req.ChainID)
	if err := chainID.Validate(); err != nil {
		return TestRPCDraftResponse{}, mapChainAPIError(err)
	}
	if a.chainReader == nil {
		return TestRPCDraftResponse{}, NewError("chain_reader_unavailable", "chain reader verification is not available in this build phase")
	}

	profileID := strings.TrimSpace(req.ProfileID)
	if profileID != "" {
		if _, gErr := a.store.GetRPCProfile(ctx, profileID); gErr != nil {
			return TestRPCDraftResponse{}, NewError("not_found", "RPC profile not found")
		}
	}

	now := a.clock()
	a.draftMu.Lock()
	a.purgeExpiredDraftsLocked(now)
	sd, ok := a.secretDrafts[req.RPCURLSecretDraftID]
	if !ok || sd.kind != secretKindRPCURL {
		a.draftMu.Unlock()
		return TestRPCDraftResponse{}, NewError("draft_expired", "captured RPC URL expired or missing; capture it again")
	}
	rawURLBytes := sd.secret.Bytes()
	safeOrigin := sd.safeOrigin
	a.draftMu.Unlock()
	defer secrets.Wipe(rawURLBytes)

	confirmed, cErr := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:        "Test this RPC?",
		Message:      "Access Layer will read the latest block and check the chain ID.",
		Detail:       fmt.Sprintf("Chain: %s (%d)\nServer: %s", chainID.Name(), uint64(chainID), safeOrigin),
		ConfirmLabel: "Test",
		CancelLabel:  "Cancel",
	})
	if cErr != nil {
		return TestRPCDraftResponse{}, NewError("prompt_failed", "confirmation dialog failed")
	}
	if !confirmed {
		return TestRPCDraftResponse{}, NewError("canceled", "RPC test canceled")
	}

	probeRes, err := a.probeRPCURL(ctx, rawURLBytes, safeOrigin, chainID)
	if err != nil {
		return TestRPCDraftResponse{}, err
	}

	rev := computeRPCDraftRevision(profileID, chainID, req.RPCURLSecretDraftID)
	draftID, exp, err := a.recordTestedDraft(a.rpcDrafts, "rdraft_", req.DraftID, rev, false)
	if err != nil {
		return TestRPCDraftResponse{}, err
	}

	return TestRPCDraftResponse{
		DraftID:     draftID,
		Revision:    rev,
		SafeOrigin:  safeOrigin,
		ChainID:     uint64(chainID),
		ChainName:   chainID.Name(),
		OK:          true,
		Probe:       probeRes,
		ExpiresAtMs: exp.UnixMilli(),
	}, nil
}

// probeRPCURL is the RPC test that every network passes before it is saved, typed or preset:
// the chain ID and a head block whose hash is checked here (DA-13).
func (a *API) probeRPCURL(ctx context.Context, rawURL []byte, safeOrigin string, chainID core.ChainID) (RPCProbeResult, error) {
	tor, err := a.torForRPC(ctx, a.snapshotAtUse(ctx), string(rawURL))
	if err != nil {
		return RPCProbeResult{}, err
	}
	ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{
		RawURL:           string(rawURL),
		DestinationLabel: safeOrigin,
		Journal:          a.journal,
		TorSOCKS:         tor,
	})
	if err != nil {
		return RPCProbeResult{}, mapEgressAPIError(err)
	}
	defer ep.Close()

	rpcCtx, cancel := context.WithTimeout(ctx, rpcRequestTimeout)
	defer cancel()
	lightClient := a.useLightClientProfile(ctx, chainID, ep)
	var probeRes RPCProbeResult
	if lc, ok := a.chainReader.(LightClientChainReader); ok && lightClient {
		probeRes, err = lc.ProbeRPCWithOptions(rpcCtx, ep, chainID, true)
	} else {
		probeRes, err = a.chainReader.ProbeRPC(rpcCtx, ep, chainID)
	}
	if err != nil {
		return RPCProbeResult{}, mapChainAPIError(err)
	}
	return probeRes, nil
}

// rpcActivationConfirm is the native dialog before a network is saved or made active (DA-06).
// A notice, when given, says what the provider sees, so the page cannot leave it out.
func rpcActivationConfirm(chainID core.ChainID, safeOrigin string, st store.Settings, profileID string, setActive bool, notice string) ConfirmRequest {
	message := "It is saved without becoming the active RPC."
	if setActive {
		if st.ActiveRPCID != "" && st.ActiveRPCID != profileID {
			message = "Balances will be read through it instead of the current RPC."
		} else {
			message = "Balances will be read through it."
		}
	}
	if notice != "" {
		message += " " + notice
	}
	return ConfirmRequest{
		Title:        "Activate this RPC?",
		Message:      message,
		Detail:       fmt.Sprintf("Chain: %s (%d)\nServer: %s", chainID.Name(), uint64(chainID), safeOrigin),
		ConfirmLabel: "Activate",
		CancelLabel:  "Cancel",
	}
}

// saveRPCProfile stores the full URL in the Keychain and the profile in one commit under the
// data folder lock, so neither is kept without the other (DA-08).
func (a *API) saveRPCProfile(ctx context.Context, p store.RPCProfile, rawURL []byte, setActive bool) (store.RPCProfile, error) {
	rpcSecret := secrets.New(rawURL)
	defer rpcSecret.Zero()

	_, err := a.coordinator.CommitWithSecret(
		ctx,
		rpcSecret,
		func(secretRef string) error {
			p.SecretRef = secretRef
			return a.store.UpsertRPCProfile(ctx, p, setActive)
		},
		func() (map[string]struct{}, error) {
			return a.store.ReferencedSecretRefs(ctx)
		},
	)
	if err != nil {
		a.updateKeychainStatus(err)
		if errors.Is(err, secrets.ErrLocked) || errors.Is(err, secrets.ErrUserDenied) || errors.Is(err, secrets.ErrUnavailable) {
			return store.RPCProfile{}, mapKeychainAPIError(err)
		}
		return store.RPCProfile{}, err
	}
	a.updateKeychainStatus(nil)
	return p, nil
}

// ActivateRPC persists a verified RPC draft (storing the full URL in Keychain under flock)
// after explicit native confirmation (DA-06, DA-08, DA-13).
func (a *API) ActivateRPC(ctx context.Context, req RPCDraftRequest) (ActivateRPCResponse, error) {
	if err := a.requireStore(); err != nil {
		return ActivateRPCResponse{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return ActivateRPCResponse{}, err
	}
	chainID := core.ChainID(req.ChainID)
	if err := chainID.Validate(); err != nil {
		return ActivateRPCResponse{}, mapChainAPIError(err)
	}

	draftID := strings.TrimSpace(req.DraftID)
	revision := strings.TrimSpace(req.Revision)
	if draftID == "" || revision == "" {
		return ActivateRPCResponse{}, NewError("invalid_params", "draftId and revision from TestRPCDraft are required")
	}

	a.activateMu.Lock()
	defer a.activateMu.Unlock()

	profileID := strings.TrimSpace(req.ProfileID)
	var existingCreatedAt int64
	if profileID != "" {
		existing, gErr := a.store.GetRPCProfile(ctx, profileID)
		if gErr != nil {
			return ActivateRPCResponse{}, NewError("not_found", "RPC profile not found")
		}
		existingCreatedAt = existing.CreatedAtMs
	}

	expectedRev := computeRPCDraftRevision(profileID, chainID, req.RPCURLSecretDraftID)
	if revision != expectedRev {
		return ActivateRPCResponse{}, NewError("stale_draft", "RPC draft changed after verification; re-run RPC test")
	}

	stBefore, err := a.store.GetSettings(ctx)
	if err != nil {
		return ActivateRPCResponse{}, err
	}
	// The first profile becomes active, unless it is an L2 profile saved for bridge reads.
	setActive := req.SetActive || stBefore.ActiveRPCID == "" && !chainID.IsL2()

	preNow := a.clock()
	a.draftMu.Lock()
	a.purgeExpiredDraftsLocked(preNow)
	sd, sdOK := a.secretDrafts[req.RPCURLSecretDraftID]
	if !testedDraftLiveLocked(a.rpcDrafts, draftID, revision, false) || !sdOK || sd.kind != secretKindRPCURL {
		a.draftMu.Unlock()
		return ActivateRPCResponse{}, NewError("draft_expired", "RPC draft expired or missing; re-test before activation")
	}
	rawURLBytes := sd.secret.Bytes()
	safeOrigin := sd.safeOrigin
	a.draftMu.Unlock()
	defer secrets.Wipe(rawURLBytes)

	confirmed, cErr := a.prompter.Confirm(ctx, rpcActivationConfirm(chainID, safeOrigin, stBefore, profileID, setActive, ""))
	if cErr != nil {
		return ActivateRPCResponse{}, NewError("prompt_failed", "confirmation dialog failed")
	}
	if !confirmed {
		return ActivateRPCResponse{Activated: false}, nil
	}

	// Re-check fresh clock AFTER Confirm on both rpcDraft and secretDraft.
	confirmNow := a.clock()
	a.draftMu.Lock()
	a.purgeExpiredDraftsLocked(confirmNow)
	if !testedDraftLiveLocked(a.rpcDrafts, draftID, revision, false) ||
		req.RPCURLSecretDraftID == "" || !a.secretDraftLiveLocked(req.RPCURLSecretDraftID, secretKindRPCURL) {
		a.draftMu.Unlock()
		return ActivateRPCResponse{}, NewError("draft_expired", "RPC draft expired before activation")
	}
	delete(a.rpcDrafts, draftID)
	a.draftMu.Unlock()

	createdAt := confirmNow.UnixMilli()
	if profileID == "" {
		profileID, err = newOpaqueID("rpc_")
		if err != nil {
			return ActivateRPCResponse{}, err
		}
	} else if existingCreatedAt > 0 {
		createdAt = existingCreatedAt
	}

	label := sanitizeSingleLineText(req.Label, 80)
	if label == "" {
		// The origin is shown next to the name everywhere, so the default name is the chain alone.
		label = chainID.Name()
	}

	saved, err := a.saveRPCProfile(ctx, store.RPCProfile{
		ID:          profileID,
		Label:       label,
		ChainID:     chainID,
		SafeOrigin:  safeOrigin,
		CreatedAtMs: createdAt,
		UpdatedAtMs: confirmNow.UnixMilli(),
	}, rawURLBytes, setActive)
	if err != nil {
		return ActivateRPCResponse{}, err
	}
	a.consumeSecretDraft(req.RPCURLSecretDraftID)
	// The simulator forks the active network.
	a.kickServices()

	stAfter, err := a.store.GetSettings(ctx)
	if err != nil {
		return ActivateRPCResponse{}, err
	}
	view := toRPCProfileView(saved, stAfter.ActiveRPCID)
	return ActivateRPCResponse{
		Activated: true,
		Profile:   &view,
	}, nil
}

// SetActiveRPC switches settings.active_rpc_id after native confirmation displaying chain + origin.
func (a *API) SetActiveRPC(ctx context.Context, req SetActiveRPCRequest) (SetActiveRPCResponse, error) {
	if err := a.requireStore(); err != nil {
		return SetActiveRPCResponse{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return SetActiveRPCResponse{}, err
	}
	profileID := strings.TrimSpace(req.ProfileID)
	rp, err := a.store.GetRPCProfile(ctx, profileID)
	if err != nil {
		return SetActiveRPCResponse{}, NewError("not_found", "RPC profile not found")
	}
	if err := rp.ChainID.Validate(); err != nil {
		return SetActiveRPCResponse{}, mapChainAPIError(err)
	}

	confirmed, cErr := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:        "Switch the active RPC?",
		Message:      "Balances will be read through this RPC.",
		Detail:       fmt.Sprintf("Chain: %s (%d)\nServer: %s", rp.ChainID.Name(), uint64(rp.ChainID), rp.SafeOrigin),
		ConfirmLabel: "Switch",
		CancelLabel:  "Cancel",
	})
	if cErr != nil {
		return SetActiveRPCResponse{}, NewError("prompt_failed", "confirmation dialog failed")
	}
	if !confirmed {
		st, sErr := a.store.GetSettings(ctx)
		if sErr != nil {
			return SetActiveRPCResponse{}, sErr
		}
		return SetActiveRPCResponse{Updated: false, ActiveRPCID: st.ActiveRPCID}, nil
	}

	if err := a.store.SetActiveRPC(ctx, rp.ID, a.clock().UnixMilli()); err != nil {
		return SetActiveRPCResponse{}, err
	}
	a.kickServices()
	a.watchRT.recheckSocket()
	a.stopRailgunEngine()
	return SetActiveRPCResponse{Updated: true, ActiveRPCID: rp.ID}, nil
}

// RemoveRPC deletes an RPC profile and removes its Keychain URL after native confirmation.
func (a *API) RemoveRPC(ctx context.Context, req RemoveRPCRequest) (RemoveRPCResponse, error) {
	if err := a.requireStore(); err != nil {
		return RemoveRPCResponse{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return RemoveRPCResponse{}, err
	}
	profileID := strings.TrimSpace(req.ProfileID)
	rp, err := a.store.GetRPCProfile(ctx, profileID)
	if err != nil {
		return RemoveRPCResponse{}, NewError("not_found", "RPC profile not found")
	}

	confirmed, cErr := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:        "Remove this RPC?",
		Message:      "Its stored URL is deleted from the macOS Keychain.",
		Detail:       fmt.Sprintf("Chain: %s (%d)\nServer: %s", rp.ChainID.Name(), uint64(rp.ChainID), rp.SafeOrigin),
		ConfirmLabel: "Remove",
		CancelLabel:  "Cancel",
		Destructive:  true,
	})
	if cErr != nil {
		return RemoveRPCResponse{}, NewError("prompt_failed", "confirmation dialog failed")
	}
	if !confirmed {
		return RemoveRPCResponse{Removed: false}, nil
	}

	err = a.coordinator.MutateAndPrune(
		ctx,
		func() error { return a.store.DeleteRPCProfile(ctx, rp.ID) },
		func() (map[string]struct{}, error) { return a.store.ReferencedSecretRefs(ctx) },
		true,
	)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return RemoveRPCResponse{}, NewError("not_found", "RPC profile not found")
		}
		return RemoveRPCResponse{}, err
	}
	a.kickServices()
	a.watchRT.recheckSocket()
	a.stopRailgunEngine()
	return RemoveRPCResponse{Removed: true}, nil
}

// SetHeliosConsensusRequest picks the consensus server that bundled Helios syncs from, by its ID in
// the app's named list, or clears the choice with "". Consensus "custom" picks the user's own server
// at URL, a public https base URL; URL is empty for every other choice.
type SetHeliosConsensusRequest struct {
	Consensus string `json:"consensus"`
	URL       string `json:"url,omitempty"`
}

// SetHeliosConsensus saves the consensus server for "Check chain data on this Mac". Only a server on
// the named list is accepted, and nothing is picked for the user (design 6.3). The new choice takes
// effect with new relay sessions and, when Helios has no cached checkpoint, a new checkpoint check.
func (a *API) SetHeliosConsensus(ctx context.Context, req SetHeliosConsensusRequest) (GetStatusResponse, error) {
	if err := a.requireStore(); err != nil {
		return GetStatusResponse{}, err
	}
	custom := req.Consensus == customConsensusID
	if req.Consensus != "" && !custom && !ValidConsensus(req.Consensus) {
		return GetStatusResponse{}, NewError("invalid_params", "Choose a consensus server from the list.")
	}
	if custom != (strings.TrimSpace(req.URL) != "") {
		return GetStatusResponse{}, NewError("invalid_params", "Enter the https address of your consensus server.")
	}
	a.serviceMu.Lock()
	cfg, err := a.executionStore.GetExecutionConfig(ctx)
	if err == nil {
		cfg.HeliosConsensus, cfg.HeliosConsensusURL = req.Consensus, req.URL
		err = a.executionStore.SetExecutionConfig(ctx, cfg)
		if errors.Is(err, executionstore.ErrExecutionConfig) {
			// Only the URL can be wrong here: the ID passed the checks above.
			err = NewError("invalid_params", "Enter the https address of a public consensus server, with no query.")
		}
	}
	if err == nil {
		// A failed apply shows in the status, and the worker tries again.
		_ = a.syncServicesLocked(ctx)
	}
	a.serviceMu.Unlock()
	if err != nil {
		return GetStatusResponse{}, err
	}
	a.kickServices()
	return a.status(ctx)
}

// RetryKeychainUnlock probes macOS Keychain access and refreshes the reported KeychainStatus (DA-08).
func (a *API) RetryKeychainUnlock(ctx context.Context, _ RetryKeychainUnlockRequest) (RetryKeychainUnlockResponse, error) {
	if a.secrets == nil {
		a.updateKeychainStatus(secrets.ErrUnavailable)
		st, msg := a.getKeychainStatus()
		return RetryKeychainUnlockResponse{KeychainStatus: st, KeychainMessage: msg}, nil
	}
	_, err := a.secrets.List(ctx)
	a.updateKeychainStatus(err)
	if err == nil {
		// The Keychain answers again, so the pairing key of the user's own detector
		// may be read again.
		a.resetOwnKey(true)
	}
	if err == nil && a.store != nil && a.coordinator != nil {
		// Opportunistically clean any orphaned credentials once Keychain unlocks.
		_, _ = a.coordinator.PruneOrphans(ctx, func() (map[string]struct{}, error) {
			return a.store.ReferencedSecretRefs(ctx)
		})
	}
	st, msg := a.getKeychainStatus()
	return RetryKeychainUnlockResponse{KeychainStatus: st, KeychainMessage: msg}, nil
}

func (a *API) resolveConnectionSecrets(ctx context.Context, mc store.ModelConnection) (baseURL string, apiKey []byte, err error) {
	if !mc.URLInKeychain && mc.AuthKind == store.AuthNone {
		// Anonymous loopback models never touch Keychain (DA-08).
		return mc.BaseURL, nil, nil
	}
	if a.secrets == nil {
		a.updateKeychainStatus(secrets.ErrUnavailable)
		return "", nil, mapKeychainAPIError(secrets.ErrUnavailable)
	}
	sec, err := a.secrets.Get(ctx, mc.SecretRef)
	if err != nil {
		a.updateKeychainStatus(err)
		return "", nil, mapKeychainAPIError(err)
	}
	defer sec.Zero()
	a.updateKeychainStatus(nil)

	raw := sec.Bytes()
	defer secrets.Wipe(raw)

	var blob modelSecretBlob
	if jErr := json.Unmarshal(raw, &blob); jErr != nil || blob.BaseURL == "" {
		return "", nil, NewError("keychain_unavailable", "stored model credential payload is invalid")
	}
	var keyCopy []byte
	if blob.APIKey != "" {
		keyCopy = []byte(blob.APIKey)
	}
	return blob.BaseURL, keyCopy, nil
}

func (a *API) resolveConnectionBaseURL(ctx context.Context, mc store.ModelConnection) (string, error) {
	baseURL, key, err := a.resolveConnectionSecrets(ctx, mc)
	secrets.Wipe(key)
	return baseURL, err
}

// buildModelEndpoint builds the model handle. forwardsRemote is the connection's mark that a
// loopback server forwards to a remote provider, so its journal rows are filed as forwarding.
func (a *API) buildModelEndpoint(ctx context.Context, presetID, canonicalBaseURL, safeOrigin string, apiKey []byte, forwardsRemote bool) (*egress.ModelEndpoint, error) {
	dest, err := egress.ValidateModelBaseURL(canonicalBaseURL)
	if err != nil {
		return nil, err
	}
	tor, err := a.torFor(ctx, a.snapshotAtUse(ctx), dest.Class)
	if err != nil {
		return nil, err
	}
	routes := openai.ResolveRoutes(presetID, canonicalBaseURL)
	cfg := egress.ModelEndpointConfig{
		BaseURL:          canonicalBaseURL,
		DestinationLabel: safeOrigin,
		BearerToken:      apiKey,
		AllowedRoutes:    routes.AllowedRoutes(),
		Journal:          a.journal,
		TorSOCKS:         tor,
		ForwardsRemote:   forwardsRemote,
	}
	if openai.IsAnthropic(presetID, canonicalBaseURL) {
		cfg.AuthHeaderName = "x-api-key"
		cfg.ExtraHeaders = map[string]string{"anthropic-version": "2023-06-01"}
	}
	return egress.NewModelEndpoint(cfg)
}

func (a *API) buildModelRedactor(apiKey []byte, canonicalBaseURL string, urlInKeychain bool) *openai.Redactor {
	var sensitive [][]byte
	if len(apiKey) > 0 {
		sensitive = append(sensitive, apiKey)
	}
	if urlInKeychain && canonicalBaseURL != "" {
		sensitive = append(sensitive, []byte(canonicalBaseURL))
	}
	var extra func(string) string
	if a.inputGuard != nil {
		extra = a.inputGuard.SanitizeOutput
	}
	return openai.NewRedactor(sensitive, extra)
}

func mapEgressAPIError(err error) *APIError {
	var apiErr *APIError
	switch {
	case errors.As(err, &apiErr):
		return apiErr
	case errors.Is(err, egress.ErrTorDown):
		return NewError("tor_down", "Tor SOCKS5 proxy is not reachable; request failed closed with no direct fallback")
	case errors.Is(err, egress.ErrInvalidTorSOCKS):
		return NewError("invalid_tor_socks", "Tor SOCKS5 address must be literal 127.0.0.1:<port> or [::1]:<port>")
	case errors.Is(err, egress.ErrNonPublic):
		return NewError("non_public_destination", "destination resolves to a non-public address and was refused")
	case errors.Is(err, egress.ErrRedirectRefused):
		return NewError("redirect_refused", "provider returned a redirect, which is refused")
	case errors.Is(err, egress.ErrBodyTooLarge):
		return NewError("body_too_large", "response exceeded maximum allowed size")
	case errors.Is(err, egress.ErrJournalFailed):
		return NewError("journal_failed", "failed to record egress attempt before sending request")
	case errors.Is(err, egress.ErrTimeout):
		return NewError("timeout", "request timed out")
	case errors.Is(err, egress.ErrCanceled):
		return NewError("canceled", "request was canceled")
	case errors.Is(err, egress.ErrTLSFailed):
		return NewError("tls_failed", "TLS handshake or certificate verification failed")
	case errors.Is(err, egress.ErrInvalidURL):
		return NewError("invalid_url", "invalid destination URL")
	default:
		return NewError("network_error", "network request failed")
	}
}

func mapModelAPIError(err error) *APIError {
	var payReq *openai.PaymentRequiredError
	if errors.As(err, &payReq) {
		reason := payReq.Reason
		if reason == "" {
			reason = "Check your x402 budget in Grants."
		}
		return NewError("x402_payment_required", "The model provider asks for an x402 payment that was not made. "+reason)
	}
	apiErr := mapModelAPIErrorBase(err)
	// Append the provider's own error code, when it sent one, so the person can see why
	// the request failed. ProviderDetail only returns identifier-like tokens.
	if code, param := openai.ProviderDetail(err); code != "" && apiErr != nil {
		apiErr.Message += "; provider code: " + code
		if param != "" {
			apiErr.Message += ", parameter: " + param
		}
	}
	return apiErr
}

func mapModelAPIErrorBase(err error) *APIError {
	switch {
	case errors.Is(err, openai.ErrAuthFailed):
		return NewError("auth_failed", "model provider rejected authentication")
	case errors.Is(err, openai.ErrEndpointNotFound):
		return NewError("endpoint_not_found", "model endpoint or model ID was not found")
	case errors.Is(err, openai.ErrRateLimited):
		return NewError("rate_limited", "model provider rate limit exceeded")
	case errors.Is(err, openai.ErrMidStreamError):
		return NewError("mid_stream_error", "model provider reported an error during streaming")
	case errors.Is(err, openai.ErrIncompleteStream):
		return NewError("incomplete_stream", "stream ended before completion marker")
	case errors.Is(err, openai.ErrOutputTooLarge):
		return NewError("output_too_large", "model response exceeded maximum size limit")
	case errors.Is(err, openai.ErrProviderError):
		return NewError("provider_error", "model provider returned an error")
	default:
		return mapEgressAPIError(err)
	}
}

// supportedChainsText names the chain table for an unsupported chain error.
var supportedChainsText = func() string {
	var names []string
	for _, id := range core.AllowedChains() {
		names = append(names, fmt.Sprintf("%s (%d)", id.Name(), uint64(id)))
	}
	return "only " + strings.Join(names, ", ") + " are supported"
}()

func mapChainAPIError(err error) *APIError {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr != nil {
		return apiErr
	}
	switch {
	case errors.Is(err, core.ErrMainnetRefused):
		return NewError("mainnet_refused", "Mainnet chains are refused: "+err.Error())
	case errors.Is(err, core.ErrUnsupportedChain):
		return NewError("unsupported_chain", supportedChainsText)
	case errors.Is(err, read.ErrWrongChain):
		return NewError("wrong_chain", "RPC endpoint reported a different chain ID than selected")
	case errors.Is(err, read.ErrHeaderHash):
		return NewError("header_invalid", "RPC block header failed local hash verification")
	case errors.Is(err, read.ErrEIP1898Unsupported):
		return NewError("eip1898_unsupported", "RPC endpoint does not support EIP-1898 canonical block-hash pinning")
	case errors.Is(err, read.ErrReorg):
		return NewError("reorg", "pinned block changed during verification; retry")
	case errors.Is(err, read.ErrStale):
		return NewError("rpc_stale_head", "RPC latest block header is too old")
	case errors.Is(err, read.ErrWrongFork):
		return NewError("wrong_fork", "RPC endpoint reported an unexpected Ethereum fork")
	case errors.Is(err, read.ErrToken):
		return NewError("unsupported_asset", "registered token contract failed on-chain verification")
	case errors.Is(err, read.ErrBadResponse), errors.Is(err, rpc.ErrResponse):
		return NewError("rpc_bad_response", "RPC endpoint returned a malformed JSON-RPC response")
	case errors.Is(err, rpc.ErrAuthFailed):
		return NewError("auth_failed", "RPC endpoint rejected authentication")
	case errors.Is(err, rpc.ErrRateLimited):
		return NewError("rate_limited", "RPC endpoint rate limit exceeded")
	case errors.Is(err, rpc.ErrHTTPStatus):
		return NewError("rpc_http_error", "RPC endpoint returned an unexpected HTTP error")
	case errors.Is(err, rpc.ErrRemote):
		return NewError("rpc_remote_error", "RPC endpoint returned an error")
	case errors.Is(err, egress.ErrTorDown),
		errors.Is(err, egress.ErrInvalidTorSOCKS),
		errors.Is(err, egress.ErrNonPublic),
		errors.Is(err, egress.ErrRedirectRefused),
		errors.Is(err, egress.ErrBodyTooLarge),
		errors.Is(err, egress.ErrJournalFailed),
		errors.Is(err, egress.ErrTimeout),
		errors.Is(err, egress.ErrCanceled),
		errors.Is(err, egress.ErrTLSFailed),
		errors.Is(err, egress.ErrDialFailed),
		errors.Is(err, egress.ErrInvalidURL):
		return mapEgressAPIError(err)
	case store.IsDatabaseError(err):
		// A local database error is not the network's; the cause goes to the local log.
		return NewError("local_storage_error", "Access Layer could not save or read its data on this Mac. The cause is in the diagnostics log.")
	default:
		return NewError("rpc_error", "RPC request failed verification")
	}
}
