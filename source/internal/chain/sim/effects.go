package sim

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

var (
	transferTopicHash = common.Hash(registry.TopicTransfer)
	zeroAddressPad    [12]byte
)

// DecodeLogs extracts and strictly validates every ERC-20 or EIP-7708 Transfer
// log in logs. Non-Transfer logs are ignored by DecodeLogs (and verified by
// CheckLogs / CheckBatchLogs). Any log carrying TopicTransfer with invalid
// topic count, non-zero address padding, or non-32-byte data returns an error.
func DecodeLogs(logs []types.Log) ([]TransferLog, error) {
	var out []TransferLog
	for i := range logs {
		tl, isTransfer, err := decodeSingleLog(&logs[i])
		if err != nil {
			return nil, fmt.Errorf("log %d: %w", i, err)
		}
		if isTransfer {
			out = append(out, tl)
		}
	}
	return out, nil
}

func decodeSingleLog(l *types.Log) (TransferLog, bool, error) {
	if l == nil {
		return TransferLog{}, false, errors.New("nil log")
	}
	if len(l.Topics) == 0 || l.Topics[0] != transferTopicHash {
		return TransferLog{}, false, nil
	}
	if len(l.Topics) != 3 || len(l.Data) != 32 {
		return TransferLog{}, false, errors.New("malformed Transfer log length")
	}
	if !bytes.Equal(l.Topics[1][:12], zeroAddressPad[:]) || !bytes.Equal(l.Topics[2][:12], zeroAddressPad[:]) {
		return TransferLog{}, false, errors.New("malformed Transfer address padding")
	}
	emitter := core.Address(l.Address)
	var from, to core.Address
	copy(from[:], l.Topics[1][12:32])
	copy(to[:], l.Topics[2][12:32])
	return TransferLog{
		Emitter: emitter,
		From:    from,
		To:      to,
		Amount:  new(big.Int).SetBytes(l.Data),
		IsETH:   emitter == registry.EIP7708System,
	}, true, nil
}

func sameTransfer(a, b TransferLog) bool {
	if a.Emitter != b.Emitter || a.From != b.From || a.To != b.To || a.IsETH != b.IsETH {
		return false
	}
	if a.Amount == nil || b.Amount == nil {
		return a.Amount == nil && b.Amount == nil
	}
	return a.Amount.Cmp(b.Amount) == 0
}

// CheckLogs verifies receipt logs for a single direct payment against the
// intended payment. Exported for Layer 6 post-inclusion receipt verification.
//
// Rules enforced:
//   - Native ETH with amsterdam == true (and Amount > 0): exactly one EIP-7708
//     Transfer log emitted by 0xff..fe at log index 0.
//   - Native ETH with amsterdam == false: zero EIP-7708 Transfer logs.
//   - ERC-20: exactly one matching Transfer log emitted by payment.Token, and
//     zero other logs from payment.Token (catching unrequested Approval events).
//   - Extra logs are allowed ONLY when emitted by payment.To AND recipientHasCode
//     is true (len(before.RecipientCode) > 0).
func CheckLogs(payment chain.Payment, logs []types.Log, recipientHasCode, amsterdam bool) []Difference {
	var recipientCodes map[core.Address]bool
	if recipientHasCode {
		recipientCodes = map[core.Address]bool{payment.To: true}
	}
	return CheckBatchLogs(payment.From, core.Address{}, []chain.Payment{payment}, logs, recipientCodes, amsterdam)
}

