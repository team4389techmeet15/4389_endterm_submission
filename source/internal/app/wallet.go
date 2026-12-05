package app

import (
	"context"
	"errors"
	"strings"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

const (
	bridgeWalletNotice    = "Reported by your browser wallet. Access Layer has not verified it. Only your wallet extension can sign."
	watchOnlyWalletNotice = "Typed into Access Layer. It has not been verified that you control this address, and nothing can be signed with it."
	revokeWalletGuidance  = "Access Layer forgot the saved wallet address locally. To revoke site permissions inside your browser wallet (for example MetaMask), open Connected Sites and disconnect http://127.0.0.1:42871."
)

// GetWalletState returns the persisted unverified wallet observation plus loopback bridge status.
func (a *API) GetWalletState(ctx context.Context, _ GetWalletStateRequest) (WalletStateView, error) {
	if err := a.requireStore(); err != nil {
		return WalletStateView{}, err
	}
	return a.loadWalletStateView(ctx)
}

func (a *API) loadWalletStateView(ctx context.Context) (WalletStateView, error) {
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return WalletStateView{}, err
	}

	view := WalletStateView{
		UnverifiedNotice: bridgeWalletNotice,
	}
	if a.walletBridge != nil {
		view.BridgeAvailable = a.walletBridge.Available()
		if !view.BridgeAvailable {
			view.BridgeUnavailableNote = a.walletBridge.UnavailableReason()
		}
		view.ActiveOperation = a.walletBridge.ActiveOperation()
	} else {
		view.BridgeAvailable = false
		view.BridgeUnavailableNote = "Loopback wallet bridge is not initialized."
	}

	if ws != nil {
		view.Connected = true
		view.Source = string(ws.Source)
		view.Address = ws.Address.Checksum()
		view.ReportedChainID = ws.ReportedChainID
		if ws.ReportedChainID != nil {
			view.ReportedChainName = core.ChainID(*ws.ReportedChainID).Name()
		}
		view.UpdatedAtMs = ws.UpdatedAtMs
		if ws.Source == store.WalletSourceWatchOnly {
			view.UnverifiedNotice = watchOnlyWalletNotice
		}
	}
	return view, nil
}

// ConnectWallet initiates an EIP-6963 connect operation in the user-selected installed browser (DA-14).
func (a *API) ConnectWallet(ctx context.Context, _ ConnectWalletRequest) (ConnectWalletResponse, error) {
	if err := a.requireStore(); err != nil {
		return ConnectWalletResponse{}, err
	}
	if a.walletBridge == nil || !a.walletBridge.Available() {
		reason := "loopback wallet bridge is unavailable"
		if a.walletBridge != nil && a.walletBridge.UnavailableReason() != "" {
			reason = a.walletBridge.UnavailableReason()
		}
		return ConnectWalletResponse{}, NewError("bridge_unavailable", reason)
	}
	bundleID, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return ConnectWalletResponse{}, err
	}
	op, err := a.walletBridge.StartConnect(ctx, bundleID)
	if err != nil {
		return ConnectWalletResponse{}, toBridgeAPIError(err)
	}
	return ConnectWalletResponse{Operation: op}, nil
}

// SwitchWalletNetwork initiates a separate chain-switch operation to a chain of the chain table (DA-13, DA-14).
func (a *API) SwitchWalletNetwork(ctx context.Context, req SwitchWalletNetworkRequest) (SwitchWalletNetworkResponse, error) {
	if err := a.requireStore(); err != nil {
		return SwitchWalletNetworkResponse{}, err
	}
	chainID := core.ChainID(req.ChainID)
	if err := chainID.Validate(); err != nil {
		return SwitchWalletNetworkResponse{}, mapChainAPIError(err)
	}
	if a.walletBridge == nil || !a.walletBridge.Available() {
		reason := "loopback wallet bridge is unavailable"
		if a.walletBridge != nil && a.walletBridge.UnavailableReason() != "" {
			reason = a.walletBridge.UnavailableReason()
		}
		return SwitchWalletNetworkResponse{}, NewError("bridge_unavailable", reason)
	}
	bundleID, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return SwitchWalletNetworkResponse{}, err
	}
	localRPC := ""
	if chainID == core.Anvil {
		if profile, _, err := a.bundledLocalnetProfile(ctx); err == nil {
			localRPC = profile.SafeOrigin
		}
	}
	op, err := a.walletBridge.StartSwitch(ctx, bundleID, chainID, localRPC)
	if err != nil {
		return SwitchWalletNetworkResponse{}, toBridgeAPIError(err)
	}
	return SwitchWalletNetworkResponse{Operation: op}, nil
}

