// Package venue is the Uniswap V3 trading venue adapter (DA-84).
// It builds and decodes
// SwapRouter02 fill calldata and reads QuoterV2 quotes and pool state through
// a caller-supplied contract caller. It opens no network connection itself.
package venue

import (
	"encoding/binary"
	"errors"
	"math/big"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

const word = 32

// Function selectors, checked on a Sepolia fork on 2026-11-26.
var (
	SelExactInputSingle = [4]byte{0x04, 0xe4, 0x5a, 0xaf}
	SelMulticall        = [4]byte{0x5a, 0xe4, 0x01, 0xdc} // multicall(uint256 deadline, bytes[])
	SelUnwrapWETH9      = [4]byte{0x49, 0x40, 0x4b, 0x7c}
	SelRefundETH        = [4]byte{0x12, 0x21, 0x0e, 0x8a}
	SelQuoteExactInput1 = [4]byte{0xc6, 0xa5, 0x02, 0x6a} // QuoterV2.quoteExactInputSingle
	SelObserve          = [4]byte{0x88, 0x3b, 0xdb, 0xfd}
	SelSlot0            = [4]byte{0x38, 0x50, 0xc7, 0xbd}
	SelApprove          = registry.SelectorApprove
)

// RouterSelf is SwapRouter02's ADDRESS_THIS recipient: the router keeps the
// output so a following unwrapWETH9 can pay ETH to the user.
var RouterSelf = core.Address{19: 0x02}

var (
	// ErrInvalidFill reports fill parameters that do not form an allowed fill.
	ErrInvalidFill = errors.New("venue: invalid fill")
	maxUint160     = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 160), big.NewInt(1))
	maxUint256     = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
)

// Shape is one of the three fill layouts this adapter builds.
type Shape string

const (
	// ShapeETHIn sells ETH: value = AmountIn, multicall[exactInputSingle, refundETH].
	ShapeETHIn Shape = "eth_in"
	// ShapeETHOut buys ETH: multicall[exactInputSingle(to router), unwrapWETH9], after an exact approval.
	ShapeETHOut Shape = "eth_out"
	// ShapeTokens trades two ERC-20s: multicall[exactInputSingle], after an exact approval.
	ShapeTokens Shape = "tokens"
)

// Fill is one exact-input fill on one allowed pool.
type Fill struct {
	Shape     Shape
	Pool      registry.V3Pool
	TokenIn   core.Address // WETH9 when Shape is ShapeETHIn
	TokenOut  core.Address // WETH9 when Shape is ShapeETHOut
	AmountIn  *big.Int
	MinOut    *big.Int
	SqrtLimit *big.Int // 0 for no price limit
	Recipient core.Address
	Deadline  uint64
}

// Call is one transaction the wallet or session key sends.
type Call struct {
	To    core.Address
	Value *big.Int
	Data  []byte
}

// Validate checks f against the venue: allowed pool, tokens, shape, and bounds.
func (f Fill) Validate(v registry.V3TradeVenue) error {
	p, ok := v.Pool(f.Pool.Address)
	if !ok || p != f.Pool {
		return errorf("pool is not an allowed venue pool")
	}
	if f.TokenIn == f.TokenOut || !p.Has(f.TokenIn) || !p.Has(f.TokenOut) {
		return errorf("tokens are not the pool's two tokens")
	}
	switch f.Shape {
	case ShapeETHIn:
		if f.TokenIn != v.WETH9 {
			return errorf("ETH in needs WETH9 as token in")
		}
	case ShapeETHOut:
		if f.TokenOut != v.WETH9 {
			return errorf("ETH out needs WETH9 as token out")
		}
	case ShapeTokens:
		// Both sides are ERC-20 tokens; WETH9 may be one of them as a plain token.
	default:
		return errorf("unknown shape")
	}
	if f.Recipient.IsZero() || f.Recipient == RouterSelf || f.Recipient == v.Router {
		return errorf("recipient must be the user")
	}
	if !positive256(f.AmountIn) || !positive256(f.MinOut) {
		return errorf("amount in and minimum out must be positive uint256 values")
	}
	if f.SqrtLimit == nil || f.SqrtLimit.Sign() < 0 || f.SqrtLimit.Cmp(maxUint160) > 0 {
		return errorf("price limit must be a uint160 value")
	}
	if f.Deadline == 0 {
		return errorf("deadline is required")
	}
	return nil
}

