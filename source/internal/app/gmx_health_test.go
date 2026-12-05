package app

import (
	"encoding/json"
	"math/big"
	"strings"
	"testing"
)

func usd8(dollars int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(dollars), big.NewInt(100_000_000))
}

func TestGMXHealthLevelsForLongsAndShorts(t *testing.T) {
	for _, c := range []struct {
		name        string
		mark, liq   int64
		long        bool
		level       string
		distanceBps int64
		moveUSD     int64
	}{
		{"long far", 2000, 1000, true, gmxHealthOK, 5000, 1000},
		{"long at 10% is ok", 2000, 1800, true, gmxHealthOK, 1000, 200},
		{"long under 10%", 2000, 1820, true, gmxHealthWarning, 900, 180},
		{"long at 5% is a warning", 2000, 1900, true, gmxHealthWarning, 500, 100},
		{"long under 5%", 2000, 1920, true, gmxHealthCritical, 400, 80},
		{"long at the price", 2000, 2000, true, gmxHealthLiquidatable, 0, 0},
		{"long past the price", 2000, 2100, true, gmxHealthLiquidatable, -500, 0},
		{"short far", 2000, 3000, false, gmxHealthOK, 5000, 1000},
		{"short under 10%", 2000, 2180, false, gmxHealthWarning, 900, 180},
		{"short under 5%", 2000, 2080, false, gmxHealthCritical, 400, 80},
		{"short past the price", 2000, 1900, false, gmxHealthLiquidatable, -500, 0},
	} {
		r, ok := gmxHealth(usd8(c.mark), usd8(c.liq), c.long)
		if !ok || r.Level != c.level || r.DistanceBps != c.distanceBps || r.MoveUSD.Cmp(usd8(c.moveUSD)) != 0 {
			t.Errorf("%s: got %+v (ok %t), want %s at %d bps moving %d USD", c.name, r, ok, c.level, c.distanceBps, c.moveUSD)
		}
	}
	for _, prices := range [][2]*big.Int{{nil, usd8(1)}, {usd8(1), nil}, {big.NewInt(0), usd8(1)}, {usd8(1), big.NewInt(-1)}} {
		if _, ok := gmxHealth(prices[0], prices[1], true); ok {
			t.Errorf("gmxHealth(%v, %v) reported a level", prices[0], prices[1])
		}
	}
}

func TestGMXHealthHysteresis(t *testing.T) {
	at := func(bps int64) gmxHealthReport {
		r, _ := gmxHealth(usd8(10_000), new(big.Int).Sub(usd8(10_000), big.NewInt(bps*10_000*100_000_000/10_000)), true)
		return r
	}
	for _, c := range []struct {
		prev string
		bps  int64
		want string
	}{
		{gmxHealthOK, 950, gmxHealthWarning},            // worsening applies at once
		{gmxHealthWarning, 1050, gmxHealthWarning},      // just over 10%: stays a warning
		{gmxHealthWarning, 1200, gmxHealthOK},           // 10% + 2 points: clears
		{gmxHealthCritical, 600, gmxHealthCritical},     // just over 5%: stays critical
		{gmxHealthCritical, 800, gmxHealthWarning},      // past 7%: down to a warning
		{gmxHealthCritical, 1300, gmxHealthOK},          // far away: clears
		{gmxHealthLiquidatable, 300, gmxHealthCritical}, // back above the price
	} {
		if got := gmxHealthWithHysteresis(c.prev, at(c.bps)); got != c.want {
			t.Errorf("from %s at %d bps: %s, want %s", c.prev, c.bps, got, c.want)
		}
	}
}

func TestGMXHealthText(t *testing.T) {
	if got := gmxPercentText(753); got != "7.53" {
		t.Errorf("percent = %q", got)
	}
	if got := gmxPercentText(-5); got != "-0.05" {
		t.Errorf("negative percent = %q", got)
	}
	// 13.15 USD size on 0.003997 ETH at 1,646.87 USD: about 2x.
	size := new(big.Int).Mul(big.NewInt(1315), new(big.Int).Exp(big.NewInt(10), big.NewInt(28), nil))
	coll := big.NewInt(3_997_000_000_000_000)
	if got := gmxLeverageText(size, coll, big.NewInt(164_687_000_000)); got != "1.99" {
		t.Errorf("leverage = %q", got)
	}
	if got := gmxLeverageText(size, big.NewInt(0), big.NewInt(1)); got != "" {
		t.Errorf("leverage without collateral = %q", got)
	}

	r, _ := gmxHealth(usd8(2000), usd8(1920), true)
	if s := gmxHealthSentence("ETH", true, r); !strings.Contains(s, "CRITICAL (under 5%)") || !strings.Contains(s, "ETH can fall") ||
		!strings.Contains(s, "stop-loss above the liquidation price") {
		t.Errorf("long critical sentence = %q", s)
	}
	r, _ = gmxHealth(usd8(2000), usd8(2180), false)
	if s := gmxHealthSentence("ETH", false, r); !strings.Contains(s, "WARNING (under 10%)") || !strings.Contains(s, "ETH can rise") ||
		!strings.Contains(s, "stop-loss below the liquidation price") {
		t.Errorf("short warning sentence = %q", s)
	}
	r, _ = gmxHealth(usd8(2000), usd8(2100), true)
	if s := gmxHealthSentence("ETH", true, r); !strings.Contains(s, "LIQUIDATABLE") {
		t.Errorf("liquidatable sentence = %q", s)
	}
}

// The liquidity risk read lists the riskiest position first and a position with no
// liquidation estimate last.
func TestGMXHealthReadPutsTheRiskiestFirst(t *testing.T) {
	e := newWatchTestEnv(t)
	position := func(long bool, mark, liq int64, key string) GMXPosition {
		r, _ := gmxHealth(usd8(mark), usd8(liq), long)
		return GMXPosition{Market: "ETH", long: long, health: r, Health: r.Level, key: key}
	}
	e.gmx = []GMXPosition{{Market: "BTC", key: "unknown"}, position(true, 2000, 1000, "long"), position(false, 2000, 2080, "short")}
	local, _ := defiScopes(t, e.h)
	var out struct {
		Positions []struct{ Position, Market, Side, Health string }
	}
	if err := json.Unmarshal([]byte(defiReadResult(t, local, "gmx_health")), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Positions) != 3 || out.Positions[0].Health != gmxHealthCritical || out.Positions[0].Side != "short" ||
		out.Positions[1].Health != gmxHealthOK || out.Positions[2].Health != "" || out.Positions[2].Market != "BTC" || out.Positions[0].Position != "P1" {
		t.Fatalf("positions = %+v", out.Positions)
	}
}