// CancelWalletOperation invalidates any active loopback bridge session so stale tabs cannot mutate wallet_state.
func (a *API) CancelWalletOperation(ctx context.Context, _ CancelWalletOperationRequest) (CancelWalletOperationResponse, error) {
	if a.walletBridge == nil {
		return CancelWalletOperationResponse{Canceled: false}, nil
	}
	if err := a.walletBridge.Cancel(ctx); err != nil {
		return CancelWalletOperationResponse{}, toBridgeAPIError(err)
	}
	return CancelWalletOperationResponse{Canceled: true}, nil
}

// ForgetWallet clears local wallet_state and returns extension disconnect guidance (DA-15).
func (a *API) ForgetWallet(ctx context.Context, _ ForgetWalletRequest) (ForgetWalletResponse, error) {
	if err := a.requireStore(); err != nil {
		return ForgetWalletResponse{}, err
	}
	if a.walletBridge != nil {
		_ = a.walletBridge.Cancel(ctx)
	}
	if err := a.store.ClearWalletState(ctx); err != nil {
		return ForgetWalletResponse{}, err
	}
	if a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "wallet.updated"})
	}
	return ForgetWalletResponse{
		Forgotten:         true,
		ExtensionGuidance: revokeWalletGuidance,
	}, nil
}

// SetWatchAddress validates an Ethereum address strictly per EIP-55 (DA-15) and saves watch-only state.
func (a *API) SetWatchAddress(ctx context.Context, req SetWatchAddressRequest) (SetWatchAddressResponse, error) {
	if err := a.requireStore(); err != nil {
		return SetWatchAddressResponse{}, err
	}
	raw := strings.TrimSpace(req.Address)
	addr, err := core.ParseAddress(raw)
	if err != nil {
		if errors.Is(err, core.ErrInvalidChecksum) {
			return SetWatchAddressResponse{}, NewError("invalid_checksum", "address has invalid mixed-case EIP-55 checksum")
		}
		return SetWatchAddressResponse{}, NewError("invalid_address", "enter a valid 0x-prefixed 40-hex-character Ethereum address")
	}

	if a.walletBridge != nil {
		_ = a.walletBridge.Cancel(ctx)
	}
	if err := a.store.SetWalletState(ctx, store.WalletState{
		Source:          store.WalletSourceWatchOnly,
		Address:         addr,
		ReportedChainID: nil,
		UpdatedAtMs:     a.clock().UnixMilli(),
	}); err != nil {
		return SetWatchAddressResponse{}, err
	}
	view, err := a.loadWalletStateView(ctx)
	if err != nil {
		return SetWatchAddressResponse{}, err
	}
	if a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "wallet.updated"})
	}
	return SetWatchAddressResponse{Wallet: view}, nil
}

