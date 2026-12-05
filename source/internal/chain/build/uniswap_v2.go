package build

import (
	"errors"

	"accesslayer/internal/core"
)

var (
	// selectorV2SwapETH is Router02's swapExactETHForTokens(uint256,address[],address,uint256).
	selectorV2SwapETH = []byte{0x7f, 0xf3, 0x6a, 0xb5}
	// selectorV2AmountsOut is Router02's getAmountsOut(uint256,address[]).
	selectorV2AmountsOut = []byte{0xd0, 0x6c, 0xa6, 0x1f}
	// selectorV2SellForETH is Router02's
	// swapExactTokensForETH(uint256,uint256,address[],address,uint256).
	selectorV2SellForETH = []byte{0x18, 0xcb, 0xaf, 0xe5}
	// selectorApprove is ERC-20 approve(address,uint256).
	selectorApprove = []byte{0x09, 0x5e, 0xa7, 0xb3}
)

// ErrSwap is a swap call with a zero amount, a zero or repeated address, or
// no deadline.
var ErrSwap = errors.New("build: invalid swap")

// V2AmountsOutCall is the calldata of a Uniswap V2 router's
// getAmountsOut(amount, [weth, token]): the quote a V2 swap's minimum is
// taken from.
func V2AmountsOutCall(amount core.Units, weth, token core.Address) ([]byte, error) {
	if amount.IsZero() || weth.IsZero() || token.IsZero() || weth == token {
		return nil, ErrSwap
	}
	return concatBytes(selectorV2AmountsOut,
		abiUintWord(amount),
		abiUint64Word(2*abiWord), // offset of the path
		abiUint64Word(2), abiAddressWord(weth), abiAddressWord(token),
	), nil
}

// V2SwapCall is the calldata of a Uniswap V2 router's
// swapExactETHForTokens(minOut, [weth, token], to, deadline). The ETH sold
// is the transaction's value, not an argument.
func V2SwapCall(minOut core.Units, weth, token, to core.Address, deadline uint64) ([]byte, error) {
	if minOut.IsZero() || weth.IsZero() || token.IsZero() || to.IsZero() || weth == token || deadline == 0 {
		return nil, ErrSwap
	}
	return concatBytes(selectorV2SwapETH,
		abiUintWord(minOut),
		abiUint64Word(4*abiWord), // offset of the path, after the four heads
		abiAddressWord(to),
		abiUint64Word(deadline),
		abiUint64Word(2), abiAddressWord(weth), abiAddressWord(token),
	), nil
}

// V2SellCall is the calldata of a Uniswap V2 router's
// swapExactTokensForETH(amountIn, minOut, [token, weth], to, deadline): a
// sale of exactly amountIn of token for at least minOut wei of ETH. The
// router must be allowed to spend amountIn of token first (ApproveCall).
func V2SellCall(amountIn, minOut core.Units, token, weth, to core.Address, deadline uint64) ([]byte, error) {
	if amountIn.IsZero() || minOut.IsZero() || weth.IsZero() || token.IsZero() || to.IsZero() || weth == token || deadline == 0 {
		return nil, ErrSwap
	}
	return concatBytes(selectorV2SellForETH,
		abiUintWord(amountIn),
		abiUintWord(minOut),
		abiUint64Word(5*abiWord), // offset of the path, after the five heads
		abiAddressWord(to),
		abiUint64Word(deadline),
		abiUint64Word(2), abiAddressWord(token), abiAddressWord(weth),
	), nil
}

// ApproveCall is the calldata of ERC-20 approve(spender, amount). Callers
// approve exactly the amount a following call spends.
func ApproveCall(spender core.Address, amount core.Units) ([]byte, error) {
	if spender.IsZero() || amount.IsZero() {
		return nil, ErrSwap
	}
	return concatBytes(selectorApprove, abiAddressWord(spender), abiUintWord(amount)), nil
}
