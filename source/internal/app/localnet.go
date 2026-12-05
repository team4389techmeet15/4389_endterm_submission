package app

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strconv"
	"strings"
	"time"

	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
)

// The local test network is a plain chain 31337 that the helper host runs on
// one saved port, with a saved state file and no fork (design 7). It runs
// while its network is active. MetaMask stores its address, so the app never
// moves the port by itself (lead decision 6): only a Reset the user approves
// moves it, when another program holds it (ruling 24).

const (
	// localnetStartWait bounds the wait for the service when the preset
	// starts it.
	localnetStartWait = 30 * time.Second
	// localnetPollInterval is the pause between snapshots during that wait.
	localnetPollInterval = 100 * time.Millisecond
	// localnetTestETHWei is what "Add test ETH" adds: 10 ETH. It is a UI
	// constant, not a measurement.
	localnetTestETHWei = "10000000000000000000"
	localnetLabel      = "Local test network"
	localnetNotice     = "A private test chain on this Mac. Its ETH has no value."
)

var (
	errLocalnetOnly     = NewError("localnet_only", "This works only on the local test network that comes with Access Layer, while it is the active network.")
	errLocalnetNotReady = NewError("localnet_not_ready", "The local test network on this Mac is not ready yet. Wait a moment and try again.")
)

// localnetOrigin is the address of the bundled service on port.
func localnetOrigin(port int) string { return "http://127.0.0.1:" + strconv.Itoa(port) }

// isBundledLocalnet reports whether p is the bundled local test network's
// profile: chain 31337 on the saved port.
func isBundledLocalnet(cfg executionstore.ExecutionConfig, p store.RPCProfile, has bool) bool {
	return has && cfg.LocalnetPort != 0 && p.ChainID == core.Anvil && p.SafeOrigin == localnetOrigin(cfg.LocalnetPort)
}

// localnetOn reports whether the service should run: its network is active,
// or the preset is starting it.
func (a *API) localnetOn(cfg executionstore.ExecutionConfig, active store.RPCProfile, has bool) bool {
	return a.localnetPending.Load() || isBundledLocalnet(cfg, active, has)
}

// localnetPlan is the service's apply. Port 0 lets the host pick the first
// port, which the app then saves.
func (a *API) localnetPlan(cfg executionstore.ExecutionConfig, active store.RPCProfile, has bool) ServiceApply {
	if !a.localnetOn(cfg, active, has) {
		return ServiceApply{Service: ServiceLocalnet}
	}
	return ServiceApply{Service: ServiceLocalnet, On: true, Port: cfg.LocalnetPort, ForkMode: cfg.LocalnetMode == executionstore.LocalnetMainnetCopy}
}

// activateLocalnet starts the bundled service, saves its port, and makes its
// network active after the RPC test and the native dialog of every network.
func (a *API) activateLocalnet(ctx context.Context) (ActivateRPCResponse, error) {
	if a.helperHost == nil {
		return ActivateRPCResponse{}, NewError("helper_unavailable", "This copy of Access Layer has no background helper.")
	}
	a.activateMu.Lock()
	defer a.activateMu.Unlock()

	port, done, err := a.startLocalnet(ctx, false)
	defer done()
	if err != nil {
		return ActivateRPCResponse{}, err
	}
	origin := localnetOrigin(port)
	profile := store.RPCProfile{Label: localnetLabel, ChainID: core.Anvil, SafeOrigin: origin}
	profiles, err := a.store.ListRPCProfiles(ctx)
	if err != nil {
		return ActivateRPCResponse{}, err
	}
	for _, p := range profiles {
		if p.ChainID == core.Anvil && p.SafeOrigin == origin {
			profile.ID, profile.Label, profile.CreatedAtMs = p.ID, p.Label, p.CreatedAtMs
			break
		}
	}
	rawURL := []byte(origin)
	if _, err := a.probeRPCURL(ctx, rawURL, origin, core.Anvil); err != nil {
		return ActivateRPCResponse{}, err
	}
	stBefore, err := a.store.GetSettings(ctx)
	if err != nil {
		return ActivateRPCResponse{}, err
	}
	confirmed, err := a.prompter.Confirm(ctx, rpcActivationConfirm(core.Anvil, origin, stBefore, profile.ID, true, localnetNotice))
	if err != nil {
		return ActivateRPCResponse{}, NewError("prompt_failed", "confirmation dialog failed")
	}
	if !confirmed {
		return ActivateRPCResponse{Activated: false}, nil
	}
	now := a.clock().UnixMilli()
	if profile.ID == "" {
		if profile.ID, err = newOpaqueID("rpc_"); err != nil {
			return ActivateRPCResponse{}, err
		}
		profile.CreatedAtMs = now
	}
	profile.UpdatedAtMs = now
	saved, err := a.saveRPCProfile(ctx, profile, rawURL, true)
	if err != nil {
		return ActivateRPCResponse{}, err
	}
	stAfter, err := a.store.GetSettings(ctx)
	if err != nil {
		return ActivateRPCResponse{}, err
	}
	view := toRPCProfileView(saved, stAfter.ActiveRPCID)
	return ActivateRPCResponse{Activated: true, Profile: &view}, nil
}

