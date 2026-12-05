package decode

import (
	"errors"
	"testing"

	"accesslayer/internal/core"
)

func pairApprove(token, spender, amount string) DefiCall {
	return DefiCall{Kind: KindERC20Approve, Target: defiAddr(token), Token: defiAddr(token), Spender: defiAddr(spender), Amount: defiUnits(amount)}
}

func pairExactIn(tokenIn, amountIn string) DefiCall {
	return DefiCall{
		Kind: KindUniswapV3ExactIn, Target: defiAddr(defiRouter02), TokenIn: defiAddr(tokenIn), TokenOut: defiAddr(defiWETH),
		Recipient: defiAddr(defiOwner), AmountIn: defiUnits(amountIn), MinOut: defiUnits("1"), Fee: 500, Deadline: 1790000600,
	}
}

func TestApprovalPairsRule(t *testing.T) {
	const (
		wstETH = "0x7f39C581F595B53c5cb19bD0b3f8dA6c935E2Ca0"
		stETH  = "0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84"
		v2     = "0x7a250d5630B4cF539739dF2C5dAcb4c659F2488D"
	)
	exactOut := DefiCall{
		Kind: KindUniswapV3ExactOut, Target: defiAddr(defiRouter02), TokenIn: defiAddr(defiUSDC), TokenOut: defiAddr(defiWETH),
		Recipient: defiAddr(defiOwner), AmountOut: defiUnits("5"), MaxIn: defiUnits("100"), Fee: 500, Deadline: 1790000600,
	}
	v2Sale := DefiCall{
		Kind: KindUniswapV2TokensForETH, Target: defiAddr(v2), TokenIn: defiAddr(defiUSDC), TokenOut: defiAddr(defiWETH),
		Recipient: defiAddr(defiOwner), AmountIn: defiUnits("100"), MinOut: defiUnits("1"), Deadline: 1790000600,
	}
	supply := DefiCall{Kind: KindAaveSupply, Target: defiAddr(defiPool), Token: defiAddr(defiUSDC), Amount: defiUnits("100"), OnBehalfOf: defiAddr(defiOwner)}
	repayMax := DefiCall{Kind: KindAaveRepay, Target: defiAddr(defiPool), Token: defiAddr(defiUSDC), Max: true, RateMode: 2, OnBehalfOf: defiAddr(defiOwner)}
	repay := DefiCall{Kind: KindAaveRepay, Target: defiAddr(defiPool), Token: defiAddr(defiUSDC), Amount: defiUnits("100"), RateMode: 2, OnBehalfOf: defiAddr(defiOwner)}
	wrap := DefiCall{Kind: KindWstETHWrap, Target: defiAddr(wstETH), Token: defiAddr(stETH), Amount: defiUnits("100")}
	deposit := DefiCall{Kind: KindWETHDeposit, Target: defiAddr(defiWETH), ValueWei: defiUnits("100"), Amount: defiUnits("100")}
	foreignSwap := pairExactIn(defiUSDC, "100")
	foreignSwap.Recipient = defiAddr(defiStranger)

	for _, tc := range []struct {
		name  string
		calls []DefiCall
		ok    bool
	}{
		{"good pair", []DefiCall{pairApprove(defiUSDC, defiRouter02, "100"), pairExactIn(defiUSDC, "100")}, true},
		{"exact-output pair followed by its revoke", []DefiCall{pairApprove(defiUSDC, defiRouter02, "100"), exactOut, pairApprove(defiUSDC, defiRouter02, "0")}, true},
		{"exact-output pair without its revoke", []DefiCall{pairApprove(defiUSDC, defiRouter02, "100"), exactOut}, false},
		{"exact-output pair with a call before its revoke", []DefiCall{pairApprove(defiUSDC, defiRouter02, "100"), exactOut, deposit, pairApprove(defiUSDC, defiRouter02, "0")}, false},
		{"exact-output pair revoking another spender", []DefiCall{pairApprove(defiUSDC, defiRouter02, "100"), exactOut, pairApprove(defiUSDC, defiPool, "0")}, false},
		{"exact-output pair revoking another token", []DefiCall{pairApprove(defiUSDC, defiRouter02, "100"), exactOut, pairApprove(defiWETH, defiRouter02, "0")}, false},
		{"revoke after an exact-input pair", []DefiCall{pairApprove(defiUSDC, defiRouter02, "100"), pairExactIn(defiUSDC, "100"), pairApprove(defiUSDC, defiRouter02, "0")}, false},
		{"good pair for a V2 sale", []DefiCall{pairApprove(defiUSDC, v2, "100"), v2Sale}, true},
		{"good pair for an Aave supply", []DefiCall{pairApprove(defiUSDC, defiPool, "100"), supply}, true},
		{"repay pair followed by its revoke", []DefiCall{pairApprove(defiUSDC, defiPool, "100"), repay, pairApprove(defiUSDC, defiPool, "0")}, true},
		{"repay pair without its revoke", []DefiCall{pairApprove(defiUSDC, defiPool, "100"), repay}, false},
		{"repay pair with a call before its revoke", []DefiCall{pairApprove(defiUSDC, defiPool, "100"), repay, deposit, pairApprove(defiUSDC, defiPool, "0")}, false},
		{"repay pair revoking another spender", []DefiCall{pairApprove(defiUSDC, defiPool, "100"), repay, pairApprove(defiUSDC, defiRouter02, "0")}, false},
		{"revoke after an Aave supply pair", []DefiCall{pairApprove(defiUSDC, defiPool, "100"), supply, pairApprove(defiUSDC, defiPool, "0")}, false},
		{"good pair for a wstETH wrap", []DefiCall{pairApprove(stETH, wstETH, "100"), wrap}, true},
		{"two good pairs", []DefiCall{pairApprove(defiUSDC, defiRouter02, "100"), pairExactIn(defiUSDC, "100"), pairApprove(defiUSDC, defiPool, "100"), supply}, true},
		{"a batch without approvals", []DefiCall{deposit, pairExactIn(defiUSDC, "100")}, true},
		{"lone approval", []DefiCall{pairApprove(defiUSDC, defiRouter02, "100")}, false},
		{"approval after its spend", []DefiCall{pairExactIn(defiUSDC, "100"), pairApprove(defiUSDC, defiRouter02, "100")}, false},
		{"approval then a spend of n-1", []DefiCall{pairApprove(defiUSDC, defiRouter02, "100"), pairExactIn(defiUSDC, "99")}, false},
		{"approval then a spend of n+1", []DefiCall{pairApprove(defiUSDC, defiRouter02, "100"), pairExactIn(defiUSDC, "101")}, false},
		{"two approvals then a spend", []DefiCall{pairApprove(defiUSDC, defiRouter02, "100"), pairApprove(defiUSDC, defiRouter02, "100"), pairExactIn(defiUSDC, "100")}, false},
		{"revoke inside a batch", []DefiCall{pairApprove(defiUSDC, defiRouter02, "0"), pairExactIn(defiUSDC, "100")}, false},
		{"spend through another spender", []DefiCall{pairApprove(defiUSDC, defiPool, "100"), pairExactIn(defiUSDC, "100")}, false},
		{"spend of another token", []DefiCall{pairApprove(defiUSDC, defiRouter02, "100"), pairExactIn(defiStranger, "100")}, false},
		{"approval followed by a call that spends no allowance", []DefiCall{pairApprove(defiUSDC, defiRouter02, "100"), deposit}, false},
		{"approval followed by a repay of the whole debt", []DefiCall{pairApprove(defiUSDC, defiPool, "100"), repayMax}, false},
		{"approval at the end after a good pair", []DefiCall{pairApprove(defiUSDC, defiRouter02, "100"), pairExactIn(defiUSDC, "100"), pairApprove(defiUSDC, defiPool, "100")}, false},
		{"good pair that pays another account", []DefiCall{pairApprove(defiUSDC, defiRouter02, "100"), foreignSwap}, false},
	} {
		err := CheckApprovalPairs(tc.calls, defiAddr(defiOwner))
		if tc.ok && err != nil {
			t.Errorf("%s: %v, want it accepted", tc.name, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("%s: accepted, want a refusal", tc.name)
		}
		if !tc.ok && !errors.Is(err, ErrApprovalPair) && !errors.Is(err, ErrForeignProceeds) {
			t.Errorf("%s: err = %v, want ErrApprovalPair or ErrForeignProceeds", tc.name, err)
		}
	}

	good := []DefiCall{pairApprove(defiUSDC, defiRouter02, "100"), pairExactIn(defiUSDC, "100")}
	if err := CheckApprovalPairs(good, core.Address{}); err == nil {
		t.Error("a zero owner was accepted")
	}
	if err := CheckApprovalPairs(nil, defiAddr(defiOwner)); err != nil {
		t.Errorf("an empty list: %v", err)
	}
}

func TestRevokeNeededAt(t *testing.T) {
	exactOut := DefiCall{
		Kind: KindUniswapV3ExactOut, Target: defiAddr(defiRouter02), TokenIn: defiAddr(defiUSDC), TokenOut: defiAddr(defiWETH),
		Recipient: defiAddr(defiOwner), AmountOut: defiUnits("5"), MaxIn: defiUnits("100"), Fee: 500, Deadline: 1790000600,
	}
	repay := DefiCall{Kind: KindAaveRepay, Target: defiAddr(defiPool), Token: defiAddr(defiUSDC), Amount: defiUnits("100"), RateMode: 2, OnBehalfOf: defiAddr(defiOwner)}
	supply := DefiCall{Kind: KindAaveSupply, Target: defiAddr(defiPool), Token: defiAddr(defiUSDC), Amount: defiUnits("100"), OnBehalfOf: defiAddr(defiOwner)}
	approve := pairApprove(defiUSDC, defiRouter02, "100")
	revoke := pairApprove(defiUSDC, defiRouter02, "0")
	poolApprove := pairApprove(defiUSDC, defiPool, "100")
	poolRevoke := pairApprove(defiUSDC, defiPool, "0")
	for _, tc := range []struct {
		name  string
		calls []DefiCall
		at    int
		want  bool
	}{
		{"exact-output pair at the end", []DefiCall{approve, exactOut}, 0, true},
		{"exact-output pair before another call", []DefiCall{approve, exactOut, pairExactIn(defiUSDC, "1")}, 0, true},
		{"exact-output pair with its revoke", []DefiCall{approve, exactOut, revoke}, 0, false},
		{"repay pair at the end", []DefiCall{poolApprove, repay}, 0, true},
		{"repay pair before another call", []DefiCall{poolApprove, repay, pairExactIn(defiUSDC, "1")}, 0, true},
		{"repay pair with its revoke", []DefiCall{poolApprove, repay, poolRevoke}, 0, false},
		{"supply pair", []DefiCall{poolApprove, supply}, 0, false},
		{"exact-input pair", []DefiCall{approve, pairExactIn(defiUSDC, "100")}, 0, false},
		{"not an approval", []DefiCall{exactOut, approve}, 0, false},
		{"out of range", []DefiCall{approve, exactOut}, 1, false},
	} {
		if got := RevokeNeededAt(tc.calls, tc.at); got != tc.want {
			t.Errorf("%s: RevokeNeededAt = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSpendCanUseLess(t *testing.T) {
	for kind, want := range map[DefiKind]bool{
		KindUniswapV3ExactOut: true, KindAaveRepay: true,
		KindUniswapV3ExactIn: false, KindUniswapV2TokensForETH: false, KindAaveSupply: false, KindWstETHWrap: false,
	} {
		if got := SpendCanUseLess(kind); got != want {
			t.Errorf("SpendCanUseLess(%s) = %v, want %v", kind, got, want)
		}
	}
}
