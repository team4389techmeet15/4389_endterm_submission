package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"accesslayer/internal/chain/ens"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/privacy/detect"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

// detectionPolicy is the pinned app-side rule set for detector spans, combining static
// public terms and the closed generic kinship/social role allowlist.
var detectionPolicy = screen.DetectionPolicy{
	Threshold:  detect.Threshold,
	PublicTerm: screen.IsDetectorAllowlisted,
	Propagate:  true,
	Possessive: true,
}

// detectionPolicyFor builds a DetectionPolicy enriched with active-chain registry token
// symbols and names so public tokens on configured networks stay readable.
func (a *API) detectionPolicyFor(ctx context.Context) screen.DetectionPolicy {
	var dynamic []string
	for _, id := range core.AllowedChains() {
		reg, err := registry.Load(id)
		if err != nil {
			continue
		}
		for _, tok := range reg.Tokens() {
			if tok.Symbol != "" {
				dynamic = append(dynamic, tok.Symbol)
			}
			if tok.Name != "" {
				dynamic = append(dynamic, tok.Name)
			}
		}
	}
	p := detectionPolicy
	p.PublicTerm = screen.NewAllowlistMatcher(dynamic)
	return p
}

// detectorKinds maps the wire labels emitted by the pinned redefiner helper to vault kinds.
// Legacy contact_alias and wallet_alias wire labels fold into KindPerson (unbound mention)
// because saved contacts are already matched deterministically as [CONTACT_N] in Stage 2.
var detectorKinds = map[string]vault.Kind{
	"person": vault.KindPerson, "email": vault.KindEmail, "phone": vault.KindPhone,
	"street_address": vault.KindStreet, "account_id": vault.KindAccountID,
	"order_id": vault.KindOrderID, "contact_alias": vault.KindPerson, "wallet_alias": vault.KindPerson,
}

// spanCache keeps detector output for texts already seen, so replayed history costs one
// detector call per text per app run. Keys are digests; values hold offsets and kinds only.
type spanCache struct {
	mu    sync.Mutex
	order [][32]byte
	spans map[[32]byte][]screen.Detection
}

const spanCacheSize = 2048

func (c *spanCache) get(k [32]byte) ([]screen.Detection, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.spans[k]
	return s, ok
}

func (c *spanCache) put(k [32]byte, s []screen.Detection) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.spans == nil {
		c.spans = make(map[[32]byte][]screen.Detection)
	}
	if _, ok := c.spans[k]; ok {
		return
	}
	if len(c.order) >= spanCacheSize {
		delete(c.spans, c.order[0])
		c.order = c.order[1:]
	}
	c.order = append(c.order, k)
	c.spans[k] = s
}

// detectorAdapter turns the helper client into a thread.Detector.
type detectorAdapter struct {
	client *detect.Client
	cache  *spanCache
}

func (d detectorAdapter) Detect(ctx context.Context, texts []string) ([][]screen.Detection, error) {
	out := make([][]screen.Detection, len(texts))
	keys := make([][32]byte, len(texts))
	var miss []string
	var which []int
	for i, t := range texts {
		keys[i] = sha256.Sum256([]byte(detect.PolicySHA256 + "\x00" + t))
		if s, ok := d.cache.get(keys[i]); ok {
			out[i] = s
			continue
		}
		miss = append(miss, t)
		which = append(which, i)
	}
	if len(miss) == 0 {
		return out, nil
	}
	found, err := detectInChunks(ctx, d.client, miss)
	if err != nil {
		return nil, err
	}
	for k, i := range which {
		spans := make([]screen.Detection, 0, len(found[k]))
		for _, s := range found[k] {
			kind, ok := detectorKinds[s.Type]
			if !ok {
				return nil, detect.ErrResponse
			}
			spans = append(spans, screen.Detection{Start: s.Start, End: s.End, Kind: kind, Confidence: s.Confidence})
		}
		out[i] = spans
		d.cache.put(keys[i], spans)
	}
	return out, nil
}

// Each helper call carries at most this many texts and bytes, well under the helper's
// 1 MiB body limit after JSON encoding twice, so a long replayed history never fails whole.
// Any single text longer than detectMaxSingleTextBytes is split into overlapping UTF-8
// windows so messages near the 64 KiB chat limit do not overflow ReDefiNER (Eval #6).
const (
	detectChunkTexts         = 16
	detectChunkBytes         = 128 << 10
	detectMaxSingleTextBytes = 8 << 10
	detectWindowOverlapBytes = 512
)

type detectWindow struct {
	origIdx int
	offset  int
	text    string
}

