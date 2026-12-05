package pnl

import (
	"errors"
	"math/big"
	"testing"
)

func n(s string) *big.Int {
	v, ok := new(big.Int).SetString(s, 10)
	if !ok {
		panic(s)
	}
	return v
}

const (
	eth01 = "100000000000000000" // 0.1 ETH
	eth02 = "200000000000000000"
)

func TestAverageCostBuysAndPartialSell(t *testing.T) {
	fills := []Fill{
		// Out of order on purpose: Replay sorts by Seq.
		{Seq: 3, AssetIn: "USDC", AmountIn: n("300000000"), AssetOut: "ETH", AmountOut: n("150000000000000000"), FeeWei: n("7")},
		{Seq: 1, AssetIn: "ETH", AmountIn: n(eth01), AssetOut: "USDC", AmountOut: n("400000000"), FeeWei: n("5")},
		{Seq: 2, AssetIn: "ETH", AmountIn: n(eth02), AssetOut: "USDC", AmountOut: n("400000000"), FeeWei: n("6")},
	}
	b, err := Replay("ETH", fills)
	if err != nil {
		t.Fatal(err)
	}
	p := b.Positions["USDC"]
	// Bought 800 USDC for 0.3 ETH. Sold 300 USDC (3/8 of it) for 0.15 ETH.
	// Removed cost = 0.3 * 3/8 = 0.1125 ETH; realized = 0.15 - 0.1125 = 0.0375 ETH.
	if p.Qty.String() != "500000000" {
		t.Errorf("Qty = %s, want 500000000", p.Qty)
	}
	if want := big.NewRat(1875, 10000); p.Cost.Cmp(new(big.Rat).Mul(want, big.NewRat(1e18, 1))) != 0 {
		t.Errorf("Cost = %s wei, want 0.1875 ETH", p.Cost.FloatString(0))
	}
	if Floor(p.Realized).String() != "37500000000000000" {
		t.Errorf("Realized = %s, want 37500000000000000", Floor(p.Realized))
	}
	if p.FeesWei.String() != "18" || p.Fills != 3 || p.Untracked.Sign() != 0 {
		t.Errorf("fees %s fills %d untracked %s", p.FeesWei, p.Fills, p.Untracked)
	}

	v, err := p.Value(n("250000000000000000")) // 0.25 ETH to sell the 500 USDC now
	if err != nil {
		t.Fatal(err)
	}
	if Floor(v.Unrealized).String() != "62500000000000000" { // 0.25 - 0.1875
		t.Errorf("Unrealized = %s", Floor(v.Unrealized))
	}
	// Average cost: 0.1875 ETH / 500 USDC = 375000000 wei per USDC base unit.
	if v.AvgCost.Cmp(big.NewRat(375000000, 1)) != 0 {
		t.Errorf("AvgCost = %s", v.AvgCost.RatString())
	}
}

func TestSellBeyondTrackedQuantity(t *testing.T) {
	b, err := Replay("ETH", []Fill{
		{Seq: 1, AssetIn: "ETH", AmountIn: n(eth01), AssetOut: "USDC", AmountOut: n("100000000")},
		// Sells 150 USDC, of which only 100 has a recorded cost.
		{Seq: 2, AssetIn: "USDC", AmountIn: n("150000000"), AssetOut: "ETH", AmountOut: n("300000000000000000")},
	})
	if err != nil {
		t.Fatal(err)
	}
	p := b.Positions["USDC"]
	if p.Qty.Sign() != 0 || p.Untracked.String() != "50000000" {
		t.Errorf("Qty %s Untracked %s", p.Qty, p.Untracked)
	}
	// Proceeds for the tracked 100 of 150 = 0.2 ETH; cost 0.1 ETH; realized 0.1 ETH.
	if Floor(p.Realized).String() != eth01 {
		t.Errorf("Realized = %s, want %s", Floor(p.Realized), eth01)
	}
	if _, err := p.Value(n("1")); !errors.Is(err, ErrNoQty) {
		t.Errorf("valuing an empty position: err = %v", err)
	}
}

func TestLossAndRounding(t *testing.T) {
	b, err := Replay("ETH", []Fill{
		{Seq: 1, AssetIn: "ETH", AmountIn: n("10"), AssetOut: "USDC", AmountOut: n("3")},
		{Seq: 2, AssetIn: "USDC", AmountIn: n("1"), AssetOut: "ETH", AmountOut: n("1")},
	})
	if err != nil {
		t.Fatal(err)
	}
	p := b.Positions["USDC"]
	// Cost of 1 of 3 = 10/3; realized = 1 - 10/3 = -7/3, floored to -3.
	if p.Realized.Cmp(big.NewRat(-7, 3)) != 0 || Floor(p.Realized).String() != "-3" {
		t.Errorf("Realized = %s (floor %s)", p.Realized.RatString(), Floor(p.Realized))
	}
	if p.Cost.Cmp(big.NewRat(20, 3)) != 0 {
		t.Errorf("Cost = %s, want 20/3", p.Cost.RatString())
	}
}

func TestReplayRefusesBadFills(t *testing.T) {
	bad := []Fill{
		{AssetIn: "ETH", AmountIn: n("0"), AssetOut: "USDC", AmountOut: n("1")},
		{AssetIn: "ETH", AmountIn: n("1"), AssetOut: "USDC"},
		{AssetIn: "ETH", AmountIn: n("1"), AssetOut: "ETH", AmountOut: n("1")},
	}
	for i, f := range bad {
		if _, err := Replay("ETH", []Fill{f}); !errors.Is(err, ErrBadFill) {
			t.Errorf("case %d: err = %v", i, err)
		}
	}
	b, err := Replay("ETH", []Fill{{AssetIn: "USDC", AmountIn: n("1"), AssetOut: "DAI", AmountOut: n("1")}})
	if err != nil || b.Skipped != 1 || len(b.Positions) != 0 {
		t.Errorf("token-to-token fill: %+v, %v", b, err)
	}
}
