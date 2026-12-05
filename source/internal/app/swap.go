package app

import (
	"context"
	"errors"
	"strings"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
)

// swapRouter is the router a new swap pays: the chain's Uniswap V2 router.
func swapRouter(reg registry.Registry) (core.Address, bool) {
	if v, ok := reg.V2Venue(); ok {
		return v.Router, true
	}
	return core.Address{}, false
}

// swapMember checks a stored swap against the registry and gives its token.
// It must sell ETH to the chain's Uniswap V2 router.
func swapMember(chainID core.ChainID, action admittedPayment) (*execution.Swap, error) {
	reg, err := registry.Load(chainID)
	if err != nil {
		return nil, err
	}
	v2, okV2 := reg.V2Venue()
	if !okV2 || action.Payment.To != v2.Router {
		return nil, execution.ErrReviewChanged
	}
	if strings.EqualFold(action.Proposal.SwapFor, "ETH") {
		// A sale of the listed token the payment carries, for ETH.
		tok, okTok := reg.ByAddress(action.Payment.Token)
		if !okTok || tok.IsNative() || action.Payment.IsNative() || tok.Symbol != action.Payment.Asset {
			return nil, execution.ErrReviewChanged
		}
		return &execution.Swap{Token: tok.Address, Sell: true}, nil
	}
	tok, okTok := reg.BySymbol(action.Proposal.SwapFor)
	if !okTok || tok.IsNative() || !action.Payment.IsNative() {
		return nil, execution.ErrReviewChanged
	}
	return &execution.Swap{Token: tok.Address}, nil
}

// quoteSwap fills m's router call from the Uniswap V2 router's quote on
// chain.
func (a *API) quoteSwap(ctx context.Context, rt *chainRuntime, m *execution.Member) error {
	sw, err := a.executionFor(rt).QuoteV2(ctx, m.Record.Payment, m.Swap.Token)
	if errors.Is(err, execution.ErrSwapNoRoute) {
		return NewError("swap_no_route", "The Uniswap V2 router has no pool with enough liquidity for this swap.")
	}
	if err != nil {
		return err
	}
	*m.Swap = sw
	return nil
}