func splitDetectWindows(origIdx int, text string) []detectWindow {
	if len(text) <= detectMaxSingleTextBytes {
		return []detectWindow{{origIdx: origIdx, offset: 0, text: text}}
	}
	var wins []detectWindow
	for start := 0; start < len(text); {
		end := start + detectMaxSingleTextBytes
		if end >= len(text) {
			wins = append(wins, detectWindow{origIdx: origIdx, offset: start, text: text[start:]})
			break
		}
		// Back up to a UTF-8 rune boundary (and prefer whitespace near the edge when available).
		for end > start && !utf8.RuneStart(text[end]) {
			end--
		}
		if end == start {
			_, w := utf8.DecodeRuneInString(text[start:])
			end = start + max(w, 1)
		}
		wins = append(wins, detectWindow{origIdx: origIdx, offset: start, text: text[start:end]})
		next := end - detectWindowOverlapBytes
		if next <= start {
			next = end
		} else {
			for next < end && !utf8.RuneStart(text[next]) {
				next++
			}
		}
		start = next
	}
	return wins
}

func detectInChunks(ctx context.Context, c *detect.Client, texts []string) ([][]detect.Span, error) {
	var wins []detectWindow
	for i, t := range texts {
		wins = append(wins, splitDetectWindows(i, t)...)
	}
	out := make([][]detect.Span, len(texts))
	for start := 0; start < len(wins); {
		end, size := start, 0
		for end < len(wins) && end-start < detectChunkTexts && (end == start || size+len(wins[end].text) <= detectChunkBytes) {
			size += len(wins[end].text)
			end++
		}
		batch := make([]string, end-start)
		for k := start; k < end; k++ {
			batch[k-start] = wins[k].text
		}
		found, err := c.Detect(ctx, batch)
		if err != nil {
			return nil, err
		}
		for k, spans := range found {
			w := wins[start+k]
			for _, s := range spans {
				out[w.origIdx] = append(out[w.origIdx], detect.Span{
					Start:      s.Start + w.offset,
					End:        s.End + w.offset,
					Type:       s.Type,
					Confidence: s.Confidence,
				})
			}
		}
		start = end
	}
	for i := range out {
		if len(out[i]) <= 1 {
			continue
		}
		slices.SortFunc(out[i], func(a, b detect.Span) int {
			if a.Start != b.Start {
				return a.Start - b.Start
			}
			if a.End != b.End {
				return a.End - b.End
			}
			return strings.Compare(a.Type, b.Type)
		})
		dedup := out[i][:0]
		for _, s := range out[i] {
			if n := len(dedup); n > 0 && dedup[n-1].Start == s.Start && dedup[n-1].End == s.End && dedup[n-1].Type == s.Type {
				if s.Confidence > dedup[n-1].Confidence {
					dedup[n-1].Confidence = s.Confidence
				}
				continue
			}
			dedup = append(dedup, s)
		}
		out[i] = dedup
	}
	return out, nil
}

// privacyDetector returns the detector for one turn and whether detection is required.
// Detection is required for a hosted or forwarding model in every mode, and for a local
// model while the local chats switch is on (design 4.5). Mode included uses the bundled
// detector on the port from the host snapshot with the session key, mode own uses the
// user's detector on the saved port with the Keychain key, and mode off has none. A
// required turn with no detector fails in the screen with thread.ErrDetectorUnavailable.
// The caller must call the returned close function when the turn ends.
func (a *API) privacyDetector(ctx context.Context, hosted bool) (thread.Detector, bool, func(), error) {
	if a.detectorOverride != nil {
		return a.detectorOverride, true, func() {}, nil
	}
	cfg, err := a.store.GetDetectorConfig(ctx)
	if err != nil {
		return nil, false, nil, err
	}
	required := hosted || cfg.LocalChats
	if !required {
		return nil, false, func() {}, nil
	}
	var client *detect.Client
	var closeFn func()
	switch {
	case cfg.Mode == store.ModeIncluded:
		port, pErr := a.includedDetectorPort(ctx)
		if pErr != nil {
			return nil, true, nil, pErr
		}
		if port == 0 {
			return nil, true, func() {}, nil
		}
		client, closeFn, err = a.sessionDetectorClient(port)
	case cfg.Mode == store.ModeOwn && cfg.SecretRef != "":
		client, closeFn, err = a.detectorClient(ctx, cfg)
	default:
		return nil, true, func() {}, nil
	}
	if err != nil {
		return nil, true, nil, err
	}
	return detectorAdapter{client: client, cache: &a.spanCache}, true, closeFn, nil
}

// includedDetectorPort is the bundled detector's port from one host snapshot. While the
// worker opens the host, while the host starts the detector, or before it applied it, it
// returns detect.ErrNotReady, so the chat says privacy protection is starting. With no host,
// a host that cannot be reached, or a detector that is not running on a loopback port of its
// own, it returns 0. It never opens or waits for the host.
func (a *API) includedDetectorPort(ctx context.Context) (int, error) {
	if a.helperHost == nil {
		return 0, nil
	}
	snap, err := a.helperHost.LeasedSnapshot(ctx)
	if errors.Is(err, errHelperHostStarting) {
		return 0, detect.ErrNotReady
	}
	if err != nil {
		return 0, nil
	}
	st, ok := snap.Services[ServiceDetector]
	switch {
	case !ok || st.State == "starting" || st.State == "off" || st.State == "":
		return 0, detect.ErrNotReady
	case st.State != "ready":
		return 0, nil
	}
	host, portStr, err := net.SplitHostPort(st.Addr)
	port, pErr := strconv.Atoi(portStr)
	if err != nil || pErr != nil || host != "127.0.0.1" || port < 1024 || port > 65535 {
		return 0, nil
	}
	return port, nil
}

