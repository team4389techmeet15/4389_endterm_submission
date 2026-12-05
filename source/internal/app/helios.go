package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
)

// Bundled Helios checks Sepolia chain data on this Mac (design 6.3). It
// reaches the active network and the chosen consensus server only through two
// read-only relay sessions, so Tor and the egress journal apply to it. While
// the switch is on, Sepolia reads go through Helios and fail closed until it
// is ready: the app never falls back to unchecked reads.

// heliosRelay opens the two relay sessions bundled Helios reads through
// (*relay.Server in the app).
type heliosRelay interface {
	OpenHeliosSessions(exec *egress.RPCEndpoint, beacon *egress.BeaconEndpoint, corrID string) (execURL, beaconURL string, closeFn func())
}

const (
	// heliosCheckTimeout bounds the first checkpoint check: one beacon read
	// and at most checkpointSearchSlots network reads, possibly through Tor.
	heliosCheckTimeout = 45 * time.Second
	// heliosRetryDelay is the wait before the app tries again to open Helios
	// sessions after a failure that can pass, so it never hammers a server.
	heliosRetryDelay = time.Minute
)

// heliosBlock says why the app opened no Helios sessions.
type heliosBlock string

const (
	heliosBlockNone        heliosBlock = ""
	heliosBlockTor         heliosBlock = "tor"
	heliosBlockKeychain    heliosBlock = "keychain"
	heliosBlockRelay       heliosBlock = "relay"
	heliosBlockUnreachable heliosBlock = "unreachable"
	// heliosBlockMismatch stays until the network, the consensus server or the
	// Tor address changes, or the user restarts the check.
	heliosBlockMismatch heliosBlock = "mismatch"
)

// heliosKey is what a pair of Helios sessions was opened for. Any change of it
// needs new sessions.
type heliosKey struct {
	profileID   string
	updatedAtMs int64
	safeOrigin  string
	secretRef   string
	consensus   string
	// tor is the Tor address of the public endpoints, "" with Tor off.
	tor string
}

func heliosProfileMatches(k heliosKey, p store.RPCProfile) bool {
	return k.profileID == p.ID && k.updatedAtMs == p.UpdatedAtMs && k.safeOrigin == p.SafeOrigin && k.secretRef == p.SecretRef
}

// heliosSession is one pair of open relay sessions and the apply they feed.
type heliosSession struct {
	key         heliosKey
	execToken   hostSecret
	beaconToken hostSecret
	// checkpoint is the checked checkpoint, or "" when Helios had one cached.
	checkpoint string
	openedAt   time.Time
	close      func()
}

// heliosState is the app's side of bundled Helios. prep serializes the work
// that opens sessions, which reads the network, so it never runs under
// serviceMu. mu guards the fields.
type heliosState struct {
	prep sync.Mutex

	mu       sync.Mutex
	sess     *heliosSession
	block    heliosBlock
	blockKey heliosKey
	retryAt  time.Time
}

// current returns a copy of the open session.
func (h *heliosState) current() (heliosSession, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sess == nil {
		return heliosSession{}, false
	}
	return *h.sess, true
}

func (h *heliosState) currentBlock() heliosBlock {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.block
}

// set replaces the session, revoking the old one, and records why there is
// none.
func (h *heliosState) set(sess *heliosSession, block heliosBlock, key heliosKey, retryAt time.Time) {
	h.mu.Lock()
	old := h.sess
	h.sess, h.block, h.blockKey, h.retryAt = sess, block, key, retryAt
	h.mu.Unlock()
	if old != nil && old != sess {
		old.close()
	}
}

// clearBlock lets the next preparation try again at once.
func (h *heliosState) clearBlock() {
	h.mu.Lock()
	h.block, h.blockKey, h.retryAt = heliosBlockNone, heliosKey{}, time.Time{}
	h.mu.Unlock()
}

// retryDue reports whether a failure that can pass has waited long enough.
func (h *heliosState) retryDue(now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch h.block {
	case heliosBlockKeychain, heliosBlockRelay, heliosBlockUnreachable:
		return !now.Before(h.retryAt)
	}
	return false
}

// heliosWanted reports whether bundled Helios should run: the switch is on, a
// server from the list is chosen, and the active network is Sepolia.
func heliosWanted(cfg executionstore.ExecutionConfig, active store.RPCProfile, hasActive bool) bool {
	_, picked := heliosServer(cfg)
	return cfg.HeliosMode == store.ModeIncluded && picked && hasActive && active.ChainID == core.Sepolia
}

