package app

import (
	"fmt"
	"math/big"
)

// GMX liquidation health (contract watcher plan, rule 4.3). Prices are USD with 8 decimals,
// the scale of the Chainlink feed that gmxPrice reads and of the liquidation estimate.

// Health levels of a GMX position, from safest to worst.
const (
	gmxHealthOK           = "ok"
	gmxHealthWarning      = "warning"
	gmxHealthCritical     = "critical"
	gmxHealthLiquidatable = "liquidatable"
)

// Thresholds in basis points of the mark price: under 10% is a warning, under 5% critical.
const (
	gmxWarningBps  = 1000
	gmxCriticalBps = 500
	// gmxRecoverBps is the hysteresis of the watcher: a level clears only after the
	// distance recovers this far above its threshold, so a price near a line does not
	// alert on every pass.
	gmxRecoverBps = 200
)

// gmxHealthReport is the liquidation health of one position at one mark price.
type gmxHealthReport struct {
	Level string
	// DistanceBps is how far the mark price may move against the position, in basis
	// points of the mark, before the liquidation price. It is zero or negative once the
	// position is liquidatable.
	DistanceBps int64
	// MoveUSD is that distance in USD with 8 decimals, never negative.
	MoveUSD *big.Int
}

// gmxHealth compares the mark price with the liquidation price. A long is liquidated when
// the price falls to the liquidation price, a short when it rises to it. It returns false
// when either price is missing or not positive.
func gmxHealth(mark, liquidation *big.Int, long bool) (gmxHealthReport, bool) {
	if mark == nil || liquidation == nil || mark.Sign() <= 0 || liquidation.Sign() <= 0 {
		return gmxHealthReport{}, false
	}
	move := new(big.Int).Sub(mark, liquidation)
	if !long {
		move.Neg(move)
	}
	bps := new(big.Int).Mul(move, big.NewInt(10_000))
	bps.Quo(bps, mark)
	r := gmxHealthReport{DistanceBps: bps.Int64(), MoveUSD: new(big.Int).Set(move)}
	if r.MoveUSD.Sign() < 0 {
		r.MoveUSD.SetInt64(0)
	}
	switch {
	case move.Sign() <= 0:
		r.Level = gmxHealthLiquidatable
	case r.DistanceBps < gmxCriticalBps:
		r.Level = gmxHealthCritical
	case r.DistanceBps < gmxWarningBps:
		r.Level = gmxHealthWarning
	default:
		r.Level = gmxHealthOK
	}
	return r, true
}

// gmxHealthWithHysteresis returns the level the watcher keeps for a position. A level only
// improves once the distance clears the worse threshold by gmxRecoverBps.
func gmxHealthWithHysteresis(prev string, r gmxHealthReport) string {
	rank := map[string]int{gmxHealthOK: 0, gmxHealthWarning: 1, gmxHealthCritical: 2, gmxHealthLiquidatable: 3}
	if rank[r.Level] >= rank[prev] {
		return r.Level
	}
	switch prev {
	case gmxHealthLiquidatable, gmxHealthCritical:
		if r.DistanceBps < gmxCriticalBps+gmxRecoverBps {
			return gmxHealthCritical
		}
		if r.DistanceBps < gmxWarningBps+gmxRecoverBps {
			return gmxHealthWarning
		}
	case gmxHealthWarning:
		if r.DistanceBps < gmxWarningBps+gmxRecoverBps {
			return gmxHealthWarning
		}
	}
	return r.Level
}

// gmxPercentText writes basis points as a percent with two decimals, such as "7.53". The
// decimal point keeps the value inside the amounts a hosted model sees hidden.
func gmxPercentText(bps int64) string {
	sign := ""
	if bps < 0 {
		sign, bps = "-", -bps
	}
	return fmt.Sprintf("%s%d.%02d", sign, bps/100, bps%100)
}

// gmxHealthSentence explains the health of a position in plain words. It names the
// direction of the price move that liquidates the position and, at warning or worse, the
// actions the app supports.
func gmxHealthSentence(market string, long bool, r gmxHealthReport) string {
	toward := "rise"
	if long {
		toward = "fall"
	}
	switch r.Level {
	case gmxHealthLiquidatable:
		return fmt.Sprintf("Liquidation risk: LIQUIDATABLE. The %s price is past the estimated liquidation price, so a GMX keeper can liquidate this position at any time. Closing it now may recover part of the collateral.", market)
	case gmxHealthCritical, gmxHealthWarning:
		label, limit := "CRITICAL", "5"
		if r.Level == gmxHealthWarning {
			label, limit = "WARNING", "10"
		}
		protect := "above"
		if !long {
			protect = "below"
		}
		return fmt.Sprintf("Liquidation risk: %s (under %s%%). Distance to liquidation %s%%: %s can %s %s USD before liquidation. To lower the risk, close half the position, or set a stop-loss %s the liquidation price.",
			label, limit, gmxPercentText(r.DistanceBps), market, toward, gmxUSDText(r.MoveUSD, 8), protect)
	}
	return fmt.Sprintf("Liquidation risk: low. Distance to liquidation %s%%: %s can %s %s USD before liquidation.",
		gmxPercentText(r.DistanceBps), market, toward, gmxUSDText(r.MoveUSD, 8))
}

// gmxLeverageText is size divided by the USD value of the collateral, with two decimals,
// such as "2.01". It returns "" when the collateral value is unknown.
func gmxLeverageText(sizeUSD30, collateralWei, markUSD8 *big.Int) string {
	if sizeUSD30 == nil || collateralWei == nil || markUSD8 == nil || collateralWei.Sign() <= 0 || markUSD8.Sign() <= 0 {
		return ""
	}
	// collateral USD with 30 decimals = wei * mark(8) * 10^4; leverage * 100 = size*100 / that.
	collUSD30 := new(big.Int).Mul(collateralWei, markUSD8)
	collUSD30.Mul(collUSD30, big.NewInt(10_000))
	hundredths := new(big.Int).Mul(sizeUSD30, big.NewInt(100))
	hundredths.Quo(hundredths, collUSD30)
	return fmt.Sprintf("%d.%02d", new(big.Int).Quo(hundredths, big.NewInt(100)), new(big.Int).Rem(hundredths, big.NewInt(100)))
}
