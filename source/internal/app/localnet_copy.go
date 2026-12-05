package app

import (
	"context"
	"errors"
	"math/big"
	"strconv"
	"sync/atomic"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
)

type forkRelayOpener interface {
	OpenForkSession(*egress.RPCEndpoint, string, string) (string, func())
}

type localnetCopySession struct {
	url   string
	tor   string
	block uint64
	close func()
}

type localnetCopyReady struct {
	generation uint64
	addr       string
	lease      <-chan struct{}
}

// serviceMu serializes startup, checkpointing and changes to the relay session.
type localnetCopyRuntime struct {
	session   *localnetCopySession
	ready     atomic.Pointer[localnetCopyReady]
	failure   atomic.Pointer[APIError]
	retryAt   time.Time
	restarted atomic.Bool
}

var errCopyStart = NewError("copy_start_failed", "The mainnet copy could not start. Check the archive endpoint and try again.")

type SetLocalnetModeRequest struct {
	Mode          executionstore.LocalnetMode `json:"mode"`
	SourceDraftID string                      `json:"sourceDraftId,omitempty"`
}

func (a *API) SetLocalnetMode(ctx context.Context, req SetLocalnetModeRequest) (GetStatusResponse, error) {
	if err := a.requireStore(); err != nil {
		return GetStatusResponse{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return GetStatusResponse{}, err
	}
	if req.Mode != executionstore.LocalnetPlain && req.Mode != executionstore.LocalnetMainnetCopy {
		return GetStatusResponse{}, NewError("invalid_params", "Choose the plain local network or the mainnet copy.")
	}

	a.activateMu.Lock()
	defer a.activateMu.Unlock()
	_, cfg, err := a.bundledLocalnetProfile(ctx)
	if err != nil {
		return GetStatusResponse{}, err
	}
	if a.helperHost == nil {
		return GetStatusResponse{}, errLocalnetNotReady
	}
	if cfg.LocalnetMode == executionstore.LocalnetPlain && req.Mode == cfg.LocalnetMode {
		return a.status(ctx)
	}

	prompt := ConfirmRequest{
		Title: "Return to the plain local network?", ConfirmLabel: "Switch", CancelLabel: "Cancel",
		Message: "The plain network uses its own balances and transactions. Clear MetaMask's activity for this network after switching, so that its nonces match.",
	}
	var origin string
	if req.Mode == executionstore.LocalnetMainnetCopy {
		_, origin, err = a.forkSourceDraft(req.SourceDraftID, false)
		if err != nil {
			return GetStatusResponse{}, err
		}
		prompt.Title, prompt.ConfirmLabel, prompt.Detail = "Start mainnet copy?", "Start", origin
		prompt.Message = "The archive provider receives reads needed by the copy. The copy uses test balances on chain 31337. Clear MetaMask's activity for this network after switching."
	}
	confirmed, err := a.prompter.Confirm(ctx, prompt)
	if err != nil {
		return GetStatusResponse{}, NewError("prompt_failed", "native confirmation failed")
	}
	if !confirmed {
		return GetStatusResponse{}, NewError("canceled", "Nothing changed.")
	}

	var source *secrets.Secret
	if req.Mode == executionstore.LocalnetMainnetCopy {
		source, origin, err = a.forkSourceDraft(req.SourceDraftID, true)
		if err != nil {
			return GetStatusResponse{}, err
		}
		defer source.Zero()
	}
	select {
	case a.chainGate <- struct{}{}:
		defer func() { <-a.chainGate }()
	case <-ctx.Done():
		return GetStatusResponse{}, ctx.Err()
	}
	if err := a.switchLocalnetMode(ctx, req.Mode, source, origin); err != nil {
		return GetStatusResponse{}, err
	}
	return a.status(ctx)
}

func (a *API) forkSourceDraft(id string, take bool) (*secrets.Secret, string, error) {
	a.draftMu.Lock()
	defer a.draftMu.Unlock()
	a.purgeExpiredDraftsLocked(a.clock())
	d := a.secretDrafts[id]
	if d == nil || d.kind != secretKindForkSource {
		return nil, "", NewError("draft_expired", "Enter the archive RPC URL again.")
	}
	if !take {
		return nil, d.safeOrigin, nil
	}
	delete(a.secretDrafts, id)
	return d.secret, d.safeOrigin, nil
}

func (a *API) switchLocalnetMode(ctx context.Context, mode executionstore.LocalnetMode, source *secrets.Secret, origin string) error {
	a.serviceMu.Lock()
	defer a.serviceMu.Unlock()
	_, old, err := a.bundledLocalnetProfile(ctx)
	if err != nil {
		return err
	}
	snap, err := a.helperHost.LeasedSnapshot(ctx)
	if err != nil {
		return errLocalnetNotReady
	}

	var session *localnetCopySession
	if source != nil {
		wallet, err := a.store.GetWalletState(ctx)
		if err != nil {
			return err
		}
		if wallet == nil {
			return NewError("wallet_not_set", "Connect a test wallet or set a watch-only test address first.")
		}
		session, err = a.openLocalnetCopy(ctx, source, origin, snap)
		if err != nil {
			return err
		}
		defer func() {
			if session != nil {
				session.close()
			}
		}()
	}
	if old.LocalnetMode == executionstore.LocalnetMainnetCopy {
		if err := a.saveLocalnetCopyLocked(ctx, snap); err != nil {
			return err
		}
	}

	next := old
	next.LocalnetMode = mode
	if source != nil {
		_, err = a.coordinator.CommitWithSecret(ctx, source, func(ref string) error {
			next.LocalnetForkSecretRef, next.LocalnetForkOrigin = ref, origin
			return a.executionStore.SetExecutionConfig(ctx, next)
		}, nil)
		if err != nil {
			a.updateKeychainStatus(err)
			if errors.Is(err, secrets.ErrLocked) || errors.Is(err, secrets.ErrUserDenied) || errors.Is(err, secrets.ErrUnavailable) {
				return mapKeychainAPIError(err)
			}
			return err
		}
		a.updateKeychainStatus(nil)
	} else if err := a.executionStore.SetExecutionConfig(ctx, next); err != nil {
		return err
	}

	a.closeLocalnetCopyLocked()
	before := snap
	plan := ServiceApply{Service: ServiceLocalnet, On: true, Port: old.LocalnetPort, ForkMode: source != nil}
	err = a.helperHost.Apply(ctx, plan)
	if err == nil {
		if last, ok := a.appliedPlans[ServiceLocalnet]; ok && last == plan {
			err = a.helperHost.Restart(ctx, ServiceLocalnet)
		}
	}
	if err == nil {
		var ready HostSnapshot
		ready, err = a.waitLocalnetGeneration(ctx, old.LocalnetPort, before)
		if err == nil && session != nil {
			err = a.initializeLocalnetCopyLocked(ctx, ready, session)
			if err == nil {
				session = nil
			}
		}
	}
	if err == nil {
		if a.appliedPlans == nil {
			a.appliedPlans = make(map[ServiceName]ServiceApply, len(AllServices))
		}
		a.appliedPlans[ServiceLocalnet] = plan
		a.kickServices()
		if source != nil {
			_, _ = a.coordinator.PruneOrphans(ctx, func() (map[string]struct{}, error) {
				return a.store.ReferencedSecretRefs(ctx)
			})
		} else {
			a.localnetCopy.restarted.Store(false)
		}
		return nil
	}

	rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if saveErr := a.executionStore.SetExecutionConfig(rollback, old); saveErr != nil {
		return errCopyStart
	}
	delete(a.appliedPlans, ServiceLocalnet)
	_ = a.syncServicesLocked(rollback)
	a.kickServices()
	return errCopyStart
}

func (a *API) waitLocalnetGeneration(ctx context.Context, port int, before HostSnapshot) (HostSnapshot, error) {
	wait, cancel := context.WithTimeout(ctx, localnetStartWait)
	defer cancel()
	ticker := time.NewTicker(localnetPollInterval)
	defer ticker.Stop()
	for {
		snap, err := a.helperHost.LeasedSnapshot(wait)
		if err != nil {
			return HostSnapshot{}, errLocalnetNotReady
		}
		st := snap.Services[ServiceLocalnet]
		if st.State == "ready" && !sameLocalnetProcess(before, snap) && st.Addr == "127.0.0.1:"+strconv.Itoa(port) {
			return snap, nil
		}
		if st.State == "missing" || st.State == "stopped" {
			return HostSnapshot{}, errLocalnetNotReady
		}
		select {
		case <-wait.Done():
			return HostSnapshot{}, wait.Err()
		case <-ticker.C:
		}
	}
}

func (a *API) openLocalnetCopy(ctx context.Context, source *secrets.Secret, origin string, snap HostSnapshot) (*localnetCopySession, error) {
	if a.forkRelay == nil {
		return nil, errCopyStart
	}
	protocols, err := registry.LoadProtocols(core.Anvil)
	if err != nil {
		return nil, errCopyStart
	}
	tor, err := a.torSOCKS(ctx, snap)
	if err != nil {
		return nil, err
	}
	var ep *egress.RPCEndpoint
	if err := source.Expose(func(raw []byte) error {
		var e error
		ep, e = egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
			RawURL: string(raw), Journal: a.journal, DestinationLabel: origin, TorSOCKS: tor,
		}, egress.PurposeSim)
		return e
	}); err != nil {
		return nil, mapEgressAPIError(err)
	}
	if ep.Class() != egress.ClassPublicHTTPS || ep.SafeOrigin() != origin {
		ep.Close()
		return nil, errCopyStart
	}
	_, scope, err := panelScope(ctx)
	if err != nil {
		ep.Close()
		return nil, err
	}
	url, revoke := a.forkRelay.OpenForkSession(ep, scope, scope)
	sess := &localnetCopySession{url: url, tor: tor, block: protocols.VerifiedAtBlock, close: func() {
		revoke()
		ep.Close()
	}}
	if url == "" {
		sess.close()
		return nil, errCopyStart
	}
	if err := a.archiveCheck(ctx, url, sess.block); err != nil {
		sess.close()
		return nil, err
	}
	return sess, nil
}