// sessionDetectorClient connects to the bundled detector on port with the session key.
func (a *API) sessionDetectorClient(port int) (*detect.Client, func(), error) {
	key, err := detect.ParseKey(*a.detectorKey)
	if err != nil {
		return nil, nil, err
	}
	return a.connectDetector(port, key)
}

// detectorClient connects to the user's own detector on cfg.Port with the Keychain key.
func (a *API) detectorClient(ctx context.Context, cfg store.DetectorConfig) (*detect.Client, func(), error) {
	key, err := a.ownPairingKey(ctx, cfg.SecretRef)
	if err != nil {
		return nil, nil, err
	}
	return a.connectDetector(cfg.Port, key)
}

// ownPairingKey returns a copy of the pairing key of the user's own detector
// for the Keychain item ref. It reads the Keychain at the first call for ref and
// keeps the key in memory. After a failed read it returns that error with no
// new read, until resetOwnKey(true) runs.
func (a *API) ownPairingKey(ctx context.Context, ref string) ([]byte, error) {
	a.ownKeyMu.Lock()
	defer a.ownKeyMu.Unlock()
	if a.ownKey != nil && a.ownKeyRef == ref {
		return bytes.Clone(a.ownKey), nil
	}
	if a.ownKeyErr != nil {
		return nil, a.ownKeyErr
	}
	if a.secrets == nil {
		a.updateKeychainStatus(secrets.ErrUnavailable)
		a.ownKeyErr = mapKeychainAPIError(secrets.ErrUnavailable)
		return nil, a.ownKeyErr
	}
	sec, err := a.secrets.Get(ctx, ref)
	if err != nil {
		a.updateKeychainStatus(err)
		a.ownKeyErr = mapKeychainAPIError(err)
		return nil, a.ownKeyErr
	}
	defer sec.Zero()
	var key []byte
	err = sec.Expose(func(b []byte) error {
		var kErr error
		key, kErr = detect.ParseKey(string(b))
		return kErr
	})
	if err != nil {
		a.ownKeyErr = err
		return nil, err
	}
	a.ownKey, a.ownKeyRef = key, ref
	return bytes.Clone(key), nil
}

// resetOwnKey drops the kept pairing key. With retry, it also lets the next
// call read the Keychain again after a failed read.
func (a *API) resetOwnKey(retry bool) {
	a.ownKeyMu.Lock()
	defer a.ownKeyMu.Unlock()
	secrets.Wipe(a.ownKey)
	a.ownKey, a.ownKeyRef = nil, ""
	if retry {
		a.ownKeyErr = nil
	}
}

// connectDetector returns a client for the detector on 127.0.0.1:port that must prove key
// before it receives any text. It wipes key.
func (a *API) connectDetector(port int, key []byte) (*detect.Client, func(), error) {
	defer secrets.Wipe(key)
	if port < 1024 || port > 65535 {
		return nil, nil, egress.ErrInvalidURL
	}
	ep, err := egress.NewDetectorEndpoint(uint16(port), a.journal)
	if err != nil {
		return nil, nil, err
	}
	client, err := detect.New(ep, key)
	if err != nil {
		ep.Close()
		return nil, nil, err
	}
	return client, ep.Close, nil
}

// mapDetectorError turns a detection failure into the message the chat shows. Nothing
// was sent to the model when any of these occur. The messages name no script, path or
// option.
func mapDetectorError(err error) (*APIError, bool) {
	switch {
	case errors.Is(err, thread.ErrDetectorUnavailable):
		return NewError("detector_unavailable", "Privacy protection is not running, so nothing was sent. Turn it on in Settings, under Privacy."), true
	case errors.Is(err, detect.ErrNotReady):
		return NewError("detector_loading", "Privacy protection is starting, so nothing was sent yet. Try again in a moment."), true
	case errors.Is(err, detect.ErrAuth), errors.Is(err, detect.ErrPolicyMismatch):
		return NewError("detector_untrusted", "Nothing was sent. The program on the privacy protection port did not prove that it is the detector this app trusts."), true
	case errors.Is(err, thread.ErrDetectorFailed), errors.Is(err, detect.ErrUnreachable), errors.Is(err, detect.ErrResponse):
		return NewError("detector_failed", "Privacy protection is not running, so nothing was sent. Check it in Settings, under Privacy, then try again."), true
	}
	return nil, false
}

var errDetectorNotOwn = NewError("detector_not_own", "Pairing applies only to your own detector. Choose My own for privacy protection first.")