// CheckBatchLogs verifies receipt logs for 1 to 10 payments (single payment,
// EIP-7702 atomic batch, or delegated grant redemption when funder != zero).
// Exported for Layer 6 post-inclusion receipt verification.
//
// Rules enforced:
//   - Every expected Transfer event appears exactly once, in exact payments order.
//   - When funder is zero and payments[0] is a non-zero native ETH transfer on
//     Amsterdam, its EIP-7708 log must appear at index 0.
//   - When funder is non-zero (delegated grant redemption), only MetaMask
//     Delegation Framework v1.3.0 logs may precede an EIP-7708 log, and framework
//     contract logs (DelegationManager and caveat enforcers) are permitted.
//   - EIP7708System and paid ERC-20 token contracts may emit nothing beyond the
//     exact expected Transfer events.
//   - Any other log is permitted ONLY when emitted by a payment recipient that
//     had non-empty code prior to execution (recipientHasCode[emitter] == true).
func CheckBatchLogs(
	sender, funder core.Address,
	payments []chain.Payment,
	logs []types.Log,
	recipientHasCode map[core.Address]bool,
	amsterdam bool,
) []Difference {
	var out []Difference
	differ := func(format string, args ...any) {
		out = append(out, Difference{Kind: KindLogs, Text: fmt.Sprintf(format, args...)})
	}

	grant := !funder.IsZero()
	payer := sender
	if grant {
		payer = funder
	}

	var want []TransferLog
	paidTokens := make(map[core.Address]bool)
	recipients := make(map[core.Address]bool, len(payments))
	for _, p := range payments {
		recipients[p.To] = true
		if p.IsNative() {
			if amsterdam && !p.Amount.IsZero() {
				want = append(want, TransferLog{
					Emitter: registry.EIP7708System,
					From:    payer,
					To:      p.To,
					Amount:  p.Amount.BigInt(),
					IsETH:   true,
				})
			}
		} else {
			paidTokens[p.Token] = true
			want = append(want, TransferLog{
				Emitter: p.Token,
				From:    payer,
				To:      p.To,
				Amount:  p.Amount.BigInt(),
				IsETH:   false,
			})
		}
	}

	isFramework := func(a core.Address) bool {
		return grant && registry.IsFrameworkContract(a)
	}
	isContractRecipient := func(a core.Address) bool {
		return recipients[a] && recipientHasCode[a]
	}

	next := 0
	nonFrameworkAhead := 0
	for i := range logs {
		l := &logs[i]
		emitter := core.Address(l.Address)
		tl, isTransfer, err := decodeSingleLog(l)
		if err != nil {
			differ("log %d is malformed: %v", i, err)
			if !isFramework(emitter) {
				nonFrameworkAhead++
			}
			continue
		}

		matched := false
		if isTransfer && next < len(want) && sameTransfer(tl, want[next]) {
			// For a single direct ETH payment (or first ETH leg of a batch) on Amsterdam,
			// the EIP-7708 log must be at index 0 (or first non-framework log under a grant).
			if want[next].IsETH && next == 0 {
				if !grant && i != 0 {
					differ("EIP-7708 ETH transfer log appeared at index %d, want index 0", i)
				} else if grant && nonFrameworkAhead != 0 {
					differ("EIP-7708 ETH transfer log was preceded by non-framework log(s)")
				}
			}
			next++
			matched = true
		}

		switch {
		case matched:
		case isTransfer && slices.ContainsFunc(want, func(w TransferLog) bool { return sameTransfer(tl, w) }):
			differ("log %d is a payment Transfer event out of order or duplicated", i)
		case emitter == registry.EIP7708System:
			differ("log %d is an unexpected EIP-7708 system log", i)
		case paidTokens[emitter]:
			differ("log %d is an unexpected extra event from paid token %s", i, emitter.Checksum())
		case isFramework(emitter):
			// DelegationManager and framework caveat enforcers emit audit logs on redemption.
		case isContractRecipient(emitter):
			// Extra logs from contract recipients with pre-existing code are allowed.
		default:
			differ("log %d from %s is not permitted", i, emitter.Checksum())
		}

		if !isFramework(emitter) {
			nonFrameworkAhead++
		}
	}

	if next != len(want) {
		differ("matched %d of %d expected Transfer log(s)", next, len(want))
	}
	return out
}

// IsStETH reports whether a payment pays the chain's stETH. A stETH transfer moves
// shares, so its balances can move up to stETHShortfallWei less than its amount.
func IsStETH(p chain.Payment) bool {
	if p.IsNative() {
		return false
	}
	protocols, err := registry.LoadProtocols(p.ChainID)
	return err == nil && protocols.Lido != nil && protocols.Lido.StETH == p.Token
}

