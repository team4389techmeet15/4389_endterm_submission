package decode

import (
	"fmt"
	"slices"

	"accesslayer/internal/chain"
)

// SwapRouter02 takes its deadline through multicall(uint256 deadline, bytes[] data), so a
// swap is that call holding exactly one exactInputSingle or exactOutputSingle. Each single
// pool struct is static: (tokenIn, tokenOut, fee, recipient, amount, limit,
// sqrtPriceLimitX96). This decoder keeps its own copy of each selector, apart from the
// builder's, and defi_test.go recomputes them from the signatures.
var selectorMulticallDeadline = [4]byte{0x5a, 0xe4, 0x01, 0xdc}

type innerLayout struct {
	selector [4]byte
	sig      string
	kind     DefiKind
}

var router02Inner = []innerLayout{
	{[4]byte{0x04, 0xe4, 0x5a, 0xaf}, "exactInputSingle((address,address,uint24,address,uint256,uint256,uint160))", KindUniswapV3ExactIn},
	{[4]byte{0x50, 0x23, 0xb4, 0xdf}, "exactOutputSingle((address,address,uint24,address,uint256,uint256,uint160))", KindUniswapV3ExactOut},
}

const (
	router02InnerWords = 7
	router02InnerLen   = 4 + router02InnerWords*wordSize
	// router02Heads are the words before the inner call: deadline, array offset, array
	// length, element offset and element length.
	router02Heads = 5
	router02Len   = 4 + router02Heads*wordSize + (router02InnerLen+wordSize-1)/wordSize*wordSize
)

// decodeRouter02 accepts exactly the ABI encoding of multicall(deadline, [inner]) with
// canonical offsets, one inner call of the exact length, zero padding and nothing after.
// The swap carries no value, so ETH legs wrap or unwrap WETH in their own call, and its
// recipient is the sender, so no refund or unwrap step exists.
func decodeRouter02(p chain.Payload, _ Targets) (DefiCall, error) {
	if !p.Value.IsZero() {
		return DefiCall{}, malformed("a SwapRouter02 swap must not carry value")
	}
	if len(p.Data) < 4+router02Heads*wordSize {
		return DefiCall{}, malformed("multicall shorter than its heads")
	}
	outer := defiArgs{b: p.Data[4 : 4+router02Heads*wordSize]}
	c := DefiCall{Target: p.To}
	c.Deadline = outer.positive(0, 64)
	outer.equals(1, 0x40, "multicall array offset")
	if outer.err == nil && !outer.holds(2, 1) {
		outer.fail("multicall holds more or less than one call")
	}
	outer.equals(3, 0x20, "multicall element offset")
	outer.equals(4, router02InnerLen, "multicall element length")
	if outer.err != nil {
		return DefiCall{}, outer.err
	}
	if len(p.Data) != router02Len {
		return DefiCall{}, malformed("multicall must hold exactly one single-pool swap")
	}
	inner := p.Data[4+router02Heads*wordSize : 4+router02Heads*wordSize+router02InnerLen]
	for _, b := range p.Data[4+router02Heads*wordSize+router02InnerLen:] {
		if b != 0 {
			return DefiCall{}, malformed("non-zero padding after the inner call")
		}
	}
	at := slices.IndexFunc(router02Inner, func(l innerLayout) bool { return l.selector == [4]byte(inner[:4]) })
	if at < 0 {
		return DefiCall{}, fmt.Errorf("%w: the inner call is not a single-pool swap", ErrUnknownCall)
	}
	c.Kind = router02Inner[at].kind
	args := defiArgs{b: inner[4:]}
	c.TokenIn = args.address(0)
	c.TokenOut = args.address(1)
	c.Fee = uint32(args.positive(2, 24))
	c.Recipient = args.address(3)
	if c.Kind == KindUniswapV3ExactIn {
		c.AmountIn = args.amount(4)
		c.MinOut = args.amount(5)
	} else {
		c.AmountOut = args.amount(4)
		c.MaxIn = args.amount(5)
	}
	args.equals(6, 0, "sqrtPriceLimitX96")
	if c.TokenIn == c.TokenOut {
		args.fail("swap of a token for itself")
	}
	if c.Recipient != p.From {
		args.fail("swap recipient is not the sender")
	}
	if args.err != nil {
		return DefiCall{}, args.err
	}
	return c, nil
}