// ReadBalance reads native ETH balance via Go over the configured active RPC using ChainReader (DA-13, DA-15).
func (a *API) ReadBalance(ctx context.Context, req ReadBalanceRequest) (ReadBalanceResponse, error) {
	if err := a.requireStore(); err != nil {
		return ReadBalanceResponse{}, err
	}
	if a.chainReader == nil {
		return ReadBalanceResponse{}, NewError("chain_reader_unavailable", "chain reader is not available in this build phase")
	}

	var addr core.Address
	if raw := strings.TrimSpace(req.Address); raw != "" {
		parsed, err := core.ParseAddress(raw)
		if err != nil {
			if errors.Is(err, core.ErrInvalidChecksum) {
				return ReadBalanceResponse{}, NewError("invalid_checksum", "address has invalid mixed-case EIP-55 checksum")
			}
			return ReadBalanceResponse{}, NewError("invalid_address", "invalid Ethereum address")
		}
		addr = parsed
	} else {
		ws, err := a.store.GetWalletState(ctx)
		if err != nil {
			return ReadBalanceResponse{}, err
		}
		if ws == nil {
			return ReadBalanceResponse{}, NewError("wallet_not_set", "connect a wallet or set a watch-only address first")
		}
		addr = ws.Address
	}

	rpcConn, done, err := a.activeRPCEndpoint(ctx, true)
	if err != nil {
		return ReadBalanceResponse{}, err
	}
	defer done()

	rpcCtx, cancel := context.WithTimeout(ctx, rpcRequestTimeout)
	defer cancel()
	var bal BalanceResult
	if lc, ok := a.chainReader.(LightClientChainReader); ok && rpcConn.lightClient {
		bal, err = lc.ReadBalanceWithOptions(rpcCtx, rpcConn.ep, rpcConn.profile.ChainID, addr, true)
	} else {
		bal, err = a.chainReader.ReadBalance(rpcCtx, rpcConn.ep, rpcConn.profile.ChainID, addr)
	}
	if err != nil {
		return ReadBalanceResponse{}, mapChainAPIError(err)
	}
	bal.ProfileLabel = rpcConn.profile.Label
	bal.SafeOrigin = rpcConn.profile.SafeOrigin
	if bal.SourceLabel == "" {
		bal.SourceLabel = "RPC-reported"
	}
	return ReadBalanceResponse{Balance: bal}, nil
}

// activeRPC is an open read endpoint to the active RPC profile.
type activeRPC struct {
	ep          *egress.RPCEndpoint
	profile     store.RPCProfile
	lightClient bool
}

// activeRPCEndpoint opens the active RPC profile under the chain gate; done closes it and wipes the secret.
// With wait false, a taken gate returns chain_busy at once instead of waiting.
func (a *API) activeRPCEndpoint(ctx context.Context, wait bool) (activeRPC, func(), error) {
	st, err := a.store.GetSettings(ctx)
	if err != nil {
		return activeRPC{}, nil, err
	}
	if st.ActiveRPCID == "" {
		return activeRPC{}, nil, NewError("rpc_not_configured", "configure and activate a Sepolia or Anvil RPC profile first")
	}
	rp, err := a.store.GetRPCProfile(ctx, st.ActiveRPCID)
	if err != nil {
		return activeRPC{}, nil, NewError("rpc_not_configured", "active RPC profile not found")
	}
	if err := rp.ChainID.Validate(); err != nil {
		return activeRPC{}, nil, mapChainAPIError(err)
	}
	if a.secrets == nil {
		a.updateKeychainStatus(secrets.ErrUnavailable)
		return activeRPC{}, nil, mapKeychainAPIError(secrets.ErrUnavailable)
	}
	sec, err := a.secrets.Get(ctx, rp.SecretRef)
	if err != nil {
		a.updateKeychainStatus(err)
		return activeRPC{}, nil, mapKeychainAPIError(err)
	}
	a.updateKeychainStatus(nil)
	rawURL := sec.Bytes()
	var cleanups []func()
	done := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}
	cleanups = append(cleanups, sec.Zero, func() { secrets.Wipe(rawURL) })
	fail := func(err error) (activeRPC, func(), error) {
		done()
		return activeRPC{}, nil, err
	}

	if err := a.acquireChainGate(ctx, wait); err != nil {
		return fail(err)
	}
	cleanups = append(cleanups, a.gateRelease(chainHolder()))
	cfg, err := a.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		return fail(err)
	}
	snap := a.snapshotAtUse(ctx)
	if err := a.requireReadyLocalnetCopy(cfg, rp, snap); err != nil {
		return fail(err)
	}
	readURL, readLabel, lightClient, err := a.readEndpoint(ctx, cfg, snap(), rp, string(rawURL))
	if err != nil {
		return fail(err)
	}
	tor, err := a.torForRPC(ctx, snap, readURL)
	if err != nil {
		return fail(err)
	}
	ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{
		RawURL:           readURL,
		DestinationLabel: readLabel,
		Journal:          a.journal,
		TorSOCKS:         tor,
	})
	if err != nil {
		return fail(mapEgressAPIError(err))
	}
	cleanups = append(cleanups, ep.Close)
	return activeRPC{ep: ep, profile: rp, lightClient: lightClient}, done, nil
}

