package registry

import "accesslayer/internal/core"

// V3TradeVenue is the Uniswap V3 trading venue on one chain (DA-84).
// A chain without one offers no trading.
type V3TradeVenue struct {
	Factory core.Address
	Router  core.Address // SwapRouter02
	Quoter  core.Address // QuoterV2
	WETH9   core.Address
	// PositionManager is the NonfungiblePositionManager of the venue's liquidity positions.
	PositionManager core.Address
	Pools           []V3Pool
}

// V3Pool is one allowed Uniswap V3 pool. Token0 sorts below Token1, as in the pool.
type V3Pool struct {
	Address core.Address
	Token0  core.Address
	Token1  core.Address
	Fee     uint32 // hundredths of a basis point: 500 is 0.05%
}

// Has reports whether token is one of the pool's two tokens.
func (p V3Pool) Has(token core.Address) bool { return p.Token0 == token || p.Token1 == token }

// Other returns the pool's token that is not token.
func (p V3Pool) Other(token core.Address) core.Address {
	if p.Token0 == token {
		return p.Token1
	}
	return p.Token0
}

// V3TradeVenue returns the chain's Uniswap V3 venue: the WETH9/USDC pools and the position
// manager of its protocol list (protocols/*.json). Anvil has none: trade tests run on an
// Anvil fork of Sepolia, which reports the Sepolia chain ID. A chain whose protocol list
// lacks the pools or WETH, or whose pools name other tokens, has no venue.
func (r Registry) V3TradeVenue() (V3TradeVenue, bool) {
	p, err := LoadProtocols(r.ChainID)
	if err != nil || p.UniswapV3 == nil || len(p.UniswapV3.Pools) == 0 || p.WETH.IsZero() {
		return V3TradeVenue{}, false
	}
	pools := p.UniswapV3.Pools
	usdc, ok := r.BySymbol("USDC")
	if !ok {
		return V3TradeVenue{}, false
	}
	for _, pool := range pools {
		if !pool.Has(usdc.Address) || !pool.Has(p.WETH) {
			return V3TradeVenue{}, false
		}
	}
	v := V3TradeVenue{Factory: p.UniswapV3.Factory, Router: p.UniswapV3.Router02, Quoter: p.UniswapV3.QuoterV2, WETH9: p.WETH,
		PositionManager: p.UniswapV3.PositionManager, Pools: pools}
	v.Pools = append([]V3Pool(nil), v.Pools...)
	return v, true
}

// PoolsFor returns the allowed pools that trade token a against token b, in fee order.
func (v V3TradeVenue) PoolsFor(a, b core.Address) []V3Pool {
	var out []V3Pool
	for _, p := range v.Pools {
		if a != b && p.Has(a) && p.Has(b) {
			out = append(out, p)
		}
	}
	return out
}

// Pool returns the allowed pool at addr.
func (v V3TradeVenue) Pool(addr core.Address) (V3Pool, bool) {
	for _, p := range v.Pools {
		if p.Address == addr {
			return p, true
		}
	}
	return V3Pool{}, false
}
