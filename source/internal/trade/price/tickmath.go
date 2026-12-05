// Package price holds exact integer and rational price math for Uniswap V3
// pools (DA-84). It does no I/O, uses no
// floating point, and imports nothing from this module.
package price

import (
	"errors"
	"math/big"
)

// Tick bounds of Uniswap V3 (TickMath.MIN_TICK and MAX_TICK).
const (
	MinTick int32 = -887272
	MaxTick int32 = 887272
)

var (
	// MinSqrtRatio is SqrtRatioAtTick(MinTick).
	MinSqrtRatio = big.NewInt(4295128739)
	// MaxSqrtRatio is SqrtRatioAtTick(MaxTick).
	MaxSqrtRatio = mustHex("fffd8963efd1fc6a506488495d951d5263988d26")

	// ErrTickRange reports a tick outside [MinTick, MaxTick].
	ErrTickRange = errors.New("price: tick out of range")
	// ErrSqrtRange reports a sqrt price outside [MinSqrtRatio, MaxSqrtRatio).
	ErrSqrtRange = errors.New("price: sqrt price out of range")
)

// tickFactors are the TickMath.getSqrtRatioAtTick constants: for bit i of
// |tick|, the Q128.128 value of sqrt(1.0001)^-(2^i).
var tickFactors = [...]*big.Int{
	mustHex("fffcb933bd6fad37aa2d162d1a594001"),
	mustHex("fff97272373d413259a46990580e213a"),
	mustHex("fff2e50f5f656932ef12357cf3c7fdcc"),
	mustHex("ffe5caca7e10e4e61c3624eaa0941cd0"),
	mustHex("ffcb9843d60f6159c9db58835c926644"),
	mustHex("ff973b41fa98c081472e6896dfb254c0"),
	mustHex("ff2ea16466c96a3843ec78b326b52861"),
	mustHex("fe5dee046a99a2a811c461f1969c3053"),
	mustHex("fcbe86c7900a88aedcffc83b479aa3a4"),
	mustHex("f987a7253ac413176f2b074cf7815e54"),
	mustHex("f3392b0822b70005940c7a398e4b70f3"),
	mustHex("e7159475a2c29b7443b29c7fa6e889d9"),
	mustHex("d097f3bdfd2022b8845ad8f792aa5825"),
	mustHex("a9f746462d870fdf8a65dc1f90e061e5"),
	mustHex("70d869a156d2a1b890bb3df62baf32f7"),
	mustHex("31be135f97d08fd981231505542fcfa6"),
	mustHex("9aa508b5b7a84e1c677de54f3e99bc9"),
	mustHex("5d6af8dedb81196699c329225ee604"),
	mustHex("2216e584f5fa1ea926041bedfe98"),
	mustHex("48a170391f7dc42444e8fa2"),
}

var (
	q128       = new(big.Int).Lsh(big.NewInt(1), 128)
	maxUint256 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	low32Mask  = big.NewInt(0xffffffff)
)

// SqrtRatioAtTick returns sqrt(1.0001^tick) * 2^96 rounded up, exactly as
// Uniswap V3 TickMath.getSqrtRatioAtTick.
func SqrtRatioAtTick(tick int32) (*big.Int, error) {
	if tick < MinTick || tick > MaxTick {
		return nil, ErrTickRange
	}
	abs := int64(tick)
	if abs < 0 {
		abs = -abs
	}
	ratio := new(big.Int).Set(q128)
	for i, f := range tickFactors {
		if abs&(1<<i) == 0 {
			continue
		}
		if i == 0 {
			ratio.Set(f)
			continue
		}
		ratio.Mul(ratio, f)
		ratio.Rsh(ratio, 128)
	}
	if tick > 0 {
		ratio.Quo(maxUint256, ratio)
	}
	out := new(big.Int).Rsh(ratio, 32)
	if new(big.Int).And(ratio, low32Mask).Sign() != 0 {
		out.Add(out, big.NewInt(1))
	}
	return out, nil
}

// TickAtSqrtRatio returns the greatest tick whose sqrt ratio is at most
// sqrtPriceX96, as Uniswap V3 TickMath.getTickAtSqrtRatio.
func TickAtSqrtRatio(sqrtPriceX96 *big.Int) (int32, error) {
	if sqrtPriceX96 == nil || sqrtPriceX96.Cmp(MinSqrtRatio) < 0 || sqrtPriceX96.Cmp(MaxSqrtRatio) >= 0 {
		return 0, ErrSqrtRange
	}
	lo, hi := MinTick, MaxTick
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		r, err := SqrtRatioAtTick(mid)
		if err != nil {
			return 0, err
		}
		if r.Cmp(sqrtPriceX96) <= 0 {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo, nil
}

// MeanTick returns the arithmetic mean tick between two observe() tick
// cumulatives taken window seconds apart, rounded toward negative infinity as
// in Uniswap V3 OracleLibrary.consult.
func MeanTick(olderCumulative, newerCumulative int64, window uint32) (int32, error) {
	if window == 0 {
		return 0, errors.New("price: zero observation window")
	}
	delta := newerCumulative - olderCumulative
	w := int64(window)
	mean := delta / w
	if delta < 0 && delta%w != 0 {
		mean--
	}
	if mean < int64(MinTick) || mean > int64(MaxTick) {
		return 0, ErrTickRange
	}
	return int32(mean), nil
}

func mustHex(s string) *big.Int {
	v, ok := new(big.Int).SetString(s, 16)
	if !ok {
		panic("price: bad hex constant " + s)
	}
	return v
}
