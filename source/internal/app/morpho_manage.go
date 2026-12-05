package app

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"strings"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/morpho"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

// Morpho creation, curation, and liquidation (DA-100, tiers 3 and 4 of the plan). Each
// action is checked on chain, built, simulated with probes, reviewed natively, and signed
// by the browser wallet, through the same runMorpho step as the vault and market actions.

// MorphoManageRequest asks for one creation, curation, or liquidation action.
type MorphoManageRequest struct {
	// Action: create_market, create_vault, vault_cap, vault_accept_cap, vault_reallocate,
	// vault_fee, vault_rename, or liquidate.
	Action   string `json:"action"`
	Market   string `json:"market,omitempty"`   // a market key, such as weth-usdc-77
	ToMarket string `json:"toMarket,omitempty"` // vault_reallocate: the destination market
	Vault    string `json:"vault,omitempty"`    // an own vault's key
	Amount   string `json:"amount,omitempty"`   // a cap or an amount in the vault's asset; vault_fee: a percent
	Asset    string `json:"asset,omitempty"`    // create_vault: USDC, Aave USDC, or WETH
	Name     string `json:"name,omitempty"`     // create_vault, vault_rename
	Symbol   string `json:"symbol,omitempty"`   // create_vault, vault_rename
	Timelock string `json:"timelockDays,omitempty"`
	Borrower string `json:"borrower,omitempty"` // liquidate
}

// morphoSigner is the connected browser wallet on Ethereum Sepolia.
func (a *API) morphoSigner(ctx context.Context) (core.Address, error) {
	if err := a.checkVenueHold(ctx, venueMorpho); err != nil {
		return core.Address{}, err
	}
	if a.actionBridge == nil || a.prompter == nil {
		return core.Address{}, NewError("bridge_unavailable", "Connect a browser wallet.")
	}
	if err := a.requireStore(); err != nil {
		return core.Address{}, err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil || ws == nil || ws.Source != store.WalletSourceBridge || ws.ReportedChainID == nil || core.ChainID(*ws.ReportedChainID) != core.Sepolia {
		return core.Address{}, NewError("wallet_required", "Connect your browser wallet on Ethereum Sepolia.")
	}
	return ws.Address, nil
}

// RequestMorphoManage runs one creation, curation, or liquidation action up to the wallet.
func (a *API) RequestMorphoManage(ctx context.Context, req MorphoManageRequest) (WalletOperationInfo, error) {
	var empty WalletOperationInfo
	owner, err := a.morphoSigner(ctx)
	if err != nil {
		return empty, err
	}
	rt, err := a.openChain(ctx, core.Sepolia)
	if err != nil {
		return empty, paymentError(err)
	}
	defer rt.close()
	var run morphoRun
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		var err error
		switch req.Action {
		case "create_market":
			run, err = a.planCreateMarket(ctx, p, req, owner)
		case "create_vault":
			run, err = a.planCreateVault(ctx, p, req, owner)
		case "vault_cap", "vault_accept_cap":
			run, err = a.planVaultCap(ctx, p, req, owner)
		case "vault_reallocate":
			run, err = a.planVaultReallocate(ctx, p, req, owner)
		case "vault_fee":
			run, err = a.planVaultFee(ctx, p, req, owner)
		case "vault_rename":
			run, err = a.planVaultRename(ctx, p, req, owner)
		case "liquidate":
			run, err = a.planLiquidate(ctx, p, req, owner)
		default:
			err = NewError("invalid_action", "Choose create_market, create_vault, vault_cap, vault_accept_cap, vault_reallocate, vault_fee, vault_rename, or liquidate.")
		}
		return err
	})
	if err != nil {
		if apiErr, ok := err.(*APIError); ok {
			return empty, apiErr
		}
		return empty, mapChainAPIError(err)
	}
	run.owner = owner
	if req.Action == "create_vault" {
		gas, err := morphoDeployGas(ctx, rt, owner, run.calls[0])
		if err != nil {
			return empty, err
		}
		run.calls[0].gas, run.gasCap = gas, gas
		run.detail += fmt.Sprintf(" Deploying the vault needs about %.1f million gas; the network fee is shown above.", float64(gas)/1.2/1e6)
	}
	if run.headCheck != nil {
		if err := run.headCheck(head); err != nil {
			return empty, err
		}
	}
	return a.runMorpho(ctx, rt, head, run)
}

func morphoWords(ctx context.Context, p *read.ReadPass, to core.Address, data []byte, n int) ([]*big.Int, error) {
	return morphoRead(ctx, p, to, data, n)
}

func morphoCreatedMarket(ctx context.Context, p *read.ReadPass, key string) (morpho.Market, morphoMarketState, error) {
	m, ok := morpho.MarketByKey(key)
	if !ok {
		return m, morphoMarketState{}, NewError("unknown_market", "Choose a Morpho market such as weth-usdc, weth-aave-usdc, or weth-usdc-77.")
	}
	st, err := readMorphoMarket(ctx, p, m.Params.ID())
	if err != nil {
		return m, st, err
	}
	if st.LastUpdate.Sign() == 0 {
		return m, st, NewError("market_not_created", fmt.Sprintf("Morpho market %s does not exist yet. Create it first with `create Morpho market %s`.", m.Key, m.Key))
	}
	return m, st, nil
}

