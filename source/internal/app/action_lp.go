package app

import (
	"context"
	"encoding/json"
	"math/big"
	"strings"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/lp"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// Uniswap V3 liquidity call drafts (step 9 of the lead's review of PR #22, Proposal DA-113).
// They reuse the Wallet view's checked preparation (prepareLP): the owner and pool of a
// position, the price against the 10-minute average, and 1% minimums. A mint or an increase
// is one batch: the WETH wrap it needs, an exact approval of each token, the manager call,
// and a revoke of each approval after it, because the manager may take less. A position is
// named by its P ref from chain_get_positions, never by its on-chain ID.

// lpRefDomain is the owner ref domain of a V3 liquidity position.
const lpRefDomain = "v3_liquidity"

// lpFeeTiers maps the fee_tier argument to the pool fee in hundredths of a basis point.
var lpFeeTiers = map[string]uint32{"0.01": 100, "0.05": 500, "0.3": 3000, "1": 10000}

func hasV3Positions(p registry.Protocols) bool {
	return p.UniswapV3 != nil && !p.UniswapV3.PositionManager.IsZero() && len(p.UniswapV3.Pools) > 0
}

func init() {
	assets := func(registry.Protocols) []string { return []string{"USDC", "WETH"} }
	actionTable["lp_mint"] = actionSpec{
		help:   "lp_mint opens a Uniswap V3 WETH/USDC position at fee_tier between price_lower and price_upper USDC per WETH, funded with amount of one asset; never ask for the other: the app adds what the range needs",
		fields: []string{"asset", "amount", "fee_tier", "price_lower", "price_upper"}, assets: assets, supported: hasV3Positions,
		build: buildLP("mint"), afterDispatch: recordLPDraft,
	}
	actionTable["lp_increase"] = actionSpec{
		help:   "lp_increase adds amount of asset, and the other token the range needs, to position",
		fields: []string{"position", "asset", "amount"}, assets: assets, supported: hasV3Positions,
		build: buildLP("increase"), afterDispatch: recordLPDraft,
	}
	actionTable["lp_decrease"] = actionSpec{
		help:   "lp_decrease removes amount percent (above 0, at most 100) of position's liquidity and collects it and its fees to the wallet in one transaction; to close or exit a position use lp_decrease with amount 100",
		fields: []string{"position", "amount"}, supported: hasV3Positions, build: buildLP("decrease"), afterDispatch: recordLPDraft,
	}
	actionTable["lp_collect"] = actionSpec{
		help: "lp_collect collects the fees owed to position", fields: []string{"position"}, supported: hasV3Positions,
		build: buildLP("collect"), afterDispatch: recordLPDraft,
	}
	actionTable["lp_burn"] = actionSpec{
		help: "lp_burn only deletes the empty position NFT after lp_decrease 100 was confirmed; never use it to withdraw", fields: []string{"position"}, supported: hasV3Positions,
		build: buildLP("burn"), afterDispatch: recordLPDraft,
	}
}

// lpPositionID resolves a P ref of this conversation to the token ID of a V3 position.
func (s *toolScope) lpPositionID(ctx context.Context, ref string) (string, error) {
	r, err := s.api.store.ResolveOwnerRef(ctx, s.privacy.ConversationID(), strings.TrimSpace(ref))
	if err != nil || r.Kind != store.RefPosition || r.Domain != lpRefDomain {
		return "", turn.RecoverableError{Code: "unknown_position", Data: map[string]string{"read": "chain_get_positions liquidity"}}
	}
	return r.Value, nil
}

func buildLP(kind string) func(context.Context, *toolScope, paymentEnv, registry.Protocols, actionArgs) (builtAction, string, error) {
	return func(ctx context.Context, s *toolScope, env paymentEnv, _ registry.Protocols, args actionArgs) (builtAction, string, error) {
		v, ok := env.registry.V3TradeVenue()
		if !ok || v.PositionManager.IsZero() {
			return builtAction{}, "", turn.RecoverableError{Code: "unsupported_action", Data: map[string]string{"chain": env.profile.ChainID.Name()}}
		}
		r := LPActionRequest{Action: kind, LowerPrice: args.PriceLower, UpperPrice: args.PriceUpper}
		var err error
		if kind == "mint" {
			fee, ok := lpFeeTiers[args.FeeTier]
			if !ok {
				return builtAction{}, "", turn.RecoverableError{Code: "invalid_arguments", Data: map[string]any{"fee_tier": []string{"0.01", "0.05", "0.3", "1"}}}
			}
			r.Fee = fee
		} else if r.TokenID, err = s.lpPositionID(ctx, args.Position); err != nil {
			return builtAction{}, "", err
		}
		oneSide, handle := "", ""
		switch kind {
		case "mint", "increase":
			if args.Asset != "USDC" && args.Asset != "WETH" {
				return builtAction{}, "", turn.RecoverableError{Code: "unsupported_asset", Data: map[string]any{"assets": []string{"USDC", "WETH"}}}
			}
			decimals := uint8(6)
			if args.Asset == "WETH" {
				decimals = 18
			}
			amount, h, err := s.actionAmount(ctx, args.Amount, args.Asset, decimals)
			if err != nil {
				return builtAction{}, "", err
			}
			r.USDC, r.WETH, oneSide, handle = "0", "0", args.Asset, h
			if args.Asset == "USDC" {
				r.USDC = amount.FormatDecimals(6)
			} else {
				r.WETH = amount.FormatDecimals(18)
			}
		case "decrease":
			if !plainDecimal.MatchString(strings.TrimSpace(args.Amount)) {
				return builtAction{}, "", turn.RecoverableError{Code: "invalid_amount", Data: map[string]string{"amount": "a percent above 0 and at most 100"}}
			}
			r.Percent = strings.TrimSpace(args.Amount)
		}
		coord, done, err := s.api.callChain(ctx, env.profile.ChainID, env.sender)
		if err != nil {
			return builtAction{}, "", recoverableOr(ctx, s, err)
		}
		defer done()
		plan, err := prepareLP(ctx, coord.Reader.RunPass, v, env.sender, r, oneSide)
		if err != nil {
			return builtAction{}, "", recoverableOr(ctx, s, err)
		}
		built, err := lpCalls(env, v, plan)
		if err != nil {
			return builtAction{}, "", recoverableOr(ctx, s, err)
		}
		return built, handle, nil
	}
}

// lpCalls builds the calls of a checked liquidity action and what the user expects of them.
func lpCalls(env paymentEnv, v registry.V3TradeVenue, plan lpPlan) (builtAction, error) {
	chainID, from, act, pool := env.profile.ChainID, env.sender, plan.act, plan.pool
	manager := chain.Payload{ChainID: chainID, From: from, To: v.PositionManager, Value: core.ZeroUnits(), Data: plan.data}
	out := builtAction{Asset: "LP", Amount: plan.tokenID, Expected: execution.ExpectedEffects{NativeDebit: new(big.Int)}, Sends: []callAmount{}, Receives: []callAmount{}}
	// The owner's position count after the calls: one more after a mint, one less after a burn.
	countView := func(delta int64) execution.ExpectedView {
		after := new(big.Int).Add(plan.positions, big.NewInt(delta))
		return execution.ExpectedView{Call: sim.ViewCall{To: v.PositionManager, Data: lp.Encode("balanceOf(address)", gmxAddrWord(from))}, After: after.FillBytes(make([]byte, 32))}
	}
	tokens := []struct {
		token    core.Address
		symbol   string
		decimals uint8
	}{{pool.Token0, "USDC", 6}, {pool.Token1, "WETH", 18}}
	switch act.Kind {
	case "mint", "increase":
		var approvals, revokes []chain.Payload
		for i, amount := range []*big.Int{act.Amount0, act.Amount1} {
			if amount.Sign() == 0 {
				continue
			}
			units, err := core.UnitsFromBigInt(amount)
			if err != nil {
				return builtAction{}, err
			}
			approve, err := build.Approve(chainID, from, tokens[i].token, v.PositionManager, units)
			if err != nil {
				return builtAction{}, err
			}
			revoke, err := build.Approve(chainID, from, tokens[i].token, v.PositionManager, core.ZeroUnits())
			if err != nil {
				return builtAction{}, err
			}
			// The revokes nest after the spend: approve A, approve B, spend, revoke B, revoke A.
			approvals, revokes = append(approvals, approve), append([]chain.Payload{revoke}, revokes...)
			out.Expected.Debits = append(out.Expected.Debits, execution.TokenDebit{Token: tokens[i].token, Amount: amount})
			out.Sends = append(out.Sends, callAmount{amount, tokens[i].decimals, tokens[i].symbol})
		}
		if plan.wrapped != nil && plan.wrapped.Sign() > 0 {
			value, err := core.UnitsFromBigInt(plan.wrapped)
			if err != nil {
				return builtAction{}, err
			}
			out.Calls = append(out.Calls, chain.Payload{ChainID: chainID, From: from, To: v.WETH9, Value: value, Data: lp.Encode("deposit()")})
			out.Expected.NativeDebit = plan.wrapped
		}
		out.Calls = append(append(append(out.Calls, approvals...), manager), revokes...)
		if act.Kind == "mint" {
			out.Expected.Views = []execution.ExpectedView{countView(1)}
		}
	case "decrease":
		for i, least := range []*big.Int{act.Min0, act.Min1} {
			if least.Sign() > 0 {
				out.Expected.Credits = append(out.Expected.Credits, sim.ExpectedCredit{Token: tokens[i].token, Amount: least})
				out.Receives = append(out.Receives, callAmount{least, tokens[i].decimals, tokens[i].symbol})
			}
		}
		out.Calls = []chain.Payload{manager}
	case "collect":
		out.Calls = []chain.Payload{manager}
	case "burn":
		out.Calls = []chain.Payload{manager}
		out.Expected.Views = []execution.ExpectedView{countView(-1)}
	}
	extra, err := json.Marshal(lpDraftExtra{Kind: act.Kind, TokenID: plan.tokenID, Calldata: hexutil.Encode(plan.data)})
	if err != nil {
		return builtAction{}, err
	}
	out.Extra = extra
	return out, nil
}

// lpDraftExtra is a liquidity draft's data for its lp_actions row.
type lpDraftExtra struct {
	Kind, TokenID, Calldata string
}

// recordLPDraft records the lp_actions row of a dispatched liquidity draft under its wallet
// operation, so the wallet's answer and the receipt reconciliation update it, as for the
// Wallet view's liquidity actions.
// shortcut: the row is written just after the wallet opened, as recordBridgeDraft does; an
// answer faster than this write is not recorded on the row, and the call action still
// tracks the transaction.
func recordLPDraft(ctx context.Context, a *API, cd *callDraft, op walletbridge.Operation) error {
	var x lpDraftExtra
	if err := json.Unmarshal(cd.Extra, &x); err != nil {
		return err
	}
	return a.store.BeginLP(ctx, store.LPAction{Operation: op.OperationID, Owner: cd.Owner.Checksum(), TokenID: x.TokenID, Kind: x.Kind,
		Status: "awaiting_wallet", Calldata: x.Calldata})
}

// recordLPCallResult updates the lp_actions row of a liquidity call draft from its sign_call
// or send_calls answer. It does nothing for an operation that has no row.
func recordLPCallResult(ctx context.Context, a *API, r walletbridge.Result) {
	if a.store == nil {
		return
	}
	status, hash := string(r.Status), ""
	if r.Status == walletbridge.StatusOK {
		var txHash [32]byte
		switch {
		case r.SignCall != nil:
			txHash = r.SignCall.TxHash
		case r.SendCalls != nil:
			txHash = r.SendCalls.TxHash
		}
		status = "invalid_response"
		if txHash != ([32]byte{}) {
			status, hash = "submitted", hexutil.Encode(txHash[:])
		}
	}
	_, _ = a.store.LPWalletResult(ctx, r.OperationID, status, hash, r.ErrorCode, r.ErrorMessage)
}

// liquidityPositions reads the wallet's V3 positions in the venue's pools at one verified
// head, each with its P ref. Amounts go through the result builder.
func (s *toolScope) liquidityPositions(ctx context.Context) (json.RawMessage, error) {
	env, err := s.paymentEnv(ctx)
	if err != nil {
		return nil, err
	}
	v, ok := env.registry.V3TradeVenue()
	if !ok || v.PositionManager.IsZero() {
		return nil, turn.RecoverableError{Code: "unsupported_domain", Data: map[string]string{"domain": "liquidity", "chain": env.profile.ChainID.Name()}}
	}
	var views []LPPositionView
	more := false
	err = s.api.readCallChain(ctx, env.profile.ChainID, env.sender, func(ctx context.Context, pass *read.ReadPass) error {
		views, more = views[:0], false
		countRaw, err := lpRead(ctx, pass, v.PositionManager, 1, "balanceOf(address)", gmxAddrWord(env.sender))
		if err != nil {
			return err
		}
		count := new(big.Int).SetBytes(countRaw)
		index := new(big.Int)
		for checked := 0; checked < 20 && index.Cmp(count) < 0; checked++ {
			id, err := lpRead(ctx, pass, v.PositionManager, 1, "tokenOfOwnerByIndex(address,uint256)", gmxAddrWord(env.sender), index.FillBytes(make([]byte, 32)))
			if err != nil {
				return err
			}
			position, err := lpRead(ctx, pass, v.PositionManager, 12, "positions(uint256)", id)
			if err != nil {
				return err
			}
			view, err := lpReadPosition(ctx, pass, v, new(big.Int).SetBytes(id).String(), position)
			if err != nil {
				return err
			}
			if view.TokenID != "" {
				views = append(views, view)
			}
			index.Add(index, big.NewInt(1))
		}
		more = index.Cmp(count) < 0
		return nil
	})
	if err != nil {
		return nil, s.simulationFailure(ctx, err)
	}
	type line struct {
		Position string `json:"position"`
		FeeTier  string `json:"fee_tier"`
		Empty    bool   `json:"empty"`
		USDC     string `json:"usdc"`
		WETH     string `json:"weth"`
		FeesUSDC string `json:"fees_usdc"`
		FeesWETH string `json:"fees_weth"`
	}
	out := struct {
		Domain    string `json:"domain"`
		Positions []line `json:"positions"`
		More      bool   `json:"more,omitempty"`
		Note      string `json:"note,omitempty"`
	}{Domain: "liquidity", Positions: make([]line, len(views)), More: more}
	tiers := map[uint32]string{100: "0.01", 500: "0.05", 3000: "0.3", 10000: "1"}
	amounts := s.out.amounts()
	for i, view := range views {
		ref, err := s.api.store.GiveOwnerRef(ctx, s.privacy.ConversationID(), store.RefPosition, lpRefDomain, view.TokenID, s.api.clock().UnixMilli())
		if err != nil {
			return nil, err
		}
		out.Positions[i] = line{Position: ref, FeeTier: tiers[view.Fee], Empty: view.Liquidity == "0"}
		for _, f := range []struct {
			text     string
			decimals uint8
			symbol   string
			set      func(string)
		}{
			{view.USDC, 6, "USDC", func(v string) { out.Positions[i].USDC = v }},
			{view.WETH, 18, "WETH", func(v string) { out.Positions[i].WETH = v }},
			{view.FeesUSDC, 6, "USDC", func(v string) { out.Positions[i].FeesUSDC = v }},
			{view.FeesWETH, 18, "WETH", func(v string) { out.Positions[i].FeesWETH = v }},
		} {
			units, err := lpDecimal(f.text, f.decimals)
			if err != nil {
				return nil, err
			}
			amounts.exact(units, f.decimals, f.symbol, f.set)
		}
	}
	note, err := amounts.register(ctx)
	if err != nil {
		return nil, err
	}
	out.Note = note
	return json.Marshal(out)
}
