package app

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/execution"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
)

type chainRuntime struct {
	reader   *read.Reader
	registry registry.Registry
	// rpc is the network, or bundled Helios with fee reads sent to the network.
	rpc       chainCaller
	simulator sim.Simulator
	calls     sim.CallsSimulator
	// anvil is the local simulator when one is configured; DeFi simulations use it first (A-10).
	anvil     *sim.AnvilSimulator
	protocols registry.Protocols
	observer  *observe.Observer
	amsterdam bool
	profile   store.RPCProfile
	settings  store.Settings
	config    executionstore.ExecutionConfig
	// snap gives the operation's one host snapshot, for the Tor and simulator
	// addresses. It reads the snapshot only when one of them needs it.
	snap      func() HostSnapshot
	endpoints []*egress.RPCEndpoint
	release   func()
}

func (rt *chainRuntime) close() {
	for _, ep := range rt.endpoints {
		ep.Close()
	}
	rt.endpoints = nil
	if rt.release != nil {
		rt.release()
		rt.release = nil
	}
}

func (a *API) activeChainProfile(ctx context.Context, want core.ChainID) (store.Settings, store.RPCProfile, error) {
	if err := a.requireStore(); err != nil {
		return store.Settings{}, store.RPCProfile{}, err
	}
	if want != 0 {
		if err := want.Validate(); err != nil {
			return store.Settings{}, store.RPCProfile{}, mapChainAPIError(err)
		}
	}
	settings, err := a.store.GetSettings(ctx)
	if err != nil {
		return store.Settings{}, store.RPCProfile{}, err
	}
	if settings.ActiveRPCID == "" {
		return store.Settings{}, store.RPCProfile{}, NewError("rpc_not_configured", "configure and activate an RPC profile first")
	}
	profile, err := a.store.GetRPCProfile(ctx, settings.ActiveRPCID)
	if err != nil {
		return store.Settings{}, store.RPCProfile{}, err
	}
	if err := profile.ChainID.Validate(); err != nil {
		return store.Settings{}, store.RPCProfile{}, mapChainAPIError(err)
	}
	if want != 0 && profile.ChainID != want {
		return store.Settings{}, store.RPCProfile{}, NewError("wrong_chain", "select an RPC profile on the wallet's network")
	}
	return settings, profile, nil
}

func (a *API) useLightClientProfile(ctx context.Context, chainID core.ChainID, ep *egress.RPCEndpoint) bool {
	if a == nil || a.executionStore == nil || ep == nil {
		return false
	}
	if chainID != core.Sepolia || ep.Class() != egress.ClassLoopbackHTTP {
		return false
	}
	cfg, err := a.executionStore.GetExecutionConfig(ctx)
	return err == nil && cfg.HeliosMode == store.ModeOwn
}

func sameRPCProfile(a, b store.RPCProfile) bool {
	return a.ID == b.ID && a.ChainID == b.ChainID && a.UpdatedAtMs == b.UpdatedAtMs &&
		a.SafeOrigin == b.SafeOrigin && a.SecretRef == b.SecretRef
}

// signer asks a runtime to refuse before any provider request: the connected
// wallet must be from on chainID, and a simulator must answer. A typed call has
// no RPC simulation fallback, and its runtime also loads the protocol registry.
// simulateOnly drops the wallet check, for a simulation that nothing signs.
type signer struct {
	from         core.Address
	chainID      core.ChainID
	call         bool
	simulateOnly bool
}

func (a *API) openChain(ctx context.Context, want core.ChainID) (*chainRuntime, error) {
	return a.openChainRuntime(ctx, want, nil, nil)
}