func (a *API) planCreateMarket(ctx context.Context, p *read.ReadPass, req MorphoManageRequest, owner core.Address) (morphoRun, error) {
	m, ok := morpho.MarketByKey(req.Market)
	if !ok {
		return morphoRun{}, NewError("unknown_market", "Name the market by its key: weth-usdc-38p5, weth-usdc-62p5, weth-usdc-77, weth-usdc-86, weth-usdc-91p5, weth-usdc-94p5, weth-usdc-96p5, weth-usdc-98, or the same with weth-aave-usdc.")
	}
	id := m.Params.ID()
	st, err := readMorphoMarket(ctx, p, id)
	if err != nil {
		return morphoRun{}, err
	}
	if st.LastUpdate.Sign() != 0 {
		return morphoRun{}, NewError("market_exists", fmt.Sprintf("Morpho market %s already exists. Lend in it with `lend 10 %s on Morpho %s`.", m.Key, m.Loan.Symbol, m.Key))
	}
	for _, c := range []struct {
		sig  string
		word []byte
	}{{"isLltvEnabled(uint256)", morpho.UintWord(m.Params.LLTV)}, {"isIrmEnabled(address)", morpho.AddrWord(m.Params.IRM)}} {
		w, err := morphoWords(ctx, p, morpho.Blue, morpho.Call(morphoSelector(c.sig), c.word), 1)
		if err != nil {
			return morphoRun{}, err
		}
		if w[0].Sign() == 0 {
			return morphoRun{}, NewError("market_params_disabled", "Morpho Blue no longer enables this LLTV or rate model, so nothing was sent.")
		}
	}
	price, err := morphoWords(ctx, p, m.Params.Oracle, morpho.SelPrice, 1)
	if err != nil {
		return morphoRun{}, err
	}
	if price[0].Sign() == 0 {
		return morphoRun{}, NewError("oracle_unavailable", "The Chainlink oracle returned no price, so nothing was sent.")
	}
	data, err := morpho.CreateMarket(m.Params)
	if err != nil {
		return morphoRun{}, NewError("invalid_morpho_action", "The market could not be built.")
	}
	priceText := morpho.OraclePriceUSD(price[0], m.Collateral.Decimals, m.Loan.Decimals)
	return morphoRun{
		calls:  []morphoCall{{to: morpho.Blue, data: data, summary: walletbridge.CallSummary{Kind: "morpho_market_create", Asset: m.Loan.Symbol, Amount: "0", Decimals: m.Loan.Decimals, Recipient: owner.Checksum()}}},
		probes: []sim.LPCall{{To: morpho.Blue, Data: morpho.Call(morpho.SelMarket, morpho.IDWord(id))}},
		effects: func(before, after, _ [][]byte) (string, error) {
			if w := wordAt(after[0], 4); w == nil || w.Sign() == 0 || wordAt(before[0], 4).Sign() != 0 {
				return "", fmt.Errorf("market not created")
			}
			return fmt.Sprintf("Create Morpho market %s: lend %s against WETH collateral, liquidation at %s%% loan-to-value. Oracle: the Chainlink ETH / USD oracle (now %s %s per WETH). Rate model: Adaptive Curve IRM. Anyone can then lend and borrow in it; creating it costs only gas.",
				m.Key, m.Loan.Symbol, morpho.LLTVPercent(m.Params.LLTV), priceText, m.Loan.Symbol), nil
		},
		detail:   fmt.Sprintf("Morpho Blue %s. Market ID %x.", morpho.Blue.Checksum(), id),
		failText: "Creating the market did not simulate successfully.",
		row:      store.MorphoAction{Action: "create_market", TargetKey: m.Key, Target: morpho.Blue.Checksum(), Asset: m.Loan.Symbol, Amount: "0"},
	}, nil
}

var slugRE = regexp.MustCompile(`[^a-z0-9]+`)

func (a *API) planCreateVault(ctx context.Context, p *read.ReadPass, req MorphoManageRequest, owner core.Address) (morphoRun, error) {
	tok, ok := morpho.TokenBySymbol(req.Asset)
	if !ok {
		return morphoRun{}, NewError("invalid_asset", "Choose the vault's asset: USDC, Aave USDC, or WETH.")
	}
	name, symbol := strings.TrimSpace(req.Name), strings.TrimSpace(req.Symbol)
	if symbol == "" {
		symbol = "mv" + strings.ReplaceAll(tok.Symbol, " ", "")
	}
	if strings.ContainsAny(name+symbol, "[]") {
		return morphoRun{}, NewError("invalid_name", "Type the vault name you want; a placeholder such as [PERSON_1] cannot be a vault name.")
	}
	if !morpho.ValidName(name) || !morpho.ValidName(symbol) {
		return morphoRun{}, NewError("invalid_name", fmt.Sprintf("Give the vault a name and symbol of 1 to %d plain characters, without quotes.", morpho.MaxNameLength))
	}
	days := big.NewInt(0)
	if t := strings.TrimSpace(req.Timelock); t != "" {
		d, ok := new(big.Int).SetString(t, 10)
		if !ok || d.Sign() < 0 || d.Cmp(big.NewInt(14)) > 0 {
			return morphoRun{}, NewError("invalid_timelock", "The timelock is a whole number of days from 0 to 14.")
		}
		days = d
	}
	timelock := new(big.Int).Mul(days, big.NewInt(86400))
	key := morphoVaultKey(name)
	_ = a.store.DeleteFailedMorphoVaults(ctx, owner.Checksum())
	own, err := a.store.MorphoVaults(ctx, owner.Checksum())
	if err != nil {
		return morphoRun{}, err
	}
	for _, v := range own {
		if v.Key == key {
			return morphoRun{}, NewError("vault_name_taken", fmt.Sprintf("You already have a vault called %s. Choose another name.", key))
		}
	}
	var salt [32]byte
	copy(salt[:], crypto.Keccak256(owner[:], []byte(name), []byte(fmt.Sprint(a.clock().UnixNano()))))
	data, err := morpho.CreateMetaMorpho(owner, timelock, tok.Address, name, symbol, salt)
	if err != nil {
		return morphoRun{}, NewError("invalid_morpho_action", "The vault could not be built.")
	}
	var vault core.Address
	timelockText := timelockText(timelock.Uint64())
	return morphoRun{
		// The simulation gas is the RPC's estimate plus 20% (morphoDeployGas).
		calls: []morphoCall{{to: morpho.VaultV1Factory, data: data, summary: walletbridge.CallSummary{Kind: "morpho_vault_create", Asset: tok.Symbol, Amount: "0", Decimals: tok.Decimals, Recipient: owner.Checksum()}}},
		effects: func(_, _, results [][]byte) (string, error) {
			if len(results) != 1 || len(results[0]) != 32 {
				return "", fmt.Errorf("no vault address")
			}
			copy(vault[:], results[0][12:])
			if vault.IsZero() {
				return "", fmt.Errorf("no vault address")
			}
			return fmt.Sprintf("Create your own Morpho vault %q (%s) for %s at %s, owned by your wallet. As owner you are also its curator and allocator: you choose which markets it lends to (`set my Morpho vault %s cap on weth-usdc to 100`) and move its money between them. Timelock: %s.",
				name, symbol, tok.Symbol, vault.Checksum(), key, timelockText), nil
		},
		detail:   fmt.Sprintf("MetaMorpho Factory V1.1 %s. Saved as %s.", morpho.VaultV1Factory.Checksum(), key),
		failText: "Creating the vault did not simulate successfully.",
		row:      store.MorphoAction{Action: "create_vault", TargetKey: key, Target: morpho.VaultV1Factory.Checksum(), Asset: tok.Symbol, Amount: "0"},
		beforeOpen: func(ctx context.Context, operation string, _ [][]byte) error {
			return a.store.AddMorphoVault(ctx, store.MorphoVault{Address: vault.Checksum(), Owner: owner.Checksum(), Key: key, Name: name, Symbol: symbol,
				Asset: tok.Address.Checksum(), Timelock: timelock.Int64(), Operation: operation, CreatedMs: a.clock().UnixMilli()})
		},
	}, nil
}