func (a *API) archiveCheck(ctx context.Context, sessionURL string, block uint64) error {
	ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{RawURL: sessionURL, Journal: a.journal})
	if err != nil {
		return errCopyStart
	}
	defer ep.Close()
	rpcCtx, cancel := context.WithTimeout(ctx, rpcRequestTimeout)
	defer cancel()
	client, err := rpc.New(ep)
	if err != nil {
		return errCopyStart
	}
	chain, err := callQuantity(rpcCtx, client, "eth_chainId")
	if err != nil {
		return mapChainAPIError(err)
	}
	if !chain.IsUint64() || chain.Uint64() != 1 {
		return NewError("fork_source_chain", "The archive endpoint must serve Ethereum mainnet.")
	}
	_, err = callQuantity(rpcCtx, client, "eth_getBalance", "0x0000000000000000000000000000000000000000", "0x"+strconv.FormatUint(block, 16))
	if errors.Is(err, rpc.ErrRemote) {
		return NewError("not_archive", "This endpoint could not read state at the pinned block. Use an archive endpoint.")
	}
	if err != nil {
		return mapChainAPIError(err)
	}
	return nil
}

func (a *API) copyNode(addr string) (*egress.RPCEndpoint, error) {
	if _, ok := localnetAddrPort(addr); !ok {
		return nil, errLocalnetNotReady
	}
	return egress.NewRPCEndpoint(egress.RPCEndpointConfig{RawURL: "http://" + addr, Journal: a.journal})
}