// stethSlack is the stETH bound of n transfers of payment's token, or zero for any other token.
func stethSlack(p chain.Payment, n int64) int64 {
	if IsStETH(p) {
		return n * stETHShortfallWei
	}
	return 0
}

// checkMove requires after to equal before plus change. With slack, the balance may move
// up to slack wei less than change, never more, and a gain stays above zero.
func checkMove(differ func(DifferenceKind, string, ...any), k DifferenceKind, what string, before, after, change *big.Int, slack int64) {
	if before == nil || after == nil || change == nil {
		differ(k, "%s is %v, want %v", what, after, addBig(before, change))
		return
	}
	moved := new(big.Int).Sub(after, before)
	least := new(big.Int).Abs(change)
	least.Sub(least, big.NewInt(slack))
	floor := int64(0)
	if change.Sign() > 0 {
		floor = 1
	}
	if least.Cmp(big.NewInt(floor)) < 0 {
		least.SetInt64(floor)
	}
	if change.Sign() < 0 {
		least.Neg(least)
	}
	// moved lies between least and change: gains rise to change, drops fall to change.
	low, high := least, change
	if change.Sign() < 0 {
		low, high = change, least
	}
	if moved.Cmp(low) < 0 || moved.Cmp(high) > 0 {
		if slack == 0 {
			differ(k, "%s is %v, want %v", what, after, addBig(before, change))
		} else {
			differ(k, "%s is %v, want %v within %d wei", what, after, addBig(before, change), slack)
		}
	}
}

// CheckEffects verifies all observed before/after state transitions, fee/gas
// bounds, and logs for a single payment (direct when funder is zero, or a
// single delegated redemption when funder is non-zero).
func CheckEffects(
	payment chain.Payment,
	funder core.Address,
	eff Effects,
	fees FeeQuote,
	amsterdam bool,
) []Difference {
	if !funder.IsZero() {
		return CheckRedemption(eff.SenderBefore.Address, funder, []chain.Payment{payment}, eff, fees, amsterdam)
	}

	var out []Difference
	differ := func(k DifferenceKind, format string, args ...any) {
		out = append(out, Difference{Kind: k, Text: fmt.Sprintf(format, args...)})
	}
	checkEqual := func(k DifferenceKind, what string, got, want *big.Int) {
		if got == nil || want == nil || got.Cmp(want) != 0 {
			differ(k, "%s is %v, want %v", what, got, want)
		}
	}

	out = append(out, checkGasAndFeeBounds(fees)...)

	sb, sa := eff.SenderBefore, eff.SenderAfter
	if sb.Nonce == ^uint64(0) || sa.Nonce != sb.Nonce+1 {
		differ(KindSenderNonce, "sender nonce went from %d to %d", sb.Nonce, sa.Nonce)
	}
	if !bytes.Equal(sb.Code, sa.Code) {
		differ(KindSenderCode, "sender code changed")
	}

	fee := feePaid(fees)
	ethVal := new(big.Int)
	if payment.IsNative() {
		ethVal = payment.Amount.BigInt()
	}
	checkEqual(KindSenderETH, "sender ETH", sa.ETH, subBig(sb.ETH, addBig(ethVal, fee)))

	if eff.RecipientBefore == nil || eff.RecipientAfter == nil {
		differ(KindRecipient, "missing recipient before/after state")
	} else {
		rb, ra := eff.RecipientBefore, eff.RecipientAfter
		checkEqual(KindRecipient, "recipient ETH", ra.ETH, addBig(rb.ETH, ethVal))
		if !payment.IsNative() {
			checkMove(differ, KindRecipient, "recipient token balance", rb.Tokens[payment.Token], ra.Tokens[payment.Token],
				payment.Amount.BigInt(), stethSlack(payment, 1))
		}
	}

	if len(sb.Tokens) != len(sa.Tokens) {
		differ(KindSenderTokens, "registered token set size changed from %d to %d", len(sb.Tokens), len(sa.Tokens))
	}
	if !payment.IsNative() && sb.Tokens[payment.Token] == nil {
		differ(KindSenderAsset, "sender balance for paid token %s was not read", payment.Token.Checksum())
	}
	for tokAddr, beforeBal := range sb.Tokens {
		afterBal := sa.Tokens[tokAddr]
		if !payment.IsNative() && tokAddr == payment.Token {
			checkMove(differ, KindSenderAsset, "sender token "+tokAddr.Checksum(), beforeBal, afterBal,
				new(big.Int).Neg(payment.Amount.BigInt()), stethSlack(payment, 1))
			continue
		}
		checkEqual(KindSenderTokens, "sender token "+tokAddr.Checksum(), afterBal, cloneBig(beforeBal))
	}

	recipientHasCode := eff.RecipientBefore != nil && len(eff.RecipientBefore.Code) > 0
	out = append(out, CheckLogs(payment, eff.RawLogs, recipientHasCode, amsterdam)...)
	return out
}