// openReadOnlyChainRPC opens a read-only RPC caller for the active profile on want
// without acquiring the simulator gate (a.chainGate). Background read-only passes such as
// the contract watcher never touch the local Anvil simulator, so they must not block user
// payment reviews or approvals waiting on a.chainGate.
func (a *API) openReadOnlyChainRPC(ctx context.Context, want core.ChainID) (chainCaller, func(), error) {
	settings, profile, err := a.activeChainProfile(ctx, want)
	if err != nil {
		return nil, nil, err
	}
	if a.executionStore == nil {
		return nil, nil, NewError("storage_unavailable", "local execution storage is unavailable")
	}
	cfg, err := a.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		return nil, nil, err
	}
	rt := &chainRuntime{
		settings: settings,
		profile:  profile,
		config:   cfg,
		snap:     a.snapshotAtUse(ctx),
	}
	ok := false
	defer func() {
		if !ok {
			rt.close()
		}
	}()
	if err := a.requireReadyLocalnetCopy(cfg, profile, rt.snap); err != nil {
		return nil, nil, err
	}
	secretURL, err := a.loadChainURL(ctx, profile)
	if err != nil {
		return nil, nil, err
	}
	defer secrets.Wipe(secretURL)
	readURL, readLabel, lightClient, err := a.readEndpoint(ctx, cfg, rt.snap(), profile, string(secretURL))
	if err != nil {
		return nil, nil, err
	}
	ep, err := a.addChainEndpoint(ctx, rt, readURL, readLabel, egress.PurposeRPC)
	if err != nil {
		return nil, nil, err
	}
	readClient, err := rpc.New(ep)
	if err != nil {
		return nil, nil, err
	}
	var caller chainCaller = readClient
	if lightClient && cfg.HeliosMode == store.ModeIncluded {
		netEP, err := a.addChainEndpoint(ctx, rt, string(secretURL), profile.SafeOrigin, egress.PurposeRPC)
		if err != nil {
			return nil, nil, err
		}
		netClient, err := rpc.New(netEP)
		if err != nil {
			return nil, nil, err
		}
		caller = &heliosCaller{helios: readClient, network: netClient}
	}
	ok = true
	return caller, rt.close, nil
}

func (a *API) openChainAtProfile(ctx context.Context, want core.ChainID, expected *store.RPCProfile) (*chainRuntime, error) {
	return a.openChainRuntime(ctx, want, expected, nil)
}

// openChainForPayment opens the runtime that reviews or dispatches p. It
// checks the connected wallet first and then, with the RPC simulation fallback
// off, the simulator, so neither failure sends a request to the provider.
func (a *API) openChainForPayment(ctx context.Context, want core.ChainID, p chain.Payment) (*chainRuntime, error) {
	return a.openChainRuntime(ctx, want, nil, &signer{from: p.From, chainID: p.ChainID})
}

// openChainForCall opens the runtime that reviews or dispatches a typed call from
// from, with the checks of openChainForPayment. The simulator is always probed,
// because call sequences have no RPC fallback.
func (a *API) openChainForCall(ctx context.Context, want core.ChainID, from core.Address) (*chainRuntime, error) {
	return a.openChainRuntime(ctx, want, nil, &signer{from: from, chainID: want, call: true})
}

// openPaymentChain opens the chain at profile for the preflight and simulation of a
// simulate or draft tool. The simulator must answer, as for a review, unless the RPC
// fallback is on; no wallet needs to be connected, because nothing is signed.
func (a *API) openPaymentChain(ctx context.Context, profile store.RPCProfile) (*execution.Coordinator, func(), error) {
	rt, err := a.openChainRuntime(ctx, profile.ChainID, &profile, &signer{chainID: profile.ChainID, simulateOnly: true})
	if err != nil {
		return nil, nil, err
	}
	return a.executionFor(rt), rt.close, nil
}

// openCallChain is the production chain access of one typed call.
func (a *API) openCallChain(ctx context.Context, want core.ChainID, from core.Address) (*execution.Coordinator, func(), error) {
	rt, err := a.openChainForCall(ctx, want, from)
	if err != nil {
		return nil, nil, err
	}
	return a.executionFor(rt), rt.close, nil
}

