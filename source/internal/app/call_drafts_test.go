package app

import (
	"context"
	"encoding/json"
	"math/big"
	"strings"
	"testing"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/model"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/turntrace"
)

// wethSim simulates WETH deposit() and withdraw(amount): the sender's WETH and ether move by
// the call's value or amount, scaled by pay so a test can make the simulation pay less.
type wethSim struct {
	weth core.Address
	pay  int64 // percent of the expected effect that the simulation shows
}

func (s wethSim) SimulateCalls(_ context.Context, req sim.CallsRequest) (sim.CallsResult, error) {
	fee := sim.FeeQuote{GasLimit: 60_000, MaxFee: big.NewInt(2_000_000_000), PriorityFee: big.NewInt(1_000_000_000)}
	res := sim.CallsResult{Mode: sim.ModeAnvilFork, BlockNumber: req.Head.Number, BlockHash: req.Head.Hash,
		Fees: []sim.FeeQuote{fee}, GasLimits: []uint64{60_000}}
	p := req.Calls[0]
	scale := func(n *big.Int) *big.Int {
		return new(big.Int).Div(new(big.Int).Mul(n, big.NewInt(s.pay)), big.NewInt(100))
	}
	if len(p.Data) == 4 { // deposit()
		v := p.Value.BigInt()
		res.TokenDelta = map[core.Address]map[core.Address]*big.Int{req.From: {s.weth: scale(v)}}
		res.NativeDelta = map[core.Address]*big.Int{req.From: new(big.Int).Neg(v)}
		res.ValueMoves = []sim.ValueMove{{From: req.From, To: s.weth, Wei: v}}
	} else { // withdraw(amount)
		n := new(big.Int).SetBytes(p.Data[4:36])
		res.TokenDelta = map[core.Address]map[core.Address]*big.Int{req.From: {s.weth: new(big.Int).Neg(n)}}
		res.NativeDelta = map[core.Address]*big.Int{req.From: scale(n)}
		res.ValueMoves = []sim.ValueMove{{From: s.weth, To: req.From, Wei: scale(n)}}
	}
	return res, nil
}

// callDraftHarness is the payment harness with a typed-call chain that answers from fakes
// and a wallet bridge that records sign_call requests.
func callDraftHarness(t *testing.T, pay int64) (*testHarness, string, *signCallBridge, core.Address) {
	t.Helper()
	h, conv := newPaymentHarness(t)
	reg, _ := registry.Load(core.Anvil)
	protocols, _ := registry.LoadProtocols(core.Anvil)
	if protocols.WETH.IsZero() {
		t.Fatal("the Anvil protocol list pins no WETH")
	}
	reader, err := read.NewReader(revokeChain{decimals: 18}, core.Anvil, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h.api.callChain = func(context.Context, core.ChainID, core.Address) (*execution.Coordinator, func(), error) {
		return &execution.Coordinator{Reader: reader, Registry: reg, Calls: h.api.executionStore,
			CallSimulator: wethSim{weth: protocols.WETH, pay: pay}, Protocols: protocols}, func() {}, nil
	}
	bridge := &signCallBridge{}
	h.api.actionBridge = bridge
	return h, conv, bridge, protocols.WETH
}

func draftActionTurn(t *testing.T, h *testHarness, conv, args string) (turn.Result, string) {
	t.Helper()
	var res turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		callStep(draftActionTool, func([]string) json.RawMessage { return json.RawMessage(args) }),
		keepResult(t, &res, replyStep("The draft is ready for your review.")),
	}}
	done := sendAndWait(t, h, conv, "wrap some ETH", "req-call-draft")
	return res, done.State
}