// Swap is a sale of a payment's ETH for at least MinOut of Token.
type Swap struct {
	Token  core.Address
	MinOut *big.Int
	// Sell makes this a sale of the payment's Token for ETH (MinOut in wei),
	// run as an approve + swap batch; CheckSell judges it.
	Sell bool
}

// CheckSwap verifies a swap: the sender pays exactly the amount and the
// fee, its nonce rises by one, its code stays, it gets at least MinOut of
// the token, and no other listed token moves. Logs are not checked.
func CheckSwap(payment chain.Payment, s Swap, eff Effects, fees FeeQuote) []Difference {
	out := checkGasAndFeeBounds(fees)
	differ := func(k DifferenceKind, format string, args ...any) {
		out = append(out, Difference{Kind: k, Text: fmt.Sprintf(format, args...)})
	}
	sb, sa := eff.SenderBefore, eff.SenderAfter
	if sb.Nonce == ^uint64(0) || sa.Nonce != sb.Nonce+1 {
		differ(KindSenderNonce, "sender nonce went from %d to %d", sb.Nonce, sa.Nonce)
	}
	if !bytes.Equal(sb.Code, sa.Code) {
		differ(KindSenderCode, "sender code changed")
	}
	if want := subBig(sb.ETH, addBig(payment.Amount.BigInt(), feePaid(fees))); sa.ETH == nil || want == nil || sa.ETH.Cmp(want) != 0 {
		differ(KindSenderETH, "sender ETH is %v, want %v", sa.ETH, want)
	}
	if len(sb.Tokens) != len(sa.Tokens) || sb.Tokens[s.Token] == nil {
		differ(KindSenderTokens, "registered token balances read differ")
	}
	for tok, before := range sb.Tokens {
		after := sa.Tokens[tok]
		switch {
		case after == nil || before == nil:
			differ(KindSenderTokens, "no balance of %s", tok.Checksum())
		case tok == s.Token && subBig(after, before).Cmp(s.MinOut) < 0:
			differ(KindSenderAsset, "sender got %v of the token, want at least %v", subBig(after, before), s.MinOut)
		case tok != s.Token && after.Cmp(before) != 0:
			differ(KindSenderTokens, "sender token %s moved", tok.Checksum())
		}
	}
	return out
}