func resetCopyNode(ctx context.Context, ep *egress.RPCEndpoint, admin *rpc.LocalnetAdmin, sess *localnetCopySession) error {
	if err := admin.ResetToFork(ctx, sess.url, sess.block); err != nil {
		return err
	}
	client, err := rpc.New(ep)
	if err != nil {
		return err
	}
	chain, err := callQuantity(ctx, client, "eth_chainId")
	if err != nil {
		return err
	}
	if !chain.IsUint64() || chain.Uint64() != uint64(core.Anvil) {
		return errLocalnetOnly
	}
	return admin.ClearDefaultAccountCode(ctx)
}

func (a *API) initializeLocalnetCopyLocked(ctx context.Context, snap HostSnapshot, sess *localnetCopySession) error {
	ctx, cancel := context.WithTimeout(ctx, rpcRequestTimeout)
	defer cancel()
	ep, err := a.copyNode(snap.Services[ServiceLocalnet].Addr)
	if err != nil {
		return err
	}
	defer ep.Close()
	admin := rpc.NewLocalnetAdmin(ep)
	if err := resetCopyNode(ctx, ep, admin, sess); err != nil {
		return err
	}
	saved, err := a.executionStore.LoadCopyState(ctx)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil {
		if saved.ForkBlock == sess.block {
			loadErr := admin.LoadState(ctx, string(saved.State))
			switch {
			case loadErr == nil:
				return a.setLocalnetCopyReadyLocked(ctx, snap, sess)
			case ctx.Err() != nil:
				return ctx.Err()
			case !errors.Is(loadErr, rpc.ErrResponse) && !errors.Is(loadErr, rpc.ErrRemote):
				return loadErr
			}
			if err := resetCopyNode(ctx, ep, admin, sess); err != nil {
				return err
			}
		}
		if !a.localnetProcessCurrent(ctx, snap) {
			return errLocalnetNotReady
		}
		if err := a.executionStore.DeleteCopyState(ctx); err != nil {
			return err
		}
		a.localnetCopy.restarted.Store(true)
	}

	wallet, err := a.store.GetWalletState(ctx)
	if err != nil {
		return err
	}
	if wallet != nil {
		if err := fundLocalnetCopy(ctx, admin, wallet.Address); err != nil {
			return err
		}
	}
	return a.setLocalnetCopyReadyLocked(ctx, snap, sess)
}