// startLocalnet starts the bundled service and waits until it is ready. A
// pending flag keeps the plan on until done runs, so the worker cannot stop
// the service before its network is active, and the start goes through the
// sync like every other apply (ruling 23). With movePort, the saved port is
// cleared and the start also resets the state (ruling 24). It returns the
// service's port. done clears the flag and syncs; the caller always runs it.
func (a *API) startLocalnet(ctx context.Context, movePort bool) (int, func(), error) {
	a.serviceMu.Lock()
	a.localnetPending.Store(true)
	done := func() {
		a.serviceMu.Lock()
		a.localnetPending.Store(false)
		_ = a.syncServicesLocked(ctx)
		a.serviceMu.Unlock()
		a.kickServices()
	}
	var err error
	if movePort {
		err = a.resetLocalnetLocked(ctx, true)
	} else {
		// Another service's failed apply does not stop this start.
		_ = a.syncServicesLocked(ctx)
		if last, ok := a.appliedPlans[ServiceLocalnet]; !ok || !last.On {
			err = errLocalnetNotReady
		}
	}
	a.serviceMu.Unlock()
	if err != nil {
		return 0, done, errLocalnetNotReady
	}
	cfg, err := a.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		return 0, done, err
	}

	wait := a.localnetWait
	if wait <= 0 {
		wait = localnetStartWait
	}
	deadline := time.Now().Add(wait)
	restarted := false
	for {
		snap, err := a.helperHost.Snapshot(ctx)
		if err == nil {
			st := snap.Services[ServiceLocalnet]
			switch {
			case st.State == "ready":
				port, ok := localnetAddrPort(st.Addr)
				if !ok || (cfg.LocalnetPort != 0 && port != cfg.LocalnetPort) {
					return 0, done, errLocalnetNotReady
				}
				if cfg.LocalnetPort == 0 {
					if err := a.saveLocalnetPort(ctx, port); err != nil {
						return 0, done, err
					}
				}
				return port, done, nil
			case st.State == "stopped" && st.Reason == "port_taken":
				return 0, done, NewError("localnet_not_ready", "Another program uses the local test network's port. Reset the local test network to move it to a free port.")
			case st.State == "stopped" && st.Reason == "restart_limit" && !restarted:
				// An equal apply does nothing after a crash, so restart it once.
				restarted = true
				if err := a.helperHost.Restart(ctx, ServiceLocalnet); err != nil {
					return 0, done, errLocalnetNotReady
				}
				continue
			case st.State == "missing" || (st.State == "stopped" && st.Reason != "exited"):
				return 0, done, NewError("localnet_not_ready", serviceMessage(ServiceLocalnet, st))
			}
		}
		if time.Now().After(deadline) {
			return 0, done, NewError("localnet_not_ready", "The local test network on this Mac did not start in time. Try again.")
		}
		select {
		case <-ctx.Done():
			return 0, done, ctx.Err()
		case <-time.After(localnetPollInterval):
		}
	}
}

