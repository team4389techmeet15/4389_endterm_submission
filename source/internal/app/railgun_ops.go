package app

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/railgun"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// Railgun operations (DA-52): sync, shield and private transfer run in the Railgun engine
// inside the wallet bridge page. This file starts them, forwards the page's network
// traffic through internal/egress, decodes and confirms each transaction, and records
// what the engine reports.

const (
	railgunIndexerHost = "rail-squid.squids.live"
	railgunIndexerPath = "/squid-railgun-eth-sepolia-v2/graphql"
	railgunIPFSHost    = "ipfs-lb.com"
	maxRailgunRPCBytes = 32 << 20
	maxArtifactBytes   = 128 << 20
	// railgunArtifactTimeout bounds one circuit download.
	railgunArtifactTimeout = 3 * time.Minute
)

// IPFS directories of the circuit artifacts the wallet SDK 11.3.5 downloads
// (services/artifacts/artifact-util.js, read 2026-11-27). The SDK checks each file
// against its pinned hashes after download.
var railgunArtifactCIDs = []string{
	"QmUsmnK4PFc7zDp2cmC4wBZxYLjNyRgWfs5GNcJJ2uLcpU",
	"QmZ2MyM6TKxffkv6stuo2hFwmUfs3q4xgMYN164Sje8new",
}

// Read-only JSON-RPC methods the engine may send through the RPC proxy.
var railgunRPCMethods = map[string]bool{
	"eth_chainId": true, "net_version": true, "eth_blockNumber": true, "eth_getBlockByNumber": true,
	"eth_getBlockByHash": true, "eth_getLogs": true, "eth_call": true, "eth_getBalance": true, "eth_getCode": true,
	"eth_getTransactionCount": true, "eth_estimateGas": true, "eth_gasPrice": true, "eth_feeHistory": true,
	"eth_maxPriorityFeePerGas": true, "eth_getTransactionReceipt": true, "eth_getTransactionByHash": true,
	"eth_getStorageAt": true,
}

// RailgunSettingsView is the Railgun network configuration.
type RailgunSettingsView struct {
	POIURL         string `json:"poiUrl"`
	IndexerEnabled bool   `json:"indexerEnabled"`
}

// RailgunAmountRequest names an asset and a decimal amount.
type RailgunAmountRequest struct {
	Asset  string `json:"asset"`
	Amount string `json:"amount"`
	// Recipient is the 0zk address of a private transfer.
	Recipient string `json:"recipient,omitempty"`
}

// RailgunOperationResponse describes the bridge operation that runs the engine. A sync
// the background engine (DA-54) runs has no operation and sets Background.
type RailgunOperationResponse struct {
	Operation  WalletOperationInfo `json:"operation"`
	Background bool                `json:"background,omitempty"`
}

// RailgunEnabledRequest turns Railgun private payments on or off.
type RailgunEnabledRequest struct {
	Enabled bool `json:"enabled"`
}

// requireRailgunEnabled refuses Railgun actions until the user opted in.
func (a *API) requireRailgunEnabled(ctx context.Context) error {
	on, err := a.store.RailgunEnabled(ctx)
	if err != nil {
		return err
	}
	if !on {
		return NewError("railgun_disabled", "Private payments (Railgun) are off. Turn them on in the private wallet section first.")
	}
	return nil
}

