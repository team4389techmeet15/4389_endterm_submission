package executionstore

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/store"
)

// beginDispatchAtNonce saves, confirms and begins one payment from core.Address{0x12} on
// chain 31337 at nonce.
func beginDispatchAtNonce(t *testing.T, st *Store, id string, nonce uint64, now time.Time) execution.Dispatch {
	t.Helper()
	ctx := context.Background()
	d := executionDispatchFixture(t, st, id, now)
	d.Review.Nonce = nonce
	if err := st.SaveExecutionReview(ctx, d.Review); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfirmExecutionReview(ctx, d.Review.ID, d.Review.RiskHash(), now); err != nil {
		t.Fatal(err)
	}
	if err := st.BeginExecution(ctx, d, now); err != nil {
		t.Fatalf("BeginExecution(%s at nonce %d): %v", id, nonce, err)
	}
	return d
}

// closeWithWatch takes a dispatch out of the active nonce index and watches its nonce
// until untilMs, as a not-sent close does, without the snapshot change.
func closeWithWatch(ctx context.Context, st *Store, reviewID string, untilMs int64) error {
	if untilMs < 0 {
		return execution.ErrReviewChanged
	}
	return requireExecutionRow(st.db.ExecContext(ctx, `UPDATE dispatches SET active = 0, watch_until_ms = ? WHERE review_id = ?`, untilMs, reviewID))
}

func callActionFixture(id string, nonce uint64, nowMs int64) CallAction {
	return CallAction{
		ID: id, ChainID: core.Anvil, Sender: core.Address{0x12}, Nonce: nonce,
		Kind: CallRevokeAllowance, State: "wallet", Active: true,
		Snapshot: []byte(`{"review":1}`), CreatedAtMs: nowMs, UpdatedAtMs: nowMs,
	}
}

func TestCallActionNonceSharedWithPayments(t *testing.T) {
	ctx := context.Background()
	st := openConfigStore(t)
	now := time.Now().UTC()
	beginDispatchAtNonce(t, st, "pay7", 7, now)

	if err := st.BeginCallAction(ctx, callActionFixture("call7", 7, now.UnixMilli())); !errors.Is(err, execution.ErrDispatchBusy) {
		t.Fatalf("BeginCallAction at the payment's nonce = %v, want ErrDispatchBusy", err)
	}
	other := callActionFixture("call7-other-chain", 7, now.UnixMilli())
	other.ChainID = core.Sepolia
	if err := st.BeginCallAction(ctx, other); err != nil {
		t.Fatalf("same nonce on another chain: %v", err)
	}
	if err := closeWithWatch(ctx, st, "pay7", now.UnixMilli()+60_000); err != nil {
		t.Fatal(err)
	}
	if err := st.BeginCallAction(ctx, callActionFixture("call7", 7, now.UnixMilli())); err != nil {
		t.Fatalf("BeginCallAction after the payment closed: %v", err)
	}
	if err := st.BeginCallAction(ctx, callActionFixture("call7-again", 7, now.UnixMilli())); !errors.Is(err, execution.ErrDispatchBusy) {
		t.Fatalf("second call action at one nonce = %v, want ErrDispatchBusy", err)
	}
	// A payment cannot take a nonce that an active call action holds.
	d := executionDispatchFixture(t, st, "pay7-next", now)
	d.Review.Nonce = 7
	if err := st.SaveExecutionReview(ctx, d.Review); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfirmExecutionReview(ctx, d.Review.ID, d.Review.RiskHash(), now); err != nil {
		t.Fatal(err)
	}
	if err := st.BeginExecution(ctx, d, now); !errors.Is(err, execution.ErrDispatchBusy) {
		t.Fatalf("BeginExecution at a call action's nonce = %v, want ErrDispatchBusy", err)
	}
}

func TestWatchedDispatchStaysTracked(t *testing.T) {
	ctx := context.Background()
	st := openConfigStore(t)
	now := time.Now().UTC()
	beginDispatchAtNonce(t, st, "pay1", 1, now)
	beginDispatchAtNonce(t, st, "pay2", 2, now)
	until := now.UnixMilli() + 1000
	if err := closeWithWatch(ctx, st, "pay1", until); err != nil {
		t.Fatal(err)
	}
	active, err := st.ActiveExecutionIDs(ctx)
	if err != nil || !slices.Equal(active, []string{"pay2"}) {
		t.Fatalf("active = %v %v, want only pay2", active, err)
	}
	watched, err := st.WatchedExecutionIDs(ctx, until-1)
	if err != nil || !slices.Equal(watched, []string{"pay1"}) {
		t.Fatalf("watched before the end = %v %v, want pay1", watched, err)
	}
	watched, err = st.WatchedExecutionIDs(ctx, until)
	if err != nil || len(watched) != 0 {
		t.Fatalf("watched at the end = %v %v, want none", watched, err)
	}
	// Ending the watch early is a close with zero.
	if err := closeWithWatch(ctx, st, "pay1", 0); err != nil {
		t.Fatal(err)
	}
	if watched, err := st.WatchedExecutionIDs(ctx, 0); err != nil || len(watched) != 0 {
		t.Fatalf("watched after the watch ended = %v %v", watched, err)
	}
	if err := closeWithWatch(ctx, st, "missing", until); !errors.Is(err, execution.ErrReviewChanged) {
		t.Fatalf("close of a missing dispatch = %v, want ErrReviewChanged", err)
	}
	if err := closeWithWatch(ctx, st, "pay2", -1); !errors.Is(err, execution.ErrReviewChanged) {
		t.Fatalf("close with a negative watch = %v, want ErrReviewChanged", err)
	}
}