// ownVault resolves and checks one of the signer's own vaults.
func (a *API) ownVault(ctx context.Context, p *read.ReadPass, key string, owner core.Address) (morpho.Vault, error) {
	v, ok := a.morphoVaultByKey(ctx, owner, key)
	if !ok || !v.Own {
		return v, NewError("unknown_vault", "Name one of your own Morpho vaults, such as my-vault. Say `my Morpho vaults` to list them.")
	}
	return v, verifyOwnMorphoVault(ctx, p, v, owner)
}

func readSupplyQueue(ctx context.Context, p *read.ReadPass, vault core.Address) ([][32]byte, error) {
	n, err := morphoWords(ctx, p, vault, morpho.SelSupplyQueueLen, 1)
	if err != nil {
		return nil, err
	}
	var out [][32]byte
	for i := int64(0); i < n[0].Int64() && i < 30; i++ {
		w, err := morphoWords(ctx, p, vault, morpho.Call(morpho.SelSupplyQueue, morpho.UintWord(big.NewInt(i))), 1)
		if err != nil {
			return nil, err
		}
		var id [32]byte
		copy(id[:], w[0].FillBytes(make([]byte, 32)))
		out = append(out, id)
	}
	return out, nil
}

func (a *API) planVaultCap(ctx context.Context, p *read.ReadPass, req MorphoManageRequest, owner core.Address) (morphoRun, error) {
	v, err := a.ownVault(ctx, p, req.Vault, owner)
	if err != nil {
		return morphoRun{}, err
	}
	m, _, err := morphoCreatedMarket(ctx, p, req.Market)
	if err != nil {
		return morphoRun{}, err
	}
	if m.Loan.Address != v.Asset.Address {
		return morphoRun{}, NewError("market_asset_mismatch", fmt.Sprintf("Market %s lends %s, but vault %s holds %s.", m.Key, m.Loan.Symbol, v.Key, v.Asset.Symbol))
	}
	id := m.Params.ID()
	cfg, err := morphoWords(ctx, p, v.Address, morpho.Call(morpho.SelConfig, morpho.IDWord(id)), 3)
	if err != nil {
		return morphoRun{}, err
	}
	pending, err := morphoWords(ctx, p, v.Address, morpho.Call(morpho.SelPendingCap, morpho.IDWord(id)), 2)
	if err != nil {
		return morphoRun{}, err
	}
	tl, err := morphoWords(ctx, p, v.Address, morpho.SelTimelock, 1)
	if err != nil {
		return morphoRun{}, err
	}
	queue, err := readSupplyQueue(ctx, p, v.Address)
	if err != nil {
		return morphoRun{}, err
	}
	inQueue := false
	for _, q := range queue {
		inQueue = inQueue || q == id
	}
	current := cfg[0]
	call := func(kind string, data []byte) morphoCall {
		return morphoCall{to: v.Address, data: data, summary: walletbridge.CallSummary{Kind: kind, Asset: v.Asset.Symbol, Amount: "0", Decimals: v.Asset.Decimals, Recipient: owner.Checksum()}}
	}
	var calls []morphoCall
	var final *big.Int // the cap in force after the batch, or nil while pending
	var review string
	var headCheck func(read.Head) error
	if req.Action == "vault_accept_cap" {
		if pending[1].Sign() == 0 {
			return morphoRun{}, NewError("no_pending_cap", fmt.Sprintf("Vault %s has no pending cap on %s.", v.Key, m.Key))
		}
		validAt := pending[1].Uint64()
		headCheck = func(h read.Head) error {
			if h.TimeUnix < validAt {
				return NewError("timelock_pending", fmt.Sprintf("The cap can be accepted in %s.", timelockText(validAt-h.TimeUnix)))
			}
			return nil
		}
		d, _ := morpho.AcceptCap(m.Params)
		calls, final = append(calls, call("morpho_vault_accept_cap", d)), pending[0]
		review = fmt.Sprintf("Accept the pending cap of %s %s for market %s on your vault %s.", formatBaseString(pending[0].String(), v.Asset.Decimals), v.Asset.Symbol, m.Key, v.Name)
	} else {
		cap, err := decimalToBase(strings.TrimSpace(req.Amount), v.Asset.Decimals)
		if err != nil || cap.Sign() < 0 || cap.BitLen() > 184 {
			return morphoRun{}, NewError("invalid_amount", fmt.Sprintf("Enter the cap in %s, 0 or more.", v.Asset.Symbol))
		}
		if cap.Cmp(current) == 0 {
			return morphoRun{}, NewError("cap_unchanged", fmt.Sprintf("The cap on %s is already %s %s.", m.Key, formatBaseString(cap.String(), v.Asset.Decimals), v.Asset.Symbol))
		}
		if pending[1].Sign() != 0 {
			return morphoRun{}, NewError("cap_pending", "A cap change on this market is already pending. Accept it first with `accept the pending cap`.")
		}
		d, _ := morpho.SubmitCap(m.Params, cap)
		calls = append(calls, call("morpho_vault_cap", d))
		switch {
		case cap.Cmp(current) < 0:
			final = cap // a lower cap applies at once
			review = fmt.Sprintf("Lower the cap of your vault %s on market %s to %s %s. It applies at once.", v.Name, m.Key, formatBaseString(cap.String(), v.Asset.Decimals), v.Asset.Symbol)
		case tl[0].Sign() == 0:
			d2, _ := morpho.AcceptCap(m.Params)
			calls, final = append(calls, call("morpho_vault_accept_cap", d2)), cap
			review = fmt.Sprintf("Let your vault %s lend up to %s %s in market %s. Its timelock is zero, so the cap applies at once.", v.Name, formatBaseString(cap.String(), v.Asset.Decimals), v.Asset.Symbol, m.Key)
		default:
			review = fmt.Sprintf("Propose a cap of %s %s on market %s for your vault %s. Its timelock is %s; then say `accept the pending cap on %s for my vault %s`.",
				formatBaseString(cap.String(), v.Asset.Decimals), v.Asset.Symbol, m.Key, v.Name, timelockText(tl[0].Uint64()), m.Key, v.Key)
		}
	}
	if final != nil && final.Sign() > 0 && !inQueue {
		d, err := morpho.SetSupplyQueue(append(append([][32]byte{}, queue...), id))
		if err != nil {
			return morphoRun{}, NewError("queue_full", "The vault's supply queue is full.")
		}
		calls = append(calls, call("morpho_vault_queue", d))
		review += " New deposits then go to it: the market joins the vault's supply queue."
	}
	probes := []sim.LPCall{{To: v.Address, Data: morpho.Call(morpho.SelConfig, morpho.IDWord(id))}, {To: v.Address, Data: morpho.Call(morpho.SelPendingCap, morpho.IDWord(id))}}
	action := req.Action
	return morphoRun{
		calls:     calls,
		probes:    probes,
		headCheck: headCheck,
		effects: func(_, after, _ [][]byte) (string, error) {
			capAfter, pendAfter := wordAt(after[0], 0), wordAt(after[1], 0)
			if capAfter == nil || pendAfter == nil {
				return "", fmt.Errorf("probe")
			}
			if final != nil && capAfter.Cmp(final) != 0 {
				return "", fmt.Errorf("cap not applied")
			}
			if final == nil && pendAfter.Cmp(mustDecimal(req.Amount, v.Asset.Decimals)) != 0 {
				return "", fmt.Errorf("cap not pending")
			}
			return review, nil
		},
		detail:   fmt.Sprintf("Your vault %s at %s. Market ID %x.", v.Name, v.Address.Checksum(), id),
		failText: "The cap change did not simulate successfully.",
		row:      store.MorphoAction{Action: action, TargetKey: v.Key + ":" + m.Key, Target: v.Address.Checksum(), Asset: v.Asset.Symbol, Amount: firstNonEmpty(req.Amount, "0")},
	}, nil
}

