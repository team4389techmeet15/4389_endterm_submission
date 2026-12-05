package app

import (
	"context"
	"math/big"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/trade/order"
	"accesslayer/internal/turn"
)

// Uniswap V3 swaps as call drafts (step 6 of the lead's review of PR #22, Proposal DA-114).
// draft_swap uses them where the chain's protocol list pins the V3 pools, and a saved order
// can carry one, which makes a limit, stop or take-profit order: the Chainlink trigger of
// save_order, then this swap's draft for the user to approve. The swap is exact input on the
// best pinned pool, refused when the live quote is more than the default tolerance away
// from the pool's 10-minute average, and bounded at the live quote less that tolerance. An
// ETH leg wraps or unwraps WETH in its own call, as the decoders require.

// swapAction is the action name of a V3 swap. It is hidden from draft_action, whose model
// reaches swaps through draft_swap.
const swapAction = "swap"

func hasV3Pools(p registry.Protocols) bool { return p.UniswapV3 != nil && len(p.UniswapV3.Pools) > 0 }

func init() {
	actionTable[swapAction] = actionSpec{
		help: "swap sells amount of asset for asset_out on the Uniswap V3 WETH/USDC pools", hidden: true,
		fields: []string{"asset", "asset_out", "amount"}, supported: hasV3Pools, build: buildV3Swap,
		assets: func(registry.Protocols) []string { return []string{"ETH", "USDC", "WETH"} },
	}
}

// v3SwapPair resolves the two assets of a V3 swap, and reports false when no pinned pool
// trades them (ETH and WETH, or a token outside the pools).
func v3SwapPair(reg registry.Registry, v registry.V3TradeVenue, sell, buy string) (tradeAsset, tradeAsset, bool) {
	in, errIn := resolveTradeAsset(reg, v, sell)
	out, errOut := resolveTradeAsset(reg, v, buy)
	if errIn != nil || errOut != nil || in.Token == out.Token || len(v.PoolsFor(in.Token, out.Token)) == 0 {
		return tradeAsset{}, tradeAsset{}, false
	}
	return in, out, true
}

func buildV3Swap(ctx context.Context, s *toolScope, env paymentEnv, _ registry.Protocols, args actionArgs) (builtAction, string, error) {
	v, ok := env.registry.V3TradeVenue()
	if !ok {
		return builtAction{}, "", turn.RecoverableError{Code: "unsupported_action", Data: map[string]string{"chain": env.profile.ChainID.Name()}}
	}
	in, out, ok := v3SwapPair(env.registry, v, args.Asset, args.AssetOut)
	if !ok {
		return builtAction{}, "", turn.RecoverableError{Code: "unsupported_swap_pair", Data: map[string]any{"assets": []string{"ETH", "USDC", "WETH"}}}
	}
	amount, handle, err := s.actionAmount(ctx, args.Amount, in.Symbol, in.Decimals)
	if err != nil {
		return builtAction{}, "", err
	}
	// The price is USDC per WETH or ETH whichever way the swap goes.
	spec := order.Spec{Kind: order.KindLimit, AssetIn: in.Symbol, AssetOut: out.Symbol, DecIn: in.Decimals, DecOut: out.Decimals,
		AmountIn: amount.BigInt(), PriceBase: in.Symbol, PriceQuote: out.Symbol}
	if in.Symbol == "USDC" {
		spec.PriceBase, spec.PriceQuote = out.Symbol, in.Symbol
	}
	var m orderMarket
	err = s.api.readCallChain(ctx, env.profile.ChainID, env.sender, func(ctx context.Context, p *read.ReadPass) error {
		var err error
		m, err = readOrderMarket(ctx, p, env.registry, spec)
		return err
	})
	if err != nil {
		return builtAction{}, "", recoverableOr(ctx, s, err)
	}
	if quoteOffTwap(spec, m) {
		return builtAction{}, "", turn.RecoverableError{Code: "pool_price_unstable"}
	}
	least, err := orderFillMinOut(spec, m)
	if err != nil {
		return builtAction{}, "", recoverableOr(ctx, s, err)
	}
	minOut, err := core.UnitsFromBigInt(least)
	if err != nil {
		return builtAction{}, "", err
	}
	calls, expected, err := v3SwapCalls(env, v, in, out, amount, minOut, m.Quote.Pool.Fee, m.Head.TimeUnix+uint64(fillDeadline.Seconds()))
	if err != nil {
		return builtAction{}, "", recoverableOr(ctx, s, err)
	}
	return builtAction{
		Calls: calls, Expected: expected,
		Sends: []callAmount{{amount.BigInt(), in.Decimals, in.Symbol}}, Receives: []callAmount{{least, out.Decimals, out.Symbol}},
		Asset: in.Symbol, Amount: amount.FormatDecimals(in.Decimals),
	}, handle, nil
}

// v3SwapCalls builds an exact-input swap of amount for at least minOut on the pool of fee:
// a WETH wrap for an ETH input, the exact approval and the swap, and an unwrap of the least
// output for an ETH output. It returns what the user expects of the calls.
func v3SwapCalls(env paymentEnv, v registry.V3TradeVenue, in, out tradeAsset, amount, minOut core.Units, fee uint32, deadline uint64) ([]chain.Payload, execution.ExpectedEffects, error) {
	chainID, from := env.profile.ChainID, env.sender
	expected := execution.ExpectedEffects{NativeDebit: new(big.Int)}
	var calls []chain.Payload
	if in.Native {
		wrap, err := build.WETHDeposit(chainID, from, v.WETH9, amount)
		if err != nil {
			return nil, execution.ExpectedEffects{}, err
		}
		calls, expected.NativeDebit = append(calls, wrap), amount.BigInt()
	} else {
		expected.Debits = []execution.TokenDebit{{Token: in.Token, Amount: amount.BigInt()}}
	}
	approve, err := build.Approve(chainID, from, in.Token, v.Router, amount)
	if err != nil {
		return nil, execution.ExpectedEffects{}, err
	}
	swap, err := build.UniswapExactInputSingle(chainID, from, v.Router, in.Token, out.Token, fee, deadline, amount, minOut)
	if err != nil {
		return nil, execution.ExpectedEffects{}, turn.RecoverableError{Code: "invalid_amount"}
	}
	calls = append(calls, approve, swap)
	if out.Native {
		// Only the least output unwraps, so any better price stays as WETH.
		unwrap, err := build.WETHWithdraw(chainID, from, v.WETH9, minOut)
		if err != nil {
			return nil, execution.ExpectedEffects{}, err
		}
		calls, expected.NativeCredit = append(calls, unwrap), minOut.BigInt()
	} else {
		expected.Credits = []sim.ExpectedCredit{{Token: out.Token, Amount: minOut.BigInt()}}
	}
	return calls, expected, nil
}