// PrivacyDetectorView is the Settings view of the local privacy detector. State is a fixed
// word for the current Privacy section, and Message is a sentence for every state.
type PrivacyDetectorView struct {
	// Mode says who runs the detector: included, own or off, as SetServiceMode sets it.
	Mode store.ServiceMode `json:"mode"`
	// LocalChats is the switch "Also check chats with models on this Mac". Hosted chats need
	// the detector in every mode.
	LocalChats bool `json:"localChats"`
	// Enabled repeats LocalChats under its old name.
	Enabled bool   `json:"enabled"`
	Paired  bool   `json:"paired"`
	Port    int    `json:"port"`
	State   string `json:"state"`
	Message string `json:"message"`
}

// GetPrivacyDetectorRequest has no fields.
type GetPrivacyDetectorRequest struct{}

// GetPrivacyDetector reports the detector configuration and checks the detector live,
// without sending any text.
func (a *API) GetPrivacyDetector(ctx context.Context, _ GetPrivacyDetectorRequest) (PrivacyDetectorView, error) {
	if err := a.requireStore(); err != nil {
		return PrivacyDetectorView{}, err
	}
	cfg, err := a.store.GetDetectorConfig(ctx)
	if err != nil {
		return PrivacyDetectorView{}, err
	}
	v := PrivacyDetectorView{Mode: cfg.Mode, LocalChats: cfg.LocalChats, Enabled: cfg.LocalChats, Paired: cfg.SecretRef != "", Port: cfg.Port}
	switch {
	case cfg.Mode == store.ModeIncluded:
		v.State, v.Message = a.checkIncludedDetector(ctx)
	case cfg.Mode == store.ModeOwn && v.Paired:
		v.State, v.Message = a.checkDetector(ctx, cfg)
	case cfg.Mode == store.ModeOwn:
		v.State, v.Message = "unpaired", "Your own detector is not paired yet. Pair it before Access Layer uses it."
	default:
		v.State, v.Message = "off", "Privacy protection is off. Hosted chats stay blocked until you turn it on."
	}
	return v, nil
}

const detectorNotRunning = "Privacy protection is not running."

// statusCheckTimeout bounds the live check of the user's own detector, so a
// detector that accepts and never answers does not hold the status.
const statusCheckTimeout = 2 * time.Second

// checkIncludedDetector checks the bundled detector on the port from the host snapshot with
// the session key.
func (a *API) checkIncludedDetector(ctx context.Context) (string, string) {
	port, err := a.includedDetectorPort(ctx)
	if errors.Is(err, detect.ErrNotReady) {
		return describeCheck(err, "", "")
	}
	if port == 0 {
		return "unreachable", detectorNotRunning
	}
	client, closeFn, err := a.sessionDetectorClient(port)
	if err != nil {
		return "unreachable", detectorNotRunning
	}
	defer closeFn()
	_, err = client.Check(ctx)
	return describeCheck(err, "The program on the privacy protection port did not prove the key of this session, so nothing is sent to it.", detectorNotRunning)
}

// checkDetector checks the user's own detector with the Keychain key. The
// check waits at most statusCheckTimeout for the detector.
func (a *API) checkDetector(ctx context.Context, cfg store.DetectorConfig) (string, string) {
	client, closeFn, err := a.detectorClient(ctx, cfg)
	if err != nil {
		if st, msg := a.getKeychainStatus(); st == KeychainLocked || st == KeychainDenied {
			return "error", msg
		}
		return "error", "The pairing key could not be read from the Keychain."
	}
	defer closeFn()
	ctx, cancel := context.WithTimeout(ctx, statusCheckTimeout)
	defer cancel()
	_, err = client.Check(ctx)
	return describeCheck(err, "The program on this port does not hold the pairing key, so nothing is sent to it.",
		"Your own detector does not answer on 127.0.0.1. Start it, then try again.")
}

// describeCheck turns the result of a detector check into a state word and a sentence.
func describeCheck(err error, untrusted, unreachable string) (string, string) {
	switch {
	case err == nil:
		return "ready", "Privacy protection is ready. The pinned model and policy are verified."
	case errors.Is(err, detect.ErrNotReady):
		return "loading", "Privacy protection is starting. Chats that need it wait until it is ready."
	case errors.Is(err, detect.ErrAuth):
		return "untrusted", untrusted
	case errors.Is(err, detect.ErrPolicyMismatch):
		return "mismatch", "The detector runs a different model or policy than this app pins, so nothing is sent to it."
	default:
		return "unreachable", unreachable
	}
}

// PairPrivacyDetectorRequest selects the helper port.
type PairPrivacyDetectorRequest struct {
	Port int `json:"port"`
}

