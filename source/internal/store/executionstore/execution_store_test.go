package executionstore

import (
	"errors"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/permission"
	"accesslayer/internal/record"
)

func TestExecutionDispatchChecksConfirmationExpiryAndPersistentNonceLock(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	a, err := openTestStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	b, err := openTestStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	now := time.Now().UTC()
	first := executionDispatchFixture(t, a, "first", now)
	second := executionDispatchFixture(t, a, "second", now)
	for _, d := range []execution.Dispatch{first, second} {
		if err := a.SaveExecutionReview(ctx, d.Review); err != nil {
			t.Fatal(err)
		}
		if err := a.BeginExecution(ctx, d, now); !errors.Is(err, execution.ErrReviewChanged) {
			t.Fatalf("unconfirmed approval dispatch: %v", err)
		}
		if err := a.ConfirmExecutionReview(ctx, d.Review.ID, d.Review.RiskHash(), now.Add(attempt.StaleAfter)); !errors.Is(err, execution.ErrReviewExpired) {
			t.Fatalf("stale approval confirmation: %v", err)
		}
		if err := a.ConfirmExecutionReview(ctx, d.Review.ID, d.Review.RiskHash(), now); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, store := range []*Store{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = store.BeginExecution(ctx, []execution.Dispatch{first, second}[i], now)
		}()
	}
	wg.Wait()
	if !((errs[0] == nil && errors.Is(errs[1], execution.ErrDispatchBusy)) ||
		(errs[1] == nil && errors.Is(errs[0], execution.ErrDispatchBusy))) {
		t.Fatalf("concurrent dispatch outcomes: %v", errs)
	}
	ids, err := a.ActiveExecutionIDs(ctx)
	if err != nil || len(ids) != 1 {
		t.Fatalf("expected only one recoverable dispatch, got %v: %v", ids, err)
	}
}

func seedExecutionDraft(t *testing.T, s *Store, id string, evidence [32]byte) {
	t.Helper()
	ctx := t.Context()
	if _, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO conversations (id, name, next_handle_seq, explain_only, created_at_ms, updated_at_ms)
		VALUES ('thread', 'thread', 1, 0, 1, 1)
	`); err != nil {
		t.Fatal(err)
	}
	var seq int
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(turn_seq), 0) + 1 FROM turns WHERE conversation_id = 'thread'`).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	turnID := "turn-" + id
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO turns (id, conversation_id, user_message_id, assistant_message_id, turn_seq, state, config_hash, screened_user_text, tainted, created_at_ms, updated_at_ms)
		VALUES (?, 'thread', ?, ?, ?, 'proposed', 'cfg', 'pay', 0, 1, 1)
	`, turnID, seq*2-1, seq*2, seq); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO drafts (id, conversation_id, turn_id, ref, snapshot, evidence, discarded, created_at_ms)
		VALUES (?, 'thread', ?, ?, X'01', ?, 0, 1)
	`, id, turnID, seq, evidence[:]); err != nil {
		t.Fatal(err)
	}
}

func executionDispatchFixture(t *testing.T, s *Store, id string, now time.Time) execution.Dispatch {
	t.Helper()
	evidence := [32]byte{1}
	if s != nil {
		seedExecutionDraft(t, s, id, evidence)
	}
	r, err := record.New(record.Identity{ID: id, PlanID: "plan", ThreadID: "thread", TurnID: "turn"})
	if err != nil {
		t.Fatal(err)
	}
	p := chain.Payment{
		ChainID: core.Anvil, From: core.Address{0x12}, To: core.Address{0x34},
		Asset: "ETH", Amount: core.UnitsFromUint64(9), Decimals: 18,
	}
	payload, err := build.Transfer(p)
	if err != nil {
		t.Fatal(err)
	}
	r, err = r.Ready(p, payload.Hash())
	if err != nil {
		t.Fatal(err)
	}
	review := execution.Review{
		ID: id, Members: []execution.Member{{Record: r.Snapshot(), Evidence: evidence, IntentID: id}},
		Payload: payload, CreatedAt: now,
		Quote:  attempt.FeeQuote{GasLimit: 21000, MaxFee: core.UnitsFromUint64(5)},
		FeeCap: core.UnitsFromUint64(1_000_000),
	}
	decision := permission.Evaluate(permission.Input{
		Mode: permission.Manual, Payment: p, RecordID: id, Revision: 1,
		PayloadHash: payload.Hash(), RiskHash: review.RiskHash(), IntentMatched: true,
		SimulationPassed: true, RiskConfirmed: true, ContactUnchanged: true,
		Wallet: &permission.Wallet{Connected: true, Account: p.From, ChainID: p.ChainID}, Now: now,
	})
	a, err := attempt.New(id+"/"+id, r, decision, review.Quote, now)
	if err != nil {
		t.Fatal(err)
	}
	a, err = a.BeginWallet()
	if err != nil {
		t.Fatal(err)
	}
	r, err = r.MarkDispatchStarted()
	if err != nil {
		t.Fatal(err)
	}
	return execution.Dispatch{
		Review: review, Attempts: []attempt.Snapshot{a.Snapshot()}, Records: []record.Snapshot{r.Snapshot()}, Version: 1, StartedAt: now,
	}
}