// activeProfile is the active network, if any.
func (a *API) activeProfile(ctx context.Context, settings store.Settings) (store.RPCProfile, bool) {
	if settings.ActiveRPCID == "" {
		return store.RPCProfile{}, false
	}
	p, err := a.store.GetRPCProfile(ctx, settings.ActiveRPCID)
	if err != nil || p.ChainID.Validate() != nil {
		return store.RPCProfile{}, false
	}
	return p, true
}

// heliosPlan is Helios's apply: on with the open sessions' tokens while they
// were opened for the active network and the chosen server, off otherwise.
// It reads no network; prepareHelios opens the sessions.
func (a *API) heliosPlan(cfg executionstore.ExecutionConfig, active store.RPCProfile, hasActive bool) ServiceApply {
	off := ServiceApply{Service: ServiceHelios}
	if !heliosWanted(cfg, active, hasActive) {
		return off
	}
	sess, ok := a.helios.current()
	if !ok || sess.key.consensus != consensusKey(cfg) || !heliosProfileMatches(sess.key, active) {
		return off
	}
	return ServiceApply{
		Service: ServiceHelios, On: true,
		ExecToken: sess.execToken, BeaconToken: sess.beaconToken, Checkpoint: sess.checkpoint,
	}
}

// prepareHelios opens the relay sessions Helios needs, or closes them when
// Helios should not run. It reads the network only to check a first
// checkpoint, and runs outside serviceMu.
func (a *API) prepareHelios(ctx context.Context) {
	if a.helperHost == nil || a.store == nil || a.executionStore == nil {
		return
	}
	h := &a.helios
	h.prep.Lock()
	defer h.prep.Unlock()

	settings, err := a.store.GetSettings(ctx)
	if err != nil {
		return
	}
	cfg, err := a.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		return
	}
	active, hasActive := a.activeProfile(ctx, settings)
	if !heliosWanted(cfg, active, hasActive) {
		h.set(nil, heliosBlockNone, heliosKey{}, time.Time{})
		return
	}
	snap, err := a.helperHost.Snapshot(ctx)
	if err != nil {
		// The status shows the helper error, and the worker tries again.
		return
	}
	// The consensus server is always public, so the Tor address is torSOCKS's.
	tor, err := a.torSOCKS(ctx, snap)
	if err != nil {
		h.set(nil, heliosBlockTor, heliosKey{}, time.Time{})
		return
	}
	key := heliosKey{
		profileID: active.ID, updatedAtMs: active.UpdatedAtMs, safeOrigin: active.SafeOrigin, secretRef: active.SecretRef,
		consensus: consensusKey(cfg), tor: tor,
	}
	cached := snap.Services[ServiceHelios].CheckpointCached

	h.mu.Lock()
	sess, block, blockKey, retryAt := h.sess, h.block, h.blockKey, h.retryAt
	h.mu.Unlock()
	if sess != nil && sess.key == key && (cached || sess.checkpoint != "") {
		return
	}
	if block != heliosBlockNone && blockKey == key && (block == heliosBlockMismatch || a.clock().Before(retryAt)) {
		return
	}
	// Revoke the old sessions before the new ones open.
	h.set(nil, heliosBlockNone, heliosKey{}, time.Time{})
	server, _ := heliosServer(cfg)
	opened, block := a.openHeliosSession(ctx, key, active, server, cached)
	if opened != nil {
		h.set(opened, heliosBlockNone, heliosKey{}, time.Time{})
		return
	}
	h.set(nil, block, key, a.clock().Add(heliosRetryDelay))
}