// PairPrivacyDetector pairs the user's own detector, in mode own only (design 8.2). It
// reads the pairing token through native secure entry, proves that the detector on the
// port holds it and runs the pinned model and policy, and then stores the token in the
// Keychain and turns on local chats. A port of 0 means the saved port.
func (a *API) PairPrivacyDetector(ctx context.Context, req PairPrivacyDetectorRequest) (PrivacyDetectorView, error) {
	if err := a.requireStore(); err != nil {
		return PrivacyDetectorView{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return PrivacyDetectorView{}, err
	}
	cfg, err := a.store.GetDetectorConfig(ctx)
	if err != nil {
		return PrivacyDetectorView{}, err
	}
	if cfg.Mode != store.ModeOwn {
		return PrivacyDetectorView{}, errDetectorNotOwn
	}
	if req.Port == 0 {
		req.Port = cfg.Port
	}
	if req.Port < 1024 || req.Port > 65535 {
		return PrivacyDetectorView{}, NewError("invalid_params", "port must be between 1024 and 65535")
	}
	raw, confirmed, err := a.prompter.ReadSecret(ctx, SecretPromptRequest{
		Title:        "Pair the privacy detector",
		Message:      "Paste the pairing token of your own detector. Access Layer stores it in the macOS Keychain.",
		Placeholder:  "64 hex characters",
		ConfirmLabel: "Pair",
		CancelLabel:  "Cancel",
	})
	defer secrets.Wipe(raw)
	if err != nil {
		return PrivacyDetectorView{}, NewError("prompt_failed", "native secret capture failed")
	}
	if !confirmed {
		return PrivacyDetectorView{}, NewError("canceled", "Pairing canceled. Nothing was stored.")
	}
	return a.pairDetector(ctx, req.Port, raw)
}

// pairDetector proves that the detector on port holds the token and runs the pinned model
// and policy, then stores the token in the Keychain and turns on local chats. The caller
// wipes raw. PairPrivacyDetector reads raw through native secure entry; ApplySetup reads it
// from the token file that scripts/setup-linux.sh wrote, after its own dialog.
func (a *API) pairDetector(ctx context.Context, port int, raw []byte) (PrivacyDetectorView, error) {
	token := strings.TrimSpace(string(raw))
	key, err := detect.ParseKey(token)
	if err != nil {
		return PrivacyDetectorView{}, NewError("invalid_params", "The pairing token must be 64 hex characters.")
	}
	ep, err := egress.NewDetectorEndpoint(uint16(port), a.journal)
	if err != nil {
		return PrivacyDetectorView{}, NewError("invalid_params", "invalid detector port")
	}
	client, err := detect.New(ep, key)
	secrets.Wipe(key)
	if err == nil {
		_, err = client.Check(ctx)
	}
	ep.Close()
	if err != nil && !errors.Is(err, detect.ErrNotReady) {
		if apiErr, ok := mapDetectorError(err); ok {
			return PrivacyDetectorView{}, apiErr
		}
		return PrivacyDetectorView{}, NewError("detector_failed", "The detector did not answer the pairing check.")
	}
	// The Keychain write and the reference write share one lock, so no prune sees the new key
	// before the store references it. The prune after the commit removes the old pairing key.
	pairing := secrets.New([]byte(token))
	defer pairing.Zero()
	var dbErr error
	_, err = a.coordinator.CommitWithSecret(
		ctx,
		pairing,
		func(secretRef string) error {
			// savePairing holds serviceMu and refuses when the mode left own while the prompt was open.
			_, dbErr = a.savePairing(ctx, store.DetectorConfig{Mode: store.ModeOwn, LocalChats: true, Port: port, SecretRef: secretRef, PairedAtMs: a.clock().UnixMilli()})
			return dbErr
		},
		func() (map[string]struct{}, error) { return a.store.ReferencedSecretRefs(ctx) },
	)
	if err != nil {
		if dbErr != nil {
			return PrivacyDetectorView{}, dbErr
		}
		a.updateKeychainStatus(err)
		return PrivacyDetectorView{}, mapKeychainAPIError(err)
	}
	return a.GetPrivacyDetector(ctx, GetPrivacyDetectorRequest{})
}

// savePairing stores cfg and returns the configuration it replaced. It holds serviceMu and
// refuses when the mode left own while the pairing prompt was open.
func (a *API) savePairing(ctx context.Context, cfg store.DetectorConfig) (store.DetectorConfig, error) {
	a.serviceMu.Lock()
	defer a.serviceMu.Unlock()
	old, err := a.store.GetDetectorConfig(ctx)
	if err != nil {
		return old, err
	}
	if old.Mode != store.ModeOwn {
		return old, errDetectorNotOwn
	}
	if err := a.store.SetDetectorConfig(ctx, cfg); err != nil {
		return old, err
	}
	// A new pairing holds a new key, and its read may succeed where an old one failed.
	a.resetOwnKey(true)
	return old, nil
}

// SetDetectorLocalChatsRequest turns the check of chats with models on this Mac on or off.
type SetDetectorLocalChatsRequest struct {
	LocalChats bool `json:"localChats"`
}

// SetDetectorLocalChats sets whether chats with models on this Mac also need the detector.
// Hosted and forwarding chats need it in every mode (design 4.5). Turning it off needs the
// user's approval (design 4.4). The mode, the port and the pairing stay as they are.
func (a *API) SetDetectorLocalChats(ctx context.Context, req SetDetectorLocalChatsRequest) (GetStatusResponse, error) {
	if err := a.requireStore(); err != nil {
		return GetStatusResponse{}, err
	}
	if err := a.setLocalChats(ctx, req.LocalChats); err != nil {
		return GetStatusResponse{}, err
	}
	return a.status(ctx)
}

// setLocalChats stores the local chats switch. It holds changeMu across the downgrade
// dialog, and it reads the row again and writes it under serviceMu, so it cannot undo a
// pairing or a mode change saved while the dialog was open.
func (a *API) setLocalChats(ctx context.Context, on bool) error {
	a.changeMu.Lock()
	defer a.changeMu.Unlock()
	cfg, err := a.store.GetDetectorConfig(ctx)
	if err != nil {
		return err
	}
	if cfg.LocalChats && !on {
		if err := a.approveDowngrade(ctx, "Stop checking chats with models on this Mac?",
			"Names and other private details in chats with models on this Mac then reach the model unchanged."); err != nil {
			return err
		}
	}
	a.serviceMu.Lock()
	defer a.serviceMu.Unlock()
	if cfg, err = a.store.GetDetectorConfig(ctx); err != nil {
		return err
	}
	cfg.LocalChats = on
	return a.store.SetDetectorConfig(ctx, cfg)
}

// ContactView is one saved contact as Settings shows it.
type ContactView struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Address   string `json:"address"`
	Source    string `json:"source"`
	Note      string `json:"note,omitempty"`
	Favourite bool   `json:"favourite"`
	ENS       string `json:"ens,omitempty"`
}