// draft_action simulates a WETH wrap through the typed-call engine and saves a call draft;
// the turn ends proposed, the card lists the draft with its decoded summary, and
// ApproveDraft prepares it again, shows the dialog and sends it to the wallet. A declined
// dialog sends nothing, and the dispatch closes the draft.
func TestCallDraftFromToolToWallet(t *testing.T) {
	h, conv, bridge, weth := callDraftHarness(t, 100)
	res, state := draftActionTurn(t, h, conv, `{"action":"weth_wrap","amount":"0.5"}`)
	var out callSimulationView
	if err := json.Unmarshal(res.Data, &out); err != nil || res.Status != turn.StatusOK || state != "proposed" ||
		!out.Saved || out.Draft != "D1" || out.Action != "weth_wrap" || len(out.Sends) != 1 || out.Sends[0] != "0.5 ETH" || out.Receives[0] != "0.5 WETH" {
		t.Fatalf("draft_action result %+v (%s), turn %s, %v", res, res.Data, state, err)
	}
	list, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
	if err != nil || len(list.Proposals) != 1 {
		t.Fatalf("drafts %+v, %v", list.Proposals, err)
	}
	p := list.Proposals[0]
	if p.Kind != "call" || p.Ref != "D1" || p.Call == nil || p.Call.Action != "weth_wrap" || p.Call.Target != weth.Checksum() ||
		p.Call.Sends[0] != "0.5 ETH" || p.Call.Receives[0] != "0.5 WETH" || p.Call.MaxFeeWei != "120000000000000" {
		t.Fatalf("card %+v %+v", p, p.Call)
	}

	h.prompter.confirmAllow = false
	if _, err := h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: p.ID}); apiCode(err) != "approval_declined" {
		t.Fatalf("declined dialog: %v", err)
	}
	if len(bridge.signs) != 0 || tableRows(t, h.store, "call_actions") != 0 {
		t.Fatal("a declined dialog opened the wallet or stored a call action")
	}
	h.prompter.confirmAllow = true
	op, err := h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: p.ID})
	if err != nil || op.Operation.OperationID == "" {
		t.Fatalf("approve: %+v %v", op, err)
	}
	if len(bridge.signs) != 1 || bridge.signs[0].To != weth.Checksum() || bridge.signs[0].ValueWei.String() != "500000000000000000" {
		t.Fatalf("wallet requests %+v", bridge.signs)
	}
	if _, err := h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: p.ID}); err == nil {
		t.Fatal("a dispatched draft was approved twice")
	}
	list, err = h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
	if err != nil || len(list.Proposals) != 1 || list.Proposals[0].Kind != "closed" {
		t.Fatalf("drafts after the dispatch %+v, %v", list.Proposals, err)
	}
}

// A simulation that does not show what the action should do saves no draft: a wrap that
// credits less WETH, and an unwrap that pays back less ether (the native credit).
func TestCallDraftRefusesAnUnexpectedSimulation(t *testing.T) {
	for _, args := range []string{`{"action":"weth_wrap","amount":"0.5"}`, `{"action":"weth_unwrap","amount":"0.5"}`} {
		h, conv, _, _ := callDraftHarness(t, 99)
		res, state := draftActionTurn(t, h, conv, args)
		if res.Status != turn.StatusError || res.Code != "unexpected_effects" || state == "proposed" || tableRows(t, h.store, "drafts") != 0 {
			t.Fatalf("%s: result %+v (%s), turn %s", args, res, res.Data, state)
		}
	}
}

func TestCallDraftSettlementAfterRestartSkipsFollowUp(t *testing.T) {
	h, conv, _, _ := callDraftHarness(t, 100)
	if _, state := draftActionTurn(t, h, conv, `{"action":"weth_wrap","amount":"0.5"}`); state != "proposed" {
		t.Fatalf("turn state = %s", state)
	}
	drafts, err := h.store.ListDrafts(t.Context(), conv)
	if err != nil || len(drafts) != 1 {
		t.Fatalf("drafts %v, %v", drafts, err)
	}
	id := drafts[0].ID
	seedCallAction(t, h, id, "op-restart", 8)
	hash := "0x" + strings.Repeat("12", 32)
	h.api.paymentWork.callPass = func(_ context.Context, _ string) (callActionView, error) {
		return callActionView{ID: id, State: string(attempt.Final), TxHash: hash}, nil
	}
	StartExecutionTracking(h.api)
	waitFor(t, "call draft settlement", func() bool {
		rows, err := h.store.ListEvents(t.Context(), conv)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.Kind == store.EventConfirmed {
				if row.FollowUpState != store.FollowUpSkipped || !strings.Contains(row.DisplayText, hash) {
					t.Fatalf("settlement = %+v", row)
				}
				return true
			}
		}
		return false
	})
}

// The trace of a turn that saved a call draft names the action, each decoded call kind and
// how many expected effects of each sort it carries, and no amount (review C20).
func TestTurnTraceShowsTheCallDraftShape(t *testing.T) {
	h, conv, _, _ := callDraftHarness(t, 100)
	if _, state := draftActionTurn(t, h, conv, `{"action":"weth_wrap","amount":"0.5"}`); state != "proposed" {
		t.Fatalf("turn %s", state)
	}
	drafts, err := h.store.ListDrafts(t.Context(), conv)
	if err != nil || len(drafts) != 1 {
		t.Fatalf("drafts %v, %v", drafts, err)
	}
	rows, err := turntrace.Load(t.Context(), h.store, drafts[0].TurnID)
	if err != nil {
		t.Fatal(err)
	}
	tr := turntrace.Build(rows, turntrace.Options{})
	d := tr.Draft
	if d == nil || d.Action != "weth_wrap" || len(d.Calls) != 1 || d.Calls[0] != "weth_deposit" ||
		d.Effects != (turntrace.Effects{Credits: 1, NativeDebit: true}) {
		t.Fatalf("draft shape %+v", d)
	}
	raw, err := json.Marshal(tr)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "500000000000000000") {
		t.Fatal("the trace carries the draft's amount")
	}
}

