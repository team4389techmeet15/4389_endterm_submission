package app

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/railgun"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// Background Railgun engine (DA-54). When the host can show a hidden in-app web view,
// the app keeps one engine page running for the connected account's private wallet. It
// syncs on its own, so the balance stays current and a transfer only catches up the
// latest blocks before it proves. Shield and transfer transactions are built by that
// engine, decoded and confirmed here, and sent by the browser wallet as a plain
// RailgunSend. Without the host port the tab flow of railgun_ops.go is used.

const (
	// railgunEngineConnect is how long a started engine has to claim its session before
	// the app tries again.
	railgunEngineConnect = 45 * time.Second
	// railgunEngineRetry is the pause after an engine failed to start.
	railgunEngineRetry = 2 * time.Minute
	// railgunEngineWait is how long a shield or transfer waits for a starting engine
	// before it falls back to the browser tab.
	railgunEngineWait = 20 * time.Second
	// railgunEngineCommand bounds one shield build or transfer proof. A transfer proof runs
	// single-threaded (the bridge CSP allows no workers) after a catch-up sync of at most
	// railgun.ts transferSyncBudget, so it gets well beyond that: 30 minutes.
	railgunEngineCommand = 30 * time.Minute
)

type railgunEngineBridge interface {
	StartEngine(walletbridge.EngineRequest) (string, error)
	StopEngine()
	EngineRunning() bool
	EngineStatus() walletbridge.EngineStatus
	RunEngine(context.Context, walletbridge.EngineCommand) (walletbridge.EngineReply, error)
}

type railgunEngineState struct {
	mu        sync.Mutex
	key       string // owner, RPC profile and network settings the engine runs with
	triedKey  string // last settings key attempted; resets failure backoff when settings change
	owner     string
	startedAt time.Time
	retryAt   time.Time
	failures  int
	starting  bool
	syncing   bool
	// gen counts stops. A start that finishes after a stop is undone, so it never keeps
	// settings read before the change.
	gen uint64
}

var errRailgunEngineUnsupported = errors.New("railgun: no background engine on this host")

// errRailgunEngineFallback means the engine could not take the command; the caller uses
// the browser-tab flow instead.
var errRailgunEngineFallback = errors.New("railgun: background engine busy or stopped")

func (a *API) railgunEnginePorts() (railgunEngineBridge, EngineHost, bool) {
	eb, ok1 := a.actionBridge.(railgunEngineBridge)
	host, ok2 := a.browser.(EngineHost)
	if !ok1 || !ok2 || a.walletBridge == nil || !a.walletBridge.Available() {
		return nil, nil, false
	}
	return eb, host, true
}