// SetRailgunEnabled turns Railgun private payments on, after a native confirmation that
// says what runs and what it contacts, or off, which stops the background engine. A
// private wallet and its recovery phrase stay in the Keychain while it is off.
func (a *API) SetRailgunEnabled(ctx context.Context, req RailgunEnabledRequest) (RailgunWalletView, error) {
	if err := a.requireStore(); err != nil {
		return RailgunWalletView{}, err
	}
	if req.Enabled {
		if err := a.requirePrompter(); err != nil {
			return RailgunWalletView{}, err
		}
		ok, err := a.prompter.Confirm(ctx, ConfirmRequest{
			Title:   "Turn on private payments (Railgun)?",
			Message: "Access Layer can then keep a Railgun private wallet on Sepolia for the connected account, shield tokens into it and send private transfers.",
			Detail: "While Access Layer is open, a hidden Railgun engine keeps the private balance synced: every few minutes it reads Railgun events through your RPC (and the Railgun indexer if you turn it on), which tells them the app is running. " +
				"You can turn private payments off at any time; your private wallet and recovery phrase stay in the Keychain.",
			ConfirmLabel: "Turn on", CancelLabel: "Cancel",
		})
		if err != nil || !ok {
			return RailgunWalletView{}, NewError("approval_declined", "Private payments stay off.")
		}
	}
	if err := a.store.SetRailgunEnabled(ctx, req.Enabled); err != nil {
		return RailgunWalletView{}, err
	}
	if !req.Enabled {
		a.stopRailgunEngine()
	} else if scope, err := a.grantScope(ctx); err == nil && scope.profile.ChainID == core.Sepolia {
		// Bring back the account's wallet from its saved phrase. A failure leaves Create,
		// which tries again and never writes over a saved phrase.
		_, _ = a.restoreRailgunWallet(ctx, scope.profile.ChainID, scope.owner)
	}
	return a.GetRailgunWallet(ctx, RailgunWalletRequest{})
}

// GetRailgunSettings returns the Railgun network configuration.
func (a *API) GetRailgunSettings(ctx context.Context, _ RailgunWalletRequest) (RailgunSettingsView, error) {
	if err := a.requireStore(); err != nil {
		return RailgunSettingsView{}, err
	}
	s, err := a.store.GetRailgunSettings(ctx)
	if err != nil {
		return RailgunSettingsView{}, err
	}
	return RailgunSettingsView{POIURL: s.POIURL, IndexerEnabled: s.IndexerEnabled}, nil
}

// SetRailgunSettings saves the Railgun network configuration after a native confirmation
// that names each third party.
func (a *API) SetRailgunSettings(ctx context.Context, req RailgunSettingsView) (RailgunSettingsView, error) {
	if err := a.requireStore(); err != nil {
		return RailgunSettingsView{}, err
	}
	poi := strings.TrimSpace(req.POIURL)
	if poi != "" {
		if _, err := egress.ValidateFetchURL(poi); err != nil {
			return RailgunSettingsView{}, NewError("invalid_poi_url", "Enter the HTTPS address of a Proof of Innocence aggregator.")
		}
	}
	if err := a.requirePrompter(); err != nil {
		return RailgunSettingsView{}, err
	}
	var lines []string
	if poi != "" {
		host := poi
		if u, err := url.Parse(poi); err == nil {
			host = u.Host
		}
		lines = append(lines, "Proof of Innocence aggregator: "+host+". It sees the blinded commitments of your private notes, your network address (unless Tor is on) and when you sync.")
	}
	if req.IndexerEnabled {
		lines = append(lines, "Railgun indexer: "+railgunIndexerHost+". It serves public Railgun events for fast sync and sees your network address (unless Tor is on) and when you sync. Private transfers need it.")
	}
	if len(lines) == 0 {
		lines = append(lines, "No third party is used. Private transfers stay unavailable.")
	}
	ok, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title: "Save Railgun network settings?", Message: strings.Join(lines, "\n"),
		ConfirmLabel: "Save", CancelLabel: "Cancel",
	})
	if err != nil || !ok {
		return RailgunSettingsView{}, NewError("approval_declined", "The Railgun settings were not changed.")
	}
	if err := a.store.SetRailgunSettings(ctx, store.RailgunSettings{POIURL: poi, IndexerEnabled: req.IndexerEnabled}); err != nil {
		return RailgunSettingsView{}, err
	}
	// The engine's proxy holds the old settings; the next tracker tick starts a new one.
	a.stopRailgunEngine()
	return RailgunSettingsView{POIURL: poi, IndexerEnabled: req.IndexerEnabled}, nil
}

// RailgunSync opens the bridge to sync the private balance. It sends the viewing key,
// plus the spending key once if the spending public key is not known yet.
func (a *API) RailgunSync(ctx context.Context, _ RailgunWalletRequest) (RailgunOperationResponse, error) {
	return a.startRailgun(ctx, walletbridge.RailgunSync, RailgunAmountRequest{})
}

// RailgunShield opens the bridge to shield ETH or a listed token into the private balance.
func (a *API) RailgunShield(ctx context.Context, req RailgunAmountRequest) (RailgunOperationResponse, error) {
	return a.trackRailgun(ctx, walletbridge.RailgunShield, req)
}