// A transfer that a call draft sent records bridge_arrived in the draft's conversation when
// it arrives; a transfer that no draft sent records nothing (review section 1.8).
func TestBridgeArrivalRecordsAnEventForItsDraft(t *testing.T) {
	h, conv, _, _ := callDraftHarness(t, 100)
	draftActionTurn(t, h, conv, `{"action":"weth_wrap","amount":"0.5"}`)
	list, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
	if err != nil || len(list.Proposals) != 1 {
		t.Fatalf("drafts %+v, %v", list.Proposals, err)
	}
	op, err := h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: list.Proposals[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	h.api.recordBridgeArrived(t.Context(), store.BridgeTransfer{Operation: "op_unknown", DestChain: 84532})
	h.api.recordBridgeArrived(t.Context(), store.BridgeTransfer{Operation: op.Operation.OperationID, DestChain: 84532})
	events, err := h.store.ListEvents(t.Context(), conv)
	if err != nil {
		t.Fatal(err)
	}
	var arrived []store.Event
	for _, e := range events {
		if e.Kind == store.EventBridgeArrived {
			arrived = append(arrived, e)
		}
	}
	if len(arrived) != 1 || !strings.Contains(arrived[0].ModelText, "D1") || !strings.Contains(arrived[0].ModelText, "arrived") {
		t.Fatalf("bridge_arrived events %+v", arrived)
	}
}

// A sent call draft is in its chat's payment list as a pending payment, and once its
// transaction is in a block as a receipt, so the panel tracks it as it tracks a transfer.
func TestSentCallDraftIsListedAsAPayment(t *testing.T) {
	h, conv, _, _ := callDraftHarness(t, 100)
	if _, state := draftActionTurn(t, h, conv, `{"action":"weth_wrap","amount":"0.5"}`); state != "proposed" {
		t.Fatalf("turn %s", state)
	}
	list, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
	if err != nil || len(list.Proposals) != 1 || len(list.Pending) != 0 || len(list.Receipts) != 0 {
		t.Fatalf("before approval: %+v, %v", list, err)
	}
	id := list.Proposals[0].ID
	h.prompter.confirmAllow = true
	if _, err := h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: id}); err != nil {
		t.Fatal(err)
	}
	list, err = h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
	if err != nil || len(list.Pending) != 1 || len(list.Receipts) != 0 {
		t.Fatalf("after approval: %+v, %v", list, err)
	}
	p := list.Pending[0]
	if p.ReviewID != id || p.Details == nil || len(p.Details.Legs) != 1 || p.Details.Legs[0].Amount != "0.5" || p.Details.Legs[0].Asset != "ETH" {
		t.Fatalf("pending %+v %+v", p, p.Details)
	}
	// The transaction lands in a block.
	action, err := h.api.executionStore.GetCallAction(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	var snap execution.CallSnapshot
	if err := json.Unmarshal(action.Snapshot, &snap); err != nil {
		t.Fatal(err)
	}
	hash := [32]byte{0x12}
	snap.Observation = &observe.Observation{Status: observe.Succeeded, TxHash: hash, BlockNumber: 77, Confirmations: 2,
		ActualFeeWei: core.UnitsFromUint64(42_000), EffectiveGasPrice: core.UnitsFromUint64(7), FeeCap: core.UnitsFromUint64(9)}
	after := action
	after.State, after.TxHash, after.Active = string(attempt.Included), hash, true
	if after.Snapshot, err = json.Marshal(snap); err != nil {
		t.Fatal(err)
	}
	if err := h.api.executionStore.ApplyCallAction(t.Context(), action, after); err != nil {
		t.Fatal(err)
	}
	list, err = h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
	if err != nil || len(list.Pending) != 0 || len(list.Receipts) != 1 {
		t.Fatalf("after the block: %+v, %v", list, err)
	}
	r := list.Receipts[0]
	if r.ReviewID != id || r.Status != string(observe.Succeeded) || r.BlockNumber != 77 || r.ActualFeeWei != "42000" || r.TxHash != "0x12"+strings.Repeat("00", 31) {
		t.Fatalf("receipt %+v", r)
	}
	// Another chat lists none of it.
	other, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: "conv_other"})
	if err != nil || len(other.Receipts) != 0 || len(other.Pending) != 0 {
		t.Fatalf("other chat: %+v, %v", other, err)
	}
}
