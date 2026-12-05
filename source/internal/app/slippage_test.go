package app

import (
	"math/big"
	"testing"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/trade/order"
	"accesslayer/internal/trade/venue"
)

// The slippage bounds of docs/reference/SLIPPAGE-HANDLING.md: a fill takes the
// larger of its own floor and the live quote less 0.5%, refuses a quote far
// from the 600-second average, and LP minimums stay within 1% of the spot.

func orderSpec(t *testing.T, req CreateOrderRequest) order.Spec {
	t.Helper()
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := specFromRequest(reg, req, time.UnixMilli(1_000))
	if err != nil {
		t.Fatal(err)
	}
	return spec
}

func TestOrderFillMinOutTightensTheLiveQuoteAndKeepsTheStopFloor(t *testing.T) {
	limit := orderSpec(t, CreateOrderRequest{Kind: "limit", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01",
		PriceBase: "ETH", PriceQuote: "USDC", Op: "gte", Price: "46000", ExpiresInS: 3600})
	floor, err := limit.MinOut(limit.Price)
	if err != nil || floor.String() != "460000000" {
		t.Fatalf("limit minimum = %v, %v", floor, err)
	}
	takeProfit := limit
	takeProfit.Kind = order.KindTakeProfit
	stop := orderSpec(t, CreateOrderRequest{Kind: "stop_loss", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01",
		PriceBase: "ETH", PriceQuote: "USDC", Op: "lte", Price: "46000", Floor: "40000", ExpiresInS: 3600})
	dca := orderSpec(t, CreateOrderRequest{Kind: "dca", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01",
		PriceBase: "ETH", PriceQuote: "USDC", PeriodS: 3600, Fills: 2, ExpiresInS: 7200})

	cases := []struct {
		name  string
		spec  order.Spec
		quote int64
		want  string
	}{
		// The quote is 3% better than the limit, so the live floor is the bound.
		{"limit with a better quote", limit, 473_800_000, "471431000"},
		// The quote is only 0.1% better, so the order price stays the bound.
		{"limit with a barely better quote", limit, 460_460_000, "460000000"},
		{"take-profit with a better quote", takeProfit, 473_800_000, "471431000"},
		// A stop-loss keeps the user's floor even when the quote is far better.
		{"stop-loss keeps the floor", stop, 430_000_000, "400000000"},
		// A DCA has no floor, so the live quote less 0.5% is the bound.
		{"dca follows the quote", dca, 500_000_000, "497500000"},
	}
	for _, c := range cases {
		got, err := orderFillMinOut(c.spec, orderMarket{Quote: venue.Quote{AmountOut: big.NewInt(c.quote)}, MinOut: floorFor(c.spec)})
		if err != nil || got == nil || got.String() != c.want {
			t.Errorf("%s: minimum = %v, %v; want %s", c.name, got, err, c.want)
		}
	}
	if _, err := orderFillMinOut(limit, orderMarket{Quote: venue.Quote{AmountOut: new(big.Int)}, MinOut: floor}); err == nil {
		t.Error("a zero quote produced a minimum")
	}
	if _, err := orderFillMinOut(limit, orderMarket{Quote: venue.Quote{AmountOut: big.NewInt(1)}}); err == nil {
		t.Error("an order with a floor but no market minimum produced a bound")
	}
}

// floorFor is the order's own minimum at its worst price, nil when it has none.
func floorFor(spec order.Spec) *big.Int {
	if spec.WorstPrice() == nil {
		return nil
	}
	m, _ := spec.MinOut(spec.WorstPrice())
	return m
}

func TestQuoteOffTwapRefusesAMovedSpotAndExemptsStopLoss(t *testing.T) {
	limit := orderSpec(t, CreateOrderRequest{Kind: "limit", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01",
		PriceBase: "ETH", PriceQuote: "USDC", Op: "gte", Price: "46000", ExpiresInS: 3600})
	stop := orderSpec(t, CreateOrderRequest{Kind: "stop_loss", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01",
		PriceBase: "ETH", PriceQuote: "USDC", Op: "lte", Price: "46000", Floor: "40000", ExpiresInS: 3600})
	dca := orderSpec(t, CreateOrderRequest{Kind: "dca", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01",
		PriceBase: "ETH", PriceQuote: "USDC", PeriodS: 3600, Fills: 2, ExpiresInS: 7200})
	twap := big.NewRat(46100, 1)

	cases := []struct {
		name  string
		spec  order.Spec
		twap  *big.Rat
		quote int64
		off   bool
	}{
		{"quote at the average", limit, twap, 461_000_000, false},
		{"quote 0.4% below the average", limit, twap, 459_200_000, false},
		{"quote 2% below the average", limit, twap, 450_000_000, true},
		{"stop-loss is exempt", stop, twap, 400_000_000, false},
		{"missing average fails closed", dca, nil, 500_000_000, true},
	}
	for _, c := range cases {
		got := quoteOffTwap(c.spec, orderMarket{Twap: c.twap, Quote: venue.Quote{AmountOut: big.NewInt(c.quote)}, MinOut: floorFor(c.spec)})
		if got != c.off {
			t.Errorf("%s: off = %t, want %t", c.name, got, c.off)
		}
	}

	// The same quote keeps an armed limit order waiting with the TWAP reason.
	d := decideArmed(limit, store.TradeOrder{ExpiresAtMs: limit.ExpiresAtMs},
		orderMarket{Twap: twap, Quote: venue.Quote{AmountOut: big.NewInt(450_000_000)}, MinOut: floorFor(limit)}, 2_000)
	if d.Next != order.Armed || d.Reason != "quote_off_twap" {
		t.Errorf("decideArmed = %+v, want armed quote_off_twap", d)
	}
}