// ListContactsRequest has no fields.
type ListContactsRequest struct{}

// ListContactsResponse lists saved contacts.
type ListContactsResponse struct {
	Contacts []ContactView `json:"contacts"`
}

// ListContacts returns the saved contacts.
func (a *API) ListContacts(ctx context.Context, _ ListContactsRequest) (ListContactsResponse, error) {
	if err := a.requireStore(); err != nil {
		return ListContactsResponse{}, err
	}
	cs, err := a.store.ListContacts(ctx)
	if err != nil {
		return ListContactsResponse{}, err
	}
	out := ListContactsResponse{Contacts: []ContactView{}}
	for _, c := range cs {
		out.Contacts = append(out.Contacts, ContactView{ID: c.ID, Label: c.Label, Address: c.Address, Source: c.Source, Note: c.Note, Favourite: c.Favourite, ENS: c.ENS})
	}
	return out, nil
}

// AddContactRequest names a recipient and the address the user wants saved for it.
type AddContactRequest struct {
	ID        string `json:"id,omitempty"`
	Note      string `json:"note,omitempty"`
	Favourite bool   `json:"favourite"`
	Label     string `json:"label"`
	Address   string `json:"address"`
}

// AddContact saves a contact only after the user confirms the full checksummed address in
// a native dialog. A contact is what lets a name in chat become a payment recipient.
func (a *API) AddContact(ctx context.Context, req AddContactRequest) (ListContactsResponse, error) {
	if req.ID != "" {
		return ListContactsResponse{}, NewError("invalid_params", "Use UpdateContact to edit a saved contact.")
	}
	return a.saveContact(ctx, req)
}

// UpdateContact edits a contact after native confirmation of any recipient changes.
func (a *API) UpdateContact(ctx context.Context, req AddContactRequest) (ListContactsResponse, error) {
	if req.ID == "" {
		return ListContactsResponse{}, NewError("invalid_params", "Choose a saved contact.")
	}
	return a.saveContact(ctx, req)
}

