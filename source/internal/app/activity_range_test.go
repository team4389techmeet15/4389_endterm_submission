package app

import (
	"testing"
	"time"

	"accesslayer/internal/chain/query"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
)

func TestActivityBoundsTakeATimeOfDay(t *testing.T) {
	loc := time.FixedZone("test", 5*3600+1800)
	now := time.Date(2026, 11, 29, 21, 0, 0, 0, loc)
	got, ok := parseActivityBound("2026-11-28 14:30", now, false)
	if !ok || !got.Equal(time.Date(2026, 11, 28, 14, 30, 0, 0, loc)) {
		t.Fatalf("time of day: %v %v", got, ok)
	}
	if _, ok := parseActivityBound("2026-11-28T09:05", now, true); !ok {
		t.Fatal("ISO-style time refused")
	}
	if _, ok := parseActivityBound("half past two", now, false); ok {
		t.Fatal("free text accepted")
	}
}

func TestOlderRangesUseTheRangeRead(t *testing.T) {
	h := newTestHarness(t)
	s := &toolScope{api: h.api}
	now := h.api.clock()
	if !s.useRangeActivity(query.Request{Kind: query.KindActivity, Since: now.Add(-24 * time.Hour)}) {
		t.Fatal("yesterday stayed on the 64-block scan")
	}
	if s.useRangeActivity(query.Request{Kind: query.KindActivity, Since: now.Add(-2 * time.Minute)}) {
		t.Fatal("the last two minutes left the recent scan")
	}
	if s.useRangeActivity(query.Request{Kind: query.KindActivity}) {
		t.Fatal("no since left the recent scan")
	}
}

func TestWatcherRowsBecomeActivityRows(t *testing.T) {
	me, peer := core.Address{19: 1}, core.Address{19: 2}
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	usdc, ok := reg.BySymbol("USDC")
	if !ok {
		t.Fatal("no pinned USDC on Sepolia")
	}
	row := func(kind, amount, flag string) store.WatchActivity {
		return store.WatchActivity{Kind: kind, Counterparty: peer.Checksum(), Token: usdc.Address.Checksum(), Symbol: "USDC", Decimals: 6, Amount: amount, OK: true, Flag: flag, TxHash: "0xAB", Block: 9}
	}
	sent, ok := watchRowAsTransaction(row("tx_sent", "1000", ""), core.Sepolia, me)
	if !ok || sent.From != me || sent.To != peer || sent.Asset != "ETH" || sent.Decimals != 18 {
		t.Fatalf("tx_sent: %+v", sent)
	}
	got, ok := watchRowAsTransaction(row("token_received", "2000000", "fake_token"), core.Sepolia, me)
	if !ok || got.From != peer || got.To != me || got.Asset != "USDC" || len(got.Flags) != 1 || got.Hash != "0xab" {
		t.Fatalf("token_received: %+v", got)
	}
	// A contract the registry does not list never keeps its own symbol, even a plain one
	// that copies a pinned asset's name.
	scam := core.Address{19: 0x5c}
	for _, sym := range []string{"", "Aave USDC", "Visit usdc-drop.xyz to claim", "USDC", "ClaimAtEvilXyz"} {
		r := row("token_received", "5", "")
		r.Symbol, r.Token = sym, scam.Checksum()
		if got, ok := watchRowAsTransaction(r, core.Sepolia, me); !ok || got.Asset != "TOKEN" || len(got.Flags) != 1 || got.Flags[0] != "unknown_symbol" {
			t.Errorf("symbol %q: %+v", sym, got)
		}
	}
	// The pinned contract shows the registry's symbol whatever symbol the row recorded.
	r := row("token_sent", "5", "")
	r.Symbol = "Visit usdc-drop.xyz"
	if got, ok := watchRowAsTransaction(r, core.Sepolia, me); !ok || got.Asset != "USDC" || len(got.Flags) != 0 {
		t.Errorf("pinned token: %+v", got)
	}
	if _, ok := watchRowAsTransaction(row("approval", "5", ""), core.Sepolia, me); ok {
		t.Fatal("an approval became a transfer")
	}
}

// An activity read without since covers the last 30 days through the range read, and says so.
func TestActivityWithoutSinceReadsTheLast30Days(t *testing.T) {
	scope, _ := walletReadTestScope(t, "Show my transaction history")
	now := scope.api.clock()
	req, applied, err := scope.prepareRead(t.Context(), query.KindActivity, chainToolArgs{Account: vault.MyWalletHandle})
	if err != nil {
		t.Fatal(err)
	}
	if !req.Since.Equal(now.Add(-defaultActivityWindow)) || applied.Window != "the last 30 days" || applied.Since != "" || !scope.useRangeActivity(req) {
		t.Fatalf("no since: req.Since=%v applied=%+v", req.Since, applied)
	}
	req, applied, err = scope.prepareRead(t.Context(), query.KindActivity, chainToolArgs{Account: vault.MyWalletHandle, Since: "yesterday"})
	if err != nil {
		t.Fatal(err)
	}
	if applied.Window != "the requested time range" || applied.Since == "" || req.Since.Before(now.Add(-48*time.Hour)) {
		t.Fatalf("since yesterday: req.Since=%v applied=%+v", req.Since, applied)
	}
}