func mustDecimal(s string, dec uint8) *big.Int {
	n, err := decimalToBase(strings.TrimSpace(s), dec)
	if err != nil {
		return big.NewInt(-1)
	}
	return n
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return b
}

func (a *API) planVaultReallocate(ctx context.Context, p *read.ReadPass, req MorphoManageRequest, owner core.Address) (morphoRun, error) {
	v, err := a.ownVault(ctx, p, req.Vault, owner)
	if err != nil {
		return morphoRun{}, err
	}
	from, fromSt, err := morphoCreatedMarket(ctx, p, req.Market)
	if err != nil {
		return morphoRun{}, err
	}
	to, _, err := morphoCreatedMarket(ctx, p, req.ToMarket)
	if err != nil {
		return morphoRun{}, err
	}
	if from.Key == to.Key || from.Loan.Address != v.Asset.Address || to.Loan.Address != v.Asset.Address {
		return morphoRun{}, NewError("invalid_markets", fmt.Sprintf("Choose two different markets that lend %s, by their exact keys from `Morpho markets` (you chose %s and %s).", v.Asset.Symbol, from.Key, to.Key))
	}
	amt, err := decimalToBase(strings.TrimSpace(req.Amount), v.Asset.Decimals)
	if err != nil || amt.Sign() <= 0 {
		return morphoRun{}, NewError("invalid_amount", fmt.Sprintf("Enter a positive %s amount.", v.Asset.Symbol))
	}
	pos, err := readMorphoPosition(ctx, p, from.Params.ID(), v.Address)
	if err != nil {
		return morphoRun{}, err
	}
	supplied := morpho.ToAssetsDown(pos.SupplyShares, fromSt.SupplyAssets, fromSt.SupplyShares)
	if supplied.Cmp(amt) < 0 {
		return morphoRun{}, NewError("reallocate_exceeds_supplied", fmt.Sprintf("Your vault has %s %s in %s.", formatBaseString(supplied.String(), v.Asset.Decimals), v.Asset.Symbol, from.Key))
	}
	if liq := new(big.Int).Sub(fromSt.SupplyAssets, fromSt.BorrowAssets); liq.Cmp(amt) < 0 {
		return morphoRun{}, NewError("withdraw_exceeds_available", fmt.Sprintf("Market %s can pay out at most %s %s right now.", from.Key, formatBaseString(liq.String(), v.Asset.Decimals), v.Asset.Symbol))
	}
	data, err := morpho.Reallocate([]morpho.Allocation{{Params: from.Params, Assets: new(big.Int).Sub(supplied, amt)}, {Params: to.Params, Assets: morpho.MaxAssets}})
	if err != nil {
		return morphoRun{}, NewError("invalid_morpho_action", "The reallocation could not be built.")
	}
	posProbe := func(m morpho.Market) sim.LPCall {
		return sim.LPCall{To: morpho.Blue, Data: morpho.Call(morpho.SelPosition, morpho.IDWord(m.Params.ID()), morpho.AddrWord(v.Address))}
	}
	mktProbe := func(m morpho.Market) sim.LPCall {
		return sim.LPCall{To: morpho.Blue, Data: morpho.Call(morpho.SelMarket, morpho.IDWord(m.Params.ID()))}
	}
	assetsOf := func(pos, mkt []byte) *big.Int {
		return morpho.ToAssetsDown(wordAt(pos, 0), wordAt(mkt, 0), wordAt(mkt, 1))
	}
	return morphoRun{
		calls:  []morphoCall{{to: v.Address, data: data, summary: walletbridge.CallSummary{Kind: "morpho_vault_reallocate", Asset: v.Asset.Symbol, Amount: amt.String(), Decimals: v.Asset.Decimals, Recipient: owner.Checksum()}}},
		probes: []sim.LPCall{posProbe(from), mktProbe(from), posProbe(to), mktProbe(to)},
		effects: func(before, after, _ [][]byte) (string, error) {
			for _, b := range append(append([][]byte{}, before...), after...) {
				if len(b) < 64 {
					return "", fmt.Errorf("probe")
				}
			}
			out := new(big.Int).Sub(assetsOf(before[0], before[1]), assetsOf(after[0], after[1]))
			in := new(big.Int).Sub(assetsOf(after[2], after[3]), assetsOf(before[2], before[3]))
			slack := big.NewInt(2) // shares rounding on both sides
			if new(big.Int).Abs(new(big.Int).Sub(out, amt)).Cmp(slack) > 0 || new(big.Int).Abs(new(big.Int).Sub(in, out)).Cmp(slack) > 0 {
				return "", fmt.Errorf("reallocation effects")
			}
			return fmt.Sprintf("Move %s %s of your vault %s from market %s to market %s (simulated: %s left %s, %s arrived in %s).",
				formatBaseString(amt.String(), v.Asset.Decimals), v.Asset.Symbol, v.Name, from.Key, to.Key,
				formatBaseString(out.String(), v.Asset.Decimals), from.Key, formatBaseString(in.String(), v.Asset.Decimals), to.Key), nil
		},
		detail:   fmt.Sprintf("Your vault %s at %s. The destination market's cap must allow the amount.", v.Name, v.Address.Checksum()),
		failText: "The reallocation did not simulate successfully. Check the destination market's cap on your vault.",
		row:      store.MorphoAction{Action: "vault_reallocate", TargetKey: v.Key + ":" + from.Key + ">" + to.Key, Target: v.Address.Checksum(), Asset: v.Asset.Symbol, Amount: amt.String()},
	}, nil
}

