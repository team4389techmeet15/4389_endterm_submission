package price

import (
	"errors"
	"math/big"
	"testing"
)

func bi(s string) *big.Int {
	v, ok := new(big.Int).SetString(s, 10)
	if !ok {
		panic(s)
	}
	return v
}

func TestSqrtRatioAtTickKnownValues(t *testing.T) {
	cases := []struct {
		tick int32
		want string
	}{
		{0, "79228162514264337593543950336"}, // 2^96
		{MinTick, "4295128739"},
		{MaxTick, "1461446703485210103287273052203988822378723970342"},
	}
	for _, c := range cases {
		got, err := SqrtRatioAtTick(c.tick)
		if err != nil {
			t.Fatalf("tick %d: %v", c.tick, err)
		}
		if got.String() != c.want {
			t.Errorf("SqrtRatioAtTick(%d) = %s, want %s", c.tick, got, c.want)
		}
	}
	for _, bad := range []int32{MinTick - 1, MaxTick + 1} {
		if _, err := SqrtRatioAtTick(bad); !errors.Is(err, ErrTickRange) {
			t.Errorf("tick %d: err = %v, want ErrTickRange", bad, err)
		}
	}
}

// slot0 samples read from the four Sepolia WETH/USDC pools on 2026-11-26.
// The pool keeps tick = TickAtSqrtRatio(sqrtPriceX96).
var sepoliaSlot0 = []struct {
	sqrt string
	tick int32
}{
	{"372760937157935974234385491620978", 169135},
	{"373186587841455960191185700565752", 169158},
	{"373755352011826954955502780560708", 169188},
	{"369994183769822327336641654923179", 168986},
}

func TestTickAtSqrtRatioMatchesSepoliaPools(t *testing.T) {
	for _, s := range sepoliaSlot0 {
		sqrt := bi(s.sqrt)
		got, err := TickAtSqrtRatio(sqrt)
		if err != nil {
			t.Fatal(err)
		}
		if got != s.tick {
			t.Errorf("TickAtSqrtRatio(%s) = %d, want %d", s.sqrt, got, s.tick)
		}
		lo, _ := SqrtRatioAtTick(s.tick)
		hi, _ := SqrtRatioAtTick(s.tick + 1)
		if lo.Cmp(sqrt) > 0 || sqrt.Cmp(hi) >= 0 {
			t.Errorf("sqrt %s not in [%s, %s)", s.sqrt, lo, hi)
		}
	}
}

func TestTickRoundTrip(t *testing.T) {
	for _, tick := range []int32{MinTick, -500000, -1, 0, 1, 60, 169158, 500000, MaxTick - 1} {
		s, err := SqrtRatioAtTick(tick)
		if err != nil {
			t.Fatal(err)
		}
		got, err := TickAtSqrtRatio(s)
		if err != nil {
			t.Fatal(err)
		}
		if got != tick {
			t.Errorf("round trip of tick %d gave %d", tick, got)
		}
	}
	if _, err := TickAtSqrtRatio(MaxSqrtRatio); !errors.Is(err, ErrSqrtRange) {
		t.Errorf("MaxSqrtRatio: err = %v, want ErrSqrtRange", err)
	}
}

func TestMeanTick(t *testing.T) {
	// observe([1800, 0]) on the Sepolia 0.05% pool at block 12,218,042.
	got, err := MeanTick(16339715985576, 16340020469652, 1800)
	if err != nil || got != 169157 {
		t.Fatalf("MeanTick = %d, %v; want 169157", got, err)
	}
	// Negative deltas round toward negative infinity.
	if got, _ := MeanTick(0, -7, 2); got != -4 {
		t.Errorf("MeanTick(-7/2) = %d, want -4", got)
	}
	if got, _ := MeanTick(0, -8, 2); got != -4 {
		t.Errorf("MeanTick(-8/2) = %d, want -4", got)
	}
	if _, err := MeanTick(0, 1, 0); err == nil {
		t.Error("zero window must fail")
	}
}

// USDC is token0 (6 decimals) and WETH is token1 (18 decimals) on Sepolia.
var usdcPerETH = Pair{Decimals0: 6, Decimals1: 18, BaseIsToken0: false}