// localnetAddrPort returns the port of a literal 127.0.0.1 address.
func localnetAddrPort(addr string) (int, bool) {
	if egress.ValidateLoopbackAddr(addr) != nil {
		return 0, false
	}
	rest, ok := strings.CutPrefix(addr, "127.0.0.1:")
	if !ok {
		return 0, false
	}
	port, err := strconv.Atoi(rest)
	return port, err == nil && port >= 1024 && port <= 65535
}

// saveLocalnetPort saves the port the host picked and records that the host
// already runs the service there, so the next sync does not restart it.
func (a *API) saveLocalnetPort(ctx context.Context, port int) error {
	a.serviceMu.Lock()
	defer a.serviceMu.Unlock()
	cfg, err := a.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		return err
	}
	cfg.LocalnetPort = port
	if err := a.executionStore.SetExecutionConfig(ctx, cfg); err != nil {
		return err
	}
	if last, ok := a.appliedPlans[ServiceLocalnet]; ok && last.On && last.Port == 0 {
		last.Port = port
		a.appliedPlans[ServiceLocalnet] = last
	}
	return nil
}

// resetLocalnetLocked sends the service's plan with ResetState, so the host
// deletes the saved state before it starts the service again. With movePort
// it first clears the saved port. It records the plan without ResetState as
// applied: the host deletes the state only for the first start of that apply,
// and a new host must not delete it again. The caller holds serviceMu.
func (a *API) resetLocalnetLocked(ctx context.Context, movePort bool) error {
	if movePort {
		cfg, err := a.executionStore.GetExecutionConfig(ctx)
		if err != nil {
			return err
		}
		cfg.LocalnetPort = 0
		if err := a.executionStore.SetExecutionConfig(ctx, cfg); err != nil {
			return err
		}
	}
	plans, err := a.servicePlans(ctx)
	if err != nil {
		return err
	}
	plan := plans[ServiceLocalnet]
	if !plan.On {
		return errLocalnetOnly
	}
	reset := plan
	if plan.ForkMode {
		if err := a.executionStore.DeleteCopyState(ctx); err != nil {
			return err
		}
		a.closeLocalnetCopyLocked()
		a.clearLocalnetCopyFailureLocked()
		a.localnetCopy.restarted.Store(true)
		if !movePort && a.appliedPlans[ServiceLocalnet] == plan {
			return a.helperHost.Restart(ctx, ServiceLocalnet)
		}
	} else {
		reset.ResetState = true
	}
	if a.appliedPlans == nil {
		a.appliedPlans = make(map[ServiceName]ServiceApply, len(AllServices))
	}
	if err := a.helperHost.Apply(ctx, reset); err != nil {
		delete(a.appliedPlans, ServiceLocalnet)
		return err
	}
	a.appliedPlans[ServiceLocalnet] = plan
	return nil
}

// bundledLocalnetProfile returns the active network when it is the bundled
// local test network.
func (a *API) bundledLocalnetProfile(ctx context.Context) (store.RPCProfile, executionstore.ExecutionConfig, error) {
	settings, err := a.store.GetSettings(ctx)
	if err != nil {
		return store.RPCProfile{}, executionstore.ExecutionConfig{}, err
	}
	cfg, err := a.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		return store.RPCProfile{}, executionstore.ExecutionConfig{}, err
	}
	active, has := a.activeProfile(ctx, settings)
	if !isBundledLocalnet(cfg, active, has) {
		return store.RPCProfile{}, cfg, errLocalnetOnly
	}
	return active, cfg, nil
}

// ResetLocalnetRequest has no fields.
type ResetLocalnetRequest struct{}

