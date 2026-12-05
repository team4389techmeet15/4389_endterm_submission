package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func storedEvent(conv, id string, kind EventKind, subject string, state FollowUpState) Event {
	return Event{ID: id, ConversationID: conv, Kind: kind, SubjectID: subject, ModelText: "[EVENT]" + id + "[/EVENT]",
		DisplayText: id, FollowUpState: state, CreatedAtMs: 40}
}

func insertEvent(t *testing.T, s *Store, e Event) bool {
	t.Helper()
	inserted, err := s.InsertEvent(context.Background(), e)
	if err != nil {
		t.Fatal(err)
	}
	return inserted
}

func eventState(t *testing.T, s *Store, conv, id string) (FollowUpState, string) {
	t.Helper()
	e, err := s.GetEvent(context.Background(), conv, id)
	if err != nil {
		t.Fatal(err)
	}
	return e.FollowUpState, e.FollowUpTurnID
}

// followUpStart is the start of follow-up turn id; eventID names an event the user asked for.
func followUpStart(conv, id, eventID string) TurnStart {
	return TurnStart{
		ConversationID: conv,
		User:           Message{Role: RoleUser, TurnID: id, Status: StatusComplete, CreatedAtMs: 50, UpdatedAtMs: 50},
		Assistant:      Message{Role: RoleAssistant, TurnID: id, Status: StatusStreaming, CreatedAtMs: 50, UpdatedAtMs: 50},
		Turn:           &NewTurn{ConfigHash: "cfg"},
		FollowUp:       &FollowUpClaim{EventID: eventID},
	}
}

// An event is recorded once per conversation, kind and subject; its anchor is the highest
// turn_seq when it was written; and its text never changes.
func TestEventIsRecordedOnceAndNeverChanges(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c", "d")
	if !insertEvent(t, s, storedEvent("c", "e0", EventDraftCreated, "draft_1", "")) {
		t.Fatal("first event not written")
	}
	draftTurn(t, s, "c", "t1")
	if insertEvent(t, s, storedEvent("c", "e0b", EventDraftCreated, "draft_1", "")) {
		t.Fatal("a repeated fact wrote a second row")
	}
	for _, e := range []Event{
		storedEvent("c", "e1", EventSubmitted, "rev/0xaa", ""),
		storedEvent("c", "e2", EventSubmitted, "rev/0xbb", ""),
		storedEvent("d", "e3", EventSubmitted, "rev/0xaa", ""),
	} {
		if !insertEvent(t, s, e) {
			t.Fatalf("event %s not written", e.ID)
		}
	}
	if _, err := s.InsertEvent(ctx, storedEvent("gone", "e4", EventDraftCreated, "x", "")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("event of a missing conversation: %v", err)
	}
	events, err := s.ListEvents(ctx, "c")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range events {
		got = append(got, e.ID)
	}
	seq, err := s.LatestTurnSeq(ctx, "c")
	if err != nil || seq == 0 {
		t.Fatalf("latest turn seq = %d, %v", seq, err)
	}
	if !reflect.DeepEqual(got, []string{"e0", "e1", "e2"}) || events[0].AfterTurnSeq != 0 || events[1].AfterTurnSeq != seq ||
		events[0].FollowUpState != FollowUpNone || events[0].PayloadJSON != "{}" {
		t.Fatalf("events = %+v", events)
	}
	for _, stmt := range []string{
		`UPDATE conversation_events SET model_text = 'x' WHERE id = 'e1'`,
		`UPDATE conversation_events SET display_text = 'x' WHERE id = 'e1'`,
		`UPDATE conversation_events SET after_turn_seq = 99 WHERE id = 'e1'`,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err == nil || !strings.Contains(err.Error(), "immutable") {
			t.Errorf("%s: %v", stmt, err)
		}
	}
}