// CheckSell verifies a sale of payment.Amount of payment.Token for ETH: the
// sender's nonce rises by one, its code stays, exactly the amount of the
// token leaves it, it ends with at least MinOut wei more ETH after the fee,
// no other listed token moves, and the router's allowance is back to zero.
func CheckSell(payment chain.Payment, s Swap, eff Effects, fees FeeQuote, allowanceAfter *big.Int) []Difference {
	out := checkGasAndFeeBounds(fees)
	differ := func(k DifferenceKind, format string, args ...any) {
		out = append(out, Difference{Kind: k, Text: fmt.Sprintf(format, args...)})
	}
	sb, sa := eff.SenderBefore, eff.SenderAfter
	if sb.Nonce == ^uint64(0) || sa.Nonce != sb.Nonce+1 {
		differ(KindSenderNonce, "sender nonce went from %d to %d", sb.Nonce, sa.Nonce)
	}
	if !bytes.Equal(sb.Code, sa.Code) {
		differ(KindSenderCode, "sender code changed")
	}
	if want := addBig(subBig(sb.ETH, feePaid(fees)), s.MinOut); sa.ETH == nil || want == nil || sa.ETH.Cmp(want) < 0 {
		differ(KindSenderETH, "sender ETH is %v, want at least %v", sa.ETH, want)
	}
	if len(sb.Tokens) != len(sa.Tokens) || sb.Tokens[s.Token] == nil || payment.Token != s.Token {
		differ(KindSenderTokens, "registered token balances read differ")
	}
	for tok, before := range sb.Tokens {
		after := sa.Tokens[tok]
		switch {
		case after == nil || before == nil:
			differ(KindSenderTokens, "no balance of %s", tok.Checksum())
		case tok == s.Token && subBig(before, after).Cmp(payment.Amount.BigInt()) != 0:
			differ(KindSenderAsset, "sender sold %v of the token, want exactly %v", subBig(before, after), payment.Amount.BigInt())
		case tok != s.Token && after.Cmp(before) != 0:
			differ(KindSenderTokens, "sender token %s moved", tok.Checksum())
		}
	}
	if allowanceAfter == nil || allowanceAfter.Sign() != 0 {
		differ(KindSenderTokens, "router allowance after the sale is %v, want 0", allowanceAfter)
	}
	return out
}

// CheckBatch verifies all observed before/after state transitions, fee/gas
// bounds, and ordered logs for an EIP-7702 / ERC-7821 atomic batch of 2 to 10 payments.
func CheckBatch(
	sender core.Address,
	payments []chain.Payment,
	eff Effects,
	fees FeeQuote,
	amsterdam bool,
) []Difference {
	return checkMultiEffects(sender, core.Address{}, payments, eff, fees, amsterdam)
}

// CheckRedemption verifies all observed before/after state transitions, fee/gas
// bounds, and ordered logs for 1 to 10 MetaMask Delegation Framework v1.3.0
// redemptions where session submits the tx and pays gas only, while funder
// (owner) funds all payment transfers and keeps unchanged nonce and code.
func CheckRedemption(
	session, funder core.Address,
	payments []chain.Payment,
	eff Effects,
	fees FeeQuote,
	amsterdam bool,
) []Difference {
	if funder.IsZero() {
		return []Difference{{Kind: KindSenderETH, Text: "redemption check requires non-zero funder address"}}
	}
	return checkMultiEffects(session, funder, payments, eff, fees, amsterdam)
}

