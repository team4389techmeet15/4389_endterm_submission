package app

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

// The statement lists only the named rows, from stored facts, with the transaction's fee
// carried onto its token transfer.
func TestDownloadStatementUsesNamedStoredRows(t *testing.T) {
	ctx := context.Background()
	e := newWatchTestEnv(t)
	saver := &receiptSaveStub{saved: true}
	e.h.api.receiptSaver = saver
	owner := e.owner.Checksum()
	to := core.Address{19: 0x77}.Checksum()
	usdc := core.Address{19: 0xc1}.Checksum()
	hash := fmt.Sprintf("0x%064x", 21)
	rows := []store.WatchActivity{
		{ChainID: 11155111, Owner: owner, Block: 21, TxHash: hash, LogIndex: -1, Kind: "tx_sent", Counterparty: usdc, Symbol: "ETH", Decimals: 18, Amount: "0", OK: true, CreatedMs: 1_700_000_000_000, FeeWei: "21000000000000"},
		{ChainID: 11155111, Owner: owner, Block: 21, TxHash: hash, LogIndex: 0, Kind: "token_sent", Counterparty: to, Label: "alice.eth", Token: usdc, Symbol: "TKN", Decimals: 6, Amount: "2500000", OK: true, CreatedMs: 1_700_000_000_000},
		{ChainID: 11155111, Owner: owner, Block: 22, TxHash: fmt.Sprintf("0x%064x", 22), LogIndex: -1, Kind: "tx_received", Counterparty: to, Symbol: "ETH", Decimals: 18, Amount: "10000000000000000", OK: true, CreatedMs: 1_700_000_100_000},
	}
	if _, err := e.h.store.SaveWatchPass(ctx, store.WatchPass{Activity: rows}); err != nil {
		t.Fatal(err)
	}
	saved, err := e.h.store.ListWatchActivity(ctx, owner, 10)
	if err != nil {
		t.Fatal(err)
	}
	var token int64
	for _, r := range saved {
		if r.Kind == "token_sent" {
			token = r.ID
		}
	}
	out, err := e.h.api.DownloadStatement(ctx, DownloadStatementRequest{WatchIDs: []int64{token}})
	if err != nil || !out.Saved || saver.calls != 1 {
		t.Fatalf("statement = %+v, %v, calls %d", out, err, saver.calls)
	}
	for _, want := range []string{"1 transactions", "Sent · Confirmed", "2.5 TKN to alice.eth (" + to + ")", "Network fee: 0.000021 ETH", "Transaction: " + hash} {
		if !strings.Contains(saver.text, want) {
			t.Fatalf("missing %q in\n%s", want, saver.text)
		}
	}
	if strings.Contains(saver.text, "0.01 ETH") {
		t.Fatal("a row that was not named entered the statement")
	}
	if _, err := e.h.api.DownloadStatement(ctx, DownloadStatementRequest{}); err == nil {
		t.Fatal("an empty statement was accepted")
	}
	if _, err := e.h.api.DownloadStatement(ctx, DownloadStatementRequest{WatchIDs: []int64{999999}}); err == nil || saver.calls != 1 {
		t.Fatal("unknown rows opened a statement")
	}
}