// saveContact validates and persists the contact without exposing notes to a model.
func (a *API) saveContact(ctx context.Context, req AddContactRequest) (ListContactsResponse, error) {
	if err := a.requireStore(); err != nil {
		return ListContactsResponse{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return ListContactsResponse{}, err
	}
	label, key, ok := contactLabel(req.Label)
	if !ok {
		return ListContactsResponse{}, NewError("invalid_params", "Enter a contact name of 1 to 128 characters.")
	}
	var previous *store.Contact
	if req.ID != "" {
		saved, err := a.store.ListContacts(ctx)
		if err != nil {
			return ListContactsResponse{}, err
		}
		for _, c := range saved {
			if c.ID == req.ID {
				previous = &c
				break
			}
		}
		if previous == nil {
			return ListContactsResponse{}, NewError("not_found", "Contact not found.")
		}
	}
	note := strings.TrimSpace(req.Note)
	if len(note) > 1000 || strings.ContainsFunc(note, func(r rune) bool {
		return unicode.Is(unicode.Cc, r) || r >= 0x202A && r <= 0x202E || r >= 0x2066 && r <= 0x2069
	}) {
		return ListContactsResponse{}, NewError("invalid_params", "Use a note of up to 1000 characters without control characters.")
	}
	rawAddress := strings.TrimSpace(req.Address)
	var ensName, ensOrigin string
	if strings.HasSuffix(strings.ToLower(rawAddress), ".eth") {
		name, err := ens.Normalize(rawAddress)
		if err != nil {
			return ListContactsResponse{}, NewError("invalid_params", "Enter a valid ENS name.")
		}
		rt, err := a.openChain(ctx, 0)
		if err != nil {
			return ListContactsResponse{}, err
		}
		resolved, err := resolveENSAt(ctx, rt, name)
		ensOrigin = rt.profile.SafeOrigin
		rt.close()
		if err != nil {
			return ListContactsResponse{}, NewError("name_not_found", "The ENS name could not be resolved on the active network. Enter its full address instead.")
		}
		rawAddress, ensName = resolved.Address.Checksum(), name
	} else if previous != nil && strings.EqualFold(rawAddress, previous.Address) {
		ensName = previous.ENS
	}
	addr, err := core.ParseAddress(rawAddress)
	if err != nil || addr.IsZero() {
		return ListContactsResponse{}, NewError("invalid_params", "Enter a full Ethereum address. Mixed-case addresses must have a valid checksum.")
	}
	if c, found, err := a.lookalikeContact(ctx, addr); err != nil {
		return ListContactsResponse{}, err
	} else if found {
		return ListContactsResponse{}, NewError("lookalike_contact", "This address looks like the saved contact "+c.Label+" but differs. Check it against a source you trust.")
	}
	if previous == nil || previous.Label != label || previous.Address != addr.Checksum() {
		detail := "Check every character of the address against a source you trust. When you name this contact in chat, Access Layer drafts payments to this address."
		if ensName != "" {
			detail += " ENS name " + ensName + " resolved through " + ensOrigin + ". The saved recipient is the address shown above."
		}
		ok, err = a.prompter.Confirm(ctx, ConfirmRequest{
			Title:        "Save contact?",
			Message:      label + " will receive payments at " + addr.Checksum(),
			Detail:       detail,
			ConfirmLabel: "Save contact",
			CancelLabel:  "Cancel",
		})
		if err != nil {
			return ListContactsResponse{}, NewError("prompt_failed", "native confirmation failed")
		}
		if !ok {
			return ListContactsResponse{}, NewError("canceled", "Contact not saved.")
		}
	}
	var saved store.Contact
	if previous != nil {
		saved = *previous
	} else {
		id, err := secrets.NewID()
		if err != nil {
			return ListContactsResponse{}, err
		}
		saved.ID = id
		saved.CreatedAtMs = a.clock().UnixMilli()
		saved.Source = "settings"
	}
	saved.Label, saved.LabelKey, saved.Address, saved.ConfirmedAtMs = label, key, addr.Checksum(), a.clock().UnixMilli()
	saved.Note, saved.Favourite, saved.ENS = note, req.Favourite, ensName
	if previous == nil {
		err = a.store.AddContact(ctx, saved)
	} else {
		err = a.store.UpdateContact(ctx, saved)
	}
	if errors.Is(err, store.ErrContactExists) {
		return ListContactsResponse{}, NewError("contact_exists", "This address is already a saved contact.")
	} else if err != nil {
		return ListContactsResponse{}, err
	}
	return a.ListContacts(ctx, ListContactsRequest{})
}

// contactLabel collapses the whitespace of a contact label and returns it with its key, or
// false when it is empty, longer than 128 bytes, or holds a control character or a direction
// control (U+202A to U+202E, U+2066 to U+2069). The label leads the line of the native
// dialog, so a direction override such as U+202E could change how the address after it
// reads. Other format characters stay, because names in some scripts need a joiner.
func contactLabel(raw string) (label, key string, ok bool) {
	label = strings.Join(strings.Fields(raw), " ")
	key = vault.NormalizeAlias(label)
	hidden := strings.ContainsFunc(label, func(r rune) bool {
		return unicode.Is(unicode.Cc, r) || r >= 0x202A && r <= 0x202E || r >= 0x2066 && r <= 0x2069
	})
	return label, key, key != "" && len(label) <= 128 && len(key) <= 128 && !hidden
}

// lookalikeContact returns a saved contact whose address resembles addr but differs, the
// address-poisoning pattern.
func (a *API) lookalikeContact(ctx context.Context, addr core.Address) (vault.Contact, bool, error) {
	existing, err := a.store.ListContacts(ctx)
	if err != nil {
		return vault.Contact{}, false, err
	}
	var saved []vault.Contact
	for _, c := range existing {
		if a2, err := core.ParseAddress(c.Address); err == nil {
			saved = append(saved, vault.Contact{ID: c.ID, Label: c.Label, Address: a2})
		}
	}
	c, ok := vault.FindLookalikeContact(addr, saved)
	return c, ok && c.Address != addr, nil
}

// insertContact saves a contact the user confirmed in a native dialog. source is "chat" for
// one saved from a chat, and "" keeps the store's default.
func (a *API) insertContact(ctx context.Context, label, key string, addr core.Address, source string) (store.Contact, error) {
	id, err := secrets.NewID()
	if err != nil {
		return store.Contact{}, err
	}
	now := a.clock().UnixMilli()
	c := store.Contact{ID: id, Label: label, LabelKey: key, Address: addr.Checksum(), ConfirmedAtMs: now, CreatedAtMs: now, Source: source}
	return c, a.store.AddContact(ctx, c)
}

// DeleteContactRequest names the contact to remove.
type DeleteContactRequest struct {
	ID string `json:"id"`
}

// DeleteContact removes a saved contact.
func (a *API) DeleteContact(ctx context.Context, req DeleteContactRequest) (ListContactsResponse, error) {
	if err := a.requireStore(); err != nil {
		return ListContactsResponse{}, err
	}
	if err := a.store.DeleteContact(ctx, req.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ListContactsResponse{}, NewError("not_found", "contact not found")
		}
		return ListContactsResponse{}, err
	}
	return a.ListContacts(ctx, ListContactsRequest{})
}