// RailgunTransfer opens the bridge for a private transfer to a 0zk address.
func (a *API) RailgunTransfer(ctx context.Context, req RailgunAmountRequest) (RailgunOperationResponse, error) {
	return a.trackRailgun(ctx, walletbridge.RailgunTransfer, req)
}

// trackRailgun runs one shield or transfer and keeps its progress for the panel (DA-81).
// Only one is built or waits for the wallet at a time: a second click then would start a
// second proof. Operations already sent keep their own watchers.
func (a *API) trackRailgun(ctx context.Context, action walletbridge.RailgunAction, req RailgunAmountRequest) (RailgunOperationResponse, error) {
	scope, err := a.grantScope(ctx)
	if err != nil {
		return RailgunOperationResponse{}, err
	}
	id, err := a.startRailgunOperation(ctx, scope.owner.Checksum(), action, strings.ToUpper(strings.TrimSpace(req.Asset)), strings.TrimSpace(req.Amount), a.clock())
	if err != nil {
		return RailgunOperationResponse{}, err
	}
	if id == "" {
		return RailgunOperationResponse{}, NewError("railgun_operation_running",
			"A private shield or transfer is still being built or waits for your wallet. Wait for it to finish; the Private wallet panel shows its progress.")
	}
	resp, err := a.startRailgun(ctx, action, req)
	a.finishRailgunBuild(ctx, id, resp.Operation.OperationID, resp.Operation.ExpiresAtMs, err, a.clock())
	if err != nil {
		// Without this line a failed private operation leaves no trace in diagnostics.
		logCause("railgun "+string(action), err)
	}
	return resp, err
}

type railgunBridge interface {
	StartRailgun(context.Context, string, walletbridge.RailgunRequest) (walletbridge.Operation, error)
}

func railgunWalletID(viewingPublicKey string) string {
	sum := sha256.Sum256([]byte("accesslayer railgun wallet v1:" + viewingPublicKey))
	return hex.EncodeToString(sum[:])
}

func railgunShieldKey(viewing [32]byte) [32]byte {
	m := hmac.New(sha256.New, viewing[:])
	m.Write([]byte("accesslayer railgun shield key v1"))
	var out [32]byte
	copy(out[:], m.Sum(nil))
	return out
}

// railgunTokens lists the tokens the page reports balances for: the registry's ERC-20
// tokens and WETH, which shielded ETH becomes.
func railgunTokens(reg registry.Registry) []walletbridge.RailgunToken {
	out := []walletbridge.RailgunToken{{Symbol: "WETH", Address: railgun.SepoliaWETH, Decimals: 18}}
	for _, t := range reg.Tokens() {
		if !t.IsNative() && t.Address != railgun.SepoliaWETH {
			out = append(out, walletbridge.RailgunToken{Symbol: t.Symbol, Address: t.Address, Decimals: t.Decimals})
		}
	}
	return out
}

