package order

import (
	"errors"
	"math/big"
	"testing"

	"accesslayer/internal/trade/price"
)

const now = int64(1_000_000)

func rat(s string) *big.Rat {
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		panic(s)
	}
	return r
}

func n(s string) *big.Int {
	v, ok := new(big.Int).SetString(s, 10)
	if !ok {
		panic(s)
	}
	return v
}

// Sell 0.01 ETH for USDC once the price reaches 46,000 USDC per ETH.
func sellETHLimit() Spec {
	return Spec{
		Kind: KindLimit, AssetIn: "ETH", AssetOut: "USDC", DecIn: 18, DecOut: 6,
		AmountIn: n("10000000000000000"), PriceBase: "ETH", PriceQuote: "USDC",
		Op: OpGTE, Price: rat("46000"), FillsTotal: 1, ExpiresAtMs: now + 3600_000,
	}
}

// A stop-loss on a USDC position (quoted in ETH): sell 100 USDC for ETH once
// ETH rises to 47,000 USDC, which is USDC losing value against ETH. Paying more
// USDC per ETH is worse for a USDC seller, so the worst price, 48,000, is higher.
func stopSellUSDC() Spec {
	return Spec{
		Kind: KindStopLoss, AssetIn: "USDC", AssetOut: "ETH", DecIn: 6, DecOut: 18,
		AmountIn: n("100000000"), PriceBase: "ETH", PriceQuote: "USDC",
		Op: OpGTE, Price: rat("47000"), Floor: rat("48000"), FillsTotal: 1, ExpiresAtMs: now + 3600_000,
	}
}

func TestValidate(t *testing.T) {
	if err := sellETHLimit().Validate(now); err != nil {
		t.Fatalf("limit: %v", err)
	}
	if err := stopSellUSDC().Validate(now); err != nil {
		t.Fatalf("stop: %v", err)
	}
	dca := Spec{
		Kind: KindDCA, AssetIn: "ETH", AssetOut: "USDC", DecIn: 18, DecOut: 6, AmountIn: n("2000000000000000"),
		PriceBase: "ETH", PriceQuote: "USDC", PeriodS: 86400, FillsTotal: 7, ExpiresAtMs: now + 8*86400_000,
	}
	if err := dca.Validate(now); err != nil {
		t.Fatalf("dca: %v", err)
	}
	bad := map[string]func(s *Spec){
		"same assets":         func(s *Spec) { s.AssetOut = s.AssetIn },
		"zero amount":         func(s *Spec) { s.AmountIn = new(big.Int) },
		"pair not the assets": func(s *Spec) { s.PriceQuote = "DAI" },
		"expired":             func(s *Spec) { s.ExpiresAtMs = now },
		"no price":            func(s *Spec) { s.Price = nil },
		"no direction":        func(s *Spec) { s.Op = OpNone },
		"limit with floor":    func(s *Spec) { s.Floor = rat("1") },
		"limit twice":         func(s *Spec) { s.FillsTotal = 2 },
		"unknown kind":        func(s *Spec) { s.Kind = "margin" },
	}
	for name, mutate := range bad {
		s := sellETHLimit()
		mutate(&s)
		if err := s.Validate(now); !errors.Is(err, ErrSpec) {
			t.Errorf("limit %s: err = %v", name, err)
		}
	}
	// A stop whose worst price is better than the stop is refused.
	s := stopSellUSDC()
	s.Floor = rat("46000")
	if err := s.Validate(now); !errors.Is(err, ErrSpec) {
		t.Errorf("stop with a better-than-stop floor accepted")
	}
	s.Floor = nil
	if err := s.Validate(now); !errors.Is(err, ErrSpec) {
		t.Errorf("stop without a floor accepted")
	}
	d := dca
	d.PeriodS = 30
	if err := d.Validate(now); !errors.Is(err, ErrSpec) {
		t.Errorf("DCA with a 30 s period accepted")
	}
	d = dca
	d.ExpiresAtMs = now + 6*86400_000 // 7 daily fills need just over 6 days
	if err := d.Validate(now); !errors.Is(err, ErrSpec) {
		t.Errorf("DCA expiring before its last fill accepted")
	}
	d = dca
	d.Floor = rat("40000")
	if err := d.Validate(now); err != nil {
		t.Errorf("DCA with a worst price: %v", err)
	}
	d = dca
	d.Op = OpLTE
	if err := d.Validate(now); !errors.Is(err, ErrSpec) {
		t.Errorf("DCA with a direction but no price accepted")
	}
}

