package sim

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
)

// ReviewDetails is what the review card shows beside the legs: each call the
// wallet signs, decoded again from the payload, and the simulated balances.
type ReviewDetails struct {
	Calls         []DecodedCall
	BalanceDeltas []BalanceDelta
}

// DecodedCall is one call of the payload. An atomic batch lists its execute
// call first, then each leg.
type DecodedCall struct {
	Kind      string
	Target    core.Address
	Recipient core.Address
	Amount    core.Units
	Selector  string
}

// BalanceDelta is one account's balance of one asset before and after the
// simulation, in base units. AfterMaxFee is the sender's ETH after the quoted
// maximum network fee instead of the simulated fee.
type BalanceDelta struct {
	Account     core.Address
	Asset       string
	Decimals    uint8
	Before      string
	After       string
	Delta       string
	AfterMaxFee string
}

// DescribeReview decodes the reviewed payload and refuses one that differs
// from the payments.
func DescribeReview(p chain.Payload, payments []chain.Payment, effects Effects, fees FeeQuote) (*ReviewDetails, error) {
	out := &ReviewDetails{}
	calls := []decode.BatchCall{{To: p.To, Value: p.Value, Data: p.Data}}
	if len(payments) > 1 {
		var err error
		calls, err = decode.Batch(p.Data)
		if err != nil || len(calls) != len(payments) {
			return nil, fmt.Errorf("%w: review: batch does not hold one call per payment", ErrInvalidRequest)
		}
		out.Calls = append(out.Calls, DecodedCall{Kind: "atomic_batch", Target: p.To, Selector: "0x" + hex.EncodeToString(p.Data[:4])})
	}
	for i, call := range calls {
		payment := payments[i]
		payload := chain.Payload{ChainID: p.ChainID, From: p.From, To: call.To, Value: call.Value, Data: call.Data}
		if diffs := decode.Compare(payload, payment); len(diffs) != 0 {
			return nil, fmt.Errorf("%w: review: call %d does not match its payment (%s)", ErrInvalidRequest, i+1, strings.Join(diffs, ","))
		}
		entry := DecodedCall{Kind: "native_transfer", Target: call.To, Recipient: call.To, Amount: call.Value}
		if len(call.Data) > 0 {
			c, err := decode.ERC20Call(call.Data)
			if err != nil || c.Kind != decode.TransferCall {
				return nil, fmt.Errorf("%w: review: call %d is not a token transfer", ErrInvalidRequest, i+1)
			}
			entry.Kind, entry.Recipient, entry.Amount = "erc20_transfer", c.To, c.Amount
			entry.Selector = "0x" + hex.EncodeToString(c.Selector[:])
		}
		out.Calls = append(out.Calls, entry)
	}
	add := func(before, after AccountState) {
		appendBalance := func(asset string, decimals uint8, start, end *big.Int) {
			if start != nil && end != nil {
				out.BalanceDeltas = append(out.BalanceDeltas, BalanceDelta{
					Account: before.Address, Asset: asset, Decimals: decimals,
					Before: start.String(), After: end.String(), Delta: new(big.Int).Sub(end, start).String(),
				})
			}
		}
		appendBalance("ETH", 18, before.ETH, after.ETH)
		var seen []core.Address
		for _, payment := range payments {
			if payment.IsNative() || slices.Contains(seen, payment.Token) {
				continue
			}
			seen = append(seen, payment.Token)
			appendBalance(payment.Asset, payment.Decimals, before.Tokens[payment.Token], after.Tokens[payment.Token])
		}
	}
	add(effects.SenderBefore, effects.SenderAfter)
	if len(out.BalanceDeltas) != 0 && out.BalanceDeltas[0].Asset == "ETH" && fees.MaxTotalFeeWei != nil {
		if actual := feePaid(fees); actual != nil {
			maxAfter := new(big.Int).Add(effects.SenderAfter.ETH, actual)
			out.BalanceDeltas[0].AfterMaxFee = maxAfter.Sub(maxAfter, fees.MaxTotalFeeWei).String()
		}
	}
	if effects.RecipientBefore != nil && effects.RecipientAfter != nil {
		add(*effects.RecipientBefore, *effects.RecipientAfter)
	} else {
		var seen []core.Address
		for _, payment := range payments {
			to := payment.To
			if !slices.Contains(seen, to) {
				seen = append(seen, to)
				add(effects.RecipientsBefore[to], effects.RecipientsAfter[to])
			}
		}
	}
	return out, nil
}

