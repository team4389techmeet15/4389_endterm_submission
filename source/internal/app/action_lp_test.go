package app

import (
	"math/big"
	"testing"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/lp"
	"accesslayer/internal/store"
	"accesslayer/internal/trade/price"
)

// The calls of a liquidity draft (Proposal DA-113) decode with the Sepolia lists and keep
// the approval rule: the wrap, an exact approval of each token, the mint, and the revokes
// nested after it.
func TestLPDraftCallsKeepTheApprovalRule(t *testing.T) {
	tokens, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	protocols, err := registry.LoadProtocols(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := tokens.V3TradeVenue()
	if !ok || v.PositionManager.IsZero() {
		t.Fatal("Sepolia has no V3 liquidity venue")
	}
	owner, _ := core.ParseAddress("0x00000000000000000000000000000000000000a1")
	env := paymentEnv{profile: store.RPCProfile{ChainID: core.Sepolia}, registry: tokens, sender: owner}
	pool := v.Pools[1]
	act := lp.Action{Kind: "mint", Amount0: big.NewInt(1_000_000), Amount1: big.NewInt(5e14), Min0: big.NewInt(990_000), Min1: big.NewInt(4e14),
		Lower: -200_000, Upper: -190_000, Deadline: 1_900_000_000}
	data, err := lp.Build(owner, pool, act)
	if err != nil {
		t.Fatal(err)
	}
	built, err := lpCalls(env, v, lpPlan{act: act, pool: pool, data: data, wrapped: big.NewInt(1e14), positions: big.NewInt(2)})
	if err != nil {
		t.Fatal(err)
	}
	targets := decode.NewTargets(protocols, tokens)
	var kinds []decode.DefiKind
	var decoded []decode.DefiCall
	for _, p := range built.Calls {
		c, err := decode.DecodeCall(p, targets)
		if err != nil {
			t.Fatalf("decode %x: %v", p.Data[:4], err)
		}
		if err := decode.CheckTargets(c, protocols, tokens); err != nil {
			t.Fatalf("%s: %v", c.Kind, err)
		}
		kinds, decoded = append(kinds, c.Kind), append(decoded, c)
	}
	want := []decode.DefiKind{decode.KindWETHDeposit, decode.KindERC20Approve, decode.KindERC20Approve, decode.KindV3Mint, decode.KindERC20Approve, decode.KindERC20Approve}
	if len(kinds) != len(want) {
		t.Fatalf("kinds %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("kinds %v, want %v", kinds, want)
		}
	}
	if decoded[4].Token != pool.Token1 || decoded[5].Token != pool.Token0 {
		t.Fatal("the revokes do not nest after the mint")
	}
	if err := decode.CheckApprovalPairs(decoded, owner); err != nil {
		t.Fatal(err)
	}
	e := built.Expected
	if e.NativeDebit.Cmp(big.NewInt(1e14)) != 0 || len(e.Debits) != 2 || len(e.Views) != 1 || new(big.Int).SetBytes(e.Views[0].After).Int64() != 3 {
		t.Fatalf("expected effects %+v", e)
	}
}

// One amount funds the liquidity of its own side only, and a range that takes only the
// other token at the price is refused.
func TestLPOneSide(t *testing.T) {
	lo, _ := price.SqrtRatioAtTick(-200)
	hi, _ := price.SqrtRatioAtTick(200)
	mid, _ := price.SqrtRatioAtTick(0)
	amount := big.NewInt(1_000_000)
	for side := range 2 {
		l, ok := lpOneSide(side, amount, lo, hi, mid)
		if !ok || l.Sign() <= 0 {
			t.Fatalf("side %d in range: %v %v", side, l, ok)
		}
		a0, a1 := lpAmounts(l, lo, hi, mid)
		if got := []*big.Int{a0, a1}[side]; got.Cmp(amount) > 0 {
			t.Fatalf("side %d needs %v of the given %v", side, got, amount)
		}
	}
	if _, ok := lpOneSide(0, amount, lo, hi, hi); ok {
		t.Fatal("token0 funded a range that sits below the price")
	}
	if _, ok := lpOneSide(1, amount, lo, hi, lo); ok {
		t.Fatal("token1 funded a range that sits above the price")
	}
}
