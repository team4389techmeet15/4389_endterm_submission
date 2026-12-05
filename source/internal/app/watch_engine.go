package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/watch"
	"accesslayer/internal/xchain"
)

// Contract watcher (DA-99, docs/reference/CONTRACT-WATCHER.md). While the app is open it
// reads the chain through the user's own RPC profiles, records local alerts, and holds a
// venue whose pinned contract changed. It never signs, sends or prepares a transaction.
// This build polls; a WebSocket wake-up needs its own egress decision (plan section 3.4).

const (
	watchInterval     = 30 * time.Second
	watchPassTimeout  = 25 * time.Second
	watchMaxInterval  = 5 * time.Minute
	watchStateEvery   = 60 * time.Second
	watchLeftoverWait = 10 * time.Minute
	// watchIntegrityBatch is how many pinned contracts one pass checks, so a public RPC is
	// not asked for every contract at once. Every contract is checked within a few minutes.
	watchIntegrityBatch = 6
	// watchApprovalBackfill is how far back the first approval scan starts.
	watchApprovalBackfill = 10_000
	// watchSocketGap is the shortest time between passes that new blocks wake: about one
	// Sepolia block, so a public RPC is not asked for every rule on every block.
	watchSocketGap = 15 * time.Second
	// watchCatchUpGap is the time between passes while a chain catches up to its head.
	watchCatchUpGap = 2 * time.Second
	// watchProfileCheck is how often the socket checks that the active profile is unchanged.
	watchProfileCheck = time.Minute
	watchLogChunk     = 2_000
)

// Watch notice kind: one per newly inserted alert.
const (
	watchAlertNotice    = "watch.alert"
	watchActivityNotice = "watch.activity"
)

// WatchAlertNotice is the payload of a watch.alert notice.
type WatchAlertNotice struct {
	ID        int64  `json:"id"`
	Severity  string `json:"severity"`
	Kind      string `json:"kind"`
	Message   string `json:"message"`
	ChainID   uint64 `json:"chainId"`
	HoldVenue string `json:"holdVenue,omitempty"`
}

// watchChain is one chain the watcher reads, with its own backoff.
type watchChain struct {
	chainID  uint64
	name     string
	source   watch.Source
	close    func()
	openErr  error
	lastHead uint64
	// catchingUp says an event scan stopped at its chunk bound before the head.
	catchingUp bool
}

// watchRuntime is the watcher's in-memory state: per-chain backoff and status, the
// integrity rotation, and when state rules last ran.
type watchRuntime struct {
	mu           sync.Mutex
	interval     map[uint64]time.Duration
	nextRun      map[uint64]time.Time
	status       map[uint64]WatchChainStatus
	integrityPos map[uint64]int
	lastState    map[string]time.Time
	lastPassMs   int64
	// socket is the WebSocket state per chain (plan section 3.4); a chain without one polls.
	socket map[uint64]rpc.SocketState
	// recheck makes the socket compare its profile and Tor route at once, as when Tor is turned on.
	recheck chan struct{}
}

func newWatchRuntime() *watchRuntime {
	return &watchRuntime{interval: map[uint64]time.Duration{}, nextRun: map[uint64]time.Time{}, status: map[uint64]WatchChainStatus{},
		integrityPos: map[uint64]int{}, lastState: map[string]time.Time{}, socket: map[uint64]rpc.SocketState{}, recheck: make(chan struct{}, 1)}
}

// recheckSocket asks the WebSocket supervisor to compare its profile and Tor route now.
func (w *watchRuntime) recheckSocket() {
	if w == nil {
		return
	}
	select {
	case w.recheck <- struct{}{}:
	default:
	}
}

// due reports whether a state rule of owner on chain ran longer ago than every, and marks
// it run when it is due.
func (w *watchRuntime) due(key string, now time.Time, every time.Duration) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if last, ok := w.lastState[key]; ok && now.Sub(last) < every {
		return false
	}
	w.lastState[key] = now
	return true
}

