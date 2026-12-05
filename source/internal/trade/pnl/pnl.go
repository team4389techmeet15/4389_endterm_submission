// Package pnl computes trading positions and profit and loss from a ledger of
// verified fills (DA-84).
// It is pure: no I/O, no floating point. Amounts are integer base units and
// cost is an exact rational in quote base units (wei when the quote asset is ETH).
package pnl

import (
	"errors"
	"math/big"
	"sort"
)

// Fill is one settled trade as read from its verified receipt.
type Fill struct {
	Seq       int64 // ledger order: block number * 1e6 + log index, or any strictly increasing key
	AssetIn   string
	AmountIn  *big.Int // base units of AssetIn that left the account
	AssetOut  string
	AmountOut *big.Int // base units of AssetOut that arrived
	FeeWei    *big.Int // network fee paid, in wei
}

// Position is the tracked state of one non-quote asset.
type Position struct {
	Asset string
	// Qty is the tracked quantity in base units: bought through recorded fills
	// and not yet sold. Holdings from outside the ledger are not included.
	Qty *big.Int
	// Cost is the cost basis of Qty in quote base units (exact).
	Cost *big.Rat
	// Realized is realized profit or loss in quote base units (exact), before fees.
	Realized *big.Rat
	// Untracked is the amount sold beyond the tracked quantity: it had no
	// recorded cost, so no profit or loss is computed for it.
	Untracked *big.Int
	// FeesWei is the total network fee of this asset's fills.
	FeesWei *big.Int
	Fills   int
}

// Book is the result of replaying a ledger.
type Book struct {
	Quote     string
	Positions map[string]*Position
	// Skipped counts fills that touch no quote asset (token to token); they are
	// not priced in this version.
	Skipped int
}

var (
	// ErrBadFill reports a fill with a missing or non-positive amount.
	ErrBadFill = errors.New("pnl: fill amounts must be positive")
	// ErrNoQty reports a valuation of an empty position.
	ErrNoQty = errors.New("pnl: position holds no tracked quantity")
)

// Replay applies fills in Seq order with average-cost accounting against the
// quote asset (for example "ETH").
//
//	buy  (quote in, asset out): Qty += out; Cost += in
//	sell (asset in, quote out): of the amount sold, the part covered by Qty
//	     removes Cost * part / Qty and realizes its share of out minus that cost;
//	     any excess is Untracked.
func Replay(quote string, fills []Fill) (Book, error) {
	sorted := append([]Fill(nil), fills...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Seq < sorted[j].Seq })
	b := Book{Quote: quote, Positions: map[string]*Position{}}
	for _, f := range sorted {
		if !positive(f.AmountIn) || !positive(f.AmountOut) || f.AssetIn == f.AssetOut {
			return Book{}, ErrBadFill
		}
		fee := f.FeeWei
		if fee == nil {
			fee = new(big.Int)
		}
		switch {
		case f.AssetIn == quote:
			p := b.position(f.AssetOut)
			p.Qty.Add(p.Qty, f.AmountOut)
			p.Cost.Add(p.Cost, new(big.Rat).SetInt(f.AmountIn))
			p.FeesWei.Add(p.FeesWei, fee)
			p.Fills++
		case f.AssetOut == quote:
			p := b.position(f.AssetIn)
			tracked := new(big.Int).Set(f.AmountIn)
			if tracked.Cmp(p.Qty) > 0 {
				tracked.Set(p.Qty)
			}
			excess := new(big.Int).Sub(f.AmountIn, tracked)
			p.Untracked.Add(p.Untracked, excess)
			if tracked.Sign() > 0 {
				share := new(big.Rat).SetFrac(tracked, p.Qty)
				removed := new(big.Rat).Mul(p.Cost, share)
				proceeds := new(big.Rat).Mul(new(big.Rat).SetInt(f.AmountOut), new(big.Rat).SetFrac(tracked, f.AmountIn))
				p.Realized.Add(p.Realized, new(big.Rat).Sub(proceeds, removed))
				p.Cost.Sub(p.Cost, removed)
				p.Qty.Sub(p.Qty, tracked)
			}
			p.FeesWei.Add(p.FeesWei, fee)
			p.Fills++
		default:
			b.Skipped++
		}
	}
	return b, nil
}

func (b *Book) position(asset string) *Position {
	p, ok := b.Positions[asset]
	if !ok {
		p = &Position{
			Asset: asset, Qty: new(big.Int), Cost: new(big.Rat), Realized: new(big.Rat),
			Untracked: new(big.Int), FeesWei: new(big.Int),
		}
		b.Positions[asset] = p
	}
	return p
}

// Valuation is a position marked to an exit quote.
type Valuation struct {
	// ExitValue is what selling Qty would return now, in quote base units.
	ExitValue *big.Int
	// Unrealized is ExitValue minus Cost (exact).
	Unrealized *big.Rat
	// AvgCost is Cost / Qty: quote base units per asset base unit (exact).
	AvgCost *big.Rat
}

// Value marks p to exitValue, the quote received for selling all of p.Qty now
// (for example a QuoterV2 quote at a verified block).
func (p Position) Value(exitValue *big.Int) (Valuation, error) {
	if p.Qty == nil || p.Qty.Sign() <= 0 {
		return Valuation{}, ErrNoQty
	}
	if exitValue == nil || exitValue.Sign() < 0 {
		return Valuation{}, ErrBadFill
	}
	return Valuation{
		ExitValue:  new(big.Int).Set(exitValue),
		Unrealized: new(big.Rat).Sub(new(big.Rat).SetInt(exitValue), p.Cost),
		AvgCost:    new(big.Rat).Quo(p.Cost, new(big.Rat).SetInt(p.Qty)),
	}, nil
}

// Floor rounds an exact quote amount down to whole base units, toward negative
// infinity, for display.
func Floor(r *big.Rat) *big.Int {
	q, m := new(big.Int).QuoRem(r.Num(), r.Denom(), new(big.Int))
	if m.Sign() < 0 {
		q.Sub(q, big.NewInt(1))
	}
	return q
}

func positive(v *big.Int) bool { return v != nil && v.Sign() > 0 }