// BuildFill returns the approval (nil for ETH in) and the router call for f.
// The approval is for exactly AmountIn, so the router allowance returns to its
// earlier value after the fill.
func BuildFill(v registry.V3TradeVenue, f Fill) (approve *Call, fill Call, err error) {
	if err := f.Validate(v); err != nil {
		return nil, Call{}, err
	}
	swapRecipient := f.Recipient
	if f.Shape == ShapeETHOut {
		swapRecipient = RouterSelf
	}
	inner := EncodeExactInputSingle(f.TokenIn, f.TokenOut, f.Pool.Fee, swapRecipient, f.AmountIn, f.MinOut, f.SqrtLimit)
	calls := [][]byte{inner}
	value := new(big.Int)
	switch f.Shape {
	case ShapeETHIn:
		calls = append(calls, SelRefundETH[:])
		value.Set(f.AmountIn)
	case ShapeETHOut:
		calls = append(calls, EncodeUnwrapWETH9(f.MinOut, f.Recipient))
	}
	if f.Shape != ShapeETHIn {
		a := Call{To: f.TokenIn, Value: new(big.Int), Data: EncodeApprove(v.Router, f.AmountIn)}
		approve = &a
	}
	return approve, Call{To: v.Router, Value: value, Data: EncodeMulticall(f.Deadline, calls)}, nil
}

// EncodeExactInputSingle encodes SwapRouter02.exactInputSingle with its static
// 7-word params tuple: tokenIn, tokenOut, fee, recipient, amountIn,
// amountOutMinimum, sqrtPriceLimitX96.
func EncodeExactInputSingle(tokenIn, tokenOut core.Address, fee uint32, recipient core.Address, amountIn, minOut, sqrtLimit *big.Int) []byte {
	out := make([]byte, 0, 4+7*word)
	out = append(out, SelExactInputSingle[:]...)
	out = append(out, addrWord(tokenIn)...)
	out = append(out, addrWord(tokenOut)...)
	out = append(out, uintWord(uint64(fee))...)
	out = append(out, addrWord(recipient)...)
	out = append(out, bigWord(amountIn)...)
	out = append(out, bigWord(minOut)...)
	out = append(out, bigWord(sqrtLimit)...)
	return out
}

// EncodeUnwrapWETH9 encodes unwrapWETH9(amountMinimum, recipient).
func EncodeUnwrapWETH9(min *big.Int, recipient core.Address) []byte {
	out := append([]byte{}, SelUnwrapWETH9[:]...)
	out = append(out, bigWord(min)...)
	return append(out, addrWord(recipient)...)
}

// EncodeApprove encodes ERC-20 approve(spender, amount).
func EncodeApprove(spender core.Address, amount *big.Int) []byte {
	out := append([]byte{}, SelApprove[:]...)
	out = append(out, addrWord(spender)...)
	return append(out, bigWord(amount)...)
}

// EncodeMulticall encodes multicall(uint256 deadline, bytes[] data) in canonical ABI form.
func EncodeMulticall(deadline uint64, calls [][]byte) []byte {
	out := append([]byte{}, SelMulticall[:]...)
	out = append(out, uintWord(deadline)...)
	out = append(out, uintWord(2*word)...) // offset of the bytes[] array
	out = append(out, uintWord(uint64(len(calls)))...)
	var tail []byte
	head := uint64(len(calls) * word)
	for _, c := range calls {
		out = append(out, uintWord(head+uint64(len(tail)))...)
		tail = append(tail, uintWord(uint64(len(c)))...)
		tail = append(tail, c...)
		tail = append(tail, make([]byte, padLen(len(c)))...)
	}
	return append(out, tail...)
}

func padLen(n int) int { return (word - n%word) % word }

func addrWord(a core.Address) []byte {
	w := make([]byte, word)
	copy(w[word-20:], a[:])
	return w
}

func uintWord(v uint64) []byte {
	w := make([]byte, word)
	binary.BigEndian.PutUint64(w[word-8:], v)
	return w
}

func bigWord(v *big.Int) []byte {
	w := make([]byte, word)
	if v != nil {
		v.FillBytes(w)
	}
	return w
}

func positive256(v *big.Int) bool {
	return v != nil && v.Sign() > 0 && v.Cmp(maxUint256) <= 0
}

func errorf(msg string) error { return errors.Join(ErrInvalidFill, errors.New("venue: "+msg)) }
