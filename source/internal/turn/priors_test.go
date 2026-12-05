package turn

import (
	"errors"
	"reflect"
	"testing"

	"accesslayer/internal/store"
)

// Priors keeps the stored order and fields, and loads steps only for a finished turn
// without page text, so a tainted or unfinished turn's steps are never read.
func TestPriorsLoadsOnlyTheStepsThatReplay(t *testing.T) {
	recorded := []store.TurnRecord{
		{ID: "a", TurnSeq: 1, State: store.TurnAnswered, ScreenedUserText: "u1", Environment: "e1", AssistantText: "r1"},
		{ID: "b", TurnSeq: 3, State: store.TurnAnswered, Tainted: true, ScreenedUserText: "u2", AssistantText: "r2"},
		{ID: "c", TurnSeq: 5, State: store.TurnInterrupted, ScreenedUserText: "u3"},
		{ID: "d", TurnSeq: 7, State: store.TurnFailed, ScreenedUserText: "u4"},
	}
	stepsOf := map[string][]store.TurnStep{
		"a": {{N: 1, Kind: store.StepModel, Outcome: "reply"}},
		"d": {{N: 1, Kind: store.StepModel, Outcome: "error"}},
	}
	var loaded []string
	got, err := Priors(recorded, nil, func(id string) ([]store.TurnStep, error) {
		loaded = append(loaded, id)
		return stepsOf[id], nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded, []string{"a", "d"}) {
		t.Fatalf("loaded the steps of %v, want a and d", loaded)
	}
	want := []Prior{
		{TurnSeq: 1, UserText: "u1", Environment: "e1", AssistantText: "r1", Steps: stepsOf["a"], State: store.TurnAnswered},
		{TurnSeq: 3, UserText: "u2", AssistantText: "r2", Tainted: true, State: store.TurnAnswered},
		{TurnSeq: 5, UserText: "u3", State: store.TurnInterrupted},
		{TurnSeq: 7, UserText: "u4", Steps: stepsOf["d"], State: store.TurnFailed},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Priors = %+v\nwant %+v", got, want)
	}

	if got, err := Priors(nil, nil, nil); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("Priors(nil) = %#v, %v; want an empty list", got, err)
	}
	boom := errors.New("boom")
	if _, err := Priors(recorded, nil, func(string) ([]store.TurnStep, error) { return nil, boom }); !errors.Is(err, boom) {
		t.Fatalf("a failed step read = %v, want it returned", err)
	}
}

// event is an event recorded when the highest turn_seq of its conversation was after.
func event(text string, after int) store.Event {
	return store.Event{Kind: store.EventSubmitted, ModelText: text, AfterTurnSeq: after}
}

// A turn carries the events written after the turn before it started and before it started
// itself, in the order given: the first turn those written before any turn, and the next turn
// one written while the turn before it ran. Every turn and event keeps its place whether or
// not the turn replays its steps.
func TestPriorsCarryEachEventWithTheNextTurn(t *testing.T) {
	recorded := []store.TurnRecord{
		{ID: "a", TurnSeq: 1, State: store.TurnAnswered},
		{ID: "b", TurnSeq: 3, State: store.TurnAwaitingUser},
		{ID: "c", TurnSeq: 5, State: store.TurnAnswered, Tainted: true},
		{ID: "d", TurnSeq: 7, State: store.TurnAnswered},
	}
	events := []store.Event{
		event("before any turn", 0), event("while a ran", 1), event("after a, second", 1),
		event("while b ran", 3), event("while c ran", 5), event("while d ran", 7),
	}
	got, err := Priors(recorded, events, func(string) ([]store.TurnStep, error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"before any turn"}, {"while a ran", "after a, second"}, {"while b ran"}, {"while c ran"}}
	for i, p := range got {
		if !reflect.DeepEqual(p.Events, want[i]) {
			t.Errorf("turn %s carries %q, want %q", recorded[i].ID, p.Events, want[i])
		}
	}
	// The event written while d ran travels with the turn after d.
	if next := CarriedEvents(events, 7, 9); !reflect.DeepEqual(next, []string{"while d ran"}) {
		t.Fatalf("the turn after d carries %q", next)
	}
	// A conversation with no events, or a turn with none, carries nil, as before events.
	if got := CarriedEvents(nil, 0, 1); got != nil {
		t.Fatalf("no events: %#v", got)
	}
	if got := CarriedEvents(events, 7, 8); !reflect.DeepEqual(got, []string{"while d ran"}) {
		t.Fatalf("a turn right after d: %q", got)
	}
	if got := CarriedEvents(events[:1], 1, 3); got != nil {
		t.Fatalf("an event of an earlier turn: %#v", got)
	}
}
