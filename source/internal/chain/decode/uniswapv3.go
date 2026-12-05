package decode

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/big"

	"accesslayer/internal/core"
)

// Uniswap V3 SwapRouter02 fill decoding for the wallet bridge (DA-84).
// It shares no code with internal/trade/venue; both read the same canonical
// layouts independently.

var (
	selV3Multicall       = []byte{0x5a, 0xe4, 0x01, 0xdc} // multicall(uint256,bytes[])
	selV3ExactInput1     = []byte{0x04, 0xe4, 0x5a, 0xaf} // exactInputSingle((7 words))
	selV3UnwrapWETH9     = []byte{0x49, 0x40, 0x4b, 0x7c} // unwrapWETH9(uint256,address)
	selV3RefundETH       = []byte{0x12, 0x21, 0x0e, 0x8a} // refundETH()
	selERC20Approve      = []byte{0x09, 0x5e, 0xa7, 0xb3}
	v3RouterSelf         = core.Address{19: 0x02}
	maxMulticallElements = uint64(2)
)

// V3Fill is a decoded SwapRouter02 fill.
type V3Fill struct {
	Deadline  uint64
	TokenIn   core.Address
	TokenOut  core.Address
	Fee       uint32
	Recipient core.Address // who receives the output: the user, also after an unwrap
	AmountIn  *big.Int
	MinOut    *big.Int
	SqrtLimit *big.Int
	RefundETH bool // the multicall ends with refundETH (ETH input)
	Unwrap    bool // the output is unwrapped to ETH for Recipient
}

// UniswapV3Fill decodes multicall(deadline, [exactInputSingle, (refundETH | unwrapWETH9)?]).
// For an unwrap, the swap must pay the router itself and the unwrap minimum
// must equal the swap minimum; Recipient is then the unwrap recipient.
func UniswapV3Fill(data []byte) (V3Fill, error) {
	bad := func(msg string) (V3Fill, error) { return V3Fill{}, fmt.Errorf("%w: %s", ErrMalformed, msg) }
	if len(data) < 4+3*wordSize || !bytes.Equal(data[:4], selV3Multicall) {
		return bad("not multicall(uint256,bytes[])")
	}
	b := data[4:]
	deadline, ok := u64(b[:wordSize])
	if !ok || deadline == 0 {
		return bad("deadline")
	}
	if off, ok := u64(b[wordSize : 2*wordSize]); !ok || off != 2*wordSize {
		return bad("array offset")
	}
	arr := b[2*wordSize:]
	n, ok := u64(arr[:wordSize])
	if !ok || n == 0 || n > maxMulticallElements {
		return bad("element count")
	}
	body := arr[wordSize:]
	if uint64(len(body)) < n*wordSize {
		return bad("element heads")
	}
	cursor := n * wordSize
	elems := make([][]byte, 0, n)
	for i := uint64(0); i < n; i++ {
		off, ok := u64(body[i*wordSize : (i+1)*wordSize])
		if !ok || off != cursor || uint64(len(body)) < cursor+wordSize {
			return bad("element offset")
		}
		l, ok := u64(body[cursor : cursor+wordSize])
		if !ok {
			return bad("element length")
		}
		start, end := cursor+wordSize, cursor+wordSize+l
		padded := end + (wordSize-l%wordSize)%wordSize
		if uint64(len(body)) < padded {
			return bad("element truncated")
		}
		for _, x := range body[end:padded] {
			if x != 0 {
				return bad("element padding")
			}
		}
		elems = append(elems, body[start:end])
		cursor = padded
	}
	if uint64(len(body)) != cursor {
		return bad("trailing bytes")
	}

	s := elems[0]
	if len(s) != 4+7*wordSize || !bytes.Equal(s[:4], selV3ExactInput1) {
		return bad("first call is not exactInputSingle")
	}
	w := func(i int) []byte { return s[4+i*wordSize : 4+(i+1)*wordSize] }
	f := V3Fill{Deadline: deadline}
	var ok1, ok2, ok4 bool
	f.TokenIn, ok1 = addr(w(0))
	f.TokenOut, ok2 = addr(w(1))
	fee, ok3 := u64(w(2))
	swapTo, ok4 := addr(w(3))
	if !ok1 || !ok2 || !ok3 || !ok4 || fee > 1_000_000 || f.TokenIn == f.TokenOut || f.TokenIn.IsZero() || f.TokenOut.IsZero() {
		return bad("swap fields")
	}
	f.Fee = uint32(fee)
	f.AmountIn = new(big.Int).SetBytes(w(4))
	f.MinOut = new(big.Int).SetBytes(w(5))
	f.SqrtLimit = new(big.Int).SetBytes(w(6))
	if f.AmountIn.Sign() == 0 || f.MinOut.Sign() == 0 || new(big.Int).Rsh(f.SqrtLimit, 160).Sign() != 0 {
		return bad("swap amounts")
	}
	f.Recipient = swapTo
	if n == 2 {
		t := elems[1]
		switch {
		case bytes.Equal(t, selV3RefundETH):
			f.RefundETH = true
		case len(t) == 4+2*wordSize && bytes.Equal(t[:4], selV3UnwrapWETH9):
			to, ok := addr(t[4+wordSize:])
			min := new(big.Int).SetBytes(t[4 : 4+wordSize])
			if !ok || swapTo != v3RouterSelf || min.Cmp(f.MinOut) != 0 {
				return bad("unwrap must follow a swap to the router with the same minimum")
			}
			f.Unwrap, f.Recipient = true, to
		default:
			return bad("second call is neither refundETH nor unwrapWETH9")
		}
	}
	if f.Recipient.IsZero() || f.Recipient == v3RouterSelf {
		return bad("recipient")
	}
	return f, nil
}

// ApproveRaw decodes a canonical 68-byte ERC-20 approve(spender, amount). Unlike Approve it
// accepts a zero amount and returns the amount as a *big.Int. Unlimited approvals (>= 2^128)
// are refused so uint256.max cannot bypass bounded-approval checks.
func ApproveRaw(data []byte) (core.Address, *big.Int, error) {
	if len(data) != 4+2*wordSize || !bytes.Equal(data[:4], selERC20Approve) {
		return core.Address{}, nil, fmt.Errorf("%w: not approve(address,uint256)", ErrMalformed)
	}
	spender, ok := addr(data[4 : 4+wordSize])
	if !ok || spender.IsZero() {
		return core.Address{}, nil, fmt.Errorf("%w: approve spender", ErrMalformed)
	}
	amount := new(big.Int).SetBytes(data[4+wordSize:])
	if amount.BitLen() > 128 {
		return core.Address{}, nil, fmt.Errorf("%w: approve amount exceeds 128 bits", ErrMalformed)
	}
	return spender, amount, nil
}

func u64(w []byte) (uint64, bool) {
	for _, x := range w[:wordSize-8] {
		if x != 0 {
			return 0, false
		}
	}
	return binary.BigEndian.Uint64(w[wordSize-8:]), true
}

func addr(w []byte) (core.Address, bool) {
	for _, x := range w[:wordSize-20] {
		if x != 0 {
			return core.Address{}, false
		}
	}
	var a core.Address
	copy(a[:], w[wordSize-20:])
	return a, true
}
