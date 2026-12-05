package venue

import (
	"bytes"
	"encoding/binary"
	"math/big"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// DecodeFill parses a router call (and its approval, nil for ETH in) back into
// the Fill it performs. It reads the bytes on its own, without the encoder,
// and accepts only the three canonical shapes BuildFill produces. Callers
// compare the result field by field with the reviewed fill.
func DecodeFill(v registry.V3TradeVenue, approve *Call, fill Call) (Fill, error) {
	return decodeFill(v, approve, fill, false)
}

// DecodeFillWithAllowance decodes a token-in fill sent without its approval, because the
// user's standing allowance to the router covers it (DA-104). An ETH-in fill decodes as
// with DecodeFill.
func DecodeFillWithAllowance(v registry.V3TradeVenue, fill Call) (Fill, error) {
	return decodeFill(v, nil, fill, true)
}

func decodeFill(v registry.V3TradeVenue, approve *Call, fill Call, standing bool) (Fill, error) {
	if fill.To != v.Router {
		return Fill{}, errorf("call target is not the venue router")
	}
	value := fill.Value
	if value == nil {
		value = new(big.Int)
	}
	deadline, calls, err := parseMulticall(fill.Data)
	if err != nil {
		return Fill{}, err
	}
	if len(calls) < 1 || len(calls) > 2 {
		return Fill{}, errorf("multicall must hold one or two calls")
	}
	f, swapRecipient, err := parseExactInputSingle(calls[0])
	if err != nil {
		return Fill{}, err
	}
	f.Deadline = deadline
	switch {
	case value.Sign() > 0:
		if len(calls) != 2 || !bytes.Equal(calls[1], SelRefundETH[:]) {
			return Fill{}, errorf("ETH in must end with refundETH")
		}
		if value.Cmp(f.AmountIn) != 0 || f.TokenIn != v.WETH9 {
			return Fill{}, errorf("ETH value must equal amount in of WETH9")
		}
		f.Shape, f.Recipient = ShapeETHIn, swapRecipient
	case len(calls) == 2:
		min, to, err := parseUnwrap(calls[1])
		if err != nil {
			return Fill{}, err
		}
		if swapRecipient != RouterSelf || f.TokenOut != v.WETH9 || min.Cmp(f.MinOut) != 0 {
			return Fill{}, errorf("ETH out must swap to the router and unwrap the same minimum")
		}
		f.Shape, f.Recipient = ShapeETHOut, to
	default:
		f.Shape, f.Recipient = ShapeTokens, swapRecipient
	}
	pool, ok := findPool(v, f.TokenIn, f.TokenOut, f.Pool.Fee)
	if !ok {
		return Fill{}, errorf("no allowed pool for these tokens and fee")
	}
	f.Pool = pool
	if err := f.Validate(v); err != nil {
		return Fill{}, err
	}
	if standing && f.Shape != ShapeETHIn {
		return f, nil
	}
	if err := checkApproval(v, f, approve); err != nil {
		return Fill{}, err
	}
	return f, nil
}

func checkApproval(v registry.V3TradeVenue, f Fill, approve *Call) error {
	if f.Shape == ShapeETHIn {
		if approve != nil {
			return errorf("ETH in takes no approval")
		}
		return nil
	}
	if approve == nil {
		return errorf("token in needs an exact approval")
	}
	if approve.To != f.TokenIn || (approve.Value != nil && approve.Value.Sign() != 0) {
		return errorf("approval must call token in with no ETH")
	}
	d := approve.Data
	if len(d) != 4+2*word || !bytes.Equal(d[:4], SelApprove[:]) {
		return errorf("approval is not approve(address,uint256)")
	}
	spender, ok := wordAddr(d[4 : 4+word])
	if !ok || spender != v.Router {
		return errorf("approval spender is not the router")
	}
	if new(big.Int).SetBytes(d[4+word:]).Cmp(f.AmountIn) != 0 {
		return errorf("approval amount is not exactly amount in")
	}
	return nil
}

func findPool(v registry.V3TradeVenue, a, b core.Address, fee uint32) (registry.V3Pool, bool) {
	for _, p := range v.PoolsFor(a, b) {
		if p.Fee == fee {
			return p, true
		}
	}
	return registry.V3Pool{}, false
}

// parseMulticall reads multicall(uint256, bytes[]) and requires canonical offsets,
// zero padding, and no trailing bytes.
func parseMulticall(d []byte) (uint64, [][]byte, error) {
	if len(d) < 4+3*word || !bytes.Equal(d[:4], SelMulticall[:]) {
		return 0, nil, errorf("call is not multicall(uint256,bytes[])")
	}
	body := d[4:]
	deadline, ok := wordUint64(body[0:word])
	if !ok || deadline == 0 {
		return 0, nil, errorf("deadline is not a positive uint64")
	}
	if off, ok := wordUint64(body[word : 2*word]); !ok || off != 2*word {
		return 0, nil, errorf("bytes[] offset is not canonical")
	}
	arr := body[2*word:]
	n, ok := wordUint64(arr[:word])
	if !ok || n == 0 || n > 4 {
		return 0, nil, errorf("bytes[] length is out of range")
	}
	heads := arr[word:]
	if uint64(len(heads)) < n*word {
		return 0, nil, errorf("bytes[] heads are truncated")
	}
	pos := n * word
	calls := make([][]byte, 0, n)
	for i := uint64(0); i < n; i++ {
		off, ok := wordUint64(heads[i*word : (i+1)*word])
		if !ok || off != pos {
			return 0, nil, errorf("bytes[] element offset is not canonical")
		}
		if uint64(len(heads)) < pos+word {
			return 0, nil, errorf("bytes[] element is truncated")
		}
		l, ok := wordUint64(heads[pos : pos+word])
		if !ok {
			return 0, nil, errorf("bytes[] element length is too large")
		}
		start := pos + word
		end := start + l
		padded := end + uint64(padLen(int(l)))
		if uint64(len(heads)) < padded {
			return 0, nil, errorf("bytes[] element is truncated")
		}
		if !allZero(heads[end:padded]) {
			return 0, nil, errorf("bytes[] padding is not zero")
		}
		calls = append(calls, heads[start:end])
		pos = padded
	}
	if uint64(len(heads)) != pos {
		return 0, nil, errorf("multicall has trailing bytes")
	}
	return deadline, calls, nil
}

func parseExactInputSingle(d []byte) (Fill, core.Address, error) {
	if len(d) != 4+7*word || !bytes.Equal(d[:4], SelExactInputSingle[:]) {
		return Fill{}, core.Address{}, errorf("first call is not exactInputSingle")
	}
	w := func(i int) []byte { return d[4+i*word : 4+(i+1)*word] }
	in, ok1 := wordAddr(w(0))
	out, ok2 := wordAddr(w(1))
	fee, ok3 := wordUint64(w(2))
	to, ok4 := wordAddr(w(3))
	if !ok1 || !ok2 || !ok3 || !ok4 || fee > 1_000_000 {
		return Fill{}, core.Address{}, errorf("exactInputSingle has a malformed field")
	}
	f := Fill{
		Pool:      registry.V3Pool{Fee: uint32(fee)},
		TokenIn:   in,
		TokenOut:  out,
		AmountIn:  new(big.Int).SetBytes(w(4)),
		MinOut:    new(big.Int).SetBytes(w(5)),
		SqrtLimit: new(big.Int).SetBytes(w(6)),
	}
	return f, to, nil
}

func parseUnwrap(d []byte) (*big.Int, core.Address, error) {
	if len(d) != 4+2*word || !bytes.Equal(d[:4], SelUnwrapWETH9[:]) {
		return nil, core.Address{}, errorf("second call is not unwrapWETH9")
	}
	to, ok := wordAddr(d[4+word:])
	if !ok {
		return nil, core.Address{}, errorf("unwrapWETH9 recipient is malformed")
	}
	return new(big.Int).SetBytes(d[4 : 4+word]), to, nil
}

func wordAddr(w []byte) (core.Address, bool) {
	if len(w) != word || !allZero(w[:word-20]) {
		return core.Address{}, false
	}
	var a core.Address
	copy(a[:], w[word-20:])
	return a, true
}

func wordUint64(w []byte) (uint64, bool) {
	if len(w) != word || !allZero(w[:word-8]) {
		return 0, false
	}
	return binary.BigEndian.Uint64(w[word-8:]), true
}

func allZero(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return false
		}
	}
	return true
}
