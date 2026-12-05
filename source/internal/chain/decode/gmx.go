package decode

import (
	"bytes"
	"fmt"
	"math/big"

	"accesslayer/internal/core"
)

var gmxRouter = mustDecodeAddress("0x3Fb6d5429612588510341eA60AacC282dB264295")
var gmxVault = mustDecodeAddress("0x1b8AC606de71686fd2a1AEDEcb6E0EFba28909a2")
var gmxWETH = mustDecodeAddress("0x980B62Da83eFf3D4576C647993b0c1D7faf17c73")
var gmxETHMarket = mustDecodeAddress("0xb6fC4C9eB02C35A134044526C62bb15014Ac0Bcc")
var gmxBTCMarket = mustDecodeAddress("0x3A83246bDDD60c4e71c91c10D9A66Fd64399bBCf")

type GMXOrder struct {
	Kind                                                          uint8
	Market                                                        core.Address
	IsLong                                                        bool
	Collateral, SizeUSD, Trigger, Acceptable, ExecutionFee, Value *big.Int
}
type gmxAddresses struct {
	Receiver, CancellationReceiver, CallbackContract, UiFeeReceiver, Market, InitialCollateralToken core.Address
}
type gmxNumbers struct{ SizeDeltaUsd, InitialCollateralDeltaAmount, TriggerPrice, AcceptablePrice, ExecutionFee, CallbackGasLimit, MinOutputAmount, ValidFromTime *big.Int }
type gmxCreate struct {
	Addresses                                   gmxAddresses
	Numbers                                     gmxNumbers
	OrderType                                   uint8
	DecreasePositionSwapType                    uint8
	IsLong, ShouldUnwrapNativeToken, AutoCancel bool
	ReferralCode                                [32]byte
}

func GMXCall(to core.Address, data []byte, value *big.Int, signer core.Address) (GMXOrder, *[32]byte, error) {
	bad := func(s string) (GMXOrder, *[32]byte, error) {
		return GMXOrder{}, nil, fmt.Errorf("%w: gmx %s", ErrMalformed, s)
	}
	if to != gmxRouter || value == nil {
		return bad("target")
	}
	if len(data) == 36 && bytes.Equal(data[:4], []byte{0x74, 0x89, 0xec, 0x23}) && value.Sign() == 0 {
		var key [32]byte
		copy(key[:], data[4:])
		if key == ([32]byte{}) {
			return bad("key")
		}
		return GMXOrder{}, &key, nil
	}
	if len(data) < 4 || !bytes.Equal(data[:4], []byte{0xac, 0x96, 0x50, 0xd8}) {
		return bad("selector")
	}
	calls, e := BytesArray(data[4:])
	if e != nil {
		return bad("multicall")
	}
	if len(calls) != 2 {
		return bad("calls")
	}
	if len(calls[0]) != 68 || !bytes.Equal(calls[0][:4], []byte{0x7d, 0x39, 0xaa, 0xf1}) {
		return bad("sendWnt")
	}
	vault, ok := addr(calls[0][4:36])
	if !ok || vault != gmxVault {
		return bad("vault")
	}
	sent := new(big.Int).SetBytes(calls[0][36:68])
	if sent.Cmp(value) != 0 {
		return bad("value")
	}
	if len(calls[1]) != 4+26*32 || !bytes.Equal(calls[1][:4], []byte{0xf5, 0x9c, 0x48, 0xeb}) {
		return bad("create")
	}
	p, ok := gmxCreateParams(calls[1][4:])
	if !ok {
		return bad("params")
	}
	owner := signer
	market := p.Addresses.Market
	kind := p.OrderType
	increase := kind == 2
	decrease := kind == 4 || kind == 5 || kind == 6
	if p.Addresses.Receiver != owner || p.Addresses.CancellationReceiver != owner || !p.Addresses.CallbackContract.IsZero() || !p.Addresses.UiFeeReceiver.IsZero() || (market != gmxETHMarket && market != gmxBTCMarket) || p.Addresses.InitialCollateralToken != gmxWETH || (!increase && !decrease) || p.DecreasePositionSwapType != 0 || p.AutoCancel || p.ReferralCode != ([32]byte{}) {
		return bad("beneficiary")
	}
	zero := func(n *big.Int) bool { return n != nil && n.Sign() == 0 }
	pos := func(n *big.Int) bool { return n != nil && n.Sign() > 0 }
	if !pos(p.Numbers.SizeDeltaUsd) || !pos(p.Numbers.AcceptablePrice) || !pos(p.Numbers.ExecutionFee) || p.Numbers.ExecutionFee.Cmp(big.NewInt(5e15)) > 0 || !zero(p.Numbers.CallbackGasLimit) || !zero(p.Numbers.MinOutputAmount) || !zero(p.Numbers.ValidFromTime) || (increase && !pos(p.Numbers.InitialCollateralDeltaAmount)) || (decrease && !zero(p.Numbers.InitialCollateralDeltaAmount)) || (increase && p.ShouldUnwrapNativeToken) || (decrease && !p.ShouldUnwrapNativeToken) || ((kind == 5 || kind == 6) && !pos(p.Numbers.TriggerPrice)) {
		return bad("terms")
	}
	if new(big.Int).Add(p.Numbers.ExecutionFee, p.Numbers.InitialCollateralDeltaAmount).Cmp(value) != 0 {
		return bad("sum")
	}
	return GMXOrder{kind, market, p.IsLong, p.Numbers.InitialCollateralDeltaAmount, p.Numbers.SizeDeltaUsd, p.Numbers.TriggerPrice, p.Numbers.AcceptablePrice, p.Numbers.ExecutionFee, new(big.Int).Set(value)}, nil, nil
}

