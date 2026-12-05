package build

import (
	"accesslayer/internal/chain"
	"accesslayer/internal/core"
)

// SwapRouter02 takes its deadline through multicall(uint256,bytes[]), and each single-pool
// swap struct is static: (tokenIn, tokenOut, fee, recipient, amount, limit,
// sqrtPriceLimitX96). swap_test.go recomputes each selector from its signature.
var (
	selectorMulticallDeadline = [4]byte{0x5a, 0xe4, 0x01, 0xdc} // multicall(uint256,bytes[])
	selectorExactInputSingle  = [4]byte{0x04, 0xe4, 0x5a, 0xaf} // exactInputSingle((address,address,uint24,address,uint256,uint256,uint160))
	selectorExactOutputSingle = [4]byte{0x50, 0x23, 0xb4, 0xdf} // exactOutputSingle((address,address,uint24,address,uint256,uint256,uint160))
)

// maxUint24 bounds a Uniswap v3 pool fee.
const maxUint24 = 1<<24 - 1

// UniswapExactInputSingle builds multicall(deadline, [exactInputSingle((tokenIn,
// tokenOut, fee, from, amountIn, minOut, 0))]) on SwapRouter02: sell exactly amountIn of
// tokenIn for at least minOut of tokenOut in the pool with the given fee, before deadline
// (unix seconds). The recipient is always from, no price limit is set, and the call
// carries no value, so an ETH leg wraps or unwraps WETH in its own call.
func UniswapExactInputSingle(chainID core.ChainID, from, router, tokenIn, tokenOut core.Address, fee uint32, deadline uint64, amountIn, minOut core.Units) (chain.Payload, error) {
	return router02Single(selectorExactInputSingle, chainID, from, router, tokenIn, tokenOut, fee, deadline, amountIn, minOut)
}

// UniswapExactOutputSingle builds multicall(deadline, [exactOutputSingle((tokenIn,
// tokenOut, fee, from, amountOut, maxIn, 0))]) on SwapRouter02: buy exactly amountOut of
// tokenOut for at most maxIn of tokenIn.
func UniswapExactOutputSingle(chainID core.ChainID, from, router, tokenIn, tokenOut core.Address, fee uint32, deadline uint64, amountOut, maxIn core.Units) (chain.Payload, error) {
	return router02Single(selectorExactOutputSingle, chainID, from, router, tokenIn, tokenOut, fee, deadline, amountOut, maxIn)
}

func router02Single(selector [4]byte, chainID core.ChainID, from, router, tokenIn, tokenOut core.Address, fee uint32, deadline uint64, amount, limit core.Units) (chain.Payload, error) {
	if tokenIn.IsZero() || tokenOut.IsZero() || tokenIn == tokenOut ||
		fee == 0 || fee > maxUint24 || deadline == 0 ||
		!validAmount(amount) || !validAmount(limit) {
		return chain.Payload{}, ErrInvalidCall
	}
	inner := concatBytes(selector[:],
		abiAddressWord(tokenIn),
		abiAddressWord(tokenOut),
		abiUint64Word(uint64(fee)),
		abiAddressWord(from),
		abiUintWord(amount),
		abiUintWord(limit),
		abiUint64Word(0),
	)
	args := abiEncodeTuple(
		[][]byte{abiUint64Word(deadline), nil},
		[][]byte{nil, abiEncodeDynamicArray([][]byte{abiEncodeBytes(inner)})},
	)
	return defiCall(chainID, from, router, selectorMulticallDeadline, args)
}