func checkMultiEffects(
	sender, funder core.Address,
	payments []chain.Payment,
	eff Effects,
	fees FeeQuote,
	amsterdam bool,
) []Difference {
	var out []Difference
	differ := func(k DifferenceKind, format string, args ...any) {
		out = append(out, Difference{Kind: k, Text: fmt.Sprintf(format, args...)})
	}
	checkEqual := func(k DifferenceKind, what string, got, want *big.Int) {
		if got == nil || want == nil || got.Cmp(want) != 0 {
			differ(k, "%s is %v, want %v", what, got, want)
		}
	}

	out = append(out, checkGasAndFeeBounds(fees)...)

	grant := !funder.IsZero()
	payer := sender
	if grant {
		payer = funder
	}

	totalETH := new(big.Int)
	spentTok := make(map[core.Address]*big.Int)
	gainETH := make(map[core.Address]*big.Int)
	gainTok := make(map[core.Address]map[core.Address]*big.Int)
	// slack is the stETH bound over the transfers of each token, and to each recipient.
	spentSlack := make(map[core.Address]int64)
	gainSlack := make(map[core.Address]map[core.Address]int64)

	for _, p := range payments {
		if p.To == sender || p.To == payer {
			differ(KindRecipient, "payment recipient matches sender or funder")
		}
		if gainETH[p.To] == nil {
			gainETH[p.To] = new(big.Int)
		}
		if p.IsNative() {
			amt := p.Amount.BigInt()
			totalETH.Add(totalETH, amt)
			gainETH[p.To].Add(gainETH[p.To], amt)
		} else {
			amt := p.Amount.BigInt()
			if spentTok[p.Token] == nil {
				spentTok[p.Token] = new(big.Int)
			}
			spentTok[p.Token].Add(spentTok[p.Token], amt)
			if gainTok[p.Token] == nil {
				gainTok[p.Token] = make(map[core.Address]*big.Int)
			}
			if gainTok[p.Token][p.To] == nil {
				gainTok[p.Token][p.To] = new(big.Int)
			}
			gainTok[p.Token][p.To].Add(gainTok[p.Token][p.To], amt)
			if gainSlack[p.Token] == nil {
				gainSlack[p.Token] = make(map[core.Address]int64)
			}
			spentSlack[p.Token] += stethSlack(p, 1)
			gainSlack[p.Token][p.To] += stethSlack(p, 1)
		}
	}

	sb, sa := eff.SenderBefore, eff.SenderAfter
	fee := feePaid(fees)

	if sb.Nonce == ^uint64(0) || sa.Nonce != sb.Nonce+1 {
		differ(KindSenderNonce, "sender nonce went from %d to %d", sb.Nonce, sa.Nonce)
	}
	if !bytes.Equal(sb.Code, sa.Code) {
		differ(KindSenderCode, "sender code changed")
	}

	payerBeforeTokens, payerAfterTokens := sb.Tokens, sa.Tokens
	if grant {
		// Session key pays gas fee ONLY and none of its registered tokens may move.
		checkEqual(KindSenderETH, "session key ETH", sa.ETH, subBig(sb.ETH, fee))
		if len(sb.Tokens) != len(sa.Tokens) {
			differ(KindSenderTokens, "session key registered token count changed")
		}
		for tokAddr, beforeBal := range sb.Tokens {
			checkEqual(KindSenderTokens, "session key token "+tokAddr.Checksum(), sa.Tokens[tokAddr], beforeBal)
		}

		// Funder (owner) pays all ETH/token values and keeps unchanged nonce and code.
		if eff.FunderBefore == nil || eff.FunderAfter == nil {
			differ(KindSenderETH, "missing funder before/after state")
			payerBeforeTokens, payerAfterTokens = nil, nil
		} else {
			fb, fa := eff.FunderBefore, eff.FunderAfter
			checkEqual(KindSenderETH, "funder ETH", fa.ETH, subBig(fb.ETH, totalETH))
			if fa.Nonce != fb.Nonce {
				differ(KindSenderNonce, "funder nonce went from %d to %d", fb.Nonce, fa.Nonce)
			}
			if !bytes.Equal(fb.Code, fa.Code) {
				differ(KindSenderCode, "funder code changed")
			}
			payerBeforeTokens, payerAfterTokens = fb.Tokens, fa.Tokens
		}
	} else {
		checkEqual(KindSenderETH, "sender ETH", sa.ETH, subBig(sb.ETH, addBig(totalETH, fee)))
	}

	if len(payerBeforeTokens) != len(payerAfterTokens) {
		differ(KindSenderTokens, "payer registered token count changed")
	}
	for tokAddr := range spentTok {
		if payerBeforeTokens[tokAddr] == nil {
			differ(KindSenderAsset, "payer balance for paid token %s was not read", tokAddr.Checksum())
		}
	}
	for tokAddr, beforeBal := range payerBeforeTokens {
		if spent, ok := spentTok[tokAddr]; ok {
			checkMove(differ, KindSenderAsset, "payer token "+tokAddr.Checksum(), beforeBal, payerAfterTokens[tokAddr],
				new(big.Int).Neg(spent), spentSlack[tokAddr])
			continue
		}
		checkEqual(KindSenderTokens, "payer token "+tokAddr.Checksum(), payerAfterTokens[tokAddr], cloneBig(beforeBal))
	}

	recipientCodes := make(map[core.Address]bool, len(gainETH))
	for r, ethGain := range gainETH {
		rb, okB := lookupRecipientState(r, eff.RecipientBefore, eff.RecipientsBefore)
		ra, okA := lookupRecipientState(r, eff.RecipientAfter, eff.RecipientsAfter)
		if !okB || !okA {
			differ(KindRecipient, "missing before/after state for recipient %s", r.Checksum())
			continue
		}
		checkEqual(KindRecipient, "recipient "+r.Checksum()+" ETH", ra.ETH, addBig(rb.ETH, ethGain))
		if len(rb.Code) > 0 {
			recipientCodes[r] = true
		}
	}
	for tokAddr, byRecip := range gainTok {
		for r, tokGain := range byRecip {
			rb, okB := lookupRecipientState(r, eff.RecipientBefore, eff.RecipientsBefore)
			ra, okA := lookupRecipientState(r, eff.RecipientAfter, eff.RecipientsAfter)
			if !okB || !okA {
				differ(KindRecipient, "missing token state for recipient %s", r.Checksum())
				continue
			}
			checkMove(differ, KindRecipient, "recipient "+r.Checksum()+" token "+tokAddr.Checksum(),
				rb.Tokens[tokAddr], ra.Tokens[tokAddr], tokGain, gainSlack[tokAddr][r])
		}
	}

	out = append(out, CheckBatchLogs(sender, funder, payments, eff.RawLogs, recipientCodes, amsterdam)...)
	return out
}