func TestLPPriceUnstableBoundsTheSpotAtOneHundredTicks(t *testing.T) {
	for _, c := range []struct {
		slot, mean int32
		unstable   bool
	}{
		{166100, 166000, false},
		{166000, 166100, false},
		{166101, 166000, true},
		{166000, 166101, true},
		{166000, 166000, false},
	} {
		if got := lpPriceUnstable(c.slot, c.mean); got != c.unstable {
			t.Errorf("lpPriceUnstable(%d, %d) = %t, want %t", c.slot, c.mean, got, c.unstable)
		}
	}
}

func TestLPSlippageMinKeepsOnePercentAndZero(t *testing.T) {
	for _, c := range []struct {
		in   int64
		want string
	}{
		{0, "0"},
		{1, "1"},
		{100, "99"},
		{10_000, "9900"},
	} {
		if got := lpSlippageMin(big.NewInt(c.in)); got.String() != c.want {
			t.Errorf("lpSlippageMin(%d) = %s, want %s", c.in, got, c.want)
		}
	}
}

func TestOrderSlippageChoiceIsUsedAndZeroMeansDefault(t *testing.T) {
	dca := orderSpec(t, CreateOrderRequest{Kind: "dca", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01",
		PriceBase: "ETH", PriceQuote: "USDC", PeriodS: 3600, Fills: 2, ExpiresInS: 7200})
	for _, c := range []struct {
		bps  int64
		want string
	}{{0, "497500000"}, {1, "499950000"}, {100, "495000000"}, {500, "475000000"}, {501, "497500000"}} {
		dca.SlippageBps = c.bps
		got, err := orderFillMinOut(dca, orderMarket{Quote: venue.Quote{AmountOut: big.NewInt(500_000_000)}})
		if err != nil || got == nil || got.String() != c.want {
			t.Errorf("%d bps: minimum = %v, %v; want %s", c.bps, got, err, c.want)
		}
	}
}

func TestSpecFromRequestAcceptsOneToFiveHundredBps(t *testing.T) {
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	req := CreateOrderRequest{Kind: "limit", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01",
		PriceBase: "ETH", PriceQuote: "USDC", Op: "gte", Price: "46000", ExpiresInS: 3600}
	for _, c := range []struct {
		in   int64
		want int64
	}{{0, 50}, {1, 1}, {500, 500}} {
		req.SlippageBps = c.in
		spec, err := specFromRequest(reg, req, time.UnixMilli(1_000))
		if err != nil || spec.SlippageBps != c.want {
			t.Errorf("%d bps: spec %d, err %v; want %d", c.in, spec.SlippageBps, err, c.want)
		}
	}
	for _, bad := range []int64{-1, 501} {
		req.SlippageBps = bad
		if _, err := specFromRequest(reg, req, time.UnixMilli(1_000)); apiCode(err) != "invalid_slippage" {
			t.Errorf("%d bps accepted: %v", bad, err)
		}
	}
}

func TestQuoteOffTwapFollowsTheChosenTolerance(t *testing.T) {
	limit := orderSpec(t, CreateOrderRequest{Kind: "limit", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01",
		PriceBase: "ETH", PriceQuote: "USDC", Op: "gte", Price: "46000", ExpiresInS: 3600})
	m := orderMarket{Twap: big.NewRat(46100, 1), Quote: venue.Quote{AmountOut: big.NewInt(458_000_000)}, MinOut: floorFor(limit)}
	limit.SlippageBps = 50
	if !quoteOffTwap(limit, m) {
		t.Error("a 0.65% deviation passed the 0.5% tolerance")
	}
	limit.SlippageBps = 100
	if quoteOffTwap(limit, m) {
		t.Error("a 0.65% deviation failed the 1% tolerance")
	}
}

func TestSlippagePercentText(t *testing.T) {
	for _, c := range []struct {
		bps  int64
		want string
	}{{0, "0.5%"}, {1, "0.01%"}, {5, "0.05%"}, {25, "0.25%"}, {50, "0.5%"}, {100, "1%"}, {500, "5%"}} {
		if got := slippagePercent(c.bps); got != c.want {
			t.Errorf("slippagePercent(%d) = %q, want %q", c.bps, got, c.want)
		}
	}
}
