// Package order holds trading order rules (DA-84):
// validation, trigger
// conditions, the state machine, and the minimum output and price limit a
// fill must carry. It is pure: no I/O, no floating point, no clock.
package order

import (
	"errors"
	"fmt"
	"math/big"

	"accesslayer/internal/trade/price"
)

// Kind is what an order does.
type Kind string

const (
	KindLimit      Kind = "limit"       // fill once when the price reaches the limit
	KindStopLoss   Kind = "stop_loss"   // sell once when the price falls to the stop
	KindTakeProfit Kind = "take_profit" // sell once when the price rises to the target
	KindDCA        Kind = "dca"         // fill a fixed amount once per period, FillsTotal times
)

// Op compares the market price with the order price.
type Op string

const (
	OpNone Op = ""    // DCA without a price condition
	OpLTE  Op = "lte" // trigger when market <= price
	OpGTE  Op = "gte" // trigger when market >= price
)

// State is an order's lifecycle state.
type State string

const (
	Armed     State = "armed"
	Triggered State = "triggered"
	Filling   State = "filling"
	Filled    State = "filled"
	Expired   State = "expired"
	Cancelled State = "cancelled"
	Failed    State = "failed"
)

// transitions lists every allowed state change.
var transitions = map[State]map[State]bool{
	Armed:     {Triggered: true, Expired: true, Cancelled: true},
	Triggered: {Filling: true, Armed: true, Expired: true, Cancelled: true},
	Filling:   {Filled: true, Armed: true, Failed: true},
}

// CanMove reports whether an order may move from one state to another.
func CanMove(from, to State) bool { return transitions[from][to] }

// Open reports whether the engine still watches an order in s.
func Open(s State) bool { return s == Armed || s == Triggered || s == Filling }

// Spec is an order as the user asked for it.
//
// Every order is exact input: AmountIn of AssetIn per fill, for AssetOut.
// Prices are "PriceQuote per PriceBase" in whole tokens, where {PriceBase,
// PriceQuote} == {AssetIn, AssetOut}. For example, selling 0.01 ETH for USDC
// at a limit of 46000 has AssetIn ETH, AssetOut USDC, PriceBase ETH,
// PriceQuote USDC, Op gte, Price 46000.
type Spec struct {
	Kind       Kind
	AssetIn    string
	AssetOut   string
	DecIn      uint8
	DecOut     uint8
	AmountIn   *big.Int
	PriceBase  string
	PriceQuote string
	Op         Op
	Price      *big.Rat // nil only for DCA without a condition
	// Floor is the worst acceptable price for a stop-loss (required), and an
	// optional worst price for a DCA fill. Limit and take-profit fills use Price.
	Floor *big.Rat
	// SlippageBps is the tolerance the user allows below the live quote, in
	// basis points. Zero means the app default.
	SlippageBps int64
	PeriodS     int64
	FillsTotal  int64
	ExpiresAtMs int64
}

// ErrSpec reports an order that cannot be accepted.
var ErrSpec = errors.New("order: invalid order")

func specErr(msg string) error { return fmt.Errorf("%w: %s", ErrSpec, msg) }

// Validate checks a spec against the rules for its kind at time nowMs.
func (s Spec) Validate(nowMs int64) error {
	if s.AssetIn == "" || s.AssetOut == "" || s.AssetIn == s.AssetOut {
		return specErr("assets must be two different symbols")
	}
	if s.AmountIn == nil || s.AmountIn.Sign() <= 0 {
		return specErr("amount must be positive")
	}
	if !((s.PriceBase == s.AssetIn && s.PriceQuote == s.AssetOut) || (s.PriceBase == s.AssetOut && s.PriceQuote == s.AssetIn)) {
		return specErr("price pair must be the two order assets")
	}
	if s.ExpiresAtMs <= nowMs {
		return specErr("expiry must be in the future")
	}
	positive := func(r *big.Rat) bool { return r != nil && r.Sign() > 0 }
	switch s.Kind {
	case KindLimit, KindTakeProfit:
		if !positive(s.Price) || (s.Op != OpLTE && s.Op != OpGTE) {
			return specErr("a limit or take-profit needs a price and a direction")
		}
		if s.Floor != nil || s.PeriodS != 0 || s.FillsTotal != 1 {
			return specErr("a limit or take-profit fills once with no floor or period")
		}
	case KindStopLoss:
		if !positive(s.Price) || s.Op != OpLTE && s.Op != OpGTE || !positive(s.Floor) {
			return specErr("a stop-loss needs a stop price, a direction, and a worst price")
		}
		if s.PeriodS != 0 || s.FillsTotal != 1 {
			return specErr("a stop-loss fills once")
		}
		if s.worse(s.Price, s.Floor) {
			return specErr("the worst price must be no better than the stop")
		}
	case KindDCA:
		if s.PeriodS < 60 || s.FillsTotal < 2 || s.FillsTotal > 1000 {
			return specErr("DCA needs a period of at least 60 seconds and 2 to 1000 fills")
		}
		if (s.Op == OpNone) != (s.Price == nil) {
			return specErr("a DCA price condition needs both a price and a direction")
		}
		if s.Price != nil && !positive(s.Price) || s.Floor != nil && !positive(s.Floor) {
			return specErr("DCA prices must be positive")
		}
		// The first fill is due at creation, so the last is due (FillsTotal-1) periods later.
		if last := nowMs + (s.FillsTotal-1)*s.PeriodS*1000; last >= s.ExpiresAtMs {
			return specErr("the order expires before its last fill is due")
		}
	default:
		return specErr("unknown order kind")
	}
	return nil
}

