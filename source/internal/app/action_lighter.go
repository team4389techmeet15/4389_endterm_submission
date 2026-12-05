package app

import (
	"context"
	"math/big"
	"strings"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/execution"
	"accesslayer/internal/turn"
)

// Lighter testnet call drafts (step 4 of the lead's review of PR #22, Proposal DA-105).
// Each action is one Sepolia call to the pinned L1CoreMessaging contract. Before it builds
// the call, Go checks that Lighter's layer1BasicInfo still names that contract and reads the
// wallet's own Lighter account; the account index never comes from an argument.
//
// The order action only reduces or closes an open position: Lighter documents that the L1
// createOrder priority transaction submits reduce-only immediate-or-cancel orders, and no
// test has shown that it can open a position (review C16).

func hasLighter(p registry.Protocols) bool { return p.Lighter != nil }

func init() {
	actionTable["lighter_reduce"] = actionSpec{
		help:   "lighter_reduce reduces or closes the open Lighter testnet position in market position by amount, at worst_price USDC or better",
		fields: []string{"position", "amount", "worst_price"}, supported: hasLighter, build: buildLighterReduce,
	}
	actionTable["lighter_cancel_all"] = actionSpec{
		help: "lighter_cancel_all cancels every open Lighter testnet order", supported: hasLighter, build: buildLighterCancelAll,
	}
	actionTable["lighter_withdraw"] = actionSpec{
		help:   "lighter_withdraw withdraws USDC from Lighter testnet to the wallet",
		fields: []string{"amount"}, supported: hasLighter, build: buildLighterWithdraw,
	}
}

// lighterAccountFor checks the pinned contract and reads the sender's Lighter account.
func (s *toolScope) lighterAccountFor(ctx context.Context, env paymentEnv, p registry.Protocols) (lighterAccountRow, error) {
	if err := s.api.lighterCheckContract(ctx, p.Lighter.Messaging); err != nil {
		return lighterAccountRow{}, err
	}
	return s.api.lighterAccountOf(ctx, env.sender)
}

// Lighter actions move no token and no ETH in their own Sepolia transaction, so they expect
// no credit, no debit and no native value.
func lighterNoEffects() execution.ExpectedEffects {
	return execution.ExpectedEffects{NativeDebit: new(big.Int)}
}

func buildLighterReduce(ctx context.Context, s *toolScope, env paymentEnv, p registry.Protocols, args actionArgs) (builtAction, string, error) {
	acct, err := s.lighterAccountFor(ctx, env, p)
	if err != nil {
		return builtAction{}, "", err
	}
	markets, err := s.api.lighterMarketList(ctx)
	if err != nil {
		return builtAction{}, "", err
	}
	var m lighterMarket
	for _, c := range markets {
		if strings.EqualFold(c.Symbol, strings.TrimSpace(args.Position)) {
			m = c
		}
	}
	if m.Symbol == "" {
		return builtAction{}, "", turn.RecoverableError{Code: "lighter_unknown_market"}
	}
	var open *big.Int
	long := false
	for _, pos := range acct.Positions {
		if pos.Symbol != m.Symbol {
			continue
		}
		if n, err := lighterUnits(pos.Position, m.SizeDecimals); err == nil && n.Sign() > 0 {
			open, long = n, pos.Sign > 0
		}
	}
	if open == nil {
		return builtAction{}, "", turn.RecoverableError{Code: "lighter_no_position", Data: map[string]string{"market": m.Symbol}}
	}
	size, handle, err := s.actionAmount(ctx, args.Amount, m.Symbol, m.SizeDecimals)
	if err != nil {
		return builtAction{}, "", err
	}
	price, _, err := s.out.proposalAmount(ctx, s.resolver(), strings.TrimSpace(args.WorstPrice), "USDC", m.PriceDecimals, "", nil)
	if err != nil {
		return builtAction{}, "", err
	}
	if size.BigInt().Cmp(open) > 0 {
		return builtAction{}, "", turn.RecoverableError{Code: "lighter_reduce_exceeds_position", Data: map[string]string{"market": m.Symbol}}
	}
	if err := lighterOrderBounds(m, size.BigInt(), price.BigInt()); err != nil {
		return builtAction{}, "", err
	}
	if !size.BigInt().IsUint64() || !price.BigInt().IsUint64() {
		return builtAction{}, "", turn.RecoverableError{Code: "invalid_amount"}
	}
	// A market order whose price is the worst price; reducing a long sells and a short buys.
	order := build.LighterOrder{Account: acct.Index, Market: m.MarketID, BaseAmount: size.BigInt().Uint64(), Price: price.BigInt().Uint64(), Sell: long, OrderType: 1}
	payload, err := build.LighterCreateOrder(env.profile.ChainID, env.sender, p.Lighter.Messaging, order)
	if err != nil {
		return builtAction{}, "", turn.RecoverableError{Code: "invalid_amount"}
	}
	return builtAction{Calls: []chain.Payload{payload}, Expected: lighterNoEffects(), Asset: m.Symbol, Amount: size.FormatDecimals(m.SizeDecimals)}, handle, nil
}

func buildLighterCancelAll(ctx context.Context, s *toolScope, env paymentEnv, p registry.Protocols, _ actionArgs) (builtAction, string, error) {
	acct, err := s.lighterAccountFor(ctx, env, p)
	if err != nil {
		return builtAction{}, "", err
	}
	payload, err := build.LighterCancelAll(env.profile.ChainID, env.sender, p.Lighter.Messaging, acct.Index)
	if err != nil {
		return builtAction{}, "", err
	}
	return builtAction{Calls: []chain.Payload{payload}, Expected: lighterNoEffects()}, "", nil
}

func buildLighterWithdraw(ctx context.Context, s *toolScope, env paymentEnv, p registry.Protocols, args actionArgs) (builtAction, string, error) {
	acct, err := s.lighterAccountFor(ctx, env, p)
	if err != nil {
		return builtAction{}, "", err
	}
	amount, handle, err := s.actionAmount(ctx, args.Amount, "USDC", lighterUSDCDecimals)
	if err != nil {
		return builtAction{}, "", err
	}
	listed := false
	for _, as := range acct.Assets {
		listed = listed || (as.AssetID == lighterUSDCAsset && as.Symbol == "USDC")
	}
	available, err := lighterUnits(acct.AvailableBalance, lighterUSDCDecimals)
	if !listed || err != nil {
		return builtAction{}, "", errLighterUnavailable
	}
	if amount.BigInt().Cmp(available) > 0 {
		return builtAction{}, "", turn.RecoverableError{Code: "lighter_insufficient"}
	}
	if !amount.BigInt().IsUint64() {
		return builtAction{}, "", turn.RecoverableError{Code: "invalid_amount"}
	}
	payload, err := build.LighterWithdraw(env.profile.ChainID, env.sender, p.Lighter.Messaging, acct.Index, lighterUSDCAsset, amount.BigInt().Uint64())
	if err != nil {
		return builtAction{}, "", turn.RecoverableError{Code: "invalid_amount"}
	}
	n := amount.BigInt()
	// Lighter pays the USDC to the owner's own L1 address after the transaction is on chain
	// and its withdrawal delay, not inside this transaction. So the simulation cannot show a
	// credit and Expected states none; Receives tells the card what arrives later.
	return builtAction{
		Calls: []chain.Payload{payload}, Expected: lighterNoEffects(),
		Receives: []callAmount{{n, lighterUSDCDecimals, "USDC"}},
		Asset:    "USDC", Amount: amount.FormatDecimals(lighterUSDCDecimals),
	}, handle, nil
}