func (a *API) planVaultFee(ctx context.Context, p *read.ReadPass, req MorphoManageRequest, owner core.Address) (morphoRun, error) {
	v, err := a.ownVault(ctx, p, req.Vault, owner)
	if err != nil {
		return morphoRun{}, err
	}
	pct := strings.TrimSuffix(strings.TrimSpace(req.Amount), "%")
	fee, err := decimalToBase(pct, 16) // percent to WAD
	if err != nil || fee.Sign() < 0 || fee.Cmp(morpho.MaxFee) > 0 {
		return morphoRun{}, NewError("invalid_fee", "The fee is a percent from 0 to 50.")
	}
	cur, err := morphoWords(ctx, p, v.Address, morpho.SelFee, 1)
	if err != nil {
		return morphoRun{}, err
	}
	if cur[0].Cmp(fee) == 0 {
		return morphoRun{}, NewError("fee_unchanged", fmt.Sprintf("The fee of %s is already %s%%.", v.Key, pct))
	}
	recipient, err := morphoWords(ctx, p, v.Address, morpho.SelFeeRecipient, 1)
	if err != nil {
		return morphoRun{}, err
	}
	call := func(kind string, data []byte) morphoCall {
		return morphoCall{to: v.Address, data: data, summary: walletbridge.CallSummary{Kind: kind, Asset: v.Asset.Symbol, Amount: "0", Decimals: v.Asset.Decimals, Recipient: owner.Checksum()}}
	}
	var calls []morphoCall
	review := fmt.Sprintf("Set the performance fee of your vault %s to %s%% of the interest it earns.", v.Name, pct)
	if fee.Sign() > 0 && recipient[0].Sign() == 0 {
		d, _ := morpho.SetFeeRecipient(owner)
		calls = append(calls, call("morpho_vault_fee_recipient", d))
		review += " Fees go to your wallet."
	}
	d, _ := morpho.SetFee(fee)
	calls = append(calls, call("morpho_vault_fee", d))
	return morphoRun{
		calls:  calls,
		probes: []sim.LPCall{{To: v.Address, Data: morpho.SelFee}},
		effects: func(_, after, _ [][]byte) (string, error) {
			if f := wordAt(after[0], 0); f == nil || f.Cmp(fee) != 0 {
				return "", fmt.Errorf("fee not set")
			}
			return review, nil
		},
		detail:   fmt.Sprintf("Your vault %s at %s.", v.Name, v.Address.Checksum()),
		failText: "The fee change did not simulate successfully.",
		row:      store.MorphoAction{Action: "vault_fee", TargetKey: v.Key, Target: v.Address.Checksum(), Asset: v.Asset.Symbol, Amount: pct},
	}, nil
}