// gmxCreateParams reads the argument of createOrder(CreateOrderParams) in the only layout
// the app accepts: an offset of 32 to the tuple, the tuple's 16 head words, then the
// addresses tuple (6 addresses, the offset of swapPath) with an empty swapPath, and an empty
// dataList. Every offset, every padding byte and every bool must be canonical.
func gmxCreateParams(b []byte) (gmxCreate, bool) {
	var p gmxCreate
	if len(b) != 26*32 {
		return p, false
	}
	w := func(i int) []byte { return b[i*32 : (i+1)*32] }
	n := func(i int) *big.Int { return new(big.Int).SetBytes(w(i)) }
	is := func(i int, v int64) bool { return n(i).Cmp(big.NewInt(v)) == 0 }
	small := func(i int) (uint8, bool) {
		x := n(i)
		return uint8(x.Uint64()), x.IsUint64() && x.Uint64() <= 255
	}
	flag := func(i int) (bool, bool) { return is(i, 1), is(i, 0) || is(i, 1) }
	// Offsets: tuple 32; inside it, addresses 16 words and dataList 24 words; inside the
	// addresses tuple, swapPath 7 words. Both arrays are empty.
	if !is(0, 32) || !is(1, 16*32) || !is(16, 24*32) || !is(23, 7*32) || !is(24, 0) || !is(25, 0) {
		return p, false
	}
	t := func(i int) int { return i + 1 } // tuple word i is argument word i+1
	nums := []**big.Int{&p.Numbers.SizeDeltaUsd, &p.Numbers.InitialCollateralDeltaAmount, &p.Numbers.TriggerPrice, &p.Numbers.AcceptablePrice,
		&p.Numbers.ExecutionFee, &p.Numbers.CallbackGasLimit, &p.Numbers.MinOutputAmount, &p.Numbers.ValidFromTime}
	for k, ptr := range nums {
		*ptr = n(t(1 + k))
	}
	var ok1, ok2, ok3, ok4, ok5 bool
	p.OrderType, ok1 = small(t(9))
	p.DecreasePositionSwapType, ok2 = small(t(10))
	p.IsLong, ok3 = flag(t(11))
	p.ShouldUnwrapNativeToken, ok4 = flag(t(12))
	p.AutoCancel, ok5 = flag(t(13))
	copy(p.ReferralCode[:], w(t(14)))
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return p, false
	}
	addrs := []*core.Address{&p.Addresses.Receiver, &p.Addresses.CancellationReceiver, &p.Addresses.CallbackContract,
		&p.Addresses.UiFeeReceiver, &p.Addresses.Market, &p.Addresses.InitialCollateralToken}
	for k, ptr := range addrs {
		a, ok := addr(w(t(16 + k)))
		if !ok {
			return p, false
		}
		*ptr = a
	}
	return p, true
}

// BytesArray reads one ABI-encoded bytes[] argument in canonical form: an offset of 32, the
// count, one offset per item in order, and each item as its length and its bytes padded with
// zeros to a whole word. Anything else, including trailing bytes, is refused.
func BytesArray(b []byte) ([][]byte, error) {
	word := func(at int) (int, bool) {
		if at < 0 || at+32 > len(b) {
			return 0, false
		}
		x := new(big.Int).SetBytes(b[at : at+32])
		if !x.IsInt64() || x.Int64() > int64(len(b)) {
			return 0, false
		}
		return int(x.Int64()), true
	}
	bad := fmt.Errorf("%w: bytes[] encoding", ErrMalformed)
	if off, ok := word(0); !ok || off != 32 {
		return nil, bad
	}
	count, ok := word(32)
	if !ok || 64+32*count > len(b) {
		return nil, bad
	}
	out := make([][]byte, count)
	next := 32 * count // the first item follows the offsets
	for i := range out {
		off, ok := word(64 + 32*i)
		if !ok || off != next {
			return nil, bad
		}
		n, ok := word(64 + off)
		start := 64 + off + 32
		padded := (n + 31) / 32 * 32
		if !ok || start+padded > len(b) {
			return nil, bad
		}
		for _, z := range b[start+n : start+padded] {
			if z != 0 {
				return nil, bad
			}
		}
		out[i] = b[start : start+n]
		next = off + 32 + padded
	}
	if 64+next != len(b) {
		return nil, bad
	}
	return out, nil
}
