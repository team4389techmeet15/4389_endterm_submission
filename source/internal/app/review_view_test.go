package app

import (
	"slices"
	"testing"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/record"

	"github.com/ethereum/go-ethereum/common"
)

func TestReviewViewShowsPinnedBlock(t *testing.T) {
	sender, payee, contract, token := core.Address{0x11}, core.Address{0x22}, core.Address{0x33}, core.Address{0x44}
	member := func(id string, p chain.Payment) execution.Member {
		return execution.Member{IntentID: id, Record: record.Snapshot{
			Identity: record.Identity{ID: id, PlanID: id, ThreadID: "conv", TurnID: id}, Payment: p,
		}}
	}
	usdc := chain.Payment{ChainID: core.Anvil, From: sender, To: payee, Asset: "USDC", Token: token, Amount: core.UnitsFromUint64(7_500_000), Decimals: 6}
	eth := chain.Payment{ChainID: core.Anvil, From: sender, To: contract, Asset: "ETH", Amount: core.UnitsFromUint64(1e16), Decimals: 18}
	hash := common.HexToHash("0x" + "ab12" + "00000000000000000000000000000000000000000000000000000000cd34")
	review := execution.Review{
		ID: "rev", Members: []execution.Member{member("a", usdc), member("b", eth)},
		Payload: chain.Payload{ChainID: core.Anvil, From: sender, To: sender},
		Head:    read.Head{Number: 4242, Hash: hash},
		Quote:   attempt.FeeQuote{GasLimit: 60_000, MaxFee: core.UnitsFromUint64(2e9), PriorityFee: core.UnitsFromUint64(1e9)},
		FeeCap:  core.UnitsFromUint64(1e15), Mode: sim.ModeRPCSimulateV1,
		Warnings:   []sim.Warning{{Code: sim.WarningCodeRPCTrusted, Message: "Simulated by the RPC provider."}},
		Recipients: map[core.Address]bool{payee: false, contract: true},
		CreatedAt:  time.UnixMilli(1760000000000),
		Details: &sim.ReviewDetails{
			Calls: []sim.DecodedCall{
				{Kind: "atomic_batch", Target: sender, Selector: "0xe9ae5c53"},
				{Kind: "erc20_transfer", Target: token, Recipient: payee, Amount: core.UnitsFromUint64(7_500_000), Selector: "0xa9059cbb"},
				{Kind: "native_transfer", Target: contract, Recipient: contract, Amount: core.UnitsFromUint64(1e16)},
			},
			BalanceDeltas: []sim.BalanceDelta{
				{Account: sender, Asset: "ETH", Decimals: 18, Before: "1000000000000000000", After: "989000000000000000", Delta: "-11000000000000000", AfterMaxFee: "988880000000000000"},
				{Account: sender, Asset: "USDC", Decimals: 6, Before: "10000000", After: "2500000", Delta: "-7500000"},
				{Account: payee, Asset: "USDC", Decimals: 6, Before: "0", After: "7500000", Delta: "7500000"},
				{Account: contract, Asset: "ETH", Decimals: 18, Before: "0", After: "0", Delta: "0"},
			},
		},
	}
	view := toReviewView(review)
	if view.PinnedBlock.Number != 4242 || view.PinnedBlock.Hash != hash.Hex() {
		t.Fatalf("pinned block = %+v", view.PinnedBlock)
	}
	wantCalls := []decodedCallView{
		{Kind: "atomic_batch", Target: sender.Checksum(), Selector: "0xe9ae5c53"},
		{Kind: "erc20_transfer", Target: token.Checksum(), Recipient: payee.Checksum(), Amount: "7.5", Asset: "USDC", Selector: "0xa9059cbb"},
		{Kind: "native_transfer", Target: contract.Checksum(), Recipient: contract.Checksum(), Amount: "0.01", Asset: "ETH"},
	}
	if !slices.Equal(view.DecodedCalls, wantCalls) {
		t.Fatalf("decoded calls = %+v", view.DecodedCalls)
	}
	wantDeltas := []balanceDeltaView{
		{Account: sender.Checksum(), Asset: "ETH", Before: "1", After: "0.989", Delta: "-0.011", AfterMaxFee: "0.98888"},
		{Account: sender.Checksum(), Asset: "USDC", Before: "10", After: "2.5", Delta: "-7.5"},
		{Account: payee.Checksum(), Asset: "USDC", Before: "0", After: "7.5", Delta: "+7.5"},
		{Account: contract.Checksum(), Asset: "ETH", Before: "0", After: "0", Delta: "0"},
	}
	if !slices.Equal(view.BalanceDeltas, wantDeltas) {
		t.Fatalf("balance deltas = %+v", view.BalanceDeltas)
	}
	if !slices.Equal(view.WarningCodes, []string{"contract_recipient", sim.WarningCodeRPCTrusted}) {
		t.Fatalf("warning codes = %v", view.WarningCodes)
	}

	plain := toReviewView(execution.Review{ID: "plain", Members: []execution.Member{member("a", usdc)}, Recipients: map[core.Address]bool{}})
	if plain.DecodedCalls == nil || plain.BalanceDeltas == nil || plain.WarningCodes == nil {
		t.Fatalf("a review without details must still list empty arrays: %+v", plain)
	}
}

