package store

import (
	"context"
	"errors"
	"testing"

	"accesslayer/internal/core"
)

// A value keeps its ref, and each kind counts its own refs per conversation.
func TestOwnerRefs(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c")
	p1, err := s.GiveOwnerRef(ctx, "c", RefPosition, "v3_liquidity", "1234", 1)
	if err != nil || p1 != "P1" {
		t.Fatalf("first position ref %q, %v", p1, err)
	}
	again, _ := s.GiveOwnerRef(ctx, "c", RefPosition, "v3_liquidity", "1234", 2)
	p2, _ := s.GiveOwnerRef(ctx, "c", RefPosition, "gmx", "0xabc", 3)
	o1, _ := s.GiveOwnerRef(ctx, "c", RefOrder, "saved_order", "so_1", 4)
	if again != "P1" || p2 != "P2" || o1 != "O1" {
		t.Fatalf("refs %q %q %q", again, p2, o1)
	}
	r, err := s.ResolveOwnerRef(ctx, "c", "P2")
	if err != nil || r.Domain != "gmx" || r.Value != "0xabc" || r.Kind != RefPosition {
		t.Fatalf("resolve P2: %+v %v", r, err)
	}
	if _, err := s.ResolveOwnerRef(ctx, "c", "P9"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown ref: %v", err)
	}
	if _, err := s.GiveOwnerRef(ctx, "c", "wallet", "x", "y", 5); !errors.Is(err, ErrInvalidOwnerRef) {
		t.Fatalf("unknown kind: %v", err)
	}
}

// A saved order closes once: a worker and a cancel never both close it.
func TestSavedOrderClosesOnce(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c")
	o := SavedOrder{ID: "so_1", ConversationID: "c", Owner: core.Address{1}, ChainID: core.Anvil, Source: "chainlink",
		Direction: "below", Threshold: "1800", ActionJSON: `{"action":"weth_wrap","amount":"0.1"}`, State: SavedOrderOpen,
		ExpiresAtMs: 100, CreatedAtMs: 1}
	if err := s.InsertSavedOrder(ctx, o); err != nil {
		t.Fatal(err)
	}
	if open, err := s.ListSavedOrders(ctx, "", true); err != nil || len(open) != 1 || open[0].Owner != o.Owner {
		t.Fatalf("open orders %+v %v", open, err)
	}
	if err := s.CloseSavedOrder(ctx, "so_1", SavedOrderDrafted, "", "", 2); err == nil {
		t.Fatal("a drafted order closed without its draft")
	}
	if err := s.CloseSavedOrder(ctx, "so_1", SavedOrderCancelled, "", "user", 2); err != nil {
		t.Fatal(err)
	}
	if err := s.CloseSavedOrder(ctx, "so_1", SavedOrderExpired, "", "", 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second close: %v", err)
	}
	got, _ := s.GetSavedOrder(ctx, "c", "so_1")
	if got.State != SavedOrderCancelled || got.Reason != "user" {
		t.Fatalf("order %+v", got)
	}
}

// A trigger turn is a running turn with a system message, so SaveDraft accepts it, and it
// ends proposed like a model turn.
func TestTriggerTurnSavesADraft(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c")
	if err := s.StartTriggerTurn(ctx, "c", "trig1", "Order O1 reached its price.", 5); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveDraft(ctx, "draft_t", "trig1", []byte(`{"call_draft":{}}`), 6); err != nil {
		t.Fatalf("save draft in a trigger turn: %v", err)
	}
	finishDraftTurn(t, s, "trig1", TurnProposed, false)
	turns, err := s.ListTurns(ctx, "c")
	if err != nil || len(turns) == 0 || turns[len(turns)-1].ConfigHash != TriggerTurn || turns[len(turns)-1].State != TurnProposed {
		t.Fatalf("turns %+v %v", turns, err)
	}
	msgs, _ := s.ListMessages(ctx, "c")
	if msgs[len(msgs)-2].Role != RoleSystem || msgs[len(msgs)-2].Text != "Order O1 reached its price." {
		t.Fatalf("messages %+v", msgs)
	}
}

// The confirmation of a saved order's draft marks the order filled once, so its event is
// recorded once however often the tracker sees the confirmation.
func TestSavedOrderFilledOnce(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c")
	if err := s.StartTriggerTurn(ctx, "c", "trig1", "Order O1 reached its price.", 5); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveDraft(ctx, "draft_t", "trig1", []byte(`{"call_draft":{}}`), 6); err != nil {
		t.Fatal(err)
	}
	o := SavedOrder{ID: "so_1", ConversationID: "c", Owner: core.Address{1}, ChainID: core.Sepolia, Source: "chainlink",
		Direction: "above", Threshold: "4000", ActionJSON: `{"action":"swap"}`, State: SavedOrderOpen, ExpiresAtMs: 100, CreatedAtMs: 1}
	if err := s.InsertSavedOrder(ctx, o); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.MarkSavedOrderFilled(ctx, "draft_t", 7); ok || err != nil {
		t.Fatalf("an open order was marked filled: %v %v", ok, err)
	}
	if err := s.CloseSavedOrder(ctx, "so_1", SavedOrderDrafted, "draft_t", "", 8); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.MarkSavedOrderFilled(ctx, "draft_t", 9)
	if !ok || err != nil || got.ID != "so_1" || got.State != SavedOrderDrafted || got.Reason != "filled" {
		t.Fatalf("first mark %+v %v %v", got, ok, err)
	}
	if _, ok, err := s.MarkSavedOrderFilled(ctx, "draft_t", 10); ok || err != nil {
		t.Fatalf("second mark %v %v", ok, err)
	}
}