// StartContractWatcher runs the watcher while the app is open. ShutdownAPI stops it
// before SQLite closes. Kept as a package function so *API exports only golden IPC methods.
func StartContractWatcher(a *API) {
	if a == nil || a.store == nil || a.watchCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(a.lifetime)
	a.watchCancel = cancel
	a.watchDone = make(chan struct{})
	wake := make(chan struct{}, 1)
	socketDone := make(chan struct{})
	go func() {
		defer close(socketDone)
		a.superviseWatchSocket(ctx, wake)
	}()
	go func() {
		defer close(a.watchDone)
		defer func() { <-socketDone }()
		ticker := time.NewTicker(watchInterval)
		defer ticker.Stop()
		for {
			pass, stop := context.WithTimeout(ctx, watchPassTimeout)
			_ = a.runWatchOnce(pass)
			stop()
			// A new block over the WebSocket wakes the next pass at once; the ticker is the
			// safety net and drives the chains that poll. Every record still comes from the
			// cursor scan of runWatchOnce, never from the socket message.
			// A chain that is catching up runs again after a short gap instead of a whole
			// interval, so a fast chain (Arbitrum Sepolia) can reach its head.
			var catchUp <-chan time.Time
			if a.watchChainDue() {
				catchUp = time.After(watchCatchUpGap)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			case <-wake:
			case <-catchUp:
			}
		}
	}()
}

// superviseWatchSocket keeps a newHeads WebSocket to the active Ethereum Sepolia profile
// open while the watcher runs (plan section 3.4). The socket opens through the profile's
// own RPCEndpoint, so the destination checks, Tor route and egress journal are those of
// the HTTPS reads. A profile change, or a profile with no WebSocket, falls back to
// polling, and the socket reconnects with backoff.
func (a *API) superviseWatchSocket(ctx context.Context, wake chan<- struct{}) {
	chain := uint64(core.Sepolia)
	setState := func(st rpc.SocketState) {
		a.watchRT.mu.Lock()
		a.watchRT.socket[chain] = st
		a.watchRT.mu.Unlock()
	}
	for ctx.Err() == nil {
		ep, fingerprint, err := a.watchSocketEndpoint(ctx)
		if err != nil {
			setState(rpc.SocketState{Err: err})
			select {
			case <-ctx.Done():
				return
			case <-time.After(watchProfileCheck):
			case <-a.watchRT.recheck:
			}
			continue
		}
		sockCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			rpc.WatchHeads(sockCtx, ep.dial, wake, setState)
		}()
		// Restart when the user switches the active profile.
		ticker := time.NewTicker(watchProfileCheck)
	watchProfile:
		for {
			select {
			case <-ctx.Done():
				break watchProfile
			case <-ticker.C:
			case <-a.watchRT.recheck:
			}
			if ctx.Err() != nil {
				break watchProfile
			}
			if _, now, err := a.watchSocketEndpointInfo(ctx); err != nil || now != fingerprint {
				break watchProfile
			}
		}
		ticker.Stop()
		stop()
		<-done
		ep.close()
		setState(rpc.SocketState{})
	}
}

// watchSocketEndpoint opens a chain-read endpoint for the active Ethereum Sepolia profile.
func (a *API) watchSocketEndpoint(ctx context.Context) (*watchSocketTarget, string, error) {
	if a.watchSocketDial != nil {
		ep, fingerprint, err := a.watchSocketDial(ctx)
		if err != nil {
			return nil, "", err
		}
		return &watchSocketTarget{eps: []*egress.RPCEndpoint{ep}}, fingerprint, nil
	}
	profile, fingerprint, err := a.watchSocketEndpointInfo(ctx)
	if err != nil {
		return nil, "", err
	}
	raw, err := a.loadChainURL(ctx, profile)
	if err != nil {
		return nil, "", err
	}
	defer secrets.Wipe(raw)
	tor, err := a.torForRPC(ctx, a.snapshotAtUse(ctx), string(raw))
	if err != nil {
		return nil, "", err
	}
	target := &watchSocketTarget{}
	for _, u := range wsURLCandidates(string(raw)) {
		ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: u, DestinationLabel: profile.SafeOrigin + " watcher", Journal: a.journal, TorSOCKS: tor}, egress.PurposeRPC)
		if err != nil {
			continue
		}
		target.eps = append(target.eps, ep)
	}
	if len(target.eps) == 0 {
		return nil, "", egress.ErrInvalidURL
	}
	return target, fingerprint, nil
}

// wsURLCandidates lists where a provider may serve WebSocket JSON-RPC for an HTTPS RPC
// URL, on the same host: the same path (publicnode, Alchemy, QuickNode, drpc), Infura's
// /ws/v3/ path, and a /ws suffix (Ankr). Only the path differs, so every candidate passes
// the same egress checks and reaches the same provider with the same key.
func wsURLCandidates(raw string) []string {
	out := []string{raw}
	add := func(u string) {
		for _, have := range out {
			if have == u {
				return
			}
		}
		out = append(out, u)
	}
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return out
	}
	host, path, _ := strings.Cut(rest, "/")
	path = "/" + path
	if strings.HasPrefix(path, "/v3/") {
		add(scheme + "://" + host + "/ws" + path)
	}
	add(strings.TrimSuffix(raw, "/") + "/ws")
	return out
}