// ResetLocalnet deletes the saved state of the local test network after a
// native dialog. The dialog tells the user to clear MetaMask's activity for
// the network, so that its nonces match. When another program holds the
// saved port, the reset also moves the service to a free port and updates
// its network (ruling 24).
func (a *API) ResetLocalnet(ctx context.Context, _ ResetLocalnetRequest) (GetStatusResponse, error) {
	if err := a.requireStore(); err != nil {
		return GetStatusResponse{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return GetStatusResponse{}, err
	}
	profile, _, err := a.bundledLocalnetProfile(ctx)
	if err != nil {
		return GetStatusResponse{}, err
	}
	if a.helperHost == nil {
		return GetStatusResponse{}, NewError("helper_unavailable", "This copy of Access Layer has no background helper.")
	}
	st := a.serviceSnapshot(ctx).Services[ServiceLocalnet]
	movePort := st.State == "stopped" && st.Reason == "port_taken"
	message := "Its accounts, balances and transactions are deleted. Afterwards, clear MetaMask's activity for this network, so that its nonces match."
	if movePort {
		message = "Another program uses its port, so it also moves to a free port. Its accounts, balances and transactions are deleted. Afterwards, update the network's address in MetaMask and clear MetaMask's activity for it."
	}
	confirmed, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:        "Reset the local test network?",
		Message:      message,
		Detail:       "Chain: " + core.Anvil.Name() + " (31337)\nServer: " + profile.SafeOrigin,
		ConfirmLabel: "Reset",
		CancelLabel:  "Cancel",
		Destructive:  true,
	})
	if err != nil {
		return GetStatusResponse{}, NewError("prompt_failed", "confirmation dialog failed")
	}
	if !confirmed {
		return GetStatusResponse{}, NewError("canceled", "Nothing was reset.")
	}

	a.activateMu.Lock()
	defer a.activateMu.Unlock()
	if !movePort {
		a.serviceMu.Lock()
		err := a.resetLocalnetLocked(ctx, false)
		a.serviceMu.Unlock()
		a.kickServices()
		if err != nil {
			if errors.Is(err, errLocalnetOnly) {
				return GetStatusResponse{}, err
			}
			return GetStatusResponse{}, NewError("restart_failed", "The local test network could not reset. Try again in a moment.")
		}
		return a.status(ctx)
	}

	oldPort := localnetPortOf(profile)
	port, done, err := a.startLocalnet(ctx, true)
	defer done()
	if err != nil {
		// Keep the old port, so the row still says that the port is taken.
		a.serviceMu.Lock()
		if cfg, cfgErr := a.executionStore.GetExecutionConfig(ctx); cfgErr == nil && cfg.LocalnetPort == 0 {
			cfg.LocalnetPort = oldPort
			_ = a.executionStore.SetExecutionConfig(ctx, cfg)
		}
		a.serviceMu.Unlock()
		return GetStatusResponse{}, err
	}
	origin := localnetOrigin(port)
	profile.SafeOrigin, profile.UpdatedAtMs = origin, a.clock().UnixMilli()
	if _, err := a.saveRPCProfile(ctx, profile, []byte(origin), true); err != nil {
		return GetStatusResponse{}, err
	}
	return a.status(ctx)
}

// localnetPortOf is the port of a bundled local test network profile.
func localnetPortOf(p store.RPCProfile) int {
	port, _ := strconv.Atoi(strings.TrimPrefix(p.SafeOrigin, "http://127.0.0.1:"))
	return port
}

// AddLocalnetTestETHRequest has no fields: the address is the connected or
// watched wallet.
type AddLocalnetTestETHRequest struct{}

// AddLocalnetTestETHResponse is the wallet's new balance on the local test
// network.
type AddLocalnetTestETHResponse struct {
	Address      string `json:"address"`
	Wei          string `json:"wei"`
	FormattedETH string `json:"formattedEth"`
}