// ensureRailgunEngine starts the background engine for the connected account's private
// wallet on Sepolia, or restarts it when the account, the RPC profile, the Railgun network
// settings or the Tor setting changed, so the engine never uses settings the user has
// since turned off. It returns quickly when the engine already runs or is starting.
func (a *API) ensureRailgunEngine(ctx context.Context) error {
	eb, host, ok := a.railgunEnginePorts()
	if !ok || a.secrets == nil || a.store == nil {
		return errRailgunEngineUnsupported
	}
	if on, err := a.store.RailgunEnabled(ctx); err != nil || !on {
		// Private payments are off: no engine.
		a.stopRailgunEngine()
		return errRailgunEngineUnsupported
	}
	scope, err := a.grantScope(ctx)
	if err != nil || scope.profile.ChainID != core.Sepolia {
		// No connected account or another network: no engine.
		a.stopRailgunEngine()
		return errRailgunEngineUnsupported
	}
	owner := scope.owner.Checksum()
	w, err := a.store.GetRailgunWallet(ctx, uint64(core.Sepolia), owner)
	if errors.Is(err, store.ErrNotFound) {
		a.stopRailgunEngine()
		return errRailgunEngineUnsupported
	}
	if err != nil {
		return err
	}
	settings, err := a.store.GetRailgunSettings(ctx)
	if err != nil {
		return err
	}
	appSettings, err := a.store.GetSettings(ctx)
	if err != nil {
		return err
	}
	torRoute := string(appSettings.TorMode) + "|" + ownTorAddr(appSettings)
	if appSettings.TorMode == store.ModeIncluded {
		st := a.serviceSnapshot(ctx).Services[ServiceTor]
		torRoute += "|" + st.State + "|" + st.Addr
	}
	key := strings.Join([]string{owner, scope.profile.ID, strconv.FormatInt(scope.profile.UpdatedAtMs, 10),
		settings.POIURL, strconv.FormatBool(settings.IndexerEnabled), torRoute}, "|")
	now := a.clock()

	// Decide under the lock; do the slow work (Keychain, proxy, native view) outside it.
	a.rgEngine.mu.Lock()
	if a.rgEngine.starting {
		a.rgEngine.mu.Unlock()
		return nil
	}
	if a.rgEngine.key != "" && a.rgEngine.key != key {
		// Settings, RPC profile, account, or Tor route changed: stop any engine running
		// under the old route before attempting a restart so clearnet traffic cannot
		// continue if the new route is not ready yet.
		a.rgEngine.mu.Unlock()
		a.stopRailgunEngine()
		a.rgEngine.mu.Lock()
		if a.rgEngine.starting {
			a.rgEngine.mu.Unlock()
			return nil
		}
	}
	if a.rgEngine.triedKey != key {
		a.rgEngine.failures = 0
		a.rgEngine.retryAt = time.Time{}
	}
	if a.rgEngine.key == key {
		if eb.EngineRunning() {
			a.rgEngine.failures = 0
			a.rgEngine.mu.Unlock()
			return nil
		}
		if now.Sub(a.rgEngine.startedAt) < railgunEngineConnect {
			a.rgEngine.mu.Unlock()
			return nil
		}
		// Started but never connected (or stopped polling): back off before the next try.
		if !a.rgEngine.startedAt.IsZero() && a.rgEngine.retryAt.Before(a.rgEngine.startedAt) {
			a.rgEngine.failures++
			a.rgEngine.retryAt = now.Add(railgunEngineBackoff(a.rgEngine.failures))
		}
	}
	if now.Before(a.rgEngine.retryAt) {
		a.rgEngine.mu.Unlock()
		return errRailgunEngineUnsupported
	}
	a.rgEngine.starting = true
	a.rgEngine.triedKey = key
	gen := a.rgEngine.gen
	a.rgEngine.mu.Unlock()

	err = a.startRailgunEngine(ctx, eb, host, scope, w, settings, owner)
	a.rgEngine.mu.Lock()
	a.rgEngine.starting = false
	if err == nil && a.rgEngine.gen != gen {
		// Stopped while starting (settings changed, account disconnected): undo; the next
		// tick starts with current settings.
		a.rgEngine.mu.Unlock()
		eb.StopEngine()
		host.CloseEnginePage()
		return nil
	}
	if err != nil {
		a.rgEngine.failures++
		a.rgEngine.retryAt = now.Add(railgunEngineBackoff(a.rgEngine.failures))
	} else {
		a.rgEngine.key, a.rgEngine.owner, a.rgEngine.startedAt = key, owner, now
	}
	a.rgEngine.mu.Unlock()
	return err
}

// railgunEngineBackoff grows the pause between failed engine starts: 2, 4, 8, then 15
// minutes.
func railgunEngineBackoff(failures int) time.Duration {
	d := railgunEngineRetry
	for i := 1; i < failures && d < 15*time.Minute; i++ {
		d *= 2
	}
	return min(d, 15*time.Minute)
}

