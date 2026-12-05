package decode

import (
	"errors"
	"fmt"

	"accesslayer/internal/core"
)

// ErrApprovalPair indicates a batch in which a non-zero approval is not followed at once by
// the call that spends exactly that amount of that token through that spender, or in which
// an approval of zero appears anywhere but right after a spend that can use less than its
// approval.
var ErrApprovalPair = errors.New("decode: an approval must be followed at once by the call that spends exactly that amount")

// CheckApprovalPairs checks the approval rule of a batch of decoded calls that one account
// sends together. A V3 mint or increase spends two allowances, so two approvals may come
// before it, token0 first, each exact (Proposal DA-113, an amendment to DA-44). Each erc20_approve of n > 0 at index i needs index i+1 to spend exactly n
// of that token through that spender, so an approval never outlives its spend. No approval
// appears anywhere else. Every call must also pay its proceeds to owner.
//
// The spend of a call is its AmountIn (an exact-input swap or a V2 sale), its MaxIn (an
// exact-output swap) or its Amount (an Aave supply or repay, or a wstETH wrap), taken by
// its target. A call that carries value spends no allowance, and a repay of the whole debt
// states no amount, so neither can complete a pair.
//
// Some spends can take less than the approved amount: an exact-output swap takes what the
// output costs up to MaxIn, and an Aave repay takes the smaller of its amount and the debt.
// Either would leave an allowance behind, so such a pair needs index i+2 to be an approval
// of zero for that token and spender, which removes the rest. Any other approval of zero,
// which stands alone as a single call, is refused inside a batch.
func CheckApprovalPairs(calls []DefiCall, owner core.Address) error {
	if owner.IsZero() {
		return fmt.Errorf("%w: zero owner", ErrForeignProceeds)
	}
	cleanup := map[int]bool{} // the revokes that pairs whose spend can use less need
	for i := 0; i < len(calls); i++ {
		c := calls[i]
		if err := CheckOwnProceeds(c, owner); err != nil {
			return fmt.Errorf("call %d: %w", i, err)
		}
		if c.Kind != KindERC20Approve {
			continue
		}
		if c.Amount.IsZero() {
			if !cleanup[i] {
				return fmt.Errorf("%w: call %d revokes an allowance inside a batch", ErrApprovalPair, i)
			}
			continue
		}
		// A run of approvals, one for each allowance that the next call spends.
		k := 1
		for i+k < len(calls) && calls[i+k].Kind == KindERC20Approve && !calls[i+k].Amount.IsZero() {
			if err := CheckOwnProceeds(calls[i+k], owner); err != nil {
				return fmt.Errorf("call %d: %w", i+k, err)
			}
			k++
		}
		if i+k >= len(calls) {
			return fmt.Errorf("%w: call %d approves with nothing after it", ErrApprovalPair, i)
		}
		spend := calls[i+k]
		spends := allowanceSpends(spend)
		if len(spends) != k || (k == 2 && calls[i].Token == calls[i+1].Token) {
			return fmt.Errorf("%w: call %d is not the exact spend of the approvals before it", ErrApprovalPair, i+k)
		}
		for j, s := range spends {
			a := calls[i+j]
			if (!s.token.IsZero() && a.Token != s.token) || a.Spender != s.spender || a.Amount != s.amount {
				return fmt.Errorf("%w: call %d is not the exact spend of the approval at call %d", ErrApprovalPair, i+k, i+j)
			}
		}
		if SpendCanUseLess(spend.Kind) {
			// The revokes nest: approve A, approve B, spend, revoke B, revoke A. So each
			// approval's revoke sits two calls after the call that follows that approval, as
			// RevokeNeededAt expects.
			for j := range k {
				at := i + 2*k - j
				if at >= len(calls) || !isRevokeOf(calls[at], calls[i+j].Token, calls[i+j].Spender) {
					return fmt.Errorf("%w: the %s at call %d can use less than its approvals and is not followed by a revoke of each", ErrApprovalPair, spend.Kind, i+k)
				}
				cleanup[at] = true
			}
		}
		i += k - 1 // the loop goes on at the spend
	}
	return nil
}

// RevokeNeededAt reports whether calls[i] is the approval of a pair whose spend can use
// less than the approval and calls[i+2] is not yet the revoke that the pair needs:
// approve(spender, 0) on the same token. A caller that builds a batch inserts that revoke
// at index i+2.
func RevokeNeededAt(calls []DefiCall, i int) bool {
	if i < 0 || i+1 >= len(calls) {
		return false
	}
	c, spend := calls[i], calls[i+1]
	if c.Kind != KindERC20Approve || c.Amount.IsZero() || !SpendCanUseLess(spend.Kind) {
		return false
	}
	return i+2 >= len(calls) || !isRevokeOf(calls[i+2], c.Token, c.Spender)
}

// SpendCanUseLess reports whether a call of this kind can take less of its token than the
// allowance it spends, and so leave the rest of an exact approval open.
func SpendCanUseLess(kind DefiKind) bool {
	return kind == KindUniswapV3ExactOut || kind == KindAaveRepay || kind == KindV3Mint || kind == KindV3Increase
}

func isRevokeOf(c DefiCall, token, spender core.Address) bool {
	return c.Kind == KindERC20Approve && c.Amount.IsZero() && c.Token == token && c.Spender == spender
}

// spendOf is one allowance that a call spends. A zero token is the token of the approval:
// an increase names its position, not its tokens, and the manager pulls only the
// position's two tokens.
type spendOf struct {
	token   core.Address
	amount  core.Units
	spender core.Address
}

// allowanceSpends lists the allowances that a call spends, in the order of their
// approvals: one for most spends, and one for each non-zero amount of a V3 mint or
// increase, token0 first.
func allowanceSpends(c DefiCall) []spendOf {
	switch c.Kind {
	case KindV3Mint, KindV3Increase:
		var out []spendOf
		for _, s := range []spendOf{{c.TokenIn, c.Position.Amount0, c.Target}, {c.TokenOut, c.Position.Amount1, c.Target}} {
			if !s.amount.IsZero() {
				out = append(out, s)
			}
		}
		return out
	}
	if token, amount, spender, ok := allowanceSpend(c); ok {
		return []spendOf{{token, amount, spender}}
	}
	return nil
}

// allowanceSpend reports the token, the amount and the spender of a call that spends one
// allowance of the sender.
func allowanceSpend(c DefiCall) (token core.Address, amount core.Units, spender core.Address, ok bool) {
	switch c.Kind {
	case KindUniswapV3ExactIn, KindUniswapV2TokensForETH:
		return c.TokenIn, c.AmountIn, c.Target, true
	case KindUniswapV3ExactOut:
		return c.TokenIn, c.MaxIn, c.Target, true
	case KindAaveSupply, KindAaveRepay, KindWstETHWrap, KindCCTPBurnWithHook:
		return c.Token, c.Amount, c.Target, true
	}
	return core.Address{}, core.Units{}, core.Address{}, false
}