// checkRPCV1Effects verifies all invariants observable in an eth_simulateV1
// single-block run (gas bounds, exact ERC-20 balance deltas on EVERY registered
// sender/funder token via packed calls[1..K], exact recipient ERC-20 credits,
// and exact Transfer logs via CheckBatchLogs).
func checkRPCV1Effects(
	sender, funder core.Address,
	payments []chain.Payment,
	eff Effects,
	fees FeeQuote,
	amsterdam bool,
) []Difference {
	var out []Difference
	differ := func(k DifferenceKind, format string, args ...any) {
		out = append(out, Difference{Kind: k, Text: fmt.Sprintf(format, args...)})
	}
	checkEqual := func(k DifferenceKind, what string, got, want *big.Int) {
		if got == nil || want == nil || got.Cmp(want) != 0 {
			differ(k, "%s is %v, want %v", what, got, want)
		}
	}

	out = append(out, checkGasAndFeeBounds(fees)...)

	grant := !funder.IsZero()
	spentTok := make(map[core.Address]*big.Int)
	gainTok := make(map[core.Address]map[core.Address]*big.Int)
	spentSlack := make(map[core.Address]int64)
	gainSlack := make(map[core.Address]map[core.Address]int64)
	recipients := make(map[core.Address]bool, len(payments))

	for _, p := range payments {
		recipients[p.To] = true
		if !p.IsNative() {
			amt := p.Amount.BigInt()
			if spentTok[p.Token] == nil {
				spentTok[p.Token] = new(big.Int)
			}
			spentTok[p.Token].Add(spentTok[p.Token], amt)
			if gainTok[p.Token] == nil {
				gainTok[p.Token] = make(map[core.Address]*big.Int)
			}
			if gainTok[p.Token][p.To] == nil {
				gainTok[p.Token][p.To] = new(big.Int)
			}
			gainTok[p.Token][p.To].Add(gainTok[p.Token][p.To], amt)
			if gainSlack[p.Token] == nil {
				gainSlack[p.Token] = make(map[core.Address]int64)
			}
			spentSlack[p.Token] += stethSlack(p, 1)
			gainSlack[p.Token][p.To] += stethSlack(p, 1)
		}
	}

	sb, sa := eff.SenderBefore, eff.SenderAfter
	payerBeforeTokens, payerAfterTokens := sb.Tokens, sa.Tokens
	if grant {
		if len(sb.Tokens) != len(sa.Tokens) {
			differ(KindSenderTokens, "session key registered token count changed")
		}
		for tokAddr, beforeBal := range sb.Tokens {
			checkEqual(KindSenderTokens, "session key token "+tokAddr.Checksum(), sa.Tokens[tokAddr], beforeBal)
		}
		if eff.FunderBefore == nil || eff.FunderAfter == nil {
			differ(KindSenderTokens, "missing funder token state")
			payerBeforeTokens, payerAfterTokens = nil, nil
		} else {
			payerBeforeTokens, payerAfterTokens = eff.FunderBefore.Tokens, eff.FunderAfter.Tokens
		}
	}

	if len(payerBeforeTokens) != len(payerAfterTokens) {
		differ(KindSenderTokens, "payer registered token count changed")
	}
	for tokAddr := range spentTok {
		if payerBeforeTokens[tokAddr] == nil {
			differ(KindSenderAsset, "payer balance for paid token %s was not read", tokAddr.Checksum())
		}
	}
	for tokAddr, beforeBal := range payerBeforeTokens {
		if spent, ok := spentTok[tokAddr]; ok {
			checkMove(differ, KindSenderAsset, "payer token "+tokAddr.Checksum(), beforeBal, payerAfterTokens[tokAddr],
				new(big.Int).Neg(spent), spentSlack[tokAddr])
			continue
		}
		checkEqual(KindSenderTokens, "payer token "+tokAddr.Checksum(), payerAfterTokens[tokAddr], cloneBig(beforeBal))
	}

	for tokAddr, byRecip := range gainTok {
		for r, tokGain := range byRecip {
			rb, okB := lookupRecipientState(r, eff.RecipientBefore, eff.RecipientsBefore)
			ra, okA := lookupRecipientState(r, eff.RecipientAfter, eff.RecipientsAfter)
			if !okB || !okA {
				differ(KindRecipient, "missing token state for recipient %s", r.Checksum())
				continue
			}
			checkMove(differ, KindRecipient, "recipient "+r.Checksum()+" token "+tokAddr.Checksum(),
				rb.Tokens[tokAddr], ra.Tokens[tokAddr], tokGain, gainSlack[tokAddr][r])
		}
	}

	recipientCodes := make(map[core.Address]bool, len(recipients))
	for r := range recipients {
		if rb, ok := lookupRecipientState(r, eff.RecipientBefore, eff.RecipientsBefore); ok && len(rb.Code) > 0 {
			recipientCodes[r] = true
		}
	}
	out = append(out, CheckBatchLogs(sender, funder, payments, eff.RawLogs, recipientCodes, amsterdam)...)
	return out
}