func TestPaymentViewsNameTheReplacement(t *testing.T) {
	by := [32]byte{0xbe, 0xef}
	d := execution.Dispatch{
		Review:   execution.Review{ID: "rev"},
		Attempts: []attempt.Snapshot{{State: attempt.Replaced, TxHash: by, Replacement: &attempt.Replacement{Kind: "cancelled_in_wallet", Hash: by}}},
	}
	pending := toPendingView(d)
	if pending.Outcome != "cancelled_in_wallet" || pending.ReplacedBy != "0xbeef000000000000000000000000000000000000000000000000000000000000" {
		t.Fatalf("pending view = %+v", pending)
	}
	receipt := withOutcome(receiptView{ReviewID: "rev"}, d)
	if receipt.Outcome != "cancelled_in_wallet" || receipt.ReplacedBy != pending.ReplacedBy {
		t.Fatalf("receipt view = %+v", receipt)
	}
	d.Attempts[0].Replacement = nil
	if v := toPendingView(d); v.Outcome != "" || v.ReplacedBy != "" {
		t.Fatalf("a payment nobody replaced names a replacement: %+v", v)
	}
}

func TestPaymentHistoryDetailsAndConversationScope(t *testing.T) {
	at := time.UnixMilli(1760000000000)
	d := execution.Dispatch{Review: execution.Review{ID: "review", Payload: chain.Payload{ChainID: core.Anvil, From: core.Address{0x11}}, Members: []execution.Member{{ENSName: "recipient.eth", Record: record.Snapshot{Identity: record.Identity{ID: "record", ThreadID: "chat-a"}, GrantID: "grant", Payment: chain.Payment{To: core.Address{0x22}, Asset: "USDC", Amount: core.UnitsFromUint64(7500000), Decimals: 6}}}}}, Attempts: []attempt.Snapshot{{State: attempt.Submitted, UpdatedAt: at}}}
	if !paymentMatchesConversation(d, "chat-a") || !paymentMatchesConversation(d, "") || paymentMatchesConversation(d, "chat-b") {
		t.Fatal("history crossed conversation boundary")
	}
	details := toPendingView(d).Details
	if details == nil || !details.Transfer || details.From != d.Review.Payload.From.Checksum() || details.Legs[0].Amount != "7.5" || details.Legs[0].Name != "recipient.eth" || details.GrantID != "grant" || details.UpdatedAtMs != at.UnixMilli() {
		t.Fatalf("incorrect display facts: %+v", details)
	}
	receipt := withOutcome(toReceiptView("review", "100", execution.Receipt{ChainID: core.Anvil, Observation: observe.Observation{Status: observe.Succeeded, BlockNumber: 42, Confirmations: 7, EffectiveGasPrice: core.UnitsFromUint64(123), ActualFeeWei: core.UnitsFromUint64(456)}}), d)
	if receipt.BlockNumber != 42 || receipt.Confirmations != 7 || receipt.EffectiveGasPriceWei != "123" || receipt.ActualFeeWei != "456" || receipt.Details.Legs[0].Amount != "7.5" {
		t.Fatalf("incorrect receipt facts: %+v", receipt)
	}
	d.Review.Members[0].Swap = &execution.Swap{}
	if paymentDetails(d).Transfer {
		t.Fatal("swap presented as repeatable transfer")
	}
}