// watchSocketTarget dials the first candidate that accepts a WebSocket and keeps using it.
type watchSocketTarget struct {
	mu   sync.Mutex
	eps  []*egress.RPCEndpoint
	good int
}

func (t *watchSocketTarget) dial(ctx context.Context) (*egress.WSConn, error) {
	t.mu.Lock()
	start := t.good
	t.mu.Unlock()
	var firstErr error
	for i := 0; i < len(t.eps); i++ {
		idx := (start + i) % len(t.eps)
		conn, err := t.eps[idx].DialWebSocket(ctx)
		if err == nil {
			t.mu.Lock()
			t.good = idx
			t.mu.Unlock()
			return conn, nil
		}
		if firstErr == nil {
			firstErr = err
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, firstErr
}

func (t *watchSocketTarget) close() {
	for _, ep := range t.eps {
		ep.Close()
	}
}

func (a *API) watchSocketEndpointInfo(ctx context.Context) (store.RPCProfile, string, error) {
	_, profile, err := a.activeChainProfile(ctx, core.Sepolia)
	if err != nil {
		return store.RPCProfile{}, "", err
	}
	// The Tor route is part of the fingerprint, so turning Tor on, or its address changing,
	// closes a socket that was opened without it (DA-12).
	settings, err := a.store.GetSettings(ctx)
	if err != nil {
		return store.RPCProfile{}, "", err
	}
	route := string(settings.TorMode) + "|" + ownTorAddr(settings)
	if settings.TorMode == store.ModeIncluded {
		st := a.serviceSnapshot(ctx).Services[ServiceTor]
		route += "|" + st.State + "|" + st.Addr
	}
	return profile, fmt.Sprintf("%s|%d|%s|%s", profile.ID, profile.UpdatedAtMs, profile.SecretRef, route), nil
}

func stopContractWatcher(a *API) {
	if a.watchCancel != nil {
		a.watchCancel()
		<-a.watchDone
		a.watchCancel = nil
	}
}

// watchSourcesFor opens the chains the watcher reads: Ethereum Sepolia through the
// active profile and Arbitrum Sepolia through the destination read path. Tests replace it.
func (a *API) watchSourcesFor(ctx context.Context) []*watchChain {
	if a.watchSources != nil {
		return a.watchSources(ctx)
	}
	sepolia := &watchChain{chainID: uint64(core.Sepolia), name: "Ethereum Sepolia", close: func() {}}
	if caller, closeCaller, err := a.openReadOnlyChainRPC(ctx, core.Sepolia); err != nil {
		sepolia.openErr = err
	} else {
		sepolia.source, sepolia.close = callerSource{chainID: uint64(core.Sepolia), call: caller.Call}, closeCaller
	}
	// One verified client per pass: its chain ID is checked once when it opens, not on
	// every read.
	arbitrum := &watchChain{chainID: xchain.ArbitrumSepolia, name: "Arbitrum Sepolia", close: func() {}}
	if client, closeClient, err := a.openDestinationRPC(ctx, xchain.ArbitrumSepolia); err != nil {
		arbitrum.openErr = err
	} else {
		arbitrum.source, arbitrum.close = callerSource{chainID: xchain.ArbitrumSepolia, call: client.Call}, closeClient
	}
	return []*watchChain{sepolia, arbitrum}
}

type callerSource struct {
	chainID uint64
	call    func(ctx context.Context, method string, args ...any) (json.RawMessage, error)
}

func (c callerSource) ChainID() uint64 { return c.chainID }
func (c callerSource) Call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	return c.call(ctx, method, args...)
}

// runWatchOnce is one pass: for each chain due, read the head once, run the rules, then
// write alerts, cursors, baselines and state in one transaction, and notify new alerts.
func (a *API) runWatchOnce(ctx context.Context) error {
	if a.store == nil {
		return nil
	}
	wallet, err := a.store.GetWalletState(ctx)
	if err != nil || wallet == nil {
		return err
	}
	owner := wallet.Address
	w := a.watchRT
	now := a.clock()
	// Chains run side by side, each within the pass's time budget, so a slow chain (such as
	// a first backfill on Ethereum Sepolia) cannot starve another (GMX on Arbitrum Sepolia).
	var wg sync.WaitGroup
	for _, ch := range a.watchSourcesFor(ctx) {
		w.mu.Lock()
		next := w.nextRun[ch.chainID]
		w.mu.Unlock()
		if ctx.Err() != nil || now.Before(next) {
			ch.close()
			continue
		}
		wg.Add(1)
		go func(ch *watchChain) {
			defer wg.Done()
			pass, errs := a.watchChainPass(ctx, ch, owner, now)
			ch.close()
			// The write gets its own short budget: what the reads finished before the pass
			// ran out of time is still saved, with its cursors.
			saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			inserted, saveErr := a.store.SaveWatchPass(saveCtx, pass)
			cancel()
			if saveErr != nil {
				errs = append(errs, saveErr)
			}
			a.recordWatchChain(ch, errs, now)
			if len(pass.Activity) > 0 && saveErr == nil && a.notifier != nil {
				a.notifier.Notify(Notice{Kind: watchActivityNotice, Payload: map[string]any{"chainId": ch.chainID, "count": len(pass.Activity)}})
			}
			for _, al := range inserted {
				if a.notifier != nil {
					a.notifier.Notify(Notice{Kind: watchAlertNotice, Payload: WatchAlertNotice{ID: al.ID, Severity: al.Severity, Kind: al.Kind, Message: al.Message, ChainID: al.ChainID, HoldVenue: al.HoldVenue}})
				}
			}
		}(ch)
	}
	wg.Wait()
	w.mu.Lock()
	w.lastPassMs = now.UnixMilli()
	w.mu.Unlock()
	return nil
}

// watchChainPass runs every rule of one chain and returns what to write. A rule that fails
// records its error and keeps its cursor; the other rules still run.
func (a *API) watchChainPass(ctx context.Context, ch *watchChain, owner core.Address, now time.Time) (store.WatchPass, []error) {
	var pass store.WatchPass
	if ch.openErr != nil || ch.source == nil {
		err := ch.openErr
		if err == nil {
			err = fmt.Errorf("no read profile")
		}
		return pass, []error{err}
	}
	head, err := watch.Head(ctx, ch.source)
	if err != nil {
		return pass, []error{err}
	}
	ch.lastHead = head.Number
	if head.Number < watch.ConfirmDepth {
		return pass, nil
	}
	at := head.Number - watch.ConfirmDepth
	r := &watchPassBuilder{a: a, ch: ch, ctx: ctx, src: ch.source, chain: ch.chainID, owner: owner, ownerKey: owner.Checksum(), head: head, at: at, now: now}
	// The save closes expected payments whose deadline passed (watch_expect.go).
	r.pass.ChainID, r.pass.Owner, r.pass.NowMs = ch.chainID, owner.Checksum(), now.UnixMilli()
	// Position and approval rules run first, so the integrity batch, the largest number of
	// reads, can never use up the time they need.
	switch ch.chainID {
	case uint64(core.Sepolia):
		r.approvals()
		if a.watchRT.due(r.ownerKey+"/leftover", now, 2*watchStateEvery) {
			r.leftoverAllowances()
		}
		if a.watchRT.due(r.ownerKey+"/aave", now, watchStateEvery) {
			r.aaveHealth()
		}
		if a.watchRT.due(r.ownerKey+"/morpho", now, watchStateEvery) {
			r.morphoHealth()
		}
		if a.watchRT.due(r.ownerKey+"/lp", now, watchStateEvery) {
			r.lpRange()
		}
	case xchain.ArbitrumSepolia:
		if a.watchRT.due(r.ownerKey+"/gmx", now, watchStateEvery) {
			r.gmxHealth()
		}
	}
	// Activity runs on every pass, so each new block the WebSocket reports shows up at once.
	r.activity()
	r.integrity()
	return r.pass, r.errs
}

// watchChainDue reports whether a chain is due again already, which recordWatchChain
// sets for a chain that is catching up.
func (a *API) watchChainDue() bool {
	w := a.watchRT
	now := a.clock()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, next := range w.nextRun {
		if !now.Before(next) {
			return true
		}
	}
	return false
}

// recordWatchChain updates a chain's status and backoff after its pass.
func (a *API) recordWatchChain(ch *watchChain, errs []error, now time.Time) {
	w := a.watchRT
	w.mu.Lock()
	defer w.mu.Unlock()
	st := WatchChainStatus{ChainID: ch.chainID, Name: ch.name, Head: ch.lastHead, CheckedMs: now.UnixMilli(), Mode: "polling"}
	interval := w.interval[ch.chainID]
	if interval == 0 {
		interval = watchInterval
	}
	limited := false
	var msgs []string
	for _, e := range errs {
		if watch.IsRateLimit(e) {
			limited = true
		}
		msgs = append(msgs, watchErrorText(e))
	}
	socket := w.socket[ch.chainID]
	switch {
	case limited:
		interval = min(interval*2, watchMaxInterval)
	case socket.Connected:
		interval = watchSocketGap
	case len(errs) == 0:
		interval = watchInterval
	}
	if socket.Connected {
		st.Mode = "websocket"
	} else if socket.Err != nil {
		st.Mode, st.Socket = "polling", "WebSocket unavailable, polling instead: "+watchErrorText(socket.Err)
	}
	w.interval[ch.chainID] = interval
	w.nextRun[ch.chainID] = now.Add(interval - time.Second)
	st.IntervalSec = int(interval / time.Second)
	switch {
	case len(msgs) > 0:
		st.State, st.Error = "degraded", strings.Join(dedupeStrings(msgs), "; ")
	case ch.catchingUp:
		st.State = "catching up"
		// Keep catching up at the normal pace rather than waiting a whole interval.
		w.nextRun[ch.chainID] = now
	default:
		st.State = "up to date"
	}
	w.status[ch.chainID] = st
}

// watchErrorText is an error in words for the status line. It never includes an RPC URL.
func watchErrorText(err error) string {
	var ruleErr watchRuleError
	if errors.As(err, &ruleErr) {
		return "the " + strings.ReplaceAll(ruleErr.rule, "_", " ") + " check: " + watchErrorText(ruleErr.err)
	}
	switch {
	case watch.IsRateLimit(err):
		return "the RPC is rate limiting"
	case err == watch.ErrInconsistent:
		return "the RPC returned inconsistent logs"
	case errors.Is(err, egress.ErrWSHandshake), errors.Is(err, rpc.ErrSubscribe):
		return "the RPC does not offer WebSocket subscriptions"
	case errors.Is(err, egress.ErrWSClosed), errors.Is(err, egress.ErrWSProtocol):
		return "the WebSocket closed; reconnecting"
	}
	if apiErr, ok := err.(*APIError); ok {
		return apiErr.Message
	}
	return "a chain read failed"
}

func dedupeStrings(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// watchPassBuilder collects one chain's alerts, cursors, baselines and state.
type watchPassBuilder struct {
	a        *API
	ctx      context.Context
	src      watch.Source
	chain    uint64
	owner    core.Address
	ownerKey string
	head     watch.Block
	at       uint64 // head - ConfirmDepth: every rule reads at this block
	now      time.Time
	pass     store.WatchPass
	errs     []error
	ch       *watchChain
}

func (r *watchPassBuilder) alert(ruleID, kind string, sev watch.Severity, subject, message, holdVenue, detail, txHash string, block uint64, keyParts ...string) {
	r.pass.Alerts = append(r.pass.Alerts, store.WatchAlert{
		DedupeKey: watch.DedupeKey(r.chain, ruleID, append([]string{r.ownerKey}, keyParts...)...),
		ChainID:   r.chain, Owner: r.ownerKey, RuleID: ruleID, Kind: kind, Severity: string(sev), Subject: subject,
		Block: block, TxHash: txHash, Message: message, HoldVenue: holdVenue, Detail: detail, CreatedMs: r.now.UnixMilli(),
	})
}

func (r *watchPassBuilder) setState(key, value string) {
	r.pass.State = append(r.pass.State, store.WatchState{Owner: r.ownerKey, Key: key, Value: value, UpdatedMs: r.now.UnixMilli()})
}

func (r *watchPassBuilder) deleteState(key string) {
	r.pass.DeleteState = append(r.pass.DeleteState, store.WatchState{Owner: r.ownerKey, Key: key})
}

func (r *watchPassBuilder) fail(rule string, err error) {
	r.errs = append(r.errs, watchRuleError{rule: rule, err: err})
}

// watchRuleError names the rule whose read failed, so the status says which check it was.
type watchRuleError struct {
	rule string
	err  error
}

func (e watchRuleError) Error() string { return e.rule + ": " + e.err.Error() }
func (e watchRuleError) Unwrap() error { return e.err }