func (a *API) startRailgun(ctx context.Context, action walletbridge.RailgunAction, req RailgunAmountRequest) (RailgunOperationResponse, error) {
	scope, err := a.grantScope(ctx)
	if err != nil {
		return RailgunOperationResponse{}, err
	}
	if scope.profile.ChainID != core.Sepolia {
		return RailgunOperationResponse{}, NewError("railgun_unsupported_network", "Railgun private payments run on Sepolia only.")
	}
	if err := a.requireRailgunEnabled(ctx); err != nil {
		return RailgunOperationResponse{}, err
	}
	bridge, ok := a.actionBridge.(railgunBridge)
	if !ok || a.walletBridge == nil || !a.walletBridge.Available() {
		return RailgunOperationResponse{}, NewError("bridge_unavailable", "The browser wallet bridge is unavailable.")
	}
	if a.secrets == nil {
		return RailgunOperationResponse{}, mapKeychainAPIError(secrets.ErrUnavailable)
	}
	w, err := a.store.GetRailgunWallet(ctx, uint64(scope.profile.ChainID), scope.owner.Checksum())
	if errors.Is(err, store.ErrNotFound) {
		return RailgunOperationResponse{}, NewError("railgun_no_wallet", "Create a private wallet first.")
	}
	if err != nil {
		return RailgunOperationResponse{}, err
	}
	settings, err := a.store.GetRailgunSettings(ctx)
	if err != nil {
		return RailgunOperationResponse{}, err
	}
	if action == walletbridge.RailgunTransfer && (settings.POIURL == "" || !settings.IndexerEnabled) {
		return RailgunOperationResponse{}, NewError("railgun_settings_required", "Private transfers need a Proof of Innocence aggregator and the Railgun indexer. Set both in the private wallet settings.")
	}
	if action == walletbridge.RailgunSync {
		// The background engine syncs without a browser tab; it syncs on connect if it is
		// still starting.
		if _, _, ok := a.railgunEnginePorts(); ok && a.ensureRailgunEngine(ctx) == nil {
			a.syncRailgunEngineSoon()
			return RailgunOperationResponse{Background: true}, nil
		}
	}
	if action != walletbridge.RailgunSync && w.SpendingPublicKey == "" {
		return RailgunOperationResponse{}, NewError("railgun_sync_first", "Sync the private wallet once before you shield or transfer.")
	}
	reg, err := registry.Load(scope.profile.ChainID)
	if err != nil {
		return RailgunOperationResponse{}, err
	}
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return RailgunOperationResponse{}, err
	}

	br := walletbridge.RailgunRequest{
		Action: action, ChainID: scope.profile.ChainID, WalletID: railgunWalletID(w.ViewingPublicKey),
		SpendingPublicKey: w.SpendingPublicKey, Tokens: railgunTokens(reg),
	}
	var summary railgunSummary
	if action != walletbridge.RailgunSync {
		br.From = scope.owner.Checksum()
		token, decimals, base, err := railgunAsset(reg, req.Asset, action == walletbridge.RailgunShield)
		if err != nil {
			return RailgunOperationResponse{}, err
		}
		amount, err := parseGrantAmount(req.Amount, decimals)
		if err != nil {
			return RailgunOperationResponse{}, NewError("invalid_amount", "Enter a positive amount within the asset's precision.")
		}
		br.Amount, br.BaseToken = amount, base
		if !base {
			br.Token = token.Checksum()
		}
		summary = railgunSummary{action: action, asset: strings.ToUpper(strings.TrimSpace(req.Asset)), amount: amount, decimals: decimals, token: token, base: base, from: scope.owner}
		if action == walletbridge.RailgunShield {
			if err := a.railgunShieldFunds(ctx, reg, summary); err != nil {
				return RailgunOperationResponse{}, err
			}
		}
		if action == walletbridge.RailgunTransfer {
			zk, err := core.ParseZkAddress(strings.TrimSpace(req.Recipient))
			if err != nil || (zk.ChainID != 0 && zk.ChainID != core.Sepolia) {
				return RailgunOperationResponse{}, NewError("invalid_zk_address", "Enter a valid Railgun 0zk address for Sepolia.")
			}
			if zk.Raw == w.ZkAddress {
				return RailgunOperationResponse{}, NewError("invalid_zk_address", "That is your own private address.")
			}
			br.Recipient, summary.recipient = zk.Raw, zk.Raw
		}
		br.Review = func(ctx context.Context, calls []walletbridge.RailgunCall) (bool, error) {
			return a.reviewRailgun(ctx, summary, calls)
		}
	}

	keys, err := a.railgunKeys(ctx, scope.profile.ChainID, scope.owner)
	if err != nil {
		return RailgunOperationResponse{}, err
	}
	defer keys.Zero()
	if action != walletbridge.RailgunSync {
		// The synced background engine builds the transaction; the tab only sends it.
		if eb, ok := a.railgunEngineReady(ctx, railgunEngineWait); ok {
			resp, err := a.railgunViaEngine(ctx, eb, scope, browser, br, summary, keys)
			if !errors.Is(err, errRailgunEngineFallback) {
				return resp, err
			}
			// The engine is busy with a long sync or stopped: use the browser tab.
		}
	}
	br.ViewingKey = keys.Viewing
	// The spending key goes to the page only for a transfer, or once to learn its public key.
	if action == walletbridge.RailgunTransfer || (action == walletbridge.RailgunSync && w.SpendingPublicKey == "") {
		sk := keys.Spending
		br.SpendingKey = &sk
	}
	if action == walletbridge.RailgunShield {
		shieldKey := railgunShieldKey(keys.Viewing)
		br.ShieldKey = &shieldKey
	}
	proxy, err := a.newRailgunProxy(ctx, scope, settings)
	if err != nil {
		return RailgunOperationResponse{}, err
	}
	br.Proxy = proxy
	op, err := bridge.StartRailgun(ctx, browser, br)
	// The bridge copied the keys into its operation; clear the request's copies.
	clear(br.ViewingKey[:])
	if br.SpendingKey != nil {
		clear(br.SpendingKey[:])
	}
	if br.ShieldKey != nil {
		clear(br.ShieldKey[:])
	}
	if err != nil {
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

// railgunAsset resolves an asset for a shield (ETH or a listed ERC-20) or a private
// transfer (a listed ERC-20, or WETH for shielded ETH).
func railgunAsset(reg registry.Registry, asset string, shield bool) (core.Address, uint8, bool, error) {
	sym := strings.ToUpper(strings.TrimSpace(asset))
	switch {
	case sym == "ETH" && shield:
		return railgun.SepoliaWETH, 18, true, nil
	case sym == "ETH" || sym == "WETH":
		return railgun.SepoliaWETH, 18, false, nil
	}
	tok, ok := reg.BySymbol(sym)
	if !ok || tok.IsNative() {
		return core.Address{}, 0, false, NewError("invalid_asset", "Choose ETH or a token listed for Sepolia.")
	}
	return tok.Address, tok.Decimals, false, nil
}

// railgunShieldFunds refuses a shield larger than the public balance, so the user reads
// the reason here instead of a wallet failure. A failed read lets the shield go on: the
// wallet still refuses a shield it cannot pay.
func (a *API) railgunShieldFunds(ctx context.Context, reg registry.Registry, s railgunSummary) error {
	rt, err := a.openChain(ctx, core.Sepolia)
	if err != nil {
		logCause("railgun shield balance", err)
		return nil
	}
	defer rt.close()
	var have core.Units
	_, err = rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		var rerr error
		if s.base {
			have, rerr = p.Balance(ctx, s.from)
			return rerr
		}
		tok, _ := reg.BySymbol(s.asset)
		have, rerr = p.TokenBalance(ctx, reg, tok, s.from)
		return rerr
	})
	if err != nil {
		logCause("railgun shield balance", err)
		return nil
	}
	if have.Cmp(s.amount) >= 0 {
		return nil
	}
	return NewError("insufficient_funds", fmt.Sprintf(
		"Your public wallet holds %s %s on Sepolia, less than the %s %s to shield. Nothing was sent. Add %s to the wallet, or shield a smaller amount.",
		have.FormatDecimals(s.decimals), s.asset, s.amount.FormatDecimals(s.decimals), s.asset, s.asset))
}