func fundLocalnetCopy(ctx context.Context, admin *rpc.LocalnetAdmin, holder core.Address) error {
	tokens, err := registry.Load(core.Anvil)
	if err != nil {
		return err
	}
	eth, _ := new(big.Int).SetString(localnetTestETHWei, 10)
	if err := admin.SetBalance(ctx, holder, eth); err != nil {
		return err
	}
	for _, token := range tokens.Tokens() {
		slot, ok := tokens.FundingSlot(token.Address)
		if !ok {
			continue
		}
		// Use one WBTC and one thousand units of each test stablecoin.
		units := big.NewInt(1000)
		if token.Symbol == "WBTC" {
			units.SetInt64(1)
		}
		scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(token.Decimals)), nil)
		if err := admin.SetTokenBalance(ctx, token.Address, holder, slot, units.Mul(units, scale)); err != nil {
			return err
		}
	}
	return nil
}

func (a *API) setLocalnetCopyReadyLocked(ctx context.Context, snap HostSnapshot, sess *localnetCopySession) error {
	if !a.localnetProcessCurrent(ctx, snap) {
		return errLocalnetNotReady
	}
	st := snap.Services[ServiceLocalnet]
	a.localnetCopy.session = sess
	a.clearLocalnetCopyFailureLocked()
	a.localnetCopy.ready.Store(&localnetCopyReady{generation: st.Generation, addr: st.Addr, lease: snap.lease})
	return nil
}

func (a *API) localnetProcessCurrent(ctx context.Context, before HostSnapshot) bool {
	now, err := a.helperHost.LeasedSnapshot(ctx)
	return err == nil && now.Services[ServiceLocalnet].State == "ready" && sameLocalnetProcess(before, now)
}

func sameLocalnetProcess(a, b HostSnapshot) bool {
	first, second := a.Services[ServiceLocalnet], b.Services[ServiceLocalnet]
	return a.lease == b.lease && first.Generation == second.Generation && first.Addr == second.Addr
}

func (a *API) closeLocalnetCopyLocked() {
	a.localnetCopy.ready.Store(nil)
	if sess := a.localnetCopy.session; sess != nil {
		sess.close()
		a.localnetCopy.session = nil
	}
}

func (a *API) localnetCopyIsReady(snap HostSnapshot) bool {
	st := snap.Services[ServiceLocalnet]
	ready := a.localnetCopy.ready.Load()
	return ready != nil && st.State == "ready" && st.Generation == ready.generation && st.Addr == ready.addr && snap.lease == ready.lease
}

