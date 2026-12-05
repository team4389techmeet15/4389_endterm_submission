package store

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
)

// The budget counts up to the limit and then refuses, across a reopen of the database, and
// concurrent calls never take more probes than the limit.
func TestChargeProbeStopsAtTheLimit(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"c1", "c2"} {
		if err := s.CreateConversation(ctx, Conversation{ID: id, Name: id, CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 3 {
		if ok, err := s.ChargeProbe(ctx, "c1", 5); err != nil || !ok {
			t.Fatalf("probe %d = %v, %v", i+1, ok, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(ctx, dataDir); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 3; i < 5; i++ {
		if ok, err := s.ChargeProbe(ctx, "c1", 5); err != nil || !ok {
			t.Fatalf("probe %d after reopen = %v, %v", i+1, ok, err)
		}
	}
	if ok, err := s.ChargeProbe(ctx, "c1", 5); err != nil || ok {
		t.Fatalf("probe 6 = %v, %v, want refused", ok, err)
	}
	var probes int
	if err := s.db.QueryRowContext(ctx, `SELECT probes FROM probe_budget WHERE conversation_id = 'c1'`).Scan(&probes); err != nil || probes != 5 {
		t.Fatalf("stored probes = %d, %v, want 5", probes, err)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	taken := 0
	for range 20 {
		wg.Go(func() {
			ok, err := s.ChargeProbe(ctx, "c2", 5)
			if err != nil {
				t.Error(err)
			}
			if ok {
				mu.Lock()
				taken++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if taken != 5 {
		t.Fatalf("concurrent calls took %d probes, want 5", taken)
	}

	if err := s.DeleteConversation(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM probe_budget WHERE conversation_id = 'c1'`).Scan(&probes); err != nil || probes != 0 {
		t.Fatalf("rows after delete = %d, %v", probes, err)
	}
}

// A named test counts once and a repeat is free, even at the limit. A test refused at the
// limit stays unpaid, so a repeat of it is refused too. Only a digest of a test is stored.
func TestChargeProbeOnceCountsEachTestOnce(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateConversation(ctx, Conversation{ID: "c1", Name: "c1", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		test   string
		ok     bool
		probes int
	}{
		{"a", true, 1}, {"a", true, 1}, {"b", true, 2}, {"", true, 3}, {"", true, 4},
		{"c", true, 5}, {"d", false, 5}, {"d", false, 5}, {"a", true, 5},
	} {
		ok, err := s.ChargeProbeOnce(ctx, "c1", tc.test, 5)
		var probes int
		if qerr := s.db.QueryRowContext(ctx, `SELECT probes FROM probe_budget WHERE conversation_id = 'c1'`).Scan(&probes); err != nil || qerr != nil || ok != tc.ok || probes != tc.probes {
			t.Fatalf("charge %d (%q) = %v, %v, %d probes (%v); want %v and %d", i+1, tc.test, ok, err, probes, qerr, tc.ok, tc.probes)
		}
	}
	var stored, plain int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE test IN ('a', 'b', 'c', 'd')) FROM probe_tests`).Scan(&stored, &plain); err != nil || stored != 3 || plain != 0 {
		t.Fatalf("probe_tests = %d rows, %d plain, %v; want 3 digests", stored, plain, err)
	}
	if err := s.DeleteConversation(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM probe_tests WHERE conversation_id = 'c1'`).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("probe_tests after delete = %d, %v", stored, err)
	}
}