type railgunSummary struct {
	action    walletbridge.RailgunAction
	asset     string
	amount    core.Units
	decimals  uint8
	token     core.Address
	base      bool
	recipient string
	from      core.Address
}

// reviewRailgun decodes the page's transactions against the request, then asks the user.
func (a *API) reviewRailgun(ctx context.Context, s railgunSummary, calls []walletbridge.RailgunCall) (bool, error) {
	if err := checkRailgunCalls(s, calls); err != nil {
		logCause("railgun", err)
		return false, nil
	}
	amount := s.amount.FormatDecimals(s.decimals) + " " + s.asset
	var title, msg, detail string
	switch s.action {
	case walletbridge.RailgunShield:
		title = "Shield into your private balance?"
		msg = "Shield " + amount + " into Railgun on Sepolia."
		detail = "Access Layer checked that the transaction shields exactly this token and amount, and nothing else. " +
			"The private note it creates is encrypted by the Railgun engine, so Access Layer cannot check that it is addressed to your private wallet; your balance shows it after the next sync. " +
			"Public on chain: your address " + s.from.Checksum() + ", the token and the amount you shield. Railgun keeps a 0.25% shield fee. Your wallet asks you to sign next."
	default:
		title = "Send a private transfer?"
		msg = "Send " + amount + " privately to " + s.recipient + "."
		detail = "Access Layer checked that the transaction stays private on Sepolia: it unshields nothing and calls no other contract. " +
			"The amount, token and recipient are encrypted inside the proof the Railgun engine built, so Access Layer cannot check them. " +
			"Public on chain: your address " + s.from.Checksum() + " pays the network fee and is linked to this Railgun transaction. Your wallet asks you to sign next."
	}
	return a.prompter.Confirm(ctx, ConfirmRequest{Title: title, Message: msg, Detail: detail, ConfirmLabel: "Continue", CancelLabel: "Cancel"})
}