func TestApplyExecutionReopenEndsWatch(t *testing.T) {
	ctx := t.Context()
	s, err := openTestStore(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	now := time.Now().UTC()
	d := executionDispatchFixture(t, s, "watched", now)
	if err := s.SaveExecutionReview(ctx, d.Review); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmExecutionReview(ctx, d.Review.ID, d.Review.RiskHash(), now); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginExecution(ctx, d, now); err != nil {
		t.Fatal(err)
	}
	if err := closeWithWatch(ctx, s, d.Review.ID, now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// The dispatch becomes active again: its payload landed.
	open := d
	open.Version++
	open.Attempts = append([]attempt.Snapshot(nil), d.Attempts...)
	open.Attempts[0].State, open.Attempts[0].TxHash = attempt.Unknown, [32]byte{0xaa}
	if err := s.ApplyExecution(ctx, d, open, nil); err != nil {
		t.Fatal(err)
	}
	if ids, err := s.ActiveExecutionIDs(ctx); err != nil || len(ids) != 1 {
		t.Fatalf("active after the reopen = %v, %v", ids, err)
	}
	// It later leaves the active list. The old watch must not list it again.
	closed := open
	closed.Version++
	closed.Attempts = append([]attempt.Snapshot(nil), open.Attempts...)
	closed.Attempts[0].State = attempt.Dropped
	if err := s.ApplyExecution(ctx, open, closed, nil); err != nil {
		t.Fatal(err)
	}
	if ids, err := s.WatchedExecutionIDs(ctx, now.UnixMilli()); err != nil || len(ids) != 0 {
		t.Fatalf("a reopened dispatch kept its old watch: %v, %v", ids, err)
	}
}

// CloseExecution only closes: a dispatch that still tracks cannot get a watch, and the
// close writes the snapshot and the watch together.
func TestCloseExecutionWatchesOnlyAClosedDispatch(t *testing.T) {
	ctx := t.Context()
	s, err := openTestStore(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	now := time.Now().UTC()
	d := executionDispatchFixture(t, s, "closing", now)
	if err := s.SaveExecutionReview(ctx, d.Review); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmExecutionReview(ctx, d.Review.ID, d.Review.RiskHash(), now); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginExecution(ctx, d, now); err != nil {
		t.Fatal(err)
	}
	until := now.Add(time.Hour).UnixMilli()
	tracking := d
	tracking.Version++
	tracking.Attempts = append([]attempt.Snapshot(nil), d.Attempts...)
	tracking.Attempts[0].State, tracking.Attempts[0].TxHash = attempt.Unknown, [32]byte{0xaa}
	if err := s.CloseExecution(ctx, d, tracking, until); !errors.Is(err, execution.ErrReviewChanged) {
		t.Fatalf("close of a dispatch that still tracks = %v, want ErrReviewChanged", err)
	}
	closed := d
	closed.Version++
	closed.Attempts = append([]attempt.Snapshot(nil), d.Attempts...)
	closed.Attempts[0].State = attempt.NotSent
	if err := s.CloseExecution(ctx, d, closed, -1); !errors.Is(err, execution.ErrReviewChanged) {
		t.Fatalf("close with a negative watch = %v, want ErrReviewChanged", err)
	}
	if err := s.CloseExecution(ctx, d, closed, until); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetExecution(ctx, d.Review.ID)
	if err != nil || got.Version != closed.Version || got.Attempts[0].State != attempt.NotSent {
		t.Fatalf("after the close = %+v, %v", got.Attempts, err)
	}
	if ids, err := s.ActiveExecutionIDs(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("active after the close = %v, %v", ids, err)
	}
	if ids, err := s.WatchedExecutionIDs(ctx, until-1); err != nil || len(ids) != 1 {
		t.Fatalf("watched after the close = %v, %v", ids, err)
	}
}

// TestSaveExecutionReviewSupersedesUnsentReview covers reviewing a swap again:
// the same proposal gets a new payload (fresh quote), the new review is saved,
// and the earlier, never-sent review can no longer dispatch.
func TestSaveExecutionReviewSupersedesUnsentReview(t *testing.T) {
	ctx := t.Context()
	s, err := openTestStore(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	now := time.Now().UTC()
	first := executionDispatchFixture(t, s, "swap", now)
	if err := s.SaveExecutionReview(ctx, first.Review); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmExecutionReview(ctx, first.Review.ID, first.Review.RiskHash(), now); err != nil {
		t.Fatal(err)
	}

	r, err := record.New(record.Identity{ID: "swap", PlanID: "plan", ThreadID: "thread", TurnID: "turn"})
	if err != nil {
		t.Fatal(err)
	}
	r, err = r.Ready(first.Review.Members[0].Record.Payment, [32]byte{7}) // a new quote: another payload hash
	if err != nil {
		t.Fatal(err)
	}
	again := first.Review
	again.ID = "swap-again"
	again.Members = []execution.Member{{Record: r.Snapshot(), Evidence: [32]byte{1}, IntentID: "swap"}}
	if err := s.SaveExecutionReview(ctx, again); err != nil {
		t.Fatalf("second review of the same unsent payment: %v", err)
	}
	if err := s.BeginExecution(ctx, first, now); !errors.Is(err, execution.ErrReviewChanged) {
		t.Fatalf("superseded review dispatched: %v", err)
	}

	// A different payment under the same record is still refused.
	other := again
	other.ID = "swap-other"
	p := r.Snapshot().Payment
	p.Amount = core.UnitsFromUint64(10)
	r2, err := record.New(record.Identity{ID: "swap", PlanID: "plan", ThreadID: "thread", TurnID: "turn"})
	if err != nil {
		t.Fatal(err)
	}
	if r2, err = r2.Ready(p, [32]byte{8}); err != nil {
		t.Fatal(err)
	}
	other.Members = []execution.Member{{Record: r2.Snapshot(), Evidence: [32]byte{1}, IntentID: "swap"}}
	if err := s.SaveExecutionReview(ctx, other); !errors.Is(err, execution.ErrReviewChanged) {
		t.Fatalf("changed payment under the same record: %v", err)
	}
}

func TestBeginExecutionFailsClosedOnBlankIntentID(t *testing.T) {
	ctx := t.Context()
	s, err := openTestStore(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	now := time.Now().UTC()
	d := executionDispatchFixture(t, nil, "blank-intent", now)
	d.Review.Members[0].IntentID = ""
	if err := s.SaveExecutionReview(ctx, d.Review); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmExecutionReview(ctx, d.Review.ID, d.Review.RiskHash(), now); !errors.Is(err, execution.ErrReviewChanged) {
		t.Fatalf("ConfirmExecutionReview with blank IntentID = %v, want ErrReviewChanged", err)
	}
	// Even if a confirmation row exists in SQLite, BeginExecution must still fail closed on blank IntentID.
	risk := d.Review.RiskHash()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO confirmations(review_id, risk_hash, confirmed_at_ms) VALUES (?, ?, ?)`,
		d.Review.ID, risk[:], now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginExecution(ctx, d, now); !errors.Is(err, execution.ErrReviewChanged) {
		t.Fatalf("BeginExecution with blank IntentID = %v, want ErrReviewChanged", err)
	}
}