// A user turn skips every pending follow-up, since its request carries their events. A
// follow-up turn claims the pending ones under its turn ID; with nothing pending it does not
// start. An event gets one follow-up turn, ever.
func TestTurnStartSkipsOrClaimsFollowUps(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c")
	draftTurn(t, s, "c", "t1")
	finishDraftTurn(t, s, "t1", TurnAnswered, false)
	insertEvent(t, s, storedEvent("c", "ok1", EventConfirmed, "r1/0xaa", FollowUpPending))
	draftTurn(t, s, "c", "t2")
	if state, turn := eventState(t, s, "c", "ok1"); state != FollowUpSkipped || turn != "" {
		t.Fatalf("after a user turn: %s %q", state, turn)
	}
	finishDraftTurn(t, s, "t2", TurnAnswered, false)

	insertEvent(t, s, storedEvent("c", "ok2", EventConfirmed, "r2/0xbb", FollowUpPending))
	insertEvent(t, s, storedEvent("c", "bad", EventReverted, "r3/0xcc", FollowUpPending))
	insertEvent(t, s, storedEvent("c", "sub", EventSubmitted, "r3/0xcc", FollowUpNone))
	started, err := s.StartTurnEvents(ctx, followUpStart("c", "f1", ""))
	if err != nil {
		t.Fatal(err)
	}
	var carried, claimed []string
	for _, e := range started.Events {
		carried = append(carried, e.ID)
	}
	for _, e := range started.FollowUps {
		claimed = append(claimed, e.ID)
	}
	if !reflect.DeepEqual(carried, []string{"ok2", "bad", "sub"}) || !reflect.DeepEqual(claimed, []string{"ok2", "bad"}) {
		t.Fatalf("carried %v, claimed %v", carried, claimed)
	}
	if state, turn := eventState(t, s, "c", "bad"); state != FollowUpRunning || turn != "f1" {
		t.Fatalf("claimed follow-up: %s %q", state, turn)
	}
	if _, err := s.StartTurnEvents(ctx, followUpStart("c", "f2", "")); !errors.Is(err, ErrNoFollowUp) || turnCount(t, s, "c") != 3 {
		t.Fatalf("a follow-up turn with nothing pending: %v, %d turns", err, turnCount(t, s, "c"))
	}
	if err := s.FinishFollowUps(ctx, "f1"); err != nil {
		t.Fatal(err)
	}
	finishDraftTurn(t, s, "f1", TurnAnswered, false)
	if state, _ := eventState(t, s, "c", "ok2"); state != FollowUpDone {
		t.Fatalf("after the follow-up turn: %s", state)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE conversation_events SET follow_up_turn_id = 't1' WHERE id = 'ok2'`); err == nil ||
		!strings.Contains(err.Error(), "already has a follow-up turn") {
		t.Fatalf("a second follow-up turn: %v", err)
	}

	// The user asks for the skipped one; an event that had its turn, or is no settlement, refuses.
	for _, id := range []string{"ok2", "sub"} {
		if _, err := s.StartTurnEvents(ctx, followUpStart("c", "f-"+id, id)); !errors.Is(err, ErrNoFollowUp) {
			t.Fatalf("manual follow-up of %s: %v", id, err)
		}
	}
	if _, err := s.StartTurnEvents(ctx, followUpStart("c", "f3", "ok1")); err != nil {
		t.Fatal(err)
	}
	if state, turn := eventState(t, s, "c", "ok1"); state != FollowUpRunning || turn != "f3" {
		t.Fatalf("manual follow-up: %s %q", state, turn)
	}
}

// A follow-up that is pending or running when the app stops is skipped at the next start, so
// no restart runs it.
func TestRestartSkipsPendingAndRunningFollowUps(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c")
	draftTurn(t, s, "c", "t1")
	finishDraftTurn(t, s, "t1", TurnAnswered, false)
	insertEvent(t, s, storedEvent("c", "run", EventConfirmed, "r1/0xaa", FollowUpPending))
	if _, err := s.StartTurnEvents(ctx, followUpStart("c", "f1", "")); err != nil {
		t.Fatal(err)
	}
	insertEvent(t, s, storedEvent("c", "wait", EventReverted, "r2/0xbb", FollowUpPending))
	insertEvent(t, s, storedEvent("c", "plain", EventApproved, "r2", FollowUpNone))
	dir := filepath.Dir(s.dbPath)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for id, want := range map[string]FollowUpState{"run": FollowUpSkipped, "wait": FollowUpSkipped, "plain": FollowUpNone} {
		if state, _ := eventState(t, s, "c", id); state != want {
			t.Errorf("%s after restart = %s, want %s", id, state, want)
		}
	}
	if pending, err := s.HasPendingFollowUp(ctx, "c"); err != nil || pending {
		t.Fatalf("pending after restart = %v, %v", pending, err)
	}
}