// AddLocalnetTestETH adds 10 test ETH to the connected or watched address on
// the bundled local test network, and on no other network. It checks that
// the host serves the service at the active network's address and that the
// node reports chain 31337, then sends one anvil_setBalance.
func (a *API) AddLocalnetTestETH(ctx context.Context, _ AddLocalnetTestETHRequest) (AddLocalnetTestETHResponse, error) {
	if err := a.requireStore(); err != nil {
		return AddLocalnetTestETHResponse{}, err
	}
	select {
	case a.chainGate <- struct{}{}:
		defer func() { <-a.chainGate }()
	case <-ctx.Done():
		return AddLocalnetTestETHResponse{}, ctx.Err()
	}
	profile, cfg, err := a.bundledLocalnetProfile(ctx)
	if err != nil {
		return AddLocalnetTestETHResponse{}, err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return AddLocalnetTestETHResponse{}, err
	}
	if ws == nil {
		return AddLocalnetTestETHResponse{}, NewError("wallet_not_set", "connect a wallet or set a watch-only address first")
	}
	snap := a.serviceSnapshot(ctx)
	st := snap.Services[ServiceLocalnet]
	if st.State != "ready" || (cfg.LocalnetMode == executionstore.LocalnetMainnetCopy && !a.localnetCopyIsReady(snap)) {
		return AddLocalnetTestETHResponse{}, errLocalnetNotReady
	}
	if port, ok := localnetAddrPort(st.Addr); !ok || port != cfg.LocalnetPort {
		return AddLocalnetTestETHResponse{}, errLocalnetOnly
	}

	ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{
		RawURL: profile.SafeOrigin, DestinationLabel: profile.SafeOrigin, Journal: a.journal,
	})
	if err != nil {
		return AddLocalnetTestETHResponse{}, mapEgressAPIError(err)
	}
	defer ep.Close()
	if ep.Class() != egress.ClassLoopbackHTTP {
		return AddLocalnetTestETHResponse{}, errLocalnetOnly
	}
	client, err := rpc.New(ep)
	if err != nil {
		return AddLocalnetTestETHResponse{}, err
	}
	rpcCtx, cancel := context.WithTimeout(ctx, rpcRequestTimeout)
	defer cancel()
	chainID, err := callQuantity(rpcCtx, client, "eth_chainId")
	if err != nil {
		return AddLocalnetTestETHResponse{}, mapChainAPIError(err)
	}
	if !chainID.IsUint64() || core.ChainID(chainID.Uint64()) != core.Anvil {
		return AddLocalnetTestETHResponse{}, errLocalnetOnly
	}
	balance, err := callQuantity(rpcCtx, client, "eth_getBalance", ws.Address.LowerHex(), "latest")
	if err != nil {
		return AddLocalnetTestETHResponse{}, mapChainAPIError(err)
	}
	add, _ := new(big.Int).SetString(localnetTestETHWei, 10)
	next := new(big.Int).Add(balance, add)
	if err := rpc.NewLocalnetAdmin(ep).SetBalance(rpcCtx, [20]byte(ws.Address), next); err != nil {
		return AddLocalnetTestETHResponse{}, mapChainAPIError(err)
	}
	formatted, err := core.FormatETHBigInt(next)
	if err != nil {
		formatted = ""
	}
	return AddLocalnetTestETHResponse{Address: ws.Address.Checksum(), Wei: next.String(), FormattedETH: formatted}, nil
}

// callQuantity reads one JSON-RPC quantity, a 0x hex number of at most 256 bits.
func callQuantity(ctx context.Context, client *rpc.Client, method string, args ...any) (*big.Int, error) {
	raw, err := client.Call(ctx, method, args...)
	if err != nil {
		return nil, err
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil || len(s) < 3 || len(s) > 66 || s[:2] != "0x" {
		return nil, rpc.ErrResponse
	}
	n, ok := new(big.Int).SetString(s[2:], 16)
	if !ok || n.Sign() < 0 {
		return nil, rpc.ErrResponse
	}
	return n, nil
}

// undeployedTokens returns the symbols of the listed tokens that hold no code
// on the bundled local test network, which the chat then leaves out (design
// 7). It returns nil when the network cannot be read: each read then fails
// with its own error.
func (a *API) undeployedTokens(ctx context.Context, profile store.RPCProfile) map[string]bool {
	rt, err := a.openChainAtProfile(ctx, core.Anvil, &profile)
	if err != nil {
		return nil
	}
	defer rt.close()
	if _, err := rt.reader.StartCheck(ctx, rt.registry); err != nil {
		return nil
	}
	absent := make(map[string]bool)
	for _, tok := range rt.reader.AbsentTokens() {
		absent[tok.Symbol] = true
	}
	return absent
}