// openHeliosSession builds the network and consensus endpoints for key,
// checks a first checkpoint when Helios has none cached, and opens the relay
// sessions.
func (a *API) openHeliosSession(ctx context.Context, key heliosKey, profile store.RPCProfile, server ConsensusServer, cached bool) (*heliosSession, heliosBlock) {
	raw, err := a.loadChainURL(ctx, profile)
	if err != nil {
		return nil, heliosBlockKeychain
	}
	defer secrets.Wipe(raw)
	execTor := key.tor
	if dest, err := egress.ValidateRPCURL(string(raw)); err == nil && dest.Class == egress.ClassLoopbackHTTP {
		// A network on this Mac never goes through Tor (DA-12).
		execTor = ""
	}
	exec, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL: string(raw), DestinationLabel: profile.SafeOrigin, Journal: a.journal, TorSOCKS: execTor,
	}, egress.PurposeRPC)
	if err != nil {
		return nil, heliosBlockUnreachable
	}
	beacon, err := egress.NewBeaconEndpoint(egress.BeaconEndpointConfig{BaseURL: server.URL, Journal: a.journal, TorSOCKS: key.tor})
	if err != nil {
		exec.Close()
		return nil, heliosBlockUnreachable
	}
	closeEndpoints := func() {
		exec.Close()
		beacon.Close()
	}
	checkpoint := ""
	if !cached {
		checkpoint, err = a.checkHeliosCheckpoint(ctx, exec, beacon)
		if err != nil {
			closeEndpoints()
			if errors.Is(err, ErrCheckpointMismatch) {
				return nil, heliosBlockMismatch
			}
			return nil, heliosBlockUnreachable
		}
	}
	if a.heliosRelay == nil {
		closeEndpoints()
		return nil, heliosBlockRelay
	}
	execURL, beaconURL, closeFn := a.heliosRelay.OpenHeliosSessions(exec, beacon, "")
	execToken, ok1 := relaySessionToken(execURL, "/h/")
	beaconToken, ok2 := relaySessionToken(beaconURL, "/b/")
	if !ok1 || !ok2 {
		closeFn()
		closeEndpoints()
		return nil, heliosBlockRelay
	}
	return &heliosSession{
		key: key, execToken: hostSecret(&execToken), beaconToken: hostSecret(&beaconToken), checkpoint: checkpoint,
		openedAt: a.clock(),
		close: func() {
			closeFn()
			closeEndpoints()
		},
	}, heliosBlockNone
}

// relaySessionToken returns the 32-hex token of a relay session URL whose path
// starts with prefix.
func relaySessionToken(sessionURL, prefix string) (string, bool) {
	i := strings.Index(sessionURL, prefix)
	if i < 0 {
		return "", false
	}
	tok := sessionURL[i+len(prefix):]
	return tok, isLowerHex(tok, 32)
}

// checkHeliosCheckpoint reads the finalized header from the consensus server
// and checks its root against parentBeaconBlockRoot from the active network,
// read through exec, never through Helios (design 6.3).
func (a *API) checkHeliosCheckpoint(ctx context.Context, exec *egress.RPCEndpoint, beacon *egress.BeaconEndpoint) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, heliosCheckTimeout)
	defer cancel()
	fetch := a.heliosFinalizedHeader
	if fetch == nil {
		fetch = fetchFinalizedHeader
	}
	body, err := fetch(ctx, beacon)
	if err != nil {
		return "", err
	}
	root, slot, err := parseFinalizedHeader(body)
	if err != nil {
		return "", err
	}
	client, err := rpc.New(exec)
	if err != nil {
		return "", err
	}
	if err := verifyCheckpoint(ctx, client, root, slot); err != nil {
		return "", err
	}
	return "0x" + hex.EncodeToString(root[:]), nil
}

func fetchFinalizedHeader(ctx context.Context, beacon *egress.BeaconEndpoint) ([]byte, error) {
	resp, err := beacon.Get(ctx, "/eth/v1/beacon/headers/finalized")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errFinalizedHeader
	}
	return resp.Body, nil
}

// readEndpoint is the RPC an operation reads the active network through. With
// bundled Helios on for Sepolia, it is Helios once Helios is ready, with the
// light client profile of DA-13. While Helios is not ready, it is an error and
// never the network itself. With the user's own Helios, the network address is
// that Helios, as before. profileURL is the network's full address.
func (a *API) readEndpoint(ctx context.Context, cfg executionstore.ExecutionConfig, snap HostSnapshot, profile store.RPCProfile, profileURL string) (rawURL, label string, lightClient bool, err error) {
	switch {
	case cfg.HeliosMode == store.ModeIncluded && profile.ChainID == core.Sepolia:
		st := snap.Services[ServiceHelios]
		sess, ok := a.helios.current()
		if ok && sess.key.consensus == consensusKey(cfg) && heliosProfileMatches(sess.key, profile) &&
			st.State == "ready" && egress.ValidateLoopbackAddr(st.Addr) == nil {
			return "http://" + st.Addr, "", true, nil
		}
		state, msg, _ := a.heliosRowState(cfg, profile.ChainID, snap)
		code := "helios_not_ready"
		if state == RowNeedsSetup {
			// Waiting does not fix a missing or mismatched consensus server.
			code = "helios_needs_setup"
		}
		return "", "", false, NewError(code, msg+" Nothing was read from the network.")
	case cfg.HeliosMode == store.ModeOwn:
		dest, err := egress.ValidateRPCURL(profileURL)
		own := err == nil && profile.ChainID == core.Sepolia && dest.Class == egress.ClassLoopbackHTTP
		return profileURL, profile.SafeOrigin, own, nil
	}
	return profileURL, profile.SafeOrigin, false, nil
}

