package sim

import (
	"errors"
	"math/big"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/core"
)

var (
	detailSender = core.Address{0x11}
	detailPayee  = core.Address{0x22}
	detailOther  = core.Address{0x33}
	detailToken  = core.Address{0x44}
)

func detailETH(to core.Address, wei uint64) chain.Payment {
	return chain.Payment{ChainID: core.Anvil, From: detailSender, To: to, Asset: "ETH", Amount: core.UnitsFromUint64(wei), Decimals: 18}
}

func detailUSDC(to core.Address, units uint64) chain.Payment {
	return chain.Payment{ChainID: core.Anvil, From: detailSender, To: to, Asset: "USDC", Token: detailToken, Amount: core.UnitsFromUint64(units), Decimals: 6}
}

func account(addr core.Address, eth int64, tokens map[core.Address]int64) AccountState {
	s := AccountState{Address: addr, ETH: big.NewInt(eth), Tokens: map[core.Address]*big.Int{}}
	for k, v := range tokens {
		s.Tokens[k] = big.NewInt(v)
	}
	return s
}

func TestDescribeReviewSingleETH(t *testing.T) {
	p := detailETH(detailPayee, 100)
	payload, err := build.Transfer(p)
	if err != nil {
		t.Fatal(err)
	}
	before, after := account(detailPayee, 5, nil), account(detailPayee, 105, nil)
	effects := Effects{
		SenderBefore: account(detailSender, 1_000_000, nil), SenderAfter: account(detailSender, 1_000_000-100-21_000, nil),
		RecipientBefore: &before, RecipientAfter: &after,
	}
	fees := FeeQuote{GasUsed: 21_000, EffectiveGasPrice: big.NewInt(1), MaxTotalFeeWei: big.NewInt(42_000)}
	got, err := DescribeReview(payload, []chain.Payment{p}, effects, fees)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Calls) != 1 || got.Calls[0].Kind != "native_transfer" || got.Calls[0].Recipient != detailPayee ||
		got.Calls[0].Amount.String() != "100" || got.Calls[0].Selector != "" {
		t.Fatalf("calls = %+v", got.Calls)
	}
	if len(got.BalanceDeltas) != 2 {
		t.Fatalf("deltas = %+v", got.BalanceDeltas)
	}
	sender, payee := got.BalanceDeltas[0], got.BalanceDeltas[1]
	if sender.Account != detailSender || sender.Asset != "ETH" || sender.Delta != "-21100" || sender.Before != "1000000" {
		t.Fatalf("sender delta = %+v", sender)
	}
	// At the quoted maximum fee the sender pays 42000 instead of the 21000 it paid in the simulation.
	if sender.AfterMaxFee != "957900" {
		t.Fatalf("sender balance at the maximum fee = %s", sender.AfterMaxFee)
	}
	if payee.Account != detailPayee || payee.Delta != "100" || payee.AfterMaxFee != "" {
		t.Fatalf("payee delta = %+v", payee)
	}
}

func TestDescribeReviewERC20Batch(t *testing.T) {
	payments := []chain.Payment{detailUSDC(detailPayee, 7), detailETH(detailOther, 9)}
	var legs []chain.Payload
	for _, p := range payments {
		leg, err := build.Transfer(p)
		if err != nil {
			t.Fatal(err)
		}
		legs = append(legs, leg)
	}
	payload, err := build.Batch(core.Anvil, detailSender, legs)
	if err != nil {
		t.Fatal(err)
	}
	effects := Effects{
		SenderBefore:     account(detailSender, 1000, map[core.Address]int64{detailToken: 50}),
		SenderAfter:      account(detailSender, 991, map[core.Address]int64{detailToken: 43}),
		RecipientsBefore: map[core.Address]AccountState{detailPayee: account(detailPayee, 0, map[core.Address]int64{detailToken: 1}), detailOther: account(detailOther, 3, nil)},
		RecipientsAfter:  map[core.Address]AccountState{detailPayee: account(detailPayee, 0, map[core.Address]int64{detailToken: 8}), detailOther: account(detailOther, 12, nil)},
	}
	got, err := DescribeReview(payload, payments, effects, FeeQuote{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Calls) != 3 || got.Calls[0].Kind != "atomic_batch" || got.Calls[0].Target != detailSender ||
		got.Calls[1].Kind != "erc20_transfer" || got.Calls[1].Target != detailToken || got.Calls[1].Recipient != detailPayee ||
		got.Calls[1].Amount.String() != "7" || got.Calls[1].Selector != "0xa9059cbb" ||
		got.Calls[2].Kind != "native_transfer" || got.Calls[2].Recipient != detailOther {
		t.Fatalf("calls = %+v", got.Calls)
	}
	want := []struct {
		account core.Address
		asset   string
		delta   string
	}{
		{detailSender, "ETH", "-9"}, {detailSender, "USDC", "-7"},
		{detailPayee, "ETH", "0"}, {detailPayee, "USDC", "7"},
		{detailOther, "ETH", "9"}, {detailOther, "USDC", ""},
	}
	var got2 []string
	for _, d := range got.BalanceDeltas {
		got2 = append(got2, d.Account.Checksum()+" "+d.Asset+" "+d.Delta)
	}
	if len(got.BalanceDeltas) != 5 {
		t.Fatalf("deltas = %v", got2)
	}
	for i, w := range want[:5] {
		d := got.BalanceDeltas[i]
		if d.Account != w.account || d.Asset != w.asset || d.Delta != w.delta {
			t.Fatalf("delta %d = %v, want %v", i, got2, want)
		}
	}
}

func TestDescribeReviewRefusesAPayloadThatDiffersFromThePayment(t *testing.T) {
	p := detailETH(detailPayee, 100)
	payload, err := build.Transfer(detailETH(detailOther, 100))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DescribeReview(payload, []chain.Payment{p}, Effects{}, FeeQuote{}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("mismatched payload: %v", err)
	}
	batch, err := build.Batch(core.Anvil, detailSender, []chain.Payload{payload, payload})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DescribeReview(batch, []chain.Payment{p}, Effects{}, FeeQuote{}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("batch with a different number of legs: %v", err)
	}
}
