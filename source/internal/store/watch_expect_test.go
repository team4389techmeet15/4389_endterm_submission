package store

import (
	"context"
	"strings"
	"testing"
)

func TestWatchExpectationsMatchArrivalsOnceAndGoOverdue(t *testing.T) {
	ctx := context.Background()
	s := openWatchStore(t)
	const owner, usdc, payer = "0xOwner", "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238", "0xPayer"
	id, err := s.AddWatchExpectation(ctx, WatchExpectation{ChainID: 11155111, Owner: owner, Token: usdc, Symbol: "USDC", Amount: "5", Sender: payer, Note: "rent", FromBlock: 100, CreatedMs: 1})
	if err != nil {
		t.Fatal(err)
	}
	late, err := s.AddWatchExpectation(ctx, WatchExpectation{ChainID: 11155111, Owner: owner, Symbol: "ETH", Amount: "0.1", FromBlock: 100, DeadlineMs: 50, CreatedMs: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddWatchExpectation(ctx, WatchExpectation{ChainID: 11155111, Owner: owner, Symbol: "USDC", Amount: "five", CreatedMs: 1}); err == nil {
		t.Fatal("a non-numeric amount was saved")
	}
	in := func(tx string, block uint64, amount, from, flag string) WatchActivity {
		return WatchActivity{ChainID: 11155111, Owner: owner, Block: block, TxHash: tx, LogIndex: 0, Kind: "token_received", Counterparty: from,
			Token: usdc, Symbol: "USDC", Decimals: 6, Amount: amount, OK: true, Flag: flag, CreatedMs: 10}
	}
	save := func(acts ...WatchActivity) []WatchAlert {
		t.Helper()
		got, err := s.SaveWatchPass(ctx, WatchPass{Activity: acts})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// Before the start block, from someone else, a flagged (fake) token: none count.
	if got := save(in("0xold", 99, "5000000", payer, ""), in("0xother", 101, "5000000", "0xSomeoneElse", ""), in("0xfake", 101, "5000000", payer, "fake_token")); len(got) != 0 {
		t.Fatalf("alerts for non-matching transfers: %+v", got)
	}
	got := save(in("0xa", 101, "2000000", payer, ""))
	if len(got) != 1 || got[0].Kind != "payment_partial" || !strings.Contains(got[0].Message, "2 USDC of the 5 USDC") {
		t.Fatalf("partial: %+v", got)
	}
	if again := save(in("0xa", 101, "2000000", payer, "")); len(again) != 0 {
		t.Fatalf("the same transfer counted twice: %+v", again)
	}
	got = save(in("0xb", 102, "3000000", payer, ""))
	if len(got) != 1 || got[0].Kind != "payment_arrived" || !strings.Contains(got[0].Message, "5 USDC of the 5 USDC") || !strings.Contains(got[0].Message, "rent") {
		t.Fatalf("arrived: %+v", got)
	}
	if more := save(in("0xc", 103, "1000000", payer, "")); len(more) != 0 {
		t.Fatalf("a met expectation matched again: %+v", more)
	}
	// The ETH one passes its deadline.
	got, err = s.SaveWatchPass(ctx, WatchPass{ChainID: 11155111, Owner: owner, NowMs: 60})
	if err != nil || len(got) != 1 || got[0].Kind != "payment_overdue" || got[0].Subject != "2" {
		t.Fatalf("overdue: %+v %v", got, err)
	}
	list, err := s.ListWatchExpectations(ctx, owner, 0)
	if err != nil || len(list) != 2 {
		t.Fatalf("list: %+v %v", list, err)
	}
	for _, e := range list {
		if (e.ID == id && (e.Status != "met" || e.Received != "5000000" || e.MetTx != "0xb")) || (e.ID == late && e.Status != "overdue") {
			t.Errorf("expectation %+v", e)
		}
	}
	if ok, _ := s.CancelWatchExpectation(ctx, owner, id, 70); ok {
		t.Error("a met expectation was cancelled")
	}
}