// acquireChainGate takes the chain gate, waiting for it only when wait is true.
func (a *API) acquireChainGate(ctx context.Context, wait bool) error {
	if !wait {
		select {
		case a.chainGate <- struct{}{}:
			return nil
		default:
			return errChainBusy()
		}
	}
	select {
	case a.chainGate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *API) resolveWalletBrowser(ctx context.Context) (string, error) {
	st, err := a.store.GetSettings(ctx)
	if err != nil {
		return "", err
	}
	if st.WalletBrowserBundleID != "" {
		return st.WalletBrowserBundleID, nil
	}
	if a.browser == nil {
		return "", NewError("browser_required", "select an installed browser for the wallet bridge in Settings")
	}
	browsers, err := a.browser.ListBrowsers(ctx)
	if err != nil || len(browsers) == 0 {
		return "", NewError("browser_required", "no installed web browser was detected")
	}
	return browsers[0].BundleID, nil
}

func toBridgeAPIError(err error) *APIError {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr != nil {
		return apiErr
	}
	// The page shows one generic line, so the cause goes to the diagnostics log.
	logCause("wallet bridge", err)
	return NewError("bridge_error", "wallet bridge operation failed")
}

// WalletBridgeResult is one validated terminal result from the loopback wallet bridge.
// Address is set only when Status is "ok".
type WalletBridgeResult struct {
	OperationID   string
	Kind          string
	Status        string
	Address       *core.Address
	ChainID       uint64
	TargetChainID uint64
	ProviderName  string
	ErrorCode     string
}

// WalletResultNotice is pushed as "wallet.result" for every terminal bridge outcome, so the
// UI can show rejected, unrecognized_chain (EIP-3326 4902), no_provider, and error states.
type WalletResultNotice struct {
	OperationID   string `json:"operationId"`
	Kind          string `json:"kind"`
	Status        string `json:"status"`
	TargetChainID uint64 `json:"targetChainId,omitempty"`
	ProviderName  string `json:"providerName,omitempty"`
	ErrorCode     string `json:"errorCode,omitempty"`
}

// NewBridgeRecorder returns the bridge result callback: it persists an ok result as an
// unverified wallet observation and notifies the WebView of every outcome. It is a package
// function so *API's exported methods stay aligned with api_methods.golden.
func NewBridgeRecorder(api *API) func(ctx context.Context, res WalletBridgeResult) error {
	return func(ctx context.Context, res WalletBridgeResult) error {
		if api == nil {
			return NewError("unavailable", "app is not initialized")
		}
		notice := WalletResultNotice{
			OperationID:   res.OperationID,
			Kind:          res.Kind,
			Status:        res.Status,
			TargetChainID: res.TargetChainID,
			ProviderName:  res.ProviderName,
			ErrorCode:     res.ErrorCode,
		}
		var saveErr error
		if res.Status == "ok" {
			saveErr = api.saveBridgeWallet(ctx, res)
			if saveErr != nil {
				// The wallet answered, but nothing was saved: say so instead of leaving the UI
				// to guess that the wallet declined.
				notice.Status = "error"
				notice.ErrorCode = "wallet_save_failed"
			}
		}
		if api.notifier != nil {
			api.notifier.Notify(Notice{Kind: "wallet.result", Payload: notice})
		}
		return saveErr
	}
}

func (a *API) saveBridgeWallet(ctx context.Context, res WalletBridgeResult) error {
	if a.store == nil {
		return NewError("storage_unavailable", "local storage is not available")
	}
	if res.Address == nil {
		return NewError("invalid_result", "wallet result has no address")
	}
	cid := res.ChainID
	if err := a.store.SetWalletState(ctx, store.WalletState{
		Source:          store.WalletSourceBridge,
		Address:         *res.Address,
		ReportedChainID: &cid,
		UpdatedAtMs:     a.clock().UnixMilli(),
	}); err != nil {
		return err
	}
	if a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "wallet.updated"})
	}
	return nil
}