func TestCallActionLifecycle(t *testing.T) {
	ctx := context.Background()
	st := openConfigStore(t)
	nowMs := time.Now().UnixMilli()
	a := callActionFixture("call1", 3, nowMs)
	if err := st.BeginCallAction(ctx, a); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetCallAction(ctx, "call1")
	if err != nil || !callActionsEqual(got, a) {
		t.Fatalf("stored = %+v %v, want %+v", got, err, a)
	}

	bound := a
	bound.OperationID, bound.State, bound.UpdatedAtMs = "op1", "submitted", nowMs+1
	bound.TxHash = [32]byte{9}
	if err := st.ApplyCallAction(ctx, a, bound); err != nil {
		t.Fatal(err)
	}
	if id, err := st.CallActionForOperation(ctx, "op1"); err != nil || id != "call1" {
		t.Fatalf("operation lookup = %q %v", id, err)
	}
	if _, err := st.CallActionForOperation(ctx, "op2"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown operation = %v, want ErrNotFound", err)
	}
	// A stale before loses.
	stale := a
	stale.State, stale.UpdatedAtMs = "rejected", nowMs+2
	if err := st.ApplyCallAction(ctx, a, stale); !errors.Is(err, execution.ErrReviewChanged) {
		t.Fatalf("apply from a stale row = %v, want ErrReviewChanged", err)
	}
	for name, change := range map[string]func(*CallAction){
		"nonce":        func(c *CallAction) { c.Nonce++ },
		"sender":       func(c *CallAction) { c.Sender = core.Address{0x13} },
		"kind":         func(c *CallAction) { c.Kind = CallDefi },
		"created":      func(c *CallAction) { c.CreatedAtMs-- },
		"operation":    func(c *CallAction) { c.OperationID = "op9" },
		"time back":    func(c *CallAction) { c.UpdatedAtMs = nowMs },
		"empty state":  func(c *CallAction) { c.State = "" },
		"no snapshot":  func(c *CallAction) { c.Snapshot = nil },
		"neg watch":    func(c *CallAction) { c.WatchUntilMs = -1 },
		"step":         func(c *CallAction) { c.StepIndex = 1 },
		"sequence":     func(c *CallAction) { c.SequenceID = "seq" },
		"grant":        func(c *CallAction) { c.GrantID = "g" },
		"chain":        func(c *CallAction) { c.ChainID = core.Sepolia },
		"other row id": func(c *CallAction) { c.ID = "call2" },
	} {
		next := bound
		next.UpdatedAtMs = nowMs + 3
		change(&next)
		if err := st.ApplyCallAction(ctx, bound, next); err == nil {
			t.Errorf("apply that changes %s was accepted", name)
		}
	}

	// A rejection closes the row and watches its nonce.
	closed := bound
	closed.State, closed.Active, closed.WatchUntilMs, closed.UpdatedAtMs = "not_sent", false, nowMs+1000, nowMs+3
	if err := st.ApplyCallAction(ctx, bound, closed); err != nil {
		t.Fatal(err)
	}
	if ids, err := st.ActiveCallActionIDs(ctx, nowMs+999); err != nil || !slices.Equal(ids, []string{"call1"}) {
		t.Fatalf("tracked call actions inside the watch = %v %v", ids, err)
	}
	if ids, err := st.ActiveCallActionIDs(ctx, nowMs+1000); err != nil || len(ids) != 0 {
		t.Fatalf("tracked call actions after the watch = %v %v", ids, err)
	}
	// The closed nonce is free for the next action and for payments.
	if err := st.BeginCallAction(ctx, callActionFixture("call2", 3, nowMs+4)); err != nil {
		t.Fatalf("next call action at a watched nonce: %v", err)
	}
	if ids, err := st.ActiveCallActionIDs(ctx, nowMs+1000); err != nil || !slices.Equal(ids, []string{"call2"}) {
		t.Fatalf("tracked call actions = %v %v", ids, err)
	}
	list, err := st.ListCallActions(ctx)
	if err != nil || len(list) != 2 || list[0].ID != "call2" || list[1].ID != "call1" {
		t.Fatalf("list = %+v %v, want call2 then call1", list, err)
	}
}