// bindAliases resolves each person alias in the screened user turn: the contact the user
// chose in Go binds it, or, with no choice, only a unique saved contact does, through a
// [CONTACT_N] handle. choices maps vault.NormalizeAlias of a mention to a contact ID, and ""
// means "Someone else", which binds nothing.
func (a *API) bindAliases(ctx context.Context, privacy *thread.Coordinator, screened string, inv EntityInventory, seq int, choices map[string]string) (map[string]aliasBinding, error) {
	out := map[string]aliasBinding{}
	for _, h := range screen.AliasHandles(screened) {
		if !isRecipientAlias(h) {
			continue
		}
		if _, done := out[h]; done {
			continue
		}
		ent, ok := inv.Aliases[h]
		if !ok || ent.Norm == "" {
			continue
		}
		var match ContactMatch
		b := aliasBinding{}
		if id, chosen := choices[ent.Norm]; chosen {
			// The user answered in Go which saved contact the name means, or someone else. Only
			// a contact whose label matches the name can be the answer.
			if i := slices.IndexFunc(ent.candidates(), func(c ContactMatch) bool { return c.ID == id }); id != "" && i >= 0 {
				match, b.Matches = ent.candidates()[i], 1
			}
		} else if b.Matches = ent.matches(); b.Matches == 1 {
			// Only an exact label match binds, and only when no longer label starts with the
			// mention; a prefix match alone never binds a recipient.
			match = ent.Exact[0]
		}
		if b.Matches == 1 {
			ref, err := privacy.RegisterTrustedContact(ctx, match.Address, match.ID, seq)
			if err != nil {
				return nil, err
			}
			b.Contact = ref
		}
		out[h] = b
	}
	return out, nil
}

func (a *API) contactStillBound(ctx context.Context, id string, addr core.Address) (bool, error) {
	cs, err := a.store.ListContacts(ctx)
	if err != nil {
		return false, err
	}
	for _, c := range cs {
		if c.ID == id {
			return c.Address == addr.Checksum(), nil
		}
	}
	return false, nil
}

// isRecipientAlias reports whether a handle is an unbound person mention ([PERSON_N]).
func isRecipientAlias(h string) bool {
	return vault.IsPersonHandle(h)
}

// savedLabels returns the labels of all saved contacts with their IDs, addresses, and
// Global Vault EntityIDs for Stage 2 direct [CONTACT_N] matching. A label that equals a
// registered token symbol or name on a supported chain is left out, so a contact saved as
// "TST" never hides the asset in a request.
func (a *API) savedLabels(ctx context.Context) ([]screen.SavedLabel, error) {
	cs, err := a.store.ListContacts(ctx)
	if err != nil {
		return nil, err
	}
	globalContacts, err := a.store.ListGlobalEntities(ctx, store.GlobalKindContact)
	if err != nil {
		return nil, err
	}
	entityByAddr := make(map[string]vault.EntityID, len(globalContacts))
	for _, ge := range globalContacts {
		entityByAddr[ge.CanonicalValue] = vault.EntityID(ge.ID)
	}
	assets := map[string]bool{}
	for _, id := range core.AllowedChains() {
		reg, err := registry.Load(id)
		if err != nil {
			return nil, err
		}
		for _, t := range reg.Tokens() {
			assets[vault.NormalizeAlias(t.Symbol)], assets[vault.NormalizeAlias(t.Name)] = true, true
		}
	}
	out := make([]screen.SavedLabel, 0, len(cs))
	for _, c := range cs {
		if assets[vault.NormalizeAlias(c.Label)] {
			continue
		}
		addr, err := core.ParseAddress(c.Address)
		if err != nil {
			continue
		}
		out = append(out, screen.SavedLabel{
			ID:       c.ID,
			Label:    c.Label,
			Address:  addr,
			EntityID: entityByAddr[addr.Checksum()],
		})
	}
	return out, nil
}
