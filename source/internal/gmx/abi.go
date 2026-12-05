package gmx

import (
	"math/big"

	"accesslayer/internal/core"
)

// The calls are encoded by hand (docs/design/chain.md): go-ethereum/accounts/abi stays in tests.

// encodeCreateOrder returns the ABI encoding of the one argument of
// ExchangeRouter.createOrder(CreateOrderParams). The tuple is dynamic, so the argument is an
// offset (32) followed by the tuple. The tuple's head is 16 words: the offset of the
// addresses tuple, the 8 numbers, orderType, decreasePositionSwapType, isLong,
// shouldUnwrapNativeToken, autoCancel, referralCode, and the offset of dataList. The tail
// holds the addresses tuple (6 addresses, the offset of swapPath, and swapPath's length 0)
// and dataList's length 0. Every receiver is the owner and every swap path is empty.
func encodeCreateOrder(o Order, collateral *big.Int) []byte {
	zero := new(big.Int)
	out := uintWord(big.NewInt(32))
	out = append(out, uintWord(big.NewInt(16*32))...) // addresses tuple
	for _, n := range []*big.Int{o.SizeDeltaUSD, collateral, triggerOrZero(o.TriggerPrice), o.AcceptablePrice, o.ExecutionFee, zero, zero, zero} {
		out = append(out, uintWord(n)...)
	}
	out = append(out, uintWord(big.NewInt(int64(o.Kind)))...)
	out = append(out, uintWord(zero)...) // decreasePositionSwapType
	out = append(out, boolWord(o.IsLong)...)
	out = append(out, boolWord(o.Kind != MarketIncrease)...) // shouldUnwrapNativeToken
	out = append(out, boolWord(false)...)                    // autoCancel
	out = append(out, make([]byte, 32)...)                   // referralCode
	out = append(out, uintWord(big.NewInt(24*32))...)        // dataList
	var none core.Address
	for _, a := range []core.Address{o.Owner, o.Owner, none, none, o.Market, WETH} {
		out = append(out, addressWord(a)...)
	}
	out = append(out, uintWord(big.NewInt(7*32))...) // swapPath, after the 7 head words
	out = append(out, uintWord(zero)...)             // swapPath length
	out = append(out, uintWord(zero)...)             // dataList length
	return out
}

// encodeBytesArray returns the ABI encoding of one bytes[] argument.
func encodeBytesArray(items [][]byte) []byte {
	out := uintWord(big.NewInt(32))
	out = append(out, uintWord(big.NewInt(int64(len(items))))...)
	var tails []byte
	offset := 32 * len(items)
	for _, item := range items {
		out = append(out, uintWord(big.NewInt(int64(offset+len(tails))))...)
		tails = append(tails, uintWord(big.NewInt(int64(len(item))))...)
		tails = append(tails, item...)
		tails = append(tails, make([]byte, (32-len(item)%32)%32)...)
	}
	return append(out, tails...)
}

func triggerOrZero(n *big.Int) *big.Int {
	if n == nil {
		return new(big.Int)
	}
	return n
}

func uintWord(n *big.Int) []byte { return n.FillBytes(make([]byte, 32)) }

func addressWord(a core.Address) []byte {
	w := make([]byte, 32)
	copy(w[12:], a[:])
	return w
}

func boolWord(b bool) []byte {
	w := make([]byte, 32)
	if b {
		w[31] = 1
	}
	return w
}