// syncLocalnetCopy handles app startup and helper restarts. Before this finishes,
// app reads cannot mistake the helper's empty chain for the copy.
func (a *API) syncLocalnetCopy(ctx context.Context) {
	a.serviceMu.Lock()
	defer a.serviceMu.Unlock()
	_, cfg, err := a.bundledLocalnetProfile(ctx)
	if err != nil || cfg.LocalnetMode != executionstore.LocalnetMainnetCopy {
		a.closeLocalnetCopyLocked()
		return
	}
	if !a.appliedPlans[ServiceLocalnet].ForkMode {
		return
	}
	snap, err := a.helperHost.LeasedSnapshot(ctx)
	if err != nil {
		a.closeLocalnetCopyLocked()
		return
	}
	st := snap.Services[ServiceLocalnet]
	if st.State != "ready" || st.Addr != "127.0.0.1:"+strconv.Itoa(cfg.LocalnetPort) {
		return
	}
	tor, err := a.torSOCKS(ctx, snap)
	if err != nil {
		if a.localnetCopy.session != nil && a.localnetCopy.session.tor == "" {
			// Tor is enabled: never leave a clearnet fork session open while Tor starts.
			a.closeLocalnetCopyLocked()
		}
		// A session already bound to Tor preserves uncheckpointed state if the same Tor listener recovers.
		a.localnetCopy.failure.Store(errTorNotReady)
		return
	}
	if a.localnetCopyIsReady(snap) && a.localnetCopy.session.tor == tor {
		a.clearLocalnetCopyFailureLocked()
		return
	}
	if tor != "" && a.localnetCopy.session != nil && a.localnetCopy.session.tor == "" {
		// Tor is active: drop any clearnet fork session immediately, even during retry backoff or if checkpoint save fails.
		if a.localnetCopyIsReady(snap) {
			if err := a.saveLocalnetCopyLocked(ctx, snap); err != nil {
				a.closeLocalnetCopyLocked()
				a.setLocalnetCopyFailureLocked(err)
				return
			}
		}
		a.closeLocalnetCopyLocked()
	}
	if time.Now().Before(a.localnetCopy.retryAt) {
		return
	}
	if a.localnetCopyIsReady(snap) {
		if err := a.saveLocalnetCopyLocked(ctx, snap); err != nil {
			a.setLocalnetCopyFailureLocked(err)
			return
		}
	}
	a.closeLocalnetCopyLocked()
	if a.secrets == nil {
		a.setLocalnetCopyFailureLocked(errCopyStart)
		return
	}
	source, err := a.secrets.Get(ctx, cfg.LocalnetForkSecretRef)
	if err != nil {
		a.updateKeychainStatus(err)
		a.setLocalnetCopyFailureLocked(mapKeychainAPIError(err))
		return
	}
	defer source.Zero()
	a.updateKeychainStatus(nil)
	sess, err := a.openLocalnetCopy(ctx, source, cfg.LocalnetForkOrigin, snap)
	if err != nil {
		a.setLocalnetCopyFailureLocked(err)
		return
	}
	if err := a.initializeLocalnetCopyLocked(ctx, snap, sess); err != nil {
		sess.close()
		a.setLocalnetCopyFailureLocked(err)
	}
}

func (a *API) setLocalnetCopyFailureLocked(err error) {
	var safe *APIError
	if !errors.As(err, &safe) {
		safe = errCopyStart
	}
	a.localnetCopy.failure.Store(safe)
	a.localnetCopy.retryAt = time.Now().Add(30 * time.Second)
}

func (a *API) clearLocalnetCopyFailureLocked() {
	a.localnetCopy.failure.Store(nil)
	a.localnetCopy.retryAt = time.Time{}
}

func (a *API) saveLocalnetCopyLocked(ctx context.Context, snap HostSnapshot) error {
	if !a.localnetCopyIsReady(snap) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ep, err := a.copyNode(snap.Services[ServiceLocalnet].Addr)
	if err != nil {
		return errCopySave
	}
	defer ep.Close()
	state, err := rpc.NewLocalnetAdmin(ep).DumpState(ctx)
	if err != nil || !a.localnetProcessCurrent(ctx, snap) {
		return errCopySave
	}
	if err := a.executionStore.SaveCopyState(ctx, a.localnetCopy.session.block, []byte(state), a.clock().UnixMilli()); err != nil {
		return errCopySave
	}
	return nil
}

var errCopySave = NewError("copy_save_failed", "Access Layer could not save the mainnet copy. Try again before switching or restarting it.")

func (a *API) saveLocalnetCopy(ctx context.Context) {
	if a.localnetCopy.ready.Load() == nil {
		return
	}
	a.serviceMu.Lock()
	defer a.serviceMu.Unlock()
	_ = a.saveLocalnetCopyLocked(ctx, a.serviceSnapshot(ctx))
}

func (a *API) requireReadyLocalnetCopy(cfg executionstore.ExecutionConfig, profile store.RPCProfile, snapshot func() HostSnapshot) error {
	if cfg.LocalnetMode == executionstore.LocalnetMainnetCopy && isBundledLocalnet(cfg, profile, true) &&
		!a.localnetCopyIsReady(snapshot()) {
		return errLocalnetNotReady
	}
	return nil
}