func TestBeginCallActionValidates(t *testing.T) {
	ctx := context.Background()
	st := openConfigStore(t)
	nowMs := time.Now().UnixMilli()
	for name, change := range map[string]func(*CallAction){
		"no id":            func(c *CallAction) { c.ID = "" },
		"mainnet":          func(c *CallAction) { c.ChainID = 1 },
		"zero sender":      func(c *CallAction) { c.Sender = core.Address{} },
		"unknown kind":     func(c *CallAction) { c.Kind = "raw_sign" },
		"inactive":         func(c *CallAction) { c.Active = false },
		"watch":            func(c *CallAction) { c.WatchUntilMs = 5 },
		"no state":         func(c *CallAction) { c.State = "" },
		"no snapshot":      func(c *CallAction) { c.Snapshot = nil },
		"disable no grant": func(c *CallAction) { c.Kind = CallDisableGrant },
		"grant on revoke":  func(c *CallAction) { c.GrantID = "g1" },
		"step no sequence": func(c *CallAction) { c.Kind = CallSequenceStep },
		"sequence on call": func(c *CallAction) { c.SequenceID = "s1" },
		"negative step":    func(c *CallAction) { c.Kind, c.SequenceID, c.StepIndex = CallSequenceStep, "s1", -1 },
		"updated first":    func(c *CallAction) { c.UpdatedAtMs = c.CreatedAtMs - 1 },
	} {
		a := callActionFixture("bad", 1, nowMs)
		change(&a)
		if err := st.BeginCallAction(ctx, a); !errors.Is(err, ErrInvalidCallAction) {
			t.Errorf("%s: BeginCallAction = %v, want ErrInvalidCallAction", name, err)
		}
	}
	step := callActionFixture("step0", 1, nowMs)
	step.Kind, step.SequenceID, step.StepIndex = CallSequenceStep, "s1", 0
	if err := st.BeginCallAction(ctx, step); err != nil {
		t.Fatalf("sequence step 0: %v", err)
	}
	got, err := st.GetCallAction(ctx, "step0")
	if err != nil || !callActionsEqual(got, step) {
		t.Fatalf("stored step = %+v %v", got, err)
	}
}

func callActionsEqual(a, b CallAction) bool {
	return reflect.DeepEqual(a, b)
}

func TestGetCallActionNotFoundMatchesBothErrors(t *testing.T) {
	_, err := openConfigStore(t).GetCallAction(t.Context(), "no-such-call")
	if !errors.Is(err, store.ErrNotFound) || !errors.Is(err, execution.ErrNoCallAction) {
		t.Fatalf("missing call action: %v", err)
	}
}

// DiscardCallAction removes only a dispatching call action that no wallet operation was
// bound to: once bound, a page may have it, and the row stays for its nonce watch.
func TestDiscardCallActionOnlyWithoutAnOperation(t *testing.T) {
	ctx := context.Background()
	st := openConfigStore(t)
	nowMs := time.Now().UnixMilli()
	fresh := callActionFixture("fresh", 3, nowMs)
	fresh.State = "dispatching"
	if err := st.BeginCallAction(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	bound := callActionFixture("bound", 4, nowMs)
	bound.State = "dispatching"
	if err := st.BeginCallAction(ctx, bound); err != nil {
		t.Fatal(err)
	}
	withOp := bound
	withOp.OperationID = "op-1"
	if err := st.ApplyCallAction(ctx, bound, withOp); err != nil {
		t.Fatal(err)
	}
	if err := st.DiscardCallAction(ctx, "bound"); !errors.Is(err, execution.ErrReviewChanged) {
		t.Fatalf("discard of a bound call action = %v, want ErrReviewChanged", err)
	}
	if err := st.DiscardCallAction(ctx, "fresh"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetCallAction(ctx, "fresh"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("after the discard: %v", err)
	}
	// The discarded row frees its nonce.
	if err := st.BeginCallAction(ctx, callActionFixture("again", 3, nowMs)); err != nil {
		t.Fatalf("a call action at the freed nonce: %v", err)
	}
}

// Two writes from one stored row in the same millisecond: the second compares its before
// with the stored row, not only the update time, so it cannot drop the first write.
func TestApplyCallActionComparesTheWholeRow(t *testing.T) {
	ctx := context.Background()
	st := openConfigStore(t)
	nowMs := time.Now().UnixMilli()
	a := callActionFixture("call-race", 3, nowMs)
	if err := st.BeginCallAction(ctx, a); err != nil {
		t.Fatal(err)
	}
	bound := a
	bound.OperationID = "op-race"
	if err := st.ApplyCallAction(ctx, a, bound); err != nil {
		t.Fatal(err)
	}
	rejected := a
	rejected.State, rejected.Active, rejected.WatchUntilMs = "not_sent", false, nowMs+1000
	if err := st.ApplyCallAction(ctx, a, rejected); !errors.Is(err, execution.ErrReviewChanged) {
		t.Fatalf("a second write from the same before in the same millisecond = %v, want ErrReviewChanged", err)
	}
	if got, err := st.GetCallAction(ctx, "call-race"); err != nil || got.OperationID != "op-race" || got.State != a.State {
		t.Fatalf("stored = %+v, %v", got, err)
	}
}
