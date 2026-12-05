package store

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func testContext(conv string, through int) ConversationContext {
	return ConversationContext{ConversationID: conv, ThroughTurnSeq: through, Facts: []string{"[PERSON_1] is the user's brother."},
		Discussion: "The user asked about gas.", Text: "conversation context text", TurnsCovered: through, ModelID: "m", CreatedAtMs: 9}
}

// Each compaction writes the next version, never one that covers fewer turns, and the
// versions go with their conversation.
func TestConversationContextVersionsMoveForwardOnly(t *testing.T) {
	ctx := context.Background()
	s := openDiagStore(t)
	diagConversation(t, s, "c")
	if _, err := s.LatestConversationContext(ctx, "c"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty conversation context: %v", err)
	}
	first, err := s.SaveConversationContext(ctx, testContext("c", 4))
	if err != nil || first.Version != 1 {
		t.Fatalf("first = %+v, %v", first, err)
	}
	if _, err := s.SaveConversationContext(ctx, testContext("c", 4)); !errors.Is(err, ErrContextBehind) {
		t.Fatalf("same through: %v", err)
	}
	next := testContext("c", 9)
	next.OpenItems = []string{"A draft to [CONTACT_1] waits for approval."}
	if next, err = s.SaveConversationContext(ctx, next); err != nil || next.Version != 2 {
		t.Fatalf("next = %+v, %v", next, err)
	}
	got, err := s.LatestConversationContext(ctx, "c")
	if err != nil || got.Version != 2 || got.ThroughTurnSeq != 9 || !slices.Equal(got.OpenItems, next.OpenItems) || !slices.Equal(got.Facts, next.Facts) {
		t.Fatalf("latest = %+v, %v", got, err)
	}
	old, err := s.ConversationContextVersion(ctx, "c", 1)
	if err != nil || old.ThroughTurnSeq != 4 || old.OpenItems == nil || len(old.OpenItems) != 0 {
		t.Fatalf("version 1 = %+v, %v", old, err)
	}
	if _, err := s.SaveConversationContext(ctx, ConversationContext{ConversationID: "c", ThroughTurnSeq: 12}); err == nil {
		t.Fatal("a conversation context without text was saved")
	}
	if err := s.DeleteConversation(ctx, "c"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LatestConversationContext(ctx, "c"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("conversation context outlived its conversation: %v", err)
	}
}

// A turn records the context version it started with; the turns after a conversation context are read alone.
func TestTurnContextVersionAndTurnsAfter(t *testing.T) {
	ctx := context.Background()
	s := openDiagStore(t)
	diagConversation(t, s, "c")
	for _, id := range []string{"t1", "t2", "t3"} {
		startDiagTurn(t, s, "c", id, testHash('a'), testDiagnostics("m"))
	}
	if v, err := s.TurnContextVersion(ctx, "t3"); err != nil || v != 0 {
		t.Fatalf("no version = %d, %v", v, err)
	}
	if err := s.SetTurnContextVersion(ctx, "t3", 2); err != nil {
		t.Fatal(err)
	}
	if v, err := s.TurnContextVersion(ctx, "t3"); err != nil || v != 2 {
		t.Fatalf("version = %d, %v", v, err)
	}
	after, err := s.ListTurnsAfter(ctx, "c", 1)
	if err != nil || len(after) != 2 || after[0].ID != "t2" || after[1].ID != "t3" {
		t.Fatalf("turns after 1 = %+v, %v", after, err)
	}
	if tokens, size, err := s.LastPromptSize(ctx, "c"); err != nil || tokens != 0 || size != 0 {
		t.Fatalf("no report = %d %d %v", tokens, size, err)
	}
	if err := s.AppendStep(ctx, "t2", TurnStep{N: 1, Kind: StepModel, StartedMs: 1}); err != nil {
		t.Fatal(err)
	}
	bytes := 4000
	if err := s.FinishStep(ctx, "t2", TurnStep{N: 1, Kind: StepModel, Outcome: "reply", PromptTokens: 1000, EndedMs: 2,
		Diag: &StepDiagnostics{RequestBytes: &bytes}}); err != nil {
		t.Fatal(err)
	}
	if tokens, size, err := s.LastPromptSize(ctx, "c"); err != nil || tokens != 1000 || size != 4000 {
		t.Fatalf("report = %d %d %v", tokens, size, err)
	}
}
