package decode

import (
	"fmt"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// The Uniswap V2 Router02 calls of the optional V2 venue, each with a two-token path
// through WETH. This decoder keeps its own copy of each selector, apart from the builder's.
var (
	selectorV2ETHForTokens = [4]byte{0x7f, 0xf3, 0x6a, 0xb5} // swapExactETHForTokens(uint256,address[],address,uint256)
	selectorV2TokensForETH = [4]byte{0x18, 0xcb, 0xaf, 0xe5} // swapExactTokensForETH(uint256,uint256,address[],address,uint256)
)

// decodeV2ETHForTokens accepts swapExactETHForTokens(minOut, [WETH, token], sender,
// deadline) with the path at its canonical offset. The ETH sold is the value.
func decodeV2ETHForTokens(p chain.Payload, t Targets) (DefiCall, error) {
	if p.Value.IsZero() {
		return DefiCall{}, malformed("swapExactETHForTokens without value")
	}
	if len(p.Data) != 4+7*wordSize {
		return DefiCall{}, malformed(fmt.Sprintf("swapExactETHForTokens expects %d argument bytes with a two-token path, got %d", 7*wordSize, len(p.Data)-4))
	}
	args := defiArgs{b: p.Data[4:]}
	c := DefiCall{Kind: KindUniswapV2ETHForTokens, Target: p.To, ValueWei: p.Value, AmountIn: p.Value}
	c.MinOut = args.amount(0)
	if args.err == nil && !args.holds(1, 4*wordSize) {
		args.fail("path is not in place after the heads")
	}
	c.Recipient = args.address(2)
	c.Deadline = args.positive(3, 64)
	if args.err == nil && !args.holds(4, 2) {
		args.fail("path is not two tokens")
	}
	c.TokenIn = args.address(5)
	c.TokenOut = args.address(6)
	if args.err == nil && !isWETH(t, c.TokenIn) {
		args.fail("path does not start at WETH")
	}
	return finishV2(p, c, &args)
}

// decodeV2TokensForETH accepts swapExactTokensForETH(amountIn, minOut, [token, WETH],
// sender, deadline) with the path at its canonical offset and no value.
func decodeV2TokensForETH(p chain.Payload, t Targets) (DefiCall, error) {
	if !p.Value.IsZero() {
		return DefiCall{}, malformed("swapExactTokensForETH must not carry value")
	}
	if len(p.Data) != 4+8*wordSize {
		return DefiCall{}, malformed(fmt.Sprintf("swapExactTokensForETH expects %d argument bytes with a two-token path, got %d", 8*wordSize, len(p.Data)-4))
	}
	args := defiArgs{b: p.Data[4:]}
	c := DefiCall{Kind: KindUniswapV2TokensForETH, Target: p.To}
	c.AmountIn = args.amount(0)
	c.MinOut = args.amount(1)
	if args.err == nil && !args.holds(2, 5*wordSize) {
		args.fail("path is not in place after the heads")
	}
	c.Recipient = args.address(3)
	c.Deadline = args.positive(4, 64)
	if args.err == nil && !args.holds(5, 2) {
		args.fail("path is not two tokens")
	}
	c.TokenIn = args.address(6)
	c.TokenOut = args.address(7)
	if args.err == nil && !isWETH(t, c.TokenOut) {
		args.fail("path does not end at WETH")
	}
	return finishV2(p, c, &args)
}

func finishV2(p chain.Payload, c DefiCall, args *defiArgs) (DefiCall, error) {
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

// isWETH reports whether a is the pinned WETH of the targets.
func isWETH(t Targets, a core.Address) bool {
	role, ok := t.Role(a)
	return ok && role == registry.RoleWETH
}
