package decode

import (
	"bytes"
	"math/big"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// selectorV2SwapETH is a Uniswap V2 router's
// swapExactETHForTokens(uint256,address[],address,uint256). Kept apart
// from the builder's copy, as every decoder here is.
var selectorV2SwapETH = []byte{0x7f, 0xf3, 0x6a, 0xb5}

// selectorV2SellForETH is a Uniswap V2 router's
// swapExactTokensForETH(uint256,uint256,address[],address,uint256).
var selectorV2SellForETH = []byte{0x18, 0xcb, 0xaf, 0xe5}

// selectorApprove is ERC-20 approve(address,uint256).
var selectorApprove = []byte{0x09, 0x5e, 0xa7, 0xb3}

// V2Swap is what a V2 swap call promises: at least MinOut of the token,
// or the router reverts, before Deadline (a unix time).
type V2Swap struct {
	MinOut   *big.Int
	Deadline uint64
}

// V2Call is a decoded canonical Uniswap V2 two-token swapExactETHForTokens
// or swapExactTokensForETH call.
type V2Call struct {
	AmountIn  *big.Int
	MinOut    *big.Int
	Recipient core.Address
	Deadline  uint64
	TokenIn   core.Address
	TokenOut  core.Address
}

// ParseV2Swap decodes canonical swapExactETHForTokens(uint256,address[],address,uint256)
// calldata with a two-token path.
func ParseV2Swap(data []byte) (V2Call, error) {
	if len(data) != v2SwapLen || !IsV2SwapCall(data) {
		return V2Call{}, ErrMalformed
	}
	w := func(i int) []byte { return data[4+i*wordSize : 4+(i+1)*wordSize] }
	num := func(i int) *big.Int { return new(big.Int).SetBytes(w(i)) }
	minOut := num(0)
	if minOut.Sign() <= 0 || num(1).Cmp(big.NewInt(4*wordSize)) != 0 {
		return V2Call{}, ErrMalformed
	}
	recipient, err := addressWord(w(2))
	if err != nil || recipient.IsZero() {
		return V2Call{}, ErrMalformed
	}
	deadline, ok := u64(w(3))
	if !ok || deadline == 0 {
		return V2Call{}, ErrMalformed
	}
	if num(4).Cmp(big.NewInt(2)) != 0 {
		return V2Call{}, ErrMalformed
	}
	tokenIn, err := addressWord(w(5))
	if err != nil || tokenIn.IsZero() {
		return V2Call{}, ErrMalformed
	}
	tokenOut, err := addressWord(w(6))
	if err != nil || tokenOut.IsZero() || tokenOut == tokenIn {
		return V2Call{}, ErrMalformed
	}
	return V2Call{
		MinOut:    minOut,
		Recipient: recipient,
		Deadline:  deadline,
		TokenIn:   tokenIn,
		TokenOut:  tokenOut,
	}, nil
}

// ParseV2Sell decodes canonical swapExactTokensForETH(uint256,uint256,address[],address,uint256)
// calldata with a two-token path.
func ParseV2Sell(data []byte) (V2Call, error) {
	if len(data) != v2SellLen || !IsV2SellCall(data) {
		return V2Call{}, ErrMalformed
	}
	w := func(i int) []byte { return data[4+i*wordSize : 4+(i+1)*wordSize] }
	num := func(i int) *big.Int { return new(big.Int).SetBytes(w(i)) }
	amountIn := num(0)
	minOut := num(1)
	if amountIn.Sign() <= 0 || minOut.Sign() <= 0 || num(2).Cmp(big.NewInt(5*wordSize)) != 0 {
		return V2Call{}, ErrMalformed
	}
	recipient, err := addressWord(w(3))
	if err != nil || recipient.IsZero() {
		return V2Call{}, ErrMalformed
	}
	deadline, ok := u64(w(4))
	if !ok || deadline == 0 {
		return V2Call{}, ErrMalformed
	}
	if num(5).Cmp(big.NewInt(2)) != 0 {
		return V2Call{}, ErrMalformed
	}
	tokenIn, err := addressWord(w(6))
	if err != nil || tokenIn.IsZero() {
		return V2Call{}, ErrMalformed
	}
	tokenOut, err := addressWord(w(7))
	if err != nil || tokenOut.IsZero() || tokenOut == tokenIn {
		return V2Call{}, ErrMalformed
	}
	return V2Call{
		AmountIn:  amountIn,
		MinOut:    minOut,
		Recipient: recipient,
		Deadline:  deadline,
		TokenIn:   tokenIn,
		TokenOut:  tokenOut,
	}, nil
}

// v2SwapLen is the one canonical encoding of a two-token path: the
// selector, four heads, then the path's length and two addresses.
const v2SwapLen = 4 + 7*wordSize

// ReadV2Swap reads a payload as a sale of value wei of ETH for token
// through v's router, paid to recipient, and lists every way it differs.
func ReadV2Swap(to core.Address, value core.Units, data []byte, v registry.V2Venue, token, recipient core.Address) (V2Swap, []string) {
	var diff []string
	if v.Router.IsZero() || to != v.Router {
		diff = append(diff, "to is not the V2 router")
	}
	if value.IsZero() {
		diff = append(diff, "the swap sells no ETH")
	}
	if token.IsZero() || token == v.WETH {
		diff = append(diff, "the token bought is not a listed token")
	}
	if len(data) != v2SwapLen || !IsV2SwapCall(data) {
		return V2Swap{}, append(diff, "call is not swapExactETHForTokens with a two-token path")
	}
	w := func(i int) []byte { return data[4+i*wordSize : 4+(i+1)*wordSize] }
	num := func(i int) *big.Int { return new(big.Int).SetBytes(w(i)) }
	// An address or a uint64 word has zero high bytes.
	addr := func(i int) (core.Address, bool) {
		var a core.Address
		copy(a[:], w(i)[12:])
		return a, bytes.Equal(w(i)[:12], make([]byte, 12))
	}
	out := V2Swap{MinOut: num(0)}
	if out.MinOut.Sign() == 0 {
		diff = append(diff, "minimum out is zero")
	}
	if num(1).Cmp(big.NewInt(4*wordSize)) != 0 {
		diff = append(diff, "path is not in place after the heads")
	}
	if a, ok := addr(2); !ok || a != recipient || recipient.IsZero() {
		diff = append(diff, "the token is not paid to the sender")
	}
	if d := w(3); !bytes.Equal(d[:24], make([]byte, 24)) || num(3).Sign() == 0 {
		diff = append(diff, "deadline is not a unix time")
	} else {
		out.Deadline = num(3).Uint64()
	}
	if num(4).Cmp(big.NewInt(2)) != 0 {
		diff = append(diff, "path is not two tokens")
	}
	if a, ok := addr(5); !ok || a != v.WETH {
		diff = append(diff, "path does not start at WETH")
	}
	if a, ok := addr(6); !ok || a != token {
		diff = append(diff, "path does not end at the token")
	}
	return out, diff
}

// IsV2SwapCall reports whether data calls a V2 router's swapExactETHForTokens.
func IsV2SwapCall(data []byte) bool {
	return len(data) >= 4 && bytes.Equal(data[:4], selectorV2SwapETH)
}

// V2AmountsOut reads the amount out of getAmountsOut's uint256[] for a
// two-token path: offset 32, length 2, amountIn, then the amount out.
func V2AmountsOut(ret []byte, amountIn core.Units) (*big.Int, error) {
	n := func(i int) *big.Int { return new(big.Int).SetBytes(ret[i*wordSize : (i+1)*wordSize]) }
	if len(ret) != 4*wordSize || n(0).Cmp(big.NewInt(wordSize)) != 0 || n(1).Cmp(big.NewInt(2)) != 0 ||
		n(2).Cmp(amountIn.BigInt()) != 0 {
		return nil, ErrMalformed
	}
	return n(3), nil
}

// v2SellLen is the one canonical encoding of a two-token sale: the
// selector, five heads, then the path's length and two addresses.
const v2SellLen = 4 + 8*wordSize

// ReadV2Sell reads a router call as a sale of exactly amountIn of token for
// ETH through v's router, paid to recipient, and lists every way it differs.
// MinOut is in wei.
func ReadV2Sell(to core.Address, value core.Units, data []byte, v registry.V2Venue, token, recipient core.Address, amountIn core.Units) (V2Swap, []string) {
	var diff []string
	if v.Router.IsZero() || to != v.Router {
		diff = append(diff, "to is not the V2 router")
	}
	if !value.IsZero() {
		diff = append(diff, "a token sale must carry no ETH")
	}
	if token.IsZero() || token == v.WETH {
		diff = append(diff, "the token sold is not a listed token")
	}
	if len(data) != v2SellLen || !IsV2SellCall(data) {
		return V2Swap{}, append(diff, "call is not swapExactTokensForETH with a two-token path")
	}
	w := func(i int) []byte { return data[4+i*wordSize : 4+(i+1)*wordSize] }
	num := func(i int) *big.Int { return new(big.Int).SetBytes(w(i)) }
	addr := func(i int) (core.Address, bool) {
		var a core.Address
		copy(a[:], w(i)[12:])
		return a, bytes.Equal(w(i)[:12], make([]byte, 12))
	}
	out := V2Swap{MinOut: num(1)}
	if amountIn.IsZero() || num(0).Cmp(amountIn.BigInt()) != 0 {
		diff = append(diff, "amount sold is not the amount asked for")
	}
	if out.MinOut.Sign() == 0 {
		diff = append(diff, "minimum out is zero")
	}
	if num(2).Cmp(big.NewInt(5*wordSize)) != 0 {
		diff = append(diff, "path is not in place after the heads")
	}
	if a, ok := addr(3); !ok || a != recipient || recipient.IsZero() {
		diff = append(diff, "the ETH is not paid to the sender")
	}
	if d := w(4); !bytes.Equal(d[:24], make([]byte, 24)) || num(4).Sign() == 0 {
		diff = append(diff, "deadline is not a unix time")
	} else {
		out.Deadline = num(4).Uint64()
	}
	if num(5).Cmp(big.NewInt(2)) != 0 {
		diff = append(diff, "path is not two tokens")
	}
	if a, ok := addr(6); !ok || a != token {
		diff = append(diff, "path does not start at the token")
	}
	if a, ok := addr(7); !ok || a != v.WETH {
		diff = append(diff, "path does not end at WETH")
	}
	return out, diff
}

// IsV2SellCall reports whether data calls a V2 router's swapExactTokensForETH.
func IsV2SellCall(data []byte) bool {
	return len(data) >= 4 && bytes.Equal(data[:4], selectorV2SellForETH)
}

// Approve reads canonical ERC-20 approve(spender, amount) calldata.
func Approve(data []byte) (core.Address, core.Units, error) {
	if len(data) != 4+2*wordSize || !bytes.Equal(data[:4], selectorApprove) {
		return core.Address{}, core.Units{}, ErrMalformed
	}
	spender, err := addressWord(data[4 : 4+wordSize])
	if err != nil || spender.IsZero() {
		return core.Address{}, core.Units{}, ErrMalformed
	}
	amount, err := core.UnitsFromBigInt(new(big.Int).SetBytes(data[4+wordSize:]))
	if err != nil || amount.IsZero() || amount.BigInt().BitLen() > 128 {
		return core.Address{}, core.Units{}, ErrMalformed
	}
	return spender, amount, nil
}