func (a *API) openChainRuntime(ctx context.Context, want core.ChainID, expected *store.RPCProfile, signing *signer) (*chainRuntime, error) {
	// Each simulator has its own mutex. Hold the desktop gate across the entire
	// operation so other requests cannot observe or overwrite its Anvil snapshot.
	if isBackgroundChain(ctx) {
		// Background work (autopay) never queues: it runs only when the gate is free.
		select {
		case a.chainGate <- struct{}{}:
		default:
			return nil, errChainBusy()
		}
	} else {
		// A user action waits for a running autopay pass. The pass yields before it
		// simulates when a user action is waiting (chainWaiters), and a grant
		// payment that has started simulating is never interrupted.
		// Read-only tracking (receipt polls) is not a user action autopay should yield to.
		waiter := !isPassiveChain(ctx)
		if waiter {
			a.chainWaiters.Add(1)
		}
		var waitStart time.Time
		select {
		case a.chainGate <- struct{}{}:
		default:
			// Logged so a slow user action shows in diagnostics as waiting, not working.
			waitStart = time.Now()
			if waiter {
				logf("chain", "a user action is waiting for another chain operation to finish")
			}
			select {
			case a.chainGate <- struct{}{}:
			case <-ctx.Done():
				if waiter {
					a.chainWaiters.Add(-1)
					logf("chain", "a user action stopped waiting after %s: %v", time.Since(waitStart).Round(time.Millisecond), ctx.Err())
				}
				return nil, ctx.Err()
			}
		}
		if waiter {
			a.chainWaiters.Add(-1)
			if !waitStart.IsZero() {
				logf("chain", "a user action waited %s for the chain", time.Since(waitStart).Round(time.Millisecond))
			}
		}
	}
	rt := &chainRuntime{release: a.gateRelease(chainHolder())}
	ok := false
	defer func() {
		if !ok {
			rt.close()
		}
	}()

	settings, profile, err := a.activeChainProfile(ctx, want)
	if err != nil {
		return nil, err
	}
	if expected != nil && !sameRPCProfile(profile, *expected) {
		return nil, NewError("rpc_changed", "The authorized RPC profile changed. Try again.")
	}
	if signing != nil && !signing.simulateOnly {
		if err := a.checkSigner(ctx, signing.from, signing.chainID); err != nil {
			return nil, err
		}
	}
	rt.settings, rt.profile = settings, profile
	if a.executionStore == nil {
		return nil, NewError("storage_unavailable", "local execution storage is unavailable")
	}
	cfg, err := a.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		return nil, err
	}
	rt.config = cfg
	rt.snap = a.snapshotAtUse(ctx)
	if err := a.requireReadyLocalnetCopy(cfg, profile, rt.snap); err != nil {
		return nil, err
	}
	router := sim.RouterConfig{AllowRPCFallback: cfg.AllowRPCSimulationFallback, AllowRPCCalls: a.onMobile()}
	// A bundled simulator that is not ready leaves chain reads working. Only
	// the simulation step fails, or uses the provider when the fallback is on.
	// Only the bundled simulator reads the host snapshot here.
	var simSnap HostSnapshot
	if cfg.SimMode == store.ModeIncluded {
		simSnap = rt.snap()
	}
	simURL, simNotReady := a.simAnvilURL(ctx, cfg, simSnap)
	var anvilEndpoint *egress.RPCEndpoint
	switch {
	case simNotReady != nil:
		router.AnvilMissing = simNotReady
	case simURL != "" && (a.simRelay == nil || !a.simRelay.Available()):
		router.AnvilMissing = sim.ErrRelayUnavailable
	case simURL != "" && simURL == profile.SafeOrigin:
		return nil, NewError("invalid_execution_config", "the simulator must be a separate local Anvil node")
	case simURL != "":
		anvilEndpoint, err = a.addChainEndpoint(ctx, rt, simURL, "", egress.PurposeSim)
		if err != nil {
			return nil, err
		}
	}
	// A call draft needs Anvil, except on mobile, where the provider runs call sequences
	// too when the fallback is on (docs/design/mobile.md, section 4).
	if signing != nil && ((signing.call && !router.AllowRPCCalls) || !router.AllowRPCFallback) && a.simOverride == nil {
		if err := simulatorReady(ctx, router.AnvilMissing, anvilEndpoint); err != nil {
			return nil, err
		}
	}
	secretURL, err := a.loadChainURL(ctx, profile)
	if err != nil {
		return nil, err
	}
	defer secrets.Wipe(secretURL)
	readURL, readLabel, lightClient, err := a.readEndpoint(ctx, cfg, rt.snap(), profile, string(secretURL))
	if err != nil {
		return nil, err
	}
	ep, err := a.addChainEndpoint(ctx, rt, readURL, readLabel, egress.PurposeRPC)
	if err != nil {
		return nil, err
	}
	readClient, err := rpc.New(ep)
	if err != nil {
		return nil, err
	}
	rt.rpc = readClient
	if lightClient && cfg.HeliosMode == store.ModeIncluded {
		// Bundled Helios does not answer fee reads, so they go to the network.
		netEP, err := a.addChainEndpoint(ctx, rt, string(secretURL), profile.SafeOrigin, egress.PurposeRPC)
		if err != nil {
			return nil, err
		}
		netClient, err := rpc.New(netEP)
		if err != nil {
			return nil, err
		}
		rt.rpc = &heliosCaller{helios: readClient, network: netClient}
	}
	chainID := profile.ChainID
	opts := read.DefaultProfileOptions(chainID, lightClient)
	opts.Clock = a.clock
	// A plain local chain holds none of the listed token contracts (design 7).
	opts.SkipUndeployedTokens = chainID == core.Anvil
	rt.reader, err = read.NewReader(rt.rpc, chainID, opts)
	if err != nil {
		return nil, err
	}
	rt.registry, err = registry.Load(chainID)
	if err != nil {
		return nil, err
	}
	if signing != nil && signing.call {
		if rt.protocols, err = registry.LoadProtocols(chainID); err != nil {
			return nil, err
		}
	}
	rt.observer, err = observe.New(rt.rpc)
	if err != nil {
		return nil, err
	}
	rt.amsterdam, err = verifiedAmsterdam(ctx, rt.rpc)
	if err != nil {
		return nil, mapChainAPIError(err)
	}

	anvil := sim.AnvilConfig{
		ChainID:                chainID,
		Amsterdam:              rt.amsterdam,
		AllowAccessListWarming: cfg.AllowRPCSimulationFallback,
	}
	if anvilEndpoint != nil {
		if simURL == ep.SafeOrigin() {
			return nil, NewError("invalid_execution_config", "the simulator must be a separate local Anvil node")
		}
		anvil.AnvilEndpoint, anvil.Relay = anvilEndpoint, a.simRelay
	}
	var upstream *egress.RPCEndpoint
	if anvil.AnvilEndpoint != nil || router.AllowRPCFallback {
		upstream, err = a.addChainEndpoint(ctx, rt, string(secretURL), profile.SafeOrigin, egress.PurposeSim)
		if err != nil {
			return nil, err
		}
		anvil.UpstreamSimEndpoint = upstream
	}
	if anvil.AnvilEndpoint != nil {
		rt.anvil, err = sim.NewAnvilSimulator(anvil)
		if err != nil {
			return nil, err
		}
		router.Anvil = rt.anvil
	}
	if router.AllowRPCFallback {
		router.RPCV1, err = sim.NewRPCV1Simulator(sim.RPCV1Config{ChainID: chainID, Endpoint: upstream, Amsterdam: rt.amsterdam})
		if err != nil {
			return nil, err
		}
	}
	simulator := sim.NewRouter(router)
	rt.simulator, rt.calls = simulator, simulator
	if a.simOverride != nil {
		rt.simulator = a.simOverride
	}
	ok = true
	return rt, nil
}