func TestHumanPriceSepolia(t *testing.T) {
	h, err := usdcPerETH.HumanFromSqrt(bi(sepoliaSlot0[1].sqrt))
	if err != nil {
		t.Fatal(err)
	}
	// QuoterV2 gave 450.440275 USDC for 0.01 ETH on this pool after its 0.05% fee,
	// so the spot price is a little above 45,044 USDC per ETH.
	lo, hi := big.NewRat(45000, 1), big.NewRat(45100, 1)
	if h.Cmp(lo) < 0 || h.Cmp(hi) > 0 {
		t.Fatalf("USDC per ETH = %s, want between 45000 and 45100", h.FloatString(4))
	}
	raw, err := usdcPerETH.Raw(h)
	if err != nil {
		t.Fatal(err)
	}
	back, _ := RawFromSqrt(bi(sepoliaSlot0[1].sqrt))
	if raw.Cmp(back) != 0 {
		t.Error("Raw(Human(x)) != x")
	}
}

func TestSqrtFromRawRoundTrip(t *testing.T) {
	for _, s := range sepoliaSlot0 {
		sqrt := bi(s.sqrt)
		raw, _ := RawFromSqrt(sqrt)
		down, err := SqrtFromRaw(raw, false)
		if err != nil || down.Cmp(sqrt) != 0 {
			t.Errorf("SqrtFromRaw(down) = %v, %v; want %s", down, err, s.sqrt)
		}
		up, err := SqrtFromRaw(raw, true)
		if err != nil || up.Cmp(sqrt) != 0 {
			t.Errorf("SqrtFromRaw(up) of an exact square = %v, %v; want %s", up, err, s.sqrt)
		}
	}
	// A non-square raw price rounds apart by one.
	raw := big.NewRat(2, 1)
	down, _ := SqrtFromRaw(raw, false)
	up, _ := SqrtFromRaw(raw, true)
	if new(big.Int).Sub(up, down).Cmp(big.NewInt(1)) != 0 {
		t.Errorf("round up - round down = %s, want 1", new(big.Int).Sub(up, down))
	}
}

func TestParseDecimal(t *testing.T) {
	for _, ok := range []string{"2600", "0.0005", "45000.123456"} {
		if _, err := ParseDecimal(ok); err != nil {
			t.Errorf("ParseDecimal(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "0", "0.0", "-1", "1e3", "1,000", " 5", "01", ".5", "5.", "NaN"} {
		if _, err := ParseDecimal(bad); err == nil {
			t.Errorf("ParseDecimal(%q) accepted", bad)
		}
	}
}

func TestAmountAt(t *testing.T) {
	// 0.01 ETH at 45,000 USDC per ETH = 450 USDC = 450000000 base units.
	rate, _ := usdcPerETH.Raw(big.NewRat(45000, 1))
	// rate is token1 per token0; ETH in means token1 in, so output per input is 1/rate.
	got, err := AmountAt(bi("10000000000000000"), new(big.Rat).Inv(rate))
	if err != nil || got.String() != "450000000" {
		t.Fatalf("AmountAt = %v, %v; want 450000000", got, err)
	}
	if _, err := AmountAt(big.NewInt(0), rate); err == nil {
		t.Error("zero amount accepted")
	}
}

func TestFloorBpsRoundsUpAndNeverLoosens(t *testing.T) {
	cases := []struct {
		x    string
		bps  int64
		want string
	}{
		{"10000", 0, "10000"},
		{"10000", 50, "9950"},
		{"10000", 9999, "1"},
		{"1", 9999, "1"},
		{"3", 5000, "2"}, // 1.5 rounds up, so the bound stays within 50%
		{"1000", 100, "990"},
		{"115792089237316195423570985008687907853269984665640564039457584007913129639935", 50,
			"115213128791129614446453130083644468314003634742312361219260296087873563991736"},
	}
	for _, c := range cases {
		if got := FloorBps(bi(c.x), c.bps); got == nil || got.String() != c.want {
			t.Errorf("FloorBps(%s, %d) = %v, want %s", c.x, c.bps, got, c.want)
		}
	}
	for _, bad := range []struct {
		x   *big.Int
		bps int64
	}{{nil, 50}, {big.NewInt(0), 50}, {big.NewInt(-1), 50}, {big.NewInt(1), -1}, {big.NewInt(1), 10000}, {big.NewInt(1), 20000}} {
		if got := FloorBps(bad.x, bad.bps); got != nil {
			t.Errorf("FloorBps(%v, %d) = %v, want nil", bad.x, bad.bps, got)
		}
	}
}