// planVaultRename sets a new name, symbol, or both on an own MetaMorpho V1.1 vault
// (setName and setSymbol, owner only). The saved name and key follow once it confirms.
func (a *API) planVaultRename(ctx context.Context, p *read.ReadPass, req MorphoManageRequest, owner core.Address) (morphoRun, error) {
	v, err := a.ownVault(ctx, p, req.Vault, owner)
	if err != nil {
		return morphoRun{}, err
	}
	name, symbol := strings.TrimSpace(req.Name), strings.TrimSpace(req.Symbol)
	if name == "" && symbol == "" {
		return morphoRun{}, NewError("invalid_name", "Give the vault's new name, its new symbol, or both.")
	}
	if strings.ContainsAny(name+symbol, "[]") {
		return morphoRun{}, NewError("invalid_name", "Type the vault name you want; a placeholder such as [PERSON_1] cannot be a vault name.")
	}
	if (name != "" && !morpho.ValidName(name)) || (symbol != "" && !morpho.ValidName(symbol)) {
		return morphoRun{}, NewError("invalid_name", fmt.Sprintf("Give a name and symbol of 1 to %d plain characters, without quotes.", morpho.MaxNameLength))
	}
	cur, err := morphoStrings(ctx, p, v.Address)
	if err != nil {
		return morphoRun{}, err
	}
	if name == cur[0] {
		name = ""
	}
	if symbol == cur[1] {
		symbol = ""
	}
	if name == "" && symbol == "" {
		return morphoRun{}, NewError("name_unchanged", fmt.Sprintf("Your vault %s already has that name and symbol.", v.Key))
	}
	if name != "" {
		if key := morphoVaultKey(name); key != v.Key && a.ownVaultKeyTaken(ctx, owner, key) {
			return morphoRun{}, NewError("vault_name_taken", fmt.Sprintf("You already have a vault called %s. Choose another name.", key))
		}
	}
	call := func(kind string, data []byte) morphoCall {
		return morphoCall{to: v.Address, data: data, summary: walletbridge.CallSummary{Kind: kind, Asset: v.Asset.Symbol, Amount: "0", Decimals: v.Asset.Decimals, Recipient: owner.Checksum()}}
	}
	var calls []morphoCall
	var parts []string
	wantName, wantSymbol := cur[0], cur[1]
	if name != "" {
		d, err := morpho.SetName(name)
		if err != nil {
			return morphoRun{}, NewError("invalid_name", "The new name could not be built.")
		}
		calls, wantName = append(calls, call("morpho_vault_name", d)), name
		parts = append(parts, fmt.Sprintf("its name from %q to %q", cur[0], name))
	}
	if symbol != "" {
		d, err := morpho.SetSymbol(symbol)
		if err != nil {
			return morphoRun{}, NewError("invalid_name", "The new symbol could not be built.")
		}
		calls, wantSymbol = append(calls, call("morpho_vault_symbol", d)), symbol
		parts = append(parts, fmt.Sprintf("its symbol from %q to %q", cur[1], symbol))
	}
	review := fmt.Sprintf("Change %s on your vault %s (%s).", strings.Join(parts, " and "), v.Key, v.Address.Checksum())
	if name != "" {
		review += fmt.Sprintf(" It will then be saved as %s.", morphoVaultKey(name))
	}
	return morphoRun{
		calls:  calls,
		probes: []sim.LPCall{{To: v.Address, Data: morpho.SelName}, {To: v.Address, Data: morpho.SelSymbol}},
		effects: func(_, after, _ [][]byte) (string, error) {
			n, ok1 := abiStringResult(after[0])
			s, ok2 := abiStringResult(after[1])
			if !ok1 || !ok2 || n != wantName || s != wantSymbol {
				return "", fmt.Errorf("name not set")
			}
			return review, nil
		},
		detail:   fmt.Sprintf("Your vault %s at %s.", v.Key, v.Address.Checksum()),
		failText: "The rename did not simulate successfully. Only the vault's owner can rename it.",
		row:      store.MorphoAction{Action: "vault_rename", TargetKey: v.Key, Target: v.Address.Checksum(), Asset: v.Asset.Symbol, Amount: "0"},
	}, nil
}