func checkRailgunCalls(s railgunSummary, calls []walletbridge.RailgunCall) error {
	proxy := railgun.SepoliaProxy
	switch {
	case s.action == walletbridge.RailgunShield && s.base:
		if len(calls) != 1 || calls[0].To != railgun.SepoliaRelayAdapt {
			return railgun.ErrCalldata
		}
		return railgun.CheckShieldBase(calls[0].Data, calls[0].Value, s.amount, railgun.SepoliaRelayAdapt)
	case s.action == walletbridge.RailgunShield:
		if len(calls) != 2 || calls[0].To != s.token || !calls[0].Value.IsZero() ||
			!bytes.Equal(calls[0].Data, railgun.ApproveCalldata(proxy, s.amount)) ||
			calls[1].To != proxy || !calls[1].Value.IsZero() {
			return railgun.ErrCalldata
		}
		return railgun.CheckShield(calls[1].Data, s.token, s.amount)
	case s.action == walletbridge.RailgunTransfer:
		if len(calls) != 1 || calls[0].To != proxy || !calls[0].Value.IsZero() {
			return railgun.ErrCalldata
		}
		return railgun.CheckTransact(calls[0].Data, core.Sepolia)
	}
	return railgun.ErrCalldata
}

// rememberRailgunResult records what the engine reported. The 0zk address must carry
// the viewing public key of the stored wallet.
func (a *API) rememberRailgunResult(ctx context.Context, res walletbridge.Result) error {
	if res.Status != walletbridge.StatusOK || res.Railgun == nil {
		return nil
	}
	if res.Railgun.Action == walletbridge.RailgunSend {
		// The background engine built this transaction; it updates the balance once mined.
		a.syncRailgunEngineSoon()
		return nil
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil || ws == nil {
		return errors.New("railgun: no wallet")
	}
	return a.rememberRailgunState(ctx, ws.Address.Checksum(), *res.Railgun)
}

// rememberRailgunState records what an engine reported for owner's private wallet. The
// 0zk address must carry the viewing public key of the stored wallet.
func (a *API) rememberRailgunState(ctx context.Context, owner string, r walletbridge.RailgunResult) error {
	res := walletbridge.Result{Railgun: &r}
	w, err := a.store.GetRailgunWallet(ctx, uint64(core.Sepolia), owner)
	if err != nil {
		return err
	}
	zk, err := core.ParseZkAddress(res.Railgun.ZkAddress)
	if err != nil || hex.EncodeToString(zk.ViewingPublicKey[:]) != w.ViewingPublicKey {
		return errors.New("railgun: reported address does not belong to this wallet")
	}
	// A shield or transfer also syncs after its transaction is mined.
	if res.Railgun.Action == walletbridge.RailgunSync || res.Railgun.ScanComplete || res.Railgun.ScanPercent > 0 {
		a.railgunScan.Store(w.Owner, railgunScanState{Percent: res.Railgun.ScanPercent, AtMs: a.clock().UnixMilli()})
	}
	balances := ""
	if res.Railgun.ScanComplete {
		// A finished sync is when a mined operation's Proof of Innocence can change.
		defer a.rgProgress.syncFinished()
		out := make([]railgunBalanceView, 0, len(res.Railgun.Balances))
		for _, b := range res.Railgun.Balances {
			out = append(out, railgunBalanceView{Token: b.Token.Checksum(), Spendable: b.Spendable.String(), Total: b.Total.String()})
		}
		raw, err := json.Marshal(out)
		if err != nil {
			return err
		}
		balances = string(raw)
	}
	return a.store.SetRailgunEngineState(ctx, uint64(core.Sepolia), w.Owner, zk.Raw, res.Railgun.SpendingPublicKey, balances, a.clock().UnixMilli())
}

type railgunBalanceView struct {
	Token     string `json:"token"`
	Spendable string `json:"spendable"`
	Total     string `json:"total"`
}

// railgunProxy forwards the engine's traffic for one operation through internal/egress.
// It keeps one endpoint per destination for the operation, so the thousands of log
// reads of a sync reuse connections instead of opening one each; the bridge closes it
// when the operation ends.
type railgunProxy struct {
	a        *API
	rpcURL   string
	rpcLabel string
	// rpcTor is the Tor address for the RPC URL, and tor the one for every public
	// destination (tor_route.go). Both are "" when Tor is off.
	rpcTor   string
	tor      string
	settings store.RailgunSettings

	mu        sync.Mutex
	closed    bool
	endpoints map[string]*egress.RPCEndpoint
}

// Close closes the operation's endpoints. Later requests are refused.
func (p *railgunProxy) Close() error {
	p.mu.Lock()
	eps := p.endpoints
	p.endpoints, p.closed = nil, true
	p.mu.Unlock()
	for _, ep := range eps {
		ep.Close()
	}
	return nil
}

func (p *railgunProxy) endpoint(rawURL, label string, purpose egress.Purpose, maxBytes int64) (*egress.RPCEndpoint, error) {
	key := string(purpose) + "\x00" + rawURL
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, walletbridge.ErrRailgunDenied
	}
	if ep, ok := p.endpoints[key]; ok {
		return ep, nil
	}
	tor := p.tor
	if rawURL == p.rpcURL {
		tor = p.rpcTor
	}
	ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL: rawURL, DestinationLabel: label, Journal: p.a.journal, TorSOCKS: tor, MaxResponseBytes: maxBytes,
	}, purpose)
	if err != nil {
		return nil, err
	}
	if p.endpoints == nil {
		p.endpoints = map[string]*egress.RPCEndpoint{}
	}
	p.endpoints[key] = ep
	return ep, nil
}