func (a *API) startRailgunEngine(ctx context.Context, eb railgunEngineBridge, host EngineHost, scope grantScope,
	w store.RailgunWallet, settings store.RailgunSettings, owner string) error {
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		return err
	}
	keys, err := a.railgunKeys(ctx, core.Sepolia, scope.owner)
	if err != nil {
		return err
	}
	defer keys.Zero()
	proxy, err := a.newRailgunProxy(ctx, scope, settings)
	if err != nil {
		return err
	}
	req := walletbridge.EngineRequest{
		ChainID: core.Sepolia, WalletID: railgunWalletID(w.ViewingPublicKey), ViewingKey: keys.Viewing,
		SpendingPublicKey: w.SpendingPublicKey, Tokens: railgunTokens(reg), Proxy: proxy,
		OnReport: func(ctx context.Context, r walletbridge.RailgunResult) {
			if err := a.rememberRailgunState(ctx, owner, r); err != nil {
				logCause("railgun engine report", err)
			}
		},
	}
	if w.SpendingPublicKey == "" {
		// Sent once so the engine can report the spending public key.
		sk := keys.Spending
		req.SpendingKey = &sk
		defer clear(sk[:])
	}
	url, err := eb.StartEngine(req)
	clear(req.ViewingKey[:])
	if err != nil {
		_ = proxy.Close()
		return err
	}
	if err := host.OpenEnginePage(ctx, url); err != nil {
		eb.StopEngine()
		return err
	}
	return nil
}

// stopRailgunEngine stops the engine and closes its page.
func (a *API) stopRailgunEngine() {
	eb, host, ok := a.railgunEnginePorts()
	a.rgEngine.mu.Lock()
	running := a.rgEngine.key != "" || a.rgEngine.starting
	a.rgEngine.key, a.rgEngine.triedKey, a.rgEngine.owner = "", "", ""
	a.rgEngine.failures = 0
	a.rgEngine.retryAt = time.Time{}
	a.rgEngine.gen++
	a.rgEngine.mu.Unlock()
	if ok && running {
		eb.StopEngine()
		host.CloseEnginePage()
	}
}

// railgunEngineTick keeps the engine running; the execution tracker calls it.
func (a *API) railgunEngineTick(ctx context.Context) {
	if _, _, ok := a.railgunEnginePorts(); !ok || ctx.Err() != nil || a.lifetime.Err() != nil {
		return
	}
	pass, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := a.ensureRailgunEngine(pass); err != nil && !errors.Is(err, errRailgunEngineUnsupported) {
		logCause("railgun engine", err)
	}
}

// railgunEngineReady starts the engine if needed and waits up to wait for it to connect.
func (a *API) railgunEngineReady(ctx context.Context, wait time.Duration) (railgunEngineBridge, bool) {
	eb, _, ok := a.railgunEnginePorts()
	if !ok || a.ensureRailgunEngine(ctx) != nil {
		return nil, false
	}
	deadline := time.Now().Add(wait)
	for !eb.EngineRunning() {
		if time.Now().After(deadline) {
			return nil, false
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-time.After(250 * time.Millisecond):
		}
	}
	return eb, true
}

