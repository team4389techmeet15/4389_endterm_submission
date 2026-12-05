package execution

import (
	"errors"
	"math/big"

	"accesslayer/internal/attempt"
)

type GasSpeed string

var ErrGasSpeed = errors.New("invalid gas speed: choose low, mid or high")
var ErrGasSpeedBatch = errors.New("batch fees must be selected in the wallet")

// Validate accepts only the supported transaction fee presets or the wallet default.
func (s GasSpeed) Validate() error {
	switch s {
	case "", "low", "mid", "high":
		return nil
	default:
		return ErrGasSpeed
	}
}

// gasSpeedFees varies the tip without increasing the reviewed maximum fee.
func gasSpeedFees(q attempt.FeeQuote, speed GasSpeed) (*big.Int, *big.Int) {
	cap, tip := q.MaxFee.BigInt(), q.PriorityFee.BigInt()
	switch speed {
	case "low":
		tip.Add(tip, big.NewInt(1)).Div(tip, big.NewInt(2))
	case "high":
		tip.Mul(tip, big.NewInt(2))
	}
	if tip.Cmp(cap) > 0 {
		tip.Set(cap)
	}
	return cap, tip
}

// GasSpeedFee is the fee of speed at baseFee: the gas limit times the base fee plus the
// speed's tip, never above the reviewed maximum fee per gas.
func GasSpeedFee(q attempt.FeeQuote, baseFee *big.Int, speed GasSpeed) *big.Int {
	cap, tip := gasSpeedFees(q, speed)
	price := new(big.Int).Add(baseFee, tip)
	if price.Cmp(cap) > 0 {
		price = cap
	}
	return price.Mul(price, new(big.Int).SetUint64(q.GasLimit))
}