// DescribeSwap decodes the payload of a chat swap and lists the sender's ETH and token
// balances. A purchase is one router call that pays ETH for token. A sale is an atomic
// batch of approve(router, amount) on token, then the router call that sells exactly
// that amount for ETH. Every call must pay its proceeds to the sender. token names the
// listed token bought or sold, with its symbol and decimals.
func DescribeSwap(p chain.Payload, payment chain.Payment, sw Swap, symbol string, decimals uint8, effects Effects, fees FeeQuote) (*ReviewDetails, error) {
	out := &ReviewDetails{}
	router := payment.To
	selector := func(data []byte) string {
		if len(data) < 4 {
			return ""
		}
		return "0x" + hex.EncodeToString(data[:4])
	}
	if sw.Sell {
		calls, err := decode.Batch(p.Data)
		if err != nil || len(calls) != 2 || p.To != payment.From || calls[0].To != sw.Token || calls[1].To != router ||
			!calls[0].Value.IsZero() || !calls[1].Value.IsZero() {
			return nil, fmt.Errorf("%w: review: token sale is not an approve and sell batch", ErrInvalidRequest)
		}
		spender, amount, err := decode.Approve(calls[0].Data)
		if err != nil || spender != router || amount.Cmp(payment.Amount) != 0 {
			return nil, fmt.Errorf("%w: review: token sale approval does not match its payment", ErrInvalidRequest)
		}
		sale, err := decode.ParseV2Sell(calls[1].Data)
		if err != nil || sale.AmountIn.Cmp(payment.Amount.BigInt()) != 0 || sale.Recipient != payment.From ||
			sale.TokenIn != sw.Token || sale.TokenOut == sw.Token {
			return nil, fmt.Errorf("%w: review: token sale router call does not match its payment", ErrInvalidRequest)
		}
		out.Calls = append(out.Calls,
			DecodedCall{Kind: "atomic_batch", Target: p.To, Selector: selector(p.Data)},
			DecodedCall{Kind: "erc20_approve", Target: sw.Token, Recipient: router, Amount: amount, Selector: selector(calls[0].Data)},
			DecodedCall{Kind: "uniswap_v2_tokens_for_eth", Target: router, Recipient: sale.Recipient, Amount: payment.Amount, Selector: selector(calls[1].Data)},
		)
	} else {
		buy, err := decode.ParseV2Swap(p.Data)
		if err != nil || p.To != router || p.Value.Cmp(payment.Amount) != 0 ||
			buy.Recipient != payment.From || buy.TokenOut != sw.Token || buy.TokenIn == sw.Token {
			return nil, fmt.Errorf("%w: review: token purchase is not a router swap for its payment", ErrInvalidRequest)
		}
		out.Calls = append(out.Calls, DecodedCall{Kind: "uniswap_v2_eth_for_tokens", Target: router, Recipient: buy.Recipient,
			Amount: payment.Amount, Selector: selector(p.Data)})
	}
	before, after := effects.SenderBefore, effects.SenderAfter
	if before.ETH != nil && after.ETH != nil {
		eth := BalanceDelta{Account: before.Address, Asset: "ETH", Decimals: 18, Before: before.ETH.String(), After: after.ETH.String(),
			Delta: new(big.Int).Sub(after.ETH, before.ETH).String()}
		if fees.MaxTotalFeeWei != nil {
			if actual := feePaid(fees); actual != nil {
				maxAfter := new(big.Int).Add(after.ETH, actual)
				eth.AfterMaxFee = maxAfter.Sub(maxAfter, fees.MaxTotalFeeWei).String()
			}
		}
		out.BalanceDeltas = append(out.BalanceDeltas, eth)
	}
	if start, end := before.Tokens[sw.Token], after.Tokens[sw.Token]; start != nil && end != nil {
		out.BalanceDeltas = append(out.BalanceDeltas, BalanceDelta{Account: before.Address, Asset: symbol, Decimals: decimals,
			Before: start.String(), After: end.String(), Delta: new(big.Int).Sub(end, start).String()})
	}
	return out, nil
}
