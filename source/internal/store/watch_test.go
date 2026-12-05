package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func openWatchStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func watchAlert(key, owner, hold string) WatchAlert {
	return WatchAlert{DedupeKey: key, ChainID: 11155111, Owner: owner, RuleID: "integrity", Kind: "contract_changed", Severity: "critical",
		Subject: "0xabc", Block: 10, Message: "A pinned contract changed.", HoldVenue: hold, Detail: `{"impl":"0x01"}`, CreatedMs: 1}
}

func TestWatchPassWritesAlertsCursorsAndStateTogether(t *testing.T) {
	ctx := context.Background()
	s := openWatchStore(t)
	pass := WatchPass{
		Alerts:    []WatchAlert{watchAlert("k1", "0xowner", "uniswap")},
		Cursors:   []WatchCursor{{ChainID: 11155111, RuleID: "approvals", Owner: "0xowner", NextBlock: 101, LastHash: "0xh100", UpdatedMs: 2}},
		Baselines: []WatchBaseline{{ChainID: 11155111, Address: "0xABC", CodeHash: "0xcode", RecordedBlock: 9}},
		State:     []WatchState{{Owner: "0xowner", Key: "gmx/ETH/long", Value: "warning", UpdatedMs: 2}},
	}
	inserted, err := s.SaveWatchPass(ctx, pass)
	if err != nil || len(inserted) != 1 || inserted[0].ID == 0 {
		t.Fatalf("inserted = %+v, %v", inserted, err)
	}
	// The same pass again inserts no alert: the dedupe key holds.
	if again, err := s.SaveWatchPass(ctx, pass); err != nil || len(again) != 0 {
		t.Fatalf("re-run inserted %+v, %v", again, err)
	}
	if c, ok, err := s.GetWatchCursor(ctx, 11155111, "approvals", "0xowner"); err != nil || !ok || c.NextBlock != 101 || c.LastHash != "0xh100" {
		t.Fatalf("cursor = %+v %t %v", c, ok, err)
	}
	if b, ok, err := s.GetWatchBaseline(ctx, 11155111, "0xabc"); err != nil || !ok || b.CodeHash != "0xcode" {
		t.Fatalf("baseline = %+v %t %v", b, ok, err)
	}
	if st, err := s.ListWatchState(ctx, "0xowner", "gmx/"); err != nil || st["gmx/ETH/long"] != "warning" {
		t.Fatalf("state = %v %v", st, err)
	}
	if _, err := s.SaveWatchPass(ctx, WatchPass{DeleteState: []WatchState{{Owner: "0xowner", Key: "gmx/ETH/long"}}}); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.ListWatchState(ctx, "0xowner", "gmx/"); len(st) != 0 {
		t.Fatalf("state after delete = %v", st)
	}
}

// A pass with one invalid alert writes nothing, not even its cursors.
func TestWatchPassIsAllOrNothing(t *testing.T) {
	ctx := context.Background()
	s := openWatchStore(t)
	bad := watchAlert("k2", "0xowner", "")
	bad.Severity = "panic"
	if _, err := s.SaveWatchPass(ctx, WatchPass{
		Alerts:  []WatchAlert{watchAlert("k1", "0xowner", ""), bad},
		Cursors: []WatchCursor{{ChainID: 1, RuleID: "r", Owner: "0xowner", NextBlock: 5}},
	}); err == nil {
		t.Fatal("an invalid severity was accepted")
	}
	if alerts, _ := s.ListWatchAlerts(ctx, "0xowner", false, 10); len(alerts) != 0 {
		t.Fatalf("alerts = %+v", alerts)
	}
	if _, ok, _ := s.GetWatchCursor(ctx, 1, "r", "0xowner"); ok {
		t.Fatal("a cursor was saved without its alerts")
	}
}

func TestWatchHoldLiftsOnAckAndRecordsTheBaseline(t *testing.T) {
	ctx := context.Background()
	s := openWatchStore(t)
	inserted, err := s.SaveWatchPass(ctx, WatchPass{Alerts: []WatchAlert{
		watchAlert("k1", "0xowner", "uniswap"),
		watchAlert("k2", "0xother", "aave"),
		{DedupeKey: "k3", ChainID: 1, Owner: "0xowner", RuleID: "lp", Kind: "lp_out_of_range", Severity: "info", Subject: "1", Message: "Out of range.", CreatedMs: 3},
	}})
	if err != nil || len(inserted) != 3 {
		t.Fatalf("inserted %d, %v", len(inserted), err)
	}
	held, err := s.HeldVenues(ctx, "0xowner")
	if err != nil || len(held) != 1 || held["uniswap"].DedupeKey != "k1" {
		t.Fatalf("held = %+v %v", held, err)
	}
	open, _ := s.ListWatchAlerts(ctx, "0xowner", true, 10)
	if len(open) != 2 || open[0].DedupeKey != "k3" {
		t.Fatalf("open alerts = %+v", open)
	}

	base := &WatchBaseline{ChainID: 11155111, Address: "0xabc", CodeHash: "0xnew", Impl: "0x01", RecordedBlock: 11}
	if err := s.AckWatchAlert(ctx, "0xowner", inserted[0].ID, 5, base); err != nil {
		t.Fatal(err)
	}
	if held, _ := s.HeldVenues(ctx, "0xowner"); len(held) != 0 {
		t.Fatalf("still held after ack: %+v", held)
	}
	if b, ok, _ := s.GetWatchBaseline(ctx, 11155111, "0xabc"); !ok || b.CodeHash != "0xnew" || b.Impl != "0x01" {
		t.Fatalf("baseline after ack = %+v", b)
	}
	if a, err := s.GetWatchAlert(ctx, "0xowner", inserted[0].ID); err != nil || a.AckedMs != 5 {
		t.Fatalf("acked alert = %+v %v", a, err)
	}
	// Acknowledging twice, or another owner's alert, finds nothing.
	if err := s.AckWatchAlert(ctx, "0xowner", inserted[0].ID, 6, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second ack: %v", err)
	}
	if err := s.AckWatchAlert(ctx, "0xowner", inserted[1].ID, 6, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ack of another owner's alert: %v", err)
	}
	if held, _ := s.HeldVenues(ctx, "0xother"); held["aave"].DedupeKey != "k2" {
		t.Fatalf("the other owner's hold = %+v", held)
	}
}