// onMobile reports a phone host (docs/design/mobile.md), which has no local Anvil.
func (a *API) onMobile() bool {
	if a.host == nil {
		return false
	}
	p := a.host.Platform()
	return p == "ios" || p == "android"
}

// simulatorReady refuses a payment that no simulator can check while the RPC
// simulation fallback is off. Its error chain matches the router's refusal.
func simulatorReady(ctx context.Context, missing error, anvil *egress.RPCEndpoint) error {
	cause := missing
	switch {
	case anvil != nil:
		cause = sim.ProbeAnvil(ctx, anvil)
	case cause == nil:
		cause = sim.ErrAnvilNotConfigured
	}
	if cause == nil {
		return nil
	}
	return fmt.Errorf("%w: %w: %w", sim.ErrUnavailable, sim.ErrRPCFallbackDisabled, cause)
}

func verifiedAmsterdam(ctx context.Context, caller read.Caller) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, rpcRequestTimeout)
	defer cancel()
	raw, err := caller.Call(ctx, "eth_getBlockByNumber", "latest", false)
	if err != nil {
		return false, err
	}
	if _, err := read.VerifyHeaderJSON(raw); err != nil {
		return false, err
	}
	var forks struct {
		BlockAccessListHash *string `json:"blockAccessListHash"`
	}
	if err := json.Unmarshal(raw, &forks); err != nil {
		return false, read.ErrBadResponse
	}
	// Anvil's Amsterdam headers carry the block access list hash without a slot number.
	return forks.BlockAccessListHash != nil, nil
}

func (a *API) loadChainURL(ctx context.Context, profile store.RPCProfile) ([]byte, error) {
	if a.secrets == nil {
		a.updateKeychainStatus(secrets.ErrUnavailable)
		return nil, mapKeychainAPIError(secrets.ErrUnavailable)
	}
	sec, err := a.secrets.Get(ctx, profile.SecretRef)
	a.updateKeychainStatus(err)
	if err != nil {
		return nil, mapKeychainAPIError(err)
	}
	defer sec.Zero()
	return sec.Bytes(), nil
}

func (a *API) addChainEndpoint(ctx context.Context, rt *chainRuntime, rawURL, label string, purpose egress.Purpose) (*egress.RPCEndpoint, error) {
	tor, err := a.torForRPC(ctx, rt.snap, rawURL)
	if err != nil {
		return nil, err
	}
	ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL:           rawURL,
		DestinationLabel: label,
		Journal:          a.journal,
		TorSOCKS:         tor,
	}, purpose)
	if err != nil {
		return nil, mapEgressAPIError(err)
	}
	rt.endpoints = append(rt.endpoints, ep)
	return ep, nil
}

func (a *API) executionFor(rt *chainRuntime) *execution.Coordinator {
	return &execution.Coordinator{
		Store: a.executionStore, Reader: rt.reader, Registry: rt.registry,
		Simulator: rt.simulator, Observer: rt.observer, Amsterdam: rt.amsterdam,
		Calls: a.executionStore, CallSimulator: rt.calls, Protocols: rt.protocols,
	}
}
