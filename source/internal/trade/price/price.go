package price

import (
	"errors"
	"math/big"
	"regexp"
)

// Side names which pool token a price is quoted for.
//
// A pool's raw price is token1 per token0 in base units: (sqrtPriceX96 / 2^96)^2.
// A human price is "quote per base" in whole tokens, for example 2600 USDC per ETH.

var (
	q192 = new(big.Int).Lsh(big.NewInt(1), 192)

	// ErrPriceFormat reports a price that is not a positive plain decimal.
	ErrPriceFormat = errors.New("price: price must be a positive plain decimal")

	decimalPattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,30})(\.[0-9]{1,36})?$`)
)

// Pair describes a pool's two tokens for price conversion.
type Pair struct {
	Decimals0 uint8
	Decimals1 uint8
	// BaseIsToken0 is true when the human price is "token1 per token0"
	// (base = token0), false when it is "token0 per token1" (base = token1).
	BaseIsToken0 bool
}

// FloorBps returns x * (10000 - bps) / 10000, rounded up, so a minimum built
// from it is never looser than bps. It returns nil when x is not positive or
// bps is outside 0 to 9999.
func FloorBps(x *big.Int, bps int64) *big.Int {
	if x == nil || x.Sign() <= 0 || bps < 0 || bps >= 10_000 {
		return nil
	}
	n := new(big.Int).Mul(x, big.NewInt(10_000-bps))
	n.Add(n, big.NewInt(9_999))
	return n.Quo(n, big.NewInt(10_000))
}

// RawFromSqrt returns the exact raw price token1/token0 in base units for a sqrtPriceX96.
func RawFromSqrt(sqrtPriceX96 *big.Int) (*big.Rat, error) {
	if sqrtPriceX96 == nil || sqrtPriceX96.Sign() <= 0 {
		return nil, ErrSqrtRange
	}
	sq := new(big.Int).Mul(sqrtPriceX96, sqrtPriceX96)
	return new(big.Rat).SetFrac(sq, q192), nil
}

// Human converts an exact raw price (token1 per token0, base units) to a human
// "quote per base" price in whole tokens.
func (p Pair) Human(raw *big.Rat) (*big.Rat, error) {
	if raw == nil || raw.Sign() <= 0 {
		return nil, ErrPriceFormat
	}
	// token1 per token0 in whole tokens = raw * 10^dec0 / 10^dec1.
	h := new(big.Rat).Mul(raw, new(big.Rat).SetFrac(pow10(p.Decimals0), pow10(p.Decimals1)))
	if p.BaseIsToken0 {
		return h, nil
	}
	return h.Inv(h), nil
}

// Raw converts a human "quote per base" price back to the exact raw price
// token1 per token0 in base units.
func (p Pair) Raw(human *big.Rat) (*big.Rat, error) {
	if human == nil || human.Sign() <= 0 {
		return nil, ErrPriceFormat
	}
	h := new(big.Rat).Set(human)
	if !p.BaseIsToken0 {
		h.Inv(h)
	}
	return h.Mul(h, new(big.Rat).SetFrac(pow10(p.Decimals1), pow10(p.Decimals0))), nil
}

// HumanFromSqrt is Human(RawFromSqrt(sqrtPriceX96)).
func (p Pair) HumanFromSqrt(sqrtPriceX96 *big.Int) (*big.Rat, error) {
	raw, err := RawFromSqrt(sqrtPriceX96)
	if err != nil {
		return nil, err
	}
	return p.Human(raw)
}

// HumanAtTick is the human price at a tick, through SqrtRatioAtTick.
func (p Pair) HumanAtTick(tick int32) (*big.Rat, error) {
	s, err := SqrtRatioAtTick(tick)
	if err != nil {
		return nil, err
	}
	return p.HumanFromSqrt(s)
}

// SqrtFromRaw returns sqrt(raw) * 2^96 for an exact raw price, rounded down
// or up. A price limit rounds in the direction that stops the swap no later
// than the user's price.
func SqrtFromRaw(raw *big.Rat, roundUp bool) (*big.Int, error) {
	if raw == nil || raw.Sign() <= 0 {
		return nil, ErrPriceFormat
	}
	// floor(sqrt(num * 2^192 / den)), then adjust for the remainder.
	scaled := new(big.Int).Mul(raw.Num(), q192)
	q, r := new(big.Int).QuoRem(scaled, raw.Denom(), new(big.Int))
	s := new(big.Int).Sqrt(q)
	if roundUp {
		exact := r.Sign() == 0 && new(big.Int).Mul(s, s).Cmp(q) == 0
		if !exact {
			s.Add(s, big.NewInt(1))
		}
	}
	if s.Cmp(MinSqrtRatio) < 0 || s.Cmp(MaxSqrtRatio) >= 0 {
		return nil, ErrSqrtRange
	}
	return s, nil
}

// ParseDecimal parses a positive plain decimal such as "2600" or "0.0005"
// into an exact rational. Exponents, signs, separators, and zero are refused.
func ParseDecimal(s string) (*big.Rat, error) {
	if !decimalPattern.MatchString(s) {
		return nil, ErrPriceFormat
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() <= 0 {
		return nil, ErrPriceFormat
	}
	return r, nil
}

// AmountAt returns floor(amountIn * rate), the base-unit output that a raw
// rate (output base units per input base unit) gives for amountIn.
func AmountAt(amountIn *big.Int, rate *big.Rat) (*big.Int, error) {
	if amountIn == nil || amountIn.Sign() <= 0 || rate == nil || rate.Sign() <= 0 {
		return nil, ErrPriceFormat
	}
	n := new(big.Int).Mul(amountIn, rate.Num())
	return n.Quo(n, rate.Denom()), nil
}

func pow10(d uint8) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(d)), nil)
}