func checkGasAndFeeBounds(fees FeeQuote) []Difference {
	var out []Difference
	if fees.GasUsed == 0 || (fees.GasLimit > 0 && fees.GasUsed > fees.GasLimit) {
		out = append(out, Difference{
			Kind: KindSenderETH,
			Text: fmt.Sprintf("gas used %d outside allowed bounds (1..%d)", fees.GasUsed, fees.GasLimit),
		})
	}
	if fees.EffectiveGasPrice == nil || fees.EffectiveGasPrice.Sign() < 0 {
		out = append(out, Difference{
			Kind: KindSenderETH,
			Text: "missing or negative effective gas price",
		})
	} else if fees.MaxFee != nil && fees.EffectiveGasPrice.Cmp(fees.MaxFee) > 0 {
		out = append(out, Difference{
			Kind: KindSenderETH,
			Text: fmt.Sprintf("effective gas price %s exceeds max fee %s", fees.EffectiveGasPrice, fees.MaxFee),
		})
	}
	return out
}

func lookupRecipientState(
	addr core.Address,
	single *AccountState,
	multi map[core.Address]AccountState,
) (AccountState, bool) {
	if multi != nil {
		if st, ok := multi[addr]; ok {
			return st, true
		}
	}
	if single != nil && single.Address == addr {
		return *single, true
	}
	return AccountState{}, false
}