func TestMet(t *testing.T) {
	s := sellETHLimit()
	for market, want := range map[string]bool{"45999.99": false, "46000": true, "46500": true} {
		if got := s.Met(rat(market)); got != want {
			t.Errorf("Met(%s) = %v", market, got)
		}
	}
	s.Op = OpLTE
	if !s.Met(rat("45000")) || s.Met(rat("46001")) {
		t.Error("lte comparison wrong")
	}
	if s.Met(nil) {
		t.Error("nil market met a condition")
	}
	s.Op, s.Price = OpNone, nil
	if !s.Met(nil) {
		t.Error("an order without a condition must be met")
	}
}

func TestMinOut(t *testing.T) {
	// 0.01 ETH at 46,000 USDC per ETH = 460 USDC.
	got, err := sellETHLimit().MinOut(rat("46000"))
	if err != nil || got.String() != "460000000" {
		t.Fatalf("MinOut = %v, %v; want 460000000", got, err)
	}
	// 100 USDC at 48,000 USDC per ETH = 0.0020833... ETH, rounded up.
	got, err = stopSellUSDC().MinOut(rat("48000"))
	if err != nil || got.String() != "2083333333333334" {
		t.Fatalf("MinOut = %v, %v; want 2083333333333334", got, err)
	}
	tiny := sellETHLimit()
	tiny.AmountIn = big.NewInt(1)
	if got, err := tiny.MinOut(rat("46000")); err != nil || got.String() != "1" {
		t.Errorf("1 wei: MinOut = %v, %v; rounds up to 1", got, err)
	}
	if _, err := sellETHLimit().MinOut(nil); err == nil {
		t.Error("nil price accepted")
	}
	if w := stopSellUSDC().WorstPrice(); w.Cmp(rat("48000")) != 0 {
		t.Errorf("stop worst price = %s", w.RatString())
	}
	if w := sellETHLimit().WorstPrice(); w.Cmp(rat("46000")) != 0 {
		t.Errorf("limit worst price = %s", w.RatString())
	}
}

// Sepolia's pools: USDC is token0 (6 decimals), WETH is token1 (18 decimals).
var ethPair = price.Pair{Decimals0: 6, Decimals1: 18, BaseIsToken0: false}

func TestSqrtLimitDirection(t *testing.T) {
	p := rat("46000")
	exact, _ := ethPair.Raw(p)
	// Selling WETH (token1, zeroForOne false): an upper bound on token1/token0, rounded down.
	up, err := SqrtLimit(p, ethPair, false)
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := price.RawFromSqrt(up); r.Cmp(exact) > 0 {
		t.Error("ETH-in limit rounds past the price")
	}
	// Selling USDC (token0, zeroForOne true): a lower bound, rounded up.
	down, err := SqrtLimit(p, ethPair, true)
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := price.RawFromSqrt(down); r.Cmp(exact) < 0 {
		t.Error("USDC-in limit rounds past the price")
	}
	if new(big.Int).Sub(down, up).Cmp(big.NewInt(1)) > 0 {
		t.Errorf("rounding gap = %s, want at most 1", new(big.Int).Sub(down, up))
	}
	// The limit maps back to the price within one unit of the last decimal shown.
	h, _ := ethPair.HumanFromSqrt(up)
	if h.FloatString(2) != "46000.00" {
		t.Errorf("limit price = %s", h.FloatString(6))
	}
}

func TestStateMachine(t *testing.T) {
	allowed := [][2]State{
		{Armed, Triggered}, {Armed, Expired}, {Armed, Cancelled},
		{Triggered, Filling}, {Triggered, Armed}, {Triggered, Cancelled}, {Triggered, Expired},
		{Filling, Filled}, {Filling, Armed}, {Filling, Failed},
	}
	for _, m := range allowed {
		if !CanMove(m[0], m[1]) {
			t.Errorf("%s -> %s refused", m[0], m[1])
		}
	}
	for _, m := range [][2]State{{Filled, Armed}, {Cancelled, Armed}, {Armed, Filled}, {Filling, Cancelled}, {Expired, Triggered}} {
		if CanMove(m[0], m[1]) {
			t.Errorf("%s -> %s allowed", m[0], m[1])
		}
	}
	if !Open(Filling) || Open(Filled) {
		t.Error("Open is wrong")
	}
}

func TestNextAtSkipsMissedPeriods(t *testing.T) {
	const day = 86400
	start := int64(10_000_000)
	if got := NextAt(start, day, start+5_000); got != start+day*1000 {
		t.Errorf("on time: %d", got)
	}
	// The app was closed for three days: the next fill is the next period start, not three catch-up fills.
	fill := start + 3*day*1000 + 5_000
	if got := NextAt(start, day, fill); got != start+4*day*1000 {
		t.Errorf("after a gap: %d, want %d", got, start+4*day*1000)
	}
	if !Due(start, start) || Due(start, start-1) {
		t.Error("Due is wrong")
	}
}
