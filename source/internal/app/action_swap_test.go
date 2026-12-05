package app

import (
	"math/big"
	"slices"
	"testing"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

// A V3 swap draft (Proposal DA-114) decodes with the Sepolia lists and keeps the approval
// rule; an ETH input wraps first and an ETH output unwraps only the least output.
func TestV3SwapCallsDecodeAndPair(t *testing.T) {
	tokens, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	protocols, err := registry.LoadProtocols(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := tokens.V3TradeVenue()
	if !ok {
		t.Fatal("Sepolia has no V3 venue")
	}
	owner, _ := core.ParseAddress("0x00000000000000000000000000000000000000a1")
	env := paymentEnv{profile: store.RPCProfile{ChainID: core.Sepolia}, registry: tokens, sender: owner}
	targets := decode.NewTargets(protocols, tokens)
	u := func(n int64) core.Units { x, _ := core.UnitsFromBigInt(big.NewInt(n)); return x }
	cases := []struct {
		sell, buy string
		kinds     []decode.DefiKind
	}{
		{"WETH", "USDC", []decode.DefiKind{decode.KindERC20Approve, decode.KindUniswapV3ExactIn}},
		{"ETH", "USDC", []decode.DefiKind{decode.KindWETHDeposit, decode.KindERC20Approve, decode.KindUniswapV3ExactIn}},
		{"USDC", "ETH", []decode.DefiKind{decode.KindERC20Approve, decode.KindUniswapV3ExactIn, decode.KindWETHWithdraw}},
	}
	for _, c := range cases {
		in, out, ok := v3SwapPair(tokens, v, c.sell, c.buy)
		if !ok {
			t.Fatalf("%s for %s is not a V3 pair", c.sell, c.buy)
		}
		calls, expected, err := v3SwapCalls(env, v, in, out, u(1_000_000), u(900), v.Pools[1].Fee, 1_900_000_000)
		if err != nil {
			t.Fatal(err)
		}
		var kinds []decode.DefiKind
		var decoded []decode.DefiCall
		for _, p := range calls {
			dc, err := decode.DecodeCall(p, targets)
			if err != nil {
				t.Fatalf("%s->%s: %v", c.sell, c.buy, err)
			}
			if err := decode.CheckTargets(dc, protocols, tokens); err != nil {
				t.Fatalf("%s->%s: %v", c.sell, c.buy, err)
			}
			kinds, decoded = append(kinds, dc.Kind), append(decoded, dc)
		}
		if !slices.Equal(kinds, c.kinds) {
			t.Fatalf("%s->%s kinds %v, want %v", c.sell, c.buy, kinds, c.kinds)
		}
		if err := decode.CheckApprovalPairs(decoded, owner); err != nil {
			t.Fatalf("%s->%s: %v", c.sell, c.buy, err)
		}
		switch {
		case in.Native && (expected.NativeDebit.Int64() != 1_000_000 || len(expected.Debits) != 0):
			t.Fatalf("ETH input effects %+v", expected)
		case out.Native && (expected.NativeCredit == nil || expected.NativeCredit.Int64() != 900 || len(expected.Credits) != 0):
			t.Fatalf("ETH output effects %+v", expected)
		case !out.Native && (len(expected.Credits) != 1 || expected.Credits[0].Amount.Int64() != 900):
			t.Fatalf("token output effects %+v", expected)
		}
	}
	if _, _, ok := v3SwapPair(tokens, v, "ETH", "WETH"); ok {
		t.Fatal("ETH for WETH is a V3 swap")
	}
}

// save_order offers the hidden swap only where the chain pins the V3 pools, and
// draft_action never lists it.
func TestSwapIsHiddenFromDraftActionAndOfferedToOrders(t *testing.T) {
	protocols, err := registry.LoadProtocols(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(supportedActions(protocols), swapAction) {
		t.Fatal("draft_action lists the swap")
	}
	if !actionTable[swapAction].supported(protocols) || !orderFields(actionTable[swapAction]) {
		t.Fatal("save_order cannot carry the swap on Sepolia")
	}
	anvil, err := registry.LoadProtocols(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	if actionTable[swapAction].supported(anvil) {
		t.Fatal("the swap is offered on a chain without V3 pools")
	}
}