func (a *API) newRailgunProxy(ctx context.Context, scope grantScope, settings store.RailgunSettings) (*railgunProxy, error) {
	secretURL, err := a.loadChainURL(ctx, scope.profile)
	if err != nil {
		return nil, err
	}
	defer secrets.Wipe(secretURL)
	// The Tor addresses come from the Tor route at the time of use (tor_route.go): the
	// bundled Tor once it is ready, the user's own, or none.
	snap := a.snapshotAtUse(ctx)
	rpcTor, err := a.torForRPC(ctx, snap, string(secretURL))
	if err != nil {
		return nil, err
	}
	tor, err := a.torFor(ctx, snap, egress.ClassPublicHTTPS)
	if err != nil {
		return nil, err
	}
	return &railgunProxy{a: a, rpcURL: string(secretURL), rpcLabel: scope.profile.SafeOrigin, rpcTor: rpcTor, tor: tor, settings: settings}, nil
}

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// checkJSONRPC accepts one JSON-RPC 2.0 request or a batch of at most 100 whose methods
// all pass allow. It returns the requests re-encoded, so the bytes forwarded are the
// ones checked: encoding/json matches keys case-insensitively and keeps the last
// duplicate, which an upstream parser may read differently.
func checkJSONRPC(body []byte, allow func(string) bool) ([]byte, error) {
	trimmed := bytes.TrimSpace(body)
	batch := len(trimmed) > 0 && trimmed[0] == '['
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var reqs []jsonRPCRequest
	if batch {
		if err := dec.Decode(&reqs); err != nil || len(reqs) == 0 || len(reqs) > 100 {
			return nil, walletbridge.ErrRailgunDenied
		}
	} else {
		var one jsonRPCRequest
		if err := dec.Decode(&one); err != nil {
			return nil, walletbridge.ErrRailgunDenied
		}
		reqs = append(reqs, one)
	}
	if dec.More() {
		return nil, walletbridge.ErrRailgunDenied
	}
	// Refuse case-variant keys, which the struct decode above would fold.
	var raw []map[string]json.RawMessage
	var err error
	if batch {
		err = json.Unmarshal(trimmed, &raw)
	} else {
		raw = make([]map[string]json.RawMessage, 1)
		err = json.Unmarshal(trimmed, &raw[0])
	}
	if err != nil {
		return nil, walletbridge.ErrRailgunDenied
	}
	for _, obj := range raw {
		for k := range obj {
			if k != "jsonrpc" && k != "id" && k != "method" && k != "params" {
				return nil, walletbridge.ErrRailgunDenied
			}
		}
	}
	for _, r := range reqs {
		if r.JSONRPC != "2.0" || len(r.ID) == 0 || !allow(r.Method) {
			return nil, walletbridge.ErrRailgunDenied
		}
	}
	var out []byte
	if batch {
		out, err = json.Marshal(reqs)
	} else {
		out, err = json.Marshal(reqs[0])
	}
	if err != nil {
		return nil, walletbridge.ErrRailgunDenied
	}
	return out, nil
}