// morphoVaultKey is the key the app saves an own vault under: my- and its name as a slug.
func morphoVaultKey(name string) string {
	key := "my-" + strings.Trim(slugRE.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if key == "my-" {
		key = "my-vault"
	}
	return key
}

func (a *API) ownVaultKeyTaken(ctx context.Context, owner core.Address, key string) bool {
	own, err := a.store.MorphoVaults(ctx, owner.Checksum())
	if err != nil {
		return true
	}
	for _, v := range own {
		if v.Key == key {
			return true
		}
	}
	return false
}

// morphoStrings reads a vault's name() and symbol().
func morphoStrings(ctx context.Context, p *read.ReadPass, vault core.Address) ([2]string, error) {
	var out [2]string
	for i, sel := range [][]byte{morpho.SelName, morpho.SelSymbol} {
		raw, err := p.CallContract(ctx, vault, sel)
		if err != nil {
			return out, err
		}
		s, ok := abiStringResult(raw)
		if !ok {
			return out, NewError("vault_unreadable", "The vault's name could not be read.")
		}
		out[i] = s
	}
	return out, nil
}

// abiStringResult decodes the return data of a function that returns one string.
func abiStringResult(b []byte) (string, bool) {
	if len(b) < 64 || new(big.Int).SetBytes(b[:32]).Cmp(big.NewInt(32)) != 0 {
		return "", false
	}
	l := new(big.Int).SetBytes(b[32:64])
	if !l.IsInt64() || l.Int64() > int64(len(b)-64) {
		return "", false
	}
	return string(b[64 : 64+l.Int64()]), true
}

var wad = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

func (a *API) planLiquidate(ctx context.Context, p *read.ReadPass, req MorphoManageRequest, owner core.Address) (morphoRun, error) {
	m, st, err := morphoCreatedMarket(ctx, p, req.Market)
	if err != nil {
		return morphoRun{}, err
	}
	borrower, err := core.ParseAddress(strings.TrimSpace(req.Borrower))
	if err != nil || borrower.IsZero() {
		return morphoRun{}, NewError("invalid_borrower", "Give the borrower's address. Say `Morpho liquidations` to find unhealthy positions.")
	}
	if borrower == owner {
		return morphoRun{}, NewError("invalid_borrower", "Repay your own position instead of liquidating it.")
	}
	id := m.Params.ID()
	pos, err := readMorphoPosition(ctx, p, id, borrower)
	if err != nil {
		return morphoRun{}, err
	}
	price, err := morphoWords(ctx, p, m.Params.Oracle, morpho.SelPrice, 1)
	if err != nil {
		return morphoRun{}, err
	}
	h := morpho.PositionHealth(pos.BorrowShares, pos.Collateral, st.BorrowAssets, st.BorrowShares, price[0], m.Params.LLTV)
	if h.Factor == nil {
		return morphoRun{}, NewError("not_liquidatable", "That address has no debt in this market.")
	}
	if h.Factor.Cmp(wad) >= 0 {
		return morphoRun{}, NewError("not_liquidatable", fmt.Sprintf("That position is healthy (health factor %s), so it cannot be liquidated.", trimDecimals(formatBaseString(h.Factor.String(), 18), 2)))
	}
	// Repay the whole debt by shares when its collateral covers the incentive; otherwise
	// seize all the collateral and repay what it is worth.
	seizeAll := morpho.SeizedFor(h.Borrowed, price[0], m.Params.LLTV)
	seized, repaidShares, repayAssets := new(big.Int), new(big.Int), new(big.Int)
	if seizeAll.Cmp(pos.Collateral) <= 0 {
		repaidShares.Set(pos.BorrowShares)
		repayAssets.Set(h.Borrowed)
		seizeAll = morpho.SeizedFor(h.Borrowed, price[0], m.Params.LLTV)
	} else {
		seized.Set(pos.Collateral)
		seizeAll = new(big.Int).Set(pos.Collateral)
		// repaid = seized * price / 1e36 * 1e18 / LIF, rounded up.
		v := new(big.Int).Mul(seized, price[0])
		v.Quo(v, new(big.Int).Exp(big.NewInt(10), big.NewInt(36), nil))
		v.Mul(v, wad)
		lif := morpho.LiquidationIncentive(m.Params.LLTV)
		repayAssets.Add(v.Quo(v.Add(v, new(big.Int).Sub(lif, big.NewInt(1))), lif), big.NewInt(1))
	}
	approve := new(big.Int).Add(repayAssets, new(big.Int).Add(new(big.Int).Quo(repayAssets, big.NewInt(1000)), big.NewInt(1)))
	bal, err := morphoWords(ctx, p, m.Loan.Address, morpho.Call(morpho.SelBalanceOf, morpho.AddrWord(owner)), 1)
	if err != nil {
		return morphoRun{}, err
	}
	if bal[0].Cmp(approve) < 0 {
		return morphoRun{}, NewError("insufficient_funds", fmt.Sprintf("Liquidating this position needs about %s %s; the wallet holds less.", formatBaseString(approve.String(), m.Loan.Decimals), m.Loan.Symbol))
	}
	data, err := morpho.Liquidate(m.Params, borrower, seized, repaidShares)
	if err != nil {
		return morphoRun{}, NewError("invalid_morpho_action", "The liquidation could not be built.")
	}
	calls := []morphoCall{
		morphoApproveCall("morpho_approve", m.Loan, morpho.Blue, approve),
		{to: morpho.Blue, data: data, summary: walletbridge.CallSummary{Kind: "morpho_liquidate", Asset: m.Loan.Symbol, Amount: repayAssets.String(), Decimals: m.Loan.Decimals, Recipient: owner.Checksum()}},
		morphoApproveCall("morpho_approve", m.Loan, morpho.Blue, new(big.Int)),
	}
	probes := []sim.LPCall{
		{To: m.Loan.Address, Data: morpho.Call(morpho.SelBalanceOf, morpho.AddrWord(owner))},
		{To: m.Loan.Address, Data: morpho.Call(morpho.SelAllowance, morpho.AddrWord(owner), morpho.AddrWord(morpho.Blue))},
		{To: m.Collateral.Address, Data: morpho.Call(morpho.SelBalanceOf, morpho.AddrWord(owner))},
		{To: morpho.Blue, Data: morpho.Call(morpho.SelPosition, morpho.IDWord(id), morpho.AddrWord(borrower))},
	}
	hf := trimDecimals(formatBaseString(h.Factor.String(), 18), 2)
	return morphoRun{
		calls:  calls,
		probes: probes,
		effects: func(before, after, _ [][]byte) (string, error) {
			spent := new(big.Int).Sub(wordAt(before[0], 0), wordAt(after[0], 0))
			got := new(big.Int).Sub(wordAt(after[2], 0), wordAt(before[2], 0))
			if wordAt(after[1], 0).Sign() != 0 || spent.Sign() <= 0 || spent.Cmp(approve) > 0 || got.Sign() <= 0 ||
				wordAt(after[3], 1).Cmp(wordAt(before[3], 1)) >= 0 {
				return "", fmt.Errorf("liquidation effects")
			}
			gotValue := new(big.Int).Quo(new(big.Int).Mul(got, price[0]), new(big.Int).Exp(big.NewInt(10), big.NewInt(36), nil))
			return fmt.Sprintf("Liquidate %s in Morpho market %s (health factor %s). You repay %s %s of its debt and receive %s %s collateral, worth %s %s at the oracle price (incentive %s%%).",
				borrower.Checksum(), m.Key, hf, formatBaseString(spent.String(), m.Loan.Decimals), m.Loan.Symbol,
				formatBaseString(got.String(), m.Collateral.Decimals), m.Collateral.Symbol, formatBaseString(gotValue.String(), m.Loan.Decimals), m.Loan.Symbol,
				trimDecimals(formatBaseString(new(big.Int).Sub(morpho.LiquidationIncentive(m.Params.LLTV), wad).String(), 16), 2)), nil
		},
		detail:   fmt.Sprintf("Morpho Blue %s. The approval holds 0.1%% more for interest until inclusion and is reset to zero in the same batch.", morpho.Blue.Checksum()),
		failText: "The liquidation did not simulate successfully. The position may no longer be liquidatable.",
		row:      store.MorphoAction{Action: "liquidate", TargetKey: m.Key + ":" + borrower.Checksum(), Target: morpho.Blue.Checksum(), Asset: m.Loan.Symbol, Amount: repayAssets.String()},
	}, nil
}

// MorphoLiquidationCandidate is a borrower found in recent Borrow events.
type MorphoLiquidationCandidate struct {
	Market       string `json:"market"`
	Borrower     string `json:"borrower"`
	Borrowed     string `json:"borrowed"`
	Collateral   string `json:"collateral"`
	HealthFactor string `json:"healthFactor"`
	Liquidatable bool   `json:"liquidatable"`
	// The raw values behind the text, for the result builder.
	factor                 *big.Int
	loanDec, collDec       uint8
	loanSymbol, collSymbol string
}

// morphoScanBlocks is how far back the liquidation scan reads Borrow events. A public RPC
// keeps recent logs only; the user's own RPC may allow more.
const morphoScanBlocks, morphoScanChunk = 50_000, 10_000

// GetMorphoLiquidations finds borrowers in the existing markets from recent Borrow events
// through the user's RPC, and reads each position's health at one block.
func (a *API) GetMorphoLiquidations(ctx context.Context, _ struct{}) ([]MorphoLiquidationCandidate, error) {
	if err := a.requireStore(); err != nil {
		return nil, err
	}
	rt, err := a.openChain(ctx, core.Sepolia)
	if err != nil {
		return nil, paymentError(err)
	}
	defer rt.close()
	var markets []morpho.Market
	var states []morphoMarketState
	var prices []*big.Int
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		for _, m := range morpho.AllMarkets() {
			st, err := readMorphoMarket(ctx, p, m.Params.ID())
			if err != nil {
				return err
			}
			if st.LastUpdate.Sign() == 0 || st.BorrowShares.Sign() == 0 {
				continue
			}
			price, err := morphoWords(ctx, p, m.Params.Oracle, morpho.SelPrice, 1)
			if err != nil {
				return err
			}
			markets, states, prices = append(markets, m), append(states, st), append(prices, price[0])
		}
		return nil
	})
	if err != nil {
		return nil, mapChainAPIError(err)
	}
	borrowers := map[int]map[core.Address]bool{}
	chunks, refused := 0, 0
	for i, m := range markets {
		id := m.Params.ID()
		borrowers[i] = map[core.Address]bool{}
		for from := int64(head.Number) - morphoScanBlocks; from <= int64(head.Number); from += morphoScanChunk {
			to := from + morphoScanChunk - 1
			if to > int64(head.Number) {
				to = int64(head.Number)
			}
			raw, err := rt.rpc.Call(ctx, "eth_getLogs", map[string]any{"address": morpho.Blue.LowerHex(), "fromBlock": hexutil.EncodeUint64(uint64(max(from, 0))), "toBlock": hexutil.EncodeUint64(uint64(to)),
				"topics": []any{morpho.TopicBorrow.Hex(), hexutil.Encode(id[:])}})
			chunks++
			if err != nil {
				refused++ // an RPC may keep recent logs only; the other ranges still count
				continue
			}
			var logs []struct{ Topics []string }
			if json.Unmarshal(raw, &logs) != nil {
				continue
			}
			for _, l := range logs {
				if len(l.Topics) >= 3 && isAddressTopic(l.Topics[2]) { // a short or non-address topic from a bad RPC must not panic or misparse
					if b, err := core.ParseAddress("0x" + l.Topics[2][26:]); err == nil {
						borrowers[i][b] = true
					}
				}
			}
		}
	}
	if chunks > 0 && refused == chunks {
		return nil, NewError("logs_unavailable", "Your RPC refused the Borrow event logs, so borrowers could not be found. You can still liquidate a known address.")
	}
	var out []MorphoLiquidationCandidate
	_, err = rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		out = nil
		for i, m := range markets {
			for b := range borrowers[i] {
				pos, err := readMorphoPosition(ctx, p, m.Params.ID(), b)
				if err != nil {
					return err
				}
				h := morpho.PositionHealth(pos.BorrowShares, pos.Collateral, states[i].BorrowAssets, states[i].BorrowShares, prices[i], m.Params.LLTV)
				if h.Factor == nil {
					continue
				}
				out = append(out, MorphoLiquidationCandidate{Market: m.Key, Borrower: b.Checksum(), Borrowed: formatBaseString(h.Borrowed.String(), m.Loan.Decimals),
					Collateral: formatBaseString(pos.Collateral.String(), m.Collateral.Decimals), HealthFactor: trimDecimals(formatBaseString(h.Factor.String(), 18), 2),
					Liquidatable: h.Factor.Cmp(wad) < 0, factor: h.Factor, loanDec: m.Loan.Decimals, collDec: m.Collateral.Decimals,
					loanSymbol: m.Loan.Symbol, collSymbol: m.Collateral.Symbol})
			}
		}
		return nil
	})
	if err != nil {
		return nil, mapChainAPIError(err)
	}
	hf := func(s string) float64 { f, _ := new(big.Float).SetString(s); v, _ := f.Float64(); return v }
	sort.Slice(out, func(i, j int) bool { return hf(out[i].HealthFactor) < hf(out[j].HealthFactor) })
	return out, nil
}