// worse reports whether price a is worse for this order than price b: it
// gives the user less AssetOut per AssetIn.
func (s Spec) worse(a, b *big.Rat) bool {
	// Out per in: if the price is quoted in AssetOut per AssetIn, higher is
	// better; otherwise lower is better.
	if s.PriceBase == s.AssetIn {
		return a.Cmp(b) < 0
	}
	return a.Cmp(b) > 0
}

// Met reports whether market satisfies the order's price condition.
// An order without a condition is always met.
func (s Spec) Met(market *big.Rat) bool {
	if s.Op == OpNone {
		return true
	}
	if market == nil {
		return false
	}
	c := market.Cmp(s.Price)
	return s.Op == OpLTE && c <= 0 || s.Op == OpGTE && c >= 0
}

// WorstPrice is the price below which a fill must not execute: the limit for
// limit and take-profit orders, the floor for stop-loss and DCA (nil when a
// DCA has no floor).
func (s Spec) WorstPrice() *big.Rat {
	switch s.Kind {
	case KindLimit, KindTakeProfit:
		return s.Price
	default:
		return s.Floor
	}
}

// MinOut is the smallest AssetOut, in base units, a fill of AmountIn may
// return at price p (rounded up, so a fill is never worse than p).
func (s Spec) MinOut(p *big.Rat) (*big.Int, error) {
	if p == nil || p.Sign() <= 0 {
		return nil, specErr("price must be positive")
	}
	// out/in in whole tokens.
	rate := new(big.Rat).Set(p)
	if s.PriceBase != s.AssetIn {
		rate.Inv(rate)
	}
	// base units: out = in * rate * 10^decOut / 10^decIn
	n := new(big.Int).Mul(s.AmountIn, rate.Num())
	n.Mul(n, pow10(s.DecOut))
	d := new(big.Int).Mul(rate.Denom(), pow10(s.DecIn))
	q, r := new(big.Int).QuoRem(n, d, new(big.Int))
	if r.Sign() != 0 {
		q.Add(q, big.NewInt(1))
	}
	if q.Sign() <= 0 {
		return nil, specErr("amount is too small for this price")
	}
	return q, nil
}

// SqrtLimit returns the sqrtPriceX96 at which a Uniswap V3 pool must stop the
// swap so it never trades past price p. pair describes the pool's tokens with
// BaseIsToken0 for the side PriceBase is on; zeroForOne is true when AssetIn
// is the pool's token0. The limit rounds in the direction that stops no later
// than p.
func SqrtLimit(p *big.Rat, pair price.Pair, zeroForOne bool) (*big.Int, error) {
	raw, err := pair.Raw(p)
	if err != nil {
		return nil, err
	}
	// Selling token0 lowers the pool price: the limit is a lower bound, round up.
	// Selling token1 raises it: the limit is an upper bound, round down.
	return price.SqrtFromRaw(raw, zeroForOne)
}

// Due reports whether a DCA order's next period has started.
func Due(nextAtMs, nowMs int64) bool { return nowMs >= nextAtMs }

// NextAt returns the next period start after a fill at fillMs, skipping
// periods that were missed while the app was closed: missed fills are not
// made up.
func NextAt(prevNextAtMs, periodS, fillMs int64) int64 {
	step := periodS * 1000
	next := prevNextAtMs + step
	if next <= fillMs {
		missed := (fillMs-next)/step + 1
		next += missed * step
	}
	return next
}

func pow10(d uint8) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(d)), nil)
}