func (p *railgunProxy) post(ctx context.Context, rawURL, label string, purpose egress.Purpose, body []byte, maxBytes int64) ([]byte, error) {
	ep, err := p.endpoint(rawURL, label, purpose, maxBytes)
	if err != nil {
		return nil, err
	}
	resp, err := ep.PostJSON(ctx, body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("railgun proxy: upstream status %d", resp.StatusCode)
	}
	return resp.Body, nil
}

// RPC forwards read-only JSON-RPC to the active RPC profile.
func (p *railgunProxy) RPC(ctx context.Context, body []byte) ([]byte, error) {
	canonical, err := checkJSONRPC(body, func(m string) bool { return railgunRPCMethods[m] })
	if err != nil {
		return nil, err
	}
	return p.post(ctx, p.rpcURL, p.rpcLabel, egress.PurposeRPC, canonical, maxRailgunRPCBytes)
}

// POI forwards ppoi_* JSON-RPC to the configured aggregator.
func (p *railgunProxy) POI(ctx context.Context, body []byte) ([]byte, error) {
	if p.settings.POIURL == "" {
		return nil, walletbridge.ErrRailgunDenied
	}
	canonical, err := checkJSONRPC(body, func(m string) bool { return strings.HasPrefix(m, "ppoi_") && len(m) <= 64 })
	if err != nil {
		return nil, err
	}
	return p.post(ctx, p.settings.POIURL, "", egress.PurposePOI, canonical, maxRailgunRPCBytes)
}

// External forwards circuit artifact downloads and, when enabled, indexer queries.
func (p *railgunProxy) External(ctx context.Context, method, host, pathAndQuery string, body []byte) (string, []byte, error) {
	switch host {
	case railgunIPFSHost:
		if method != "GET" || len(body) != 0 || !railgunArtifactPath(pathAndQuery) {
			return "", nil, walletbridge.ErrRailgunDenied
		}
		ep, err := egress.NewFetchEndpoint(egress.FetchEndpointConfig{
			Purpose: egress.PurposeArtifact, Journal: p.a.journal, TorSOCKS: p.tor, MaxResponseBytes: maxArtifactBytes,
			RequestTimeout: railgunArtifactTimeout,
		})
		if err != nil {
			return "", nil, err
		}
		defer ep.Close()
		resp, err := ep.Get(ctx, "https://"+railgunIPFSHost+pathAndQuery)
		if err != nil {
			return "", nil, err
		}
		if resp.Redirect != nil || resp.StatusCode != 200 {
			return "", nil, fmt.Errorf("railgun proxy: artifact status %d", resp.StatusCode)
		}
		return "application/octet-stream", resp.Body, nil
	case railgunIndexerHost:
		if method != "POST" || pathAndQuery != railgunIndexerPath || !p.settings.IndexerEnabled {
			return "", nil, walletbridge.ErrRailgunDenied
		}
		out, err := p.post(ctx, "https://"+railgunIndexerHost+railgunIndexerPath, "", egress.PurposeIndexer, body, maxRailgunRPCBytes)
		return "application/json", out, err
	}
	return "", nil, walletbridge.ErrRailgunDenied
}

func railgunArtifactPath(p string) bool {
	if strings.ContainsAny(p, "?#\\") || strings.Contains(p, "..") || len(p) > 300 {
		return false
	}
	for _, cid := range railgunArtifactCIDs {
		if strings.HasPrefix(p, "/ipfs/"+cid+"/") {
			return true
		}
	}
	return false
}