// GetMorphoHistory lists the wallet's Morpho actions, newest first.
func (a *API) GetMorphoHistory(ctx context.Context, _ struct{}) ([]store.MorphoAction, error) {
	if err := a.requireStore(); err != nil {
		return nil, err
	}
	owner, err := a.watchOwner(ctx)
	if err != nil {
		return nil, err
	}
	return a.store.MorphoActions(ctx, owner, false)
}

// morphoDeployGas asks the RPC how much gas a vault deployment needs and returns it plus
// 20% for the simulation. Sepolia charges far more gas per byte of new contract code than
// a local fork: a MetaMorpho vault creation used 30,956,961 gas on Sepolia (transaction
// 0xfcfe2ee4...e6, block 12071561) against about 4.2 million on a fork. A deployment
// that needs more than the block's gas limit is refused with that reason.
func morphoDeployGas(ctx context.Context, rt *chainRuntime, owner core.Address, c morphoCall) (uint64, error) {
	raw, err := rt.rpc.Call(ctx, "eth_estimateGas", map[string]string{"from": owner.LowerHex(), "to": c.to.LowerHex(), "data": hexutil.Encode(c.data)})
	if err != nil {
		return 0, NewError("simulation_unavailable", "The RPC could not estimate the vault's deployment gas, so nothing was sent.")
	}
	var hexGas string
	if json.Unmarshal(raw, &hexGas) != nil {
		return 0, NewError("simulation_unavailable", "The RPC returned no gas estimate for the vault, so nothing was sent.")
	}
	gas, err := hexutil.DecodeUint64(hexGas)
	if err != nil || gas == 0 {
		return 0, NewError("simulation_unavailable", "The RPC returned no gas estimate for the vault, so nothing was sent.")
	}
	raw, err = rt.rpc.Call(ctx, "eth_getBlockByNumber", "latest", false)
	var block struct {
		GasLimit hexutil.Uint64 `json:"gasLimit"`
	}
	if err == nil && json.Unmarshal(raw, &block) == nil && block.GasLimit > 0 && gas > uint64(block.GasLimit) {
		return 0, NewError("vault_too_large_for_network", fmt.Sprintf("Creating this vault needs about %.1f million gas, more than an Ethereum Sepolia block holds (%.1f million). Nothing was sent.",
			float64(gas)/1e6, float64(block.GasLimit)/1e6))
	}
	return gas + gas/5, nil
}

func isAddressTopic(t string) bool {
	return len(t) == 66 && strings.HasPrefix(strings.ToLower(t), "0x000000000000000000000000")
}
