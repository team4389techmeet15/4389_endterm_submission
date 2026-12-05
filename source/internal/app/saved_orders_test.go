package app

import (
	"encoding/json"
	"math/big"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// toolTurn runs one model turn that calls tool with args and then replies, and returns the
// tool's result.
func toolTurn(t *testing.T, h *testHarness, conv, tool, args, reqID string) turn.Result {
	t.Helper()
	var res turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		callStep(tool, func([]string) json.RawMessage { return json.RawMessage(args) }),
		keepResult(t, &res, replyStep("Done.")),
	}}
	sendAndWait(t, h, conv, "save it", reqID)
	return res
}

func feedAt(t *testing.T, usd int64) *testFeed {
	return newTestFeed(t, core.Anvil, fakeHeadTime-600).with(func(f *testFeed) { f.round[1] = big.NewInt(usd * 100_000_000) })
}

// A saved order waits while the feed price is on the wrong side; once the price crosses, the
// worker opens a trigger turn that saves the order's draft, the order closes as drafted, and
// the conversation records order_triggered. The user still approves the draft on its card.
func TestSavedOrderSavesItsDraftInATriggerTurn(t *testing.T) {
	h, conv, bridge, _ := callDraftHarness(t, 100)
	h.payments.setFeed(feedAt(t, 1900))
	res := toolTurn(t, h, conv, saveOrderTool, `{"action":"weth_wrap","amount":"0.5","direction":"below","price":"1800","expires_hours":24}`, "req-save")
	var saved savedOrderView
	if err := json.Unmarshal(res.Data, &saved); err != nil || res.Status != turn.StatusOK || saved.Order != "O1" || saved.State != store.SavedOrderOpen {
		t.Fatalf("save_order %+v (%s), %v", res, res.Data, err)
	}
	if err := h.api.runSavedOrders(t.Context()); err != nil {
		t.Fatal(err)
	}
	if tableRows(t, h.store, "drafts") != 0 {
		t.Fatal("an order above its threshold saved a draft")
	}
	h.payments.setFeed(feedAt(t, 1750))
	if err := h.api.runSavedOrders(t.Context()); err != nil {
		t.Fatal(err)
	}
	orders, _ := h.store.ListSavedOrders(t.Context(), conv, false)
	if len(orders) != 1 || orders[0].State != store.SavedOrderDrafted || orders[0].DraftID == "" {
		t.Fatalf("orders %+v", orders)
	}
	turns, _ := h.store.ListTurns(t.Context(), conv)
	last := turns[len(turns)-1]
	if last.ConfigHash != store.TriggerTurn || last.State != store.TurnProposed || last.ModelCalls != 0 {
		t.Fatalf("trigger turn %+v", last)
	}
	list, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
	if err != nil || len(list.Proposals) != 1 || list.Proposals[0].Kind != "call" || list.Proposals[0].Call.Action != "weth_wrap" {
		t.Fatalf("drafts %+v, %v", list.Proposals, err)
	}
	events, _ := h.store.ListEvents(t.Context(), conv)
	var triggered bool
	for _, e := range events {
		triggered = triggered || e.Kind == store.EventOrderTriggered
	}
	if !triggered {
		t.Fatalf("no order_triggered event in %+v", events)
	}
	if len(bridge.signs) != 0 {
		t.Fatal("the worker opened the wallet")
	}
	// A second pass drafts nothing more.
	if err := h.api.runSavedOrders(t.Context()); err != nil || tableRows(t, h.store, "drafts") != 1 {
		t.Fatalf("second pass: %v, %d drafts", err, tableRows(t, h.store, "drafts"))
	}
}

// An order past its expiry ends without a draft, and an open order can be cancelled by its
// ref after the native dialog.
func TestSavedOrderExpiresAndCancels(t *testing.T) {
	h, conv, _, _ := callDraftHarness(t, 100)
	h.payments.setFeed(feedAt(t, 1900))
	toolTurn(t, h, conv, saveOrderTool, `{"action":"weth_wrap","amount":"0.5","direction":"below","price":"1800","expires_hours":1}`, "req-a")
	toolTurn(t, h, conv, saveOrderTool, `{"action":"weth_wrap","amount":"0.2","direction":"above","price":"2500","expires_hours":24}`, "req-b")
	res := toolTurn(t, h, conv, cancelOrderTool, `{"order":"O2"}`, "req-c")
	if res.Status != turn.StatusOK {
		t.Fatalf("cancel_order %+v (%s)", res, res.Data)
	}
	h.advance(2 * time.Hour)
	if err := h.api.runSavedOrders(t.Context()); err != nil {
		t.Fatal(err)
	}
	orders, _ := h.store.ListSavedOrders(t.Context(), conv, false)
	states := map[string]string{}
	for _, o := range orders {
		var a actionArgs
		_ = json.Unmarshal([]byte(o.ActionJSON), &a)
		states[a.Amount] = o.State
	}
	if states["0.5"] != store.SavedOrderExpired || states["0.2"] != store.SavedOrderCancelled || tableRows(t, h.store, "drafts") != 0 {
		t.Fatalf("states %v", states)
	}
	if res := toolTurn(t, h, conv, cancelOrderTool, `{"order":"O2"}`, "req-d"); res.Code != "order_closed" {
		t.Fatalf("second cancel %+v", res)
	}
	if res := toolTurn(t, h, conv, cancelOrderTool, `{"order":"O9"}`, "req-e"); res.Code != "unknown_ref" {
		t.Fatalf("unknown ref %+v", res)
	}
}