// syncRailgunEngineSoon asks a running engine for a sync, unless one is already under way.
func (a *API) syncRailgunEngineSoon() {
	eb, _, ok := a.railgunEnginePorts()
	if !ok || !eb.EngineRunning() {
		return
	}
	a.rgEngine.mu.Lock()
	if a.rgEngine.syncing {
		a.rgEngine.mu.Unlock()
		return
	}
	a.rgEngine.syncing = true
	a.rgEngine.mu.Unlock()
	go func() {
		defer func() {
			a.rgEngine.mu.Lock()
			a.rgEngine.syncing = false
			a.rgEngine.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(a.lifetime, railgunEngineCommand)
		defer cancel()
		if _, err := eb.RunEngine(ctx, walletbridge.EngineCommand{Kind: walletbridge.EngineSync}); err != nil {
			logCause("railgun engine sync", err)
		}
	}()
}

// railgunViaEngine builds a shield or transfer in the background engine, reviews it,
// and opens the browser wallet to send exactly the reviewed calls.
func (a *API) railgunViaEngine(ctx context.Context, eb railgunEngineBridge, scope grantScope, browser string,
	br walletbridge.RailgunRequest, summary railgunSummary, keys railgun.Keys) (RailgunOperationResponse, error) {
	cmd := walletbridge.EngineCommand{Token: br.Token, BaseToken: br.BaseToken, Amount: br.Amount, From: br.From}
	switch br.Action {
	case walletbridge.RailgunShield:
		cmd.Kind = walletbridge.EngineShield
		shieldKey := railgunShieldKey(keys.Viewing)
		cmd.ShieldKey = &shieldKey
		defer clear(shieldKey[:])
	case walletbridge.RailgunTransfer:
		cmd.Kind = walletbridge.EngineTransfer
		sk := keys.Spending
		cmd.SpendingKey, cmd.Recipient = &sk, br.Recipient
		defer clear(sk[:])
	default:
		return RailgunOperationResponse{}, NewError("railgun_invalid_request", "The private wallet request is not valid.")
	}
	runCtx, cancel := context.WithTimeout(ctx, railgunEngineCommand)
	reply, err := eb.RunEngine(runCtx, cmd)
	cancel()
	if err != nil {
		var cmdErr *walletbridge.ErrEngineCommand
		switch {
		case errors.As(err, &cmdErr) && cmdErr.Code == "railgun_sync_incomplete":
			return RailgunOperationResponse{}, NewError("railgun_sync_incomplete", "The private balance is still syncing. Try again when the sync has finished.")
		case errors.As(err, &cmdErr):
			return RailgunOperationResponse{}, NewError("railgun_engine_failed", "The Railgun engine could not build the transaction ("+cmdErr.Code+").")
		case errors.Is(err, walletbridge.ErrEngineBusy), errors.Is(err, walletbridge.ErrEngineUnavailable):
			return RailgunOperationResponse{}, errRailgunEngineFallback
		case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
			// Our own limit, not the caller's: say what happened. Nothing was signed.
			return RailgunOperationResponse{}, NewError("railgun_proof_timeout",
				"Building the private transaction took longer than 30 minutes, so nothing was sent. Keep Access Layer open and try again; a busy or slow Mac can make the proof slow.")
		default:
			return RailgunOperationResponse{}, NewError("railgun_engine_unavailable", "The Railgun engine stopped. Try again in a moment.")
		}
	}
	approved, err := a.reviewRailgun(ctx, summary, reply.Calls)
	if err != nil || !approved {
		return RailgunOperationResponse{}, NewError("approval_declined", "The private wallet transaction was not sent.")
	}
	settings, err := a.store.GetRailgunSettings(ctx)
	if err != nil {
		return RailgunOperationResponse{}, err
	}
	proxy, err := a.newRailgunProxy(ctx, scope, settings)
	if err != nil {
		return RailgunOperationResponse{}, err
	}
	bridge, ok := a.actionBridge.(railgunBridge)
	if !ok {
		_ = proxy.Close()
		return RailgunOperationResponse{}, NewError("bridge_unavailable", "The browser wallet bridge is unavailable.")
	}
	op, err := bridge.StartRailgun(ctx, browser, walletbridge.RailgunRequest{
		Action: walletbridge.RailgunSend, ChainID: core.Sepolia, From: br.From, Calls: reply.Calls, Proxy: proxy,
	})
	if err != nil {
		_ = proxy.Close()
		if errors.Is(err, walletbridge.ErrInvalidRailgunRequest) {
			return RailgunOperationResponse{}, NewError("railgun_invalid_request", "The private wallet request is not valid.")
		}
		return RailgunOperationResponse{}, toBridgeAPIError(err)
	}
	return RailgunOperationResponse{Operation: WalletOperationInfo{
		OperationID: op.OperationID, Kind: string(op.Kind), MatchingCode: op.MatchingCode,
		TargetChainID: uint64(op.TargetChainID), ExpiresAtMs: op.ExpiresAt.UnixMilli(),
	}}, nil
}