// heliosRowState is the state and sentence of bundled Helios for the active
// chain. Catching up is not a failure: it says starting, with the time since
// the sessions opened. No sentence names an address.
func (a *API) heliosRowState(cfg executionstore.ExecutionConfig, chain core.ChainID, snap HostSnapshot) (RowState, string, bool) {
	if _, picked := heliosServer(cfg); !picked {
		return RowNeedsSetup, "Choose a consensus server to verify chain data on this Mac.", false
	}
	if chain != core.Sepolia {
		return RowStopped, "Chain data is checked on this Mac only on the Sepolia test network.", false
	}
	sess, ok := a.helios.current()
	if !ok {
		switch a.helios.currentBlock() {
		case heliosBlockTor:
			return RowStarting, "Chain data verification waits for Tor to be ready.", false
		case heliosBlockKeychain:
			return RowStopped, "Chain data verification cannot read your network's address while the Keychain is locked. Unlock it, then restart verification.", true
		case heliosBlockRelay:
			return RowStopped, "Access Layer could not connect chain data verification to your network. Quit and reopen Access Layer.", false
		case heliosBlockUnreachable:
			return RowStopped, "Access Layer could not reach the consensus server or your network to find where chain data verification starts. It tries again in a minute.", true
		case heliosBlockMismatch:
			return RowNeedsSetup, "The consensus server and your network disagree about the chain, so chain data verification did not start. Choose another consensus server or another network.", true
		}
		return RowStarting, "Chain data verification is starting.", false
	}
	st := snap.Services[ServiceHelios]
	switch st.State {
	case "ready":
		return RowReady, serviceMessage(ServiceHelios, st), true
	case "starting", "off", "":
		return RowStarting, "Chain data verification is catching up with the network. It started " + sinceText(a.clock().Sub(sess.openedAt)) + ", and reads wait until it is done.", false
	}
	return hostRowState(st.State), serviceMessage(ServiceHelios, st), st.State == "stopped"
}

// sinceText says how long ago something started, in whole minutes or hours.
func sinceText(d time.Duration) string {
	switch m := int(d / time.Minute); {
	case m < 1:
		return "less than a minute ago"
	case m == 1:
		return "1 minute ago"
	case m < 120:
		return strconv.Itoa(m) + " minutes ago"
	default:
		return strconv.Itoa(m/60) + " hours ago"
	}
}

// heliosNetworkMethods are reads that go to the active network even while
// Helios checks chain data: fee suggestions and the gas estimate, which are
// not chain data Helios checks. Helios 0.12.1 answers eth_feeHistory with
// -32601 (run of 2026-11-27).
var heliosNetworkMethods = map[string]bool{
	"eth_feeHistory":           true,
	"eth_gasPrice":             true,
	"eth_maxPriorityFeePerGas": true,
	"eth_estimateGas":          true,
}

// chainCaller is the RPC an operation reads through.
type chainCaller interface {
	read.Caller
	read.BatchCaller
}

// heliosCaller sends chain data reads to bundled Helios and the methods in
// heliosNetworkMethods to the active network through egress.
type heliosCaller struct {
	helios  *rpc.Client
	network *rpc.Client
}

func (c *heliosCaller) Call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	if heliosNetworkMethods[method] {
		return c.network.Call(ctx, method, args...)
	}
	return c.helios.Call(ctx, method, args...)
}

// CallBatch sends a batch of chain data reads to Helios. A batch that holds a
// network method runs one call at a time, with the same error rule as
// rpc.Client: a JSON-RPC error stays with its item, any other error ends the
// batch.
func (c *heliosCaller) CallBatch(ctx context.Context, calls []rpc.BatchCall) ([]rpc.BatchResult, error) {
	mixed := false
	for _, call := range calls {
		mixed = mixed || heliosNetworkMethods[call.Method]
	}
	if !mixed {
		return c.helios.CallBatch(ctx, calls)
	}
	out := make([]rpc.BatchResult, len(calls))
	for i, call := range calls {
		res, err := c.Call(ctx, call.Method, call.Args...)
		var rem *rpc.RemoteError
		switch {
		case err == nil:
			out[i].Result = res
		case errors.As(err, &rem):
			out[i].Err = rem
		default:
			return nil, err
		}
	}
	return out, nil
}
