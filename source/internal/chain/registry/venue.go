package registry

import "accesslayer/internal/core"

// V2Venue is a Uniswap V2 Router02 and the WETH its paths start from. It
// is the swap route: the app quotes it on chain with getAmountsOut and
// builds swapExactETHForTokens itself, so it needs no local solver. A chain
// without one offers no swap.
type V2Venue struct {
	Router, WETH core.Address
}

// Sepolia's Router02 (developers.uniswap.org): its WETH() returns this
// WETH, and getAmountsOut(0.001 ETH, [WETH, USDC]) answers (both read
// 2026-11-24).
var v2Venues = map[core.ChainID]V2Venue{
	core.Sepolia: {
		Router: mustAddress("0xeE567Fe1712Faf6149d80dA1E6934E354124CfE3"),
		WETH:   mustAddress("0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14"),
	},
}

// V2Venue is the registry chain's Uniswap V2 router, if it has one.
func (r Registry) V2Venue() (V2Venue, bool) {
	v, ok := v2Venues[r.ChainID]
	return v, ok
}

// HasSwap reports whether the chain offers a swap route.
func (r Registry) HasSwap() bool {
	_, ok := r.V2Venue()
	return ok
}
