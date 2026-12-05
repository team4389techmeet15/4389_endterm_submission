package build

import (
	"accesslayer/internal/chain"
	"accesslayer/internal/core"
)

// Uniswap V2 Router02 calls with a two-token path through WETH. swap_v2_test.go
// recomputes each selector from its signature.
var (
	selectorV2ETHForTokens = [4]byte{0x7f, 0xf3, 0x6a, 0xb5} // swapExactETHForTokens(uint256,address[],address,uint256)
	selectorV2TokensForETH = [4]byte{0x18, 0xcb, 0xaf, 0xe5} // swapExactTokensForETH(uint256,uint256,address[],address,uint256)
)

// V2EthForTokens builds swapExactETHForTokens(minOut, [weth, token], from, deadline)
// with msg.value amountIn: sell exactly amountIn wei of ETH for at least minOut of token.
func V2EthForTokens(chainID core.ChainID, from, router, weth, token core.Address, amountIn core.Wei, minOut core.Units, deadline uint64) (chain.Payload, error) {
	if weth.IsZero() || token.IsZero() || weth == token || deadline == 0 || !validAmount(amountIn) || !validAmount(minOut) {
		return chain.Payload{}, ErrInvalidCall
	}
	payload, err := defiCall(chainID, from, router, selectorV2ETHForTokens,
		abiUintWord(minOut),
		abiUint64Word(4*abiWord), // offset of the path, after the four heads
		abiAddressWord(from),
		abiUint64Word(deadline),
		abiUint64Word(2), abiAddressWord(weth), abiAddressWord(token),
	)
	if err != nil {
		return chain.Payload{}, err
	}
	payload.Value = amountIn
	return payload, nil
}

// V2TokensForEth builds swapExactTokensForETH(amountIn, minOut, [token, weth], from,
// deadline): sell exactly amountIn of token for at least minOut wei of ETH. The router must
// be allowed to spend amountIn of token first.
func V2TokensForEth(chainID core.ChainID, from, router, weth, token core.Address, amountIn core.Units, minOut core.Wei, deadline uint64) (chain.Payload, error) {
	if weth.IsZero() || token.IsZero() || weth == token || deadline == 0 || !validAmount(amountIn) || !validAmount(minOut) {
		return chain.Payload{}, ErrInvalidCall
	}
	return defiCall(chainID, from, router, selectorV2TokensForETH,
		abiUintWord(amountIn),
		abiUintWord(minOut),
		abiUint64Word(5*abiWord), // offset of the path, after the five heads
		abiAddressWord(from),
		abiUint64Word(deadline),
		abiUint64Word(2), abiAddressWord(token), abiAddressWord(weth),
	)
}
