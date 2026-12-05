package turn

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"accesslayer/internal/model"
	"accesslayer/internal/store"
)

func txCall(n int) model.Call {
	return call("explain_tx", fmt.Sprintf(`{"tx":"[TX_%d]"}`, n))
}

// A step with five calls on a cap of four runs the first four in model order; the fifth gets
// not_run too_many_calls, uses no tool-call budget, and the turn goes on.
func TestEngineCapsTheCallsOfAStep(t *testing.T) {
	f := newTurnFixture(t)
	tx := patternTool()
	p := newScripted(
		callsDecision(txCall(1), txCall(2), txCall(3), txCall(4), txCall(5)),
		callsDecision(txCall(6)),
		scriptStep{chunks: []string{"Read them."}},
	)
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{tx}
	tr.MaxCallsPerStep = 4
	// Four calls run in the first step; had the capped call counted, the second step would be
	// the last and its call would not run.
	tr.MaxToolCalls = 5
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || final.Text != "Read them." || tx.runs() != 5 {
		t.Fatalf("final = %+v, runs %d", final, tx.runs())
	}
	for i, args := range tx.execs[:4] {
		if want := fmt.Sprintf(`{"tx":"[TX_%d]"}`, i+1); string(args) != want {
			t.Fatalf("run %d had args %s, want %s", i, args, want)
		}
	}
	_, steps := f.turn(t, "conv-a", tr.ID)
	tools := toolSteps(steps)
	if len(tools) != 6 {
		t.Fatalf("tool steps = %+v", tools)
	}
	for i, st := range tools[:5] {
		got := resultOf(t, st)
		wantID := fmt.Sprintf("call_%d", i+1)
		if st.CallID != wantID {
			t.Fatalf("tool step %d answers %s, want %s in model order", i, st.CallID, wantID)
		}
		if i < 4 && got.Status != StatusOK {
			t.Fatalf("call %d = %+v, want ok", i+1, got)
		}
		if i >= 4 && (got.Status != StatusNotRun || got.Code != CodeTooManyCalls || got.Message == "") {
			t.Fatalf("call %d = %+v, want not_run %s", i+1, got, CodeTooManyCalls)
		}
	}
	if got := resultOf(t, tools[5]); got.Status != StatusOK {
		t.Fatalf("the next step's call = %+v, want ok", got)
	}
	// The model reads every result, the capped ones included.
	h := p.requests()[1].History
	if len(h) != 7 || len(h[1].Calls) != 5 || h[6].CallID != callID(tr.TurnSeq, "call_5") {
		t.Fatalf("replayed history = %+v", h)
	}
}

func askTool() *fakeTool {
	return &fakeTool{
		name: "ask_user", spec: Spec{Interactive: true},
		params: json.RawMessage(`{"type":"object","properties":{"question":{"type":"string"}},"required":["question"],"additionalProperties":false}`),
		result: json.RawMessage(`{"asked":true}`),
	}
}

// A capped effect call takes no effect slot: it gets too_many_calls, not
// one_effect_in_a_step, and the effect call within the cap runs.
func TestEngineCappedEffectCallTakesNoSlot(t *testing.T) {
	f := newTurnFixture(t)
	propose := proposeTool()
	p := newScripted(callsDecision(
		call("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`),
		call("propose_transfer", `{"to":"[ADDR_2]","amount":"0.2"}`),
	), scriptStep{chunks: []string{"One draft waits for review."}})
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{propose}
	tr.MaxCallsPerStep = 1
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnProposed || propose.runs() != 1 || string(propose.execs[0]) != `{"to":"[ADDR_1]","amount":"0.1"}` {
		t.Fatalf("final = %+v, drafts %d", final, propose.runs())
	}
	_, steps := f.turn(t, "conv-a", tr.ID)
	tools := toolSteps(steps)
	if len(tools) != 2 || resultOf(t, tools[0]).Status != StatusOK || resultOf(t, tools[1]).Code != CodeTooManyCalls {
		t.Fatalf("tool steps = %+v", tools)
	}
}

// An interactive call anywhere in a step, past the cap included, keeps every effect call of
// the step from running (spec 5.2). The capped interactive call itself gets too_many_calls.
func TestEngineAnInteractiveCallPastTheCapStillBlocksEffects(t *testing.T) {
	f := newTurnFixture(t)
	propose, ask := proposeTool(), askTool()
	p := newScripted(callsDecision(
		call("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`),
		call("ask_user", `{"question":"Which one?"}`),
	), scriptStep{chunks: []string{"Which address do you mean?"}})
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{propose, ask}
	tr.MaxCallsPerStep = 1
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || propose.runs() != 0 || ask.runs() != 0 {
		t.Fatalf("final = %+v, drafts %d, questions %d", final, propose.runs(), ask.runs())
	}
	_, steps := f.turn(t, "conv-a", tr.ID)
	tools := toolSteps(steps)
	if len(tools) != 2 {
		t.Fatalf("tool steps = %+v", tools)
	}
	if got := resultOf(t, tools[0]); got.Status != StatusNotRun || got.Code != CodeEffectWithInteractive {
		t.Fatalf("effect call = %+v, want not_run %s", got, CodeEffectWithInteractive)
	}
	if got := resultOf(t, tools[1]); got.Status != StatusNotRun || got.Code != CodeTooManyCalls {
		t.Fatalf("capped question = %+v, want not_run %s", got, CodeTooManyCalls)
	}
}

// A call that the output limit cut reaches the engine with null args. The engine answers it
// with invalid_arguments through its schema check, the tool does not run, and the turn goes
// on with the completed call's result.
func TestEngineAnswersACutCallWithInvalidArguments(t *testing.T) {
	f := newTurnFixture(t)
	tx := patternTool()
	p := newScripted(
		scriptStep{out: model.Outcome{Text: "Checking. ", Finish: "length", Calls: []model.Call{txCall(1), {Name: "explain_tx", Args: json.RawMessage("null")}}}},
		scriptStep{chunks: []string{"The first one is 1 ETH."}},
	)
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{tx}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || tx.runs() != 1 || final.Text != "Checking.\n\nThe first one is 1 ETH." {
		t.Fatalf("final = %+v, runs %d", final, tx.runs())
	}
	_, steps := f.turn(t, "conv-a", tr.ID)
	tools := toolSteps(steps)
	if len(tools) != 2 || resultOf(t, tools[0]).Status != StatusOK || tools[1].ArgsJSON != "null" {
		t.Fatalf("tool steps = %+v", tools)
	}
	if got := resultOf(t, tools[1]); got.Status != StatusError || got.Code != CodeInvalidArguments || got.Retry != RetryFixArguments {
		t.Fatalf("cut call = %+v, want invalid_arguments", got)
	}
	if got := lastResult(t, p.requests()[1]); got.Code != CodeInvalidArguments {
		t.Fatalf("the model read %+v", got)
	}
}
