package turn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/model"
	"accesslayer/internal/store"
)

func toolDecision(name, args string) scriptStep {
	return scriptStep{out: model.Outcome{Calls: []model.Call{{Name: name, Args: json.RawMessage(args)}}}}
}

func callsDecision(calls ...model.Call) scriptStep {
	return scriptStep{out: model.Outcome{Calls: calls}}
}

func call(name, args string) model.Call {
	return model.Call{Name: name, Args: json.RawMessage(args)}
}

// toolSteps returns the tool steps of a turn in order.
func toolSteps(steps []store.TurnStep) []store.TurnStep {
	var out []store.TurnStep
	for _, st := range steps {
		if st.Kind == store.StepTool {
			out = append(out, st)
		}
	}
	return out
}

func TestEngineRunsTheCallsOfAStepInOrder(t *testing.T) {
	f := newTurnFixture(t)
	read, tx := readTool(), patternTool()
	p := newScripted(callsDecision(call("explain_tx", `{"tx":"[TX_1]"}`), call("wallet_overview", `{}`)), scriptStep{chunks: []string{"Both read."}})
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{read, tx}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || read.runs() != 1 || tx.runs() != 1 {
		t.Fatalf("final = %+v, runs %d and %d", final, read.runs(), tx.runs())
	}
	_, steps := f.turn(t, "conv-a", tr.ID)
	tools := toolSteps(steps)
	if len(steps) != 4 || len(steps[0].Calls) != 2 || len(tools) != 2 ||
		tools[0].Tool != "explain_tx" || tools[0].CallID != "call_1" || tools[1].Tool != "wallet_overview" || tools[1].CallID != "call_2" {
		t.Fatalf("steps = %+v", steps)
	}
	h := p.requests()[1].History
	if len(h) != 4 || len(h[1].Calls) != 2 || h[2].CallID != "t1_call_1" || h[3].CallID != "t1_call_2" {
		t.Fatalf("replayed history = %+v", h)
	}
}

// A second call with an effect in a step does not run; the other calls of the step do.
func TestEngineRunsOneEffectInAStep(t *testing.T) {
	f := newTurnFixture(t)
	propose, read := proposeTool(), readTool()
	p := newScripted(callsDecision(
		call("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`),
		call("propose_transfer", `{"to":"[ADDR_2]","amount":"0.2"}`),
		call("wallet_overview", `{}`),
	), scriptStep{chunks: []string{"One draft waits for review."}})
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{propose, read}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnProposed || propose.runs() != 1 || read.runs() != 1 {
		t.Fatalf("final = %+v, drafts %d, reads %d", final, propose.runs(), read.runs())
	}
	if string(propose.execs[0]) != `{"to":"[ADDR_1]","amount":"0.1"}` {
		t.Fatalf("draft ran with %s, want the first call", propose.execs[0])
	}
	_, steps := f.turn(t, "conv-a", tr.ID)
	tools := toolSteps(steps)
	if got := resultOf(t, tools[1]); got.Status != StatusNotRun || got.Code != CodeOneEffect {
		t.Fatalf("second draft = %+v", got)
	}
	if got := resultOf(t, tools[2]); got.Status != StatusOK {
		t.Fatalf("read in the same step = %+v", got)
	}
}

// A schema-invalid or policy-denied effect call does not consume the step's effect slot.
func TestEngineInvalidEffectDoesNotLatchStepEffectSlot(t *testing.T) {
	f := newTurnFixture(t)
	propose := proposeTool()
	p := newScripted(callsDecision(
		call("propose_transfer", `{"to":"[ADDR_1]"}`), // missing required "amount"
		call("propose_transfer", `{"to":"[ADDR_2]","amount":"0.2"}`),
	), scriptStep{chunks: []string{"Draft created."}})
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{propose}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnProposed || propose.runs() != 1 {
		t.Fatalf("final = %+v, runs = %d", final, propose.runs())
	}
	_, steps := f.turn(t, "conv-a", tr.ID)
	tools := toolSteps(steps)
	if got := resultOf(t, tools[0]); got.Status != StatusError || got.Code != CodeInvalidArguments {
		t.Fatalf("first draft = %+v, want invalid_arguments", got)
	}
	if got := resultOf(t, tools[1]); got.Status != StatusOK {
		t.Fatalf("second draft = %+v, want ok", got)
	}
}

// Unknown tools, schema mismatches, and not_run skips do not burn MaxToolCalls.
func TestEngineRejectedCallsDoNotBurnToolBudget(t *testing.T) {
	f := newTurnFixture(t)
	tx := patternTool()
	p := newScripted(
		callsDecision(
			call("missing_tool", `{}`),
			call("explain_tx", `{"tx":"0xabc"}`), // invalid schema
		),
		toolDecision("explain_tx", `{"tx":"[TX_1]"}`),
		scriptStep{chunks: []string{"Done."}},
	)
	tr := f.start(t, "conv-a", p, nil)
	tr.MaxToolCalls = 1
	tr.Catalog = Catalog{tx}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || tx.runs() != 1 {
		t.Fatalf("final = %+v, tx runs = %d (want 1)", final, tx.runs())
	}
}

// Combining an interactive tool (ask_user) with an effect call runs reads first, skips the
// effect call with effect_with_ask_user, and runs at most one interactive call last. The
// question it opens ends the turn awaiting_user with no stored result for its call; every
// other call of the step keeps its result, and no further model step runs.
func TestEngineInteractiveStepSkipsEffectsAndRunsLast(t *testing.T) {
	f := newTurnFixture(t)
	var order []string
	ask := &fakeTool{
		name: "ask_user", spec: Spec{Interactive: true},
		params: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"],"additionalProperties":false}`),
		result: json.RawMessage(`{"asked":true}`),
	}
	read := readTool()
	propose := proposeTool()
	p := newScripted(callsDecision(
		call("ask_user", `{"q":"Which token?"}`),
		call("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`),
		call("wallet_overview", `{}`),
		call("ask_user", `{"q":"Second question?"}`),
	))
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{ask, read, propose}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAwaitingUser || final.Status != store.StatusComplete || read.runs() != 1 || propose.runs() != 0 || ask.runs() != 1 {
		t.Fatalf("final = %+v, read %d, propose %d, ask %d", final, read.runs(), propose.runs(), ask.runs())
	}
	if n := len(p.requests()); n != 1 {
		t.Fatalf("%d model steps, want 1: the question ends the turn", n)
	}
	_, steps := f.turn(t, "conv-a", tr.ID)
	tools := toolSteps(steps)
	for _, st := range tools {
		order = append(order, st.Tool)
	}
	// Non-interactive calls run first in model order, then interactive calls last.
	if len(tools) != 4 || order[0] != "propose_transfer" || order[1] != "wallet_overview" || order[2] != "ask_user" || order[3] != "ask_user" {
		t.Fatalf("execution order = %v", order)
	}
	if got := resultOf(t, tools[0]); got.Status != StatusNotRun || got.Code != CodeEffectWithInteractive {
		t.Fatalf("propose in interactive step = %+v", got)
	}
	if got := resultOf(t, tools[1]); got.Status != StatusOK {
		t.Fatalf("read in interactive step = %+v", got)
	}
	if tools[2].Outcome != outcomeAwaiting || tools[2].ResultJSON != "" {
		t.Fatalf("first ask_user = %+v, want an open question with no stored result", tools[2])
	}
	if got := resultOf(t, tools[3]); got.Status != StatusNotRun || got.Code != CodeOneInteractive {
		t.Fatalf("second ask_user = %+v", got)
	}
}

// ErrPrivacyScreen ends with CodeReplyScreen while unexpected tool errors end with CodeToolFailed.
func TestEngineDistinguishesPrivacyScreenHardStopFromUnexpectedError(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		wantCode string
		wantText string
	}{
		{"privacy screen", ErrPrivacyScreen, CodeReplyScreen, "private values"},
		{"unexpected", errors.New("boom"), CodeToolFailed, "unexpectedly"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTurnFixture(t)
			tool := readTool()
			tool.err = tc.err
			p := newScripted(toolDecision("wallet_overview", `{}`))
			tr := f.start(t, "conv-a", p, nil)
			tr.Catalog = Catalog{tool}
			final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
			if final.State != store.TurnFailed || final.Code != tc.wantCode || !strings.Contains(final.Message, tc.wantText) {
				t.Fatalf("final = %+v, want code %s containing %q", final, tc.wantCode, tc.wantText)
			}
		})
	}
}

// A schema mismatch is an invalid_arguments result that names the field and the pattern,
// and the model corrects the call in the same turn.
func TestEngineInvalidArgumentsLetTheModelCorrectTheCall(t *testing.T) {
	f := newTurnFixture(t)
	tx := patternTool()
	p := newScripted(toolDecision("explain_tx", `{"tx":"0xabc"}`), toolDecision("explain_tx", `{"tx":"[TX_1]"}`), scriptStep{chunks: []string{"It sent 1 ETH."}})
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{tx}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || tx.runs() != 1 || string(tx.execs[0]) != `{"tx":"[TX_1]"}` {
		t.Fatalf("final = %+v, runs %v", final, tx.execs)
	}
	got := lastResult(t, p.requests()[1])
	var detail struct{ Field, Problem, Pattern string }
	if err := json.Unmarshal(got.Data, &detail); err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusError || got.Code != CodeInvalidArguments || got.Retry != RetryFixArguments ||
		detail.Field != "tx" || detail.Pattern != `^\[TX_[1-9][0-9]*\]$` || strings.Contains(string(got.Data), "0xabc") {
		t.Fatalf("result = %+v, detail %+v", got, detail)
	}
}

// When a budget ends, the model gets one last step with a notice, and no call of it runs.
func TestEngineBudgetEndsWithALastStep(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*Turn, *turnFixture)
		// script is the model's answers until the last step.
		script []scriptStep
		reads  int
	}{
		{"model steps", func(tr *Turn, _ *turnFixture) { tr.MaxModelSteps = 2 },
			[]scriptStep{toolDecision("wallet_overview", `{}`), toolDecision("explain_tx", `{"tx":"[TX_1]"}`)}, 2},
		{"tool calls", func(tr *Turn, _ *turnFixture) { tr.MaxToolCalls = 1 },
			[]scriptStep{callsDecision(call("wallet_overview", `{}`), call("explain_tx", `{"tx":"[TX_1]"}`))}, 1},
		{"time", func(tr *Turn, f *turnFixture) {
			tr.TurnTimeout = time.Minute
			step := tr.Step
			tr.Step = func(ctx context.Context, req model.Request, onText func(string)) (model.Outcome, error) {
				out, err := step(ctx, req, onText)
				f.clock.advance(2 * time.Minute)
				return out, err
			}
		}, []scriptStep{toolDecision("wallet_overview", `{}`)}, 0},
	} {
		for _, lastText := range []string{"Here is what I found.", ""} {
			t.Run(tc.name+" text="+lastText, func(t *testing.T) {
				f := newTurnFixture(t)
				read, tx := readTool(), patternTool()
				last := toolDecision("wallet_overview", `{}`)
				last.out.Text = lastText
				p := newScripted(append(append([]scriptStep{}, tc.script...), last)...)
				tr := f.start(t, "conv-a", p, nil)
				tr.Catalog = Catalog{read, tx}
				tc.setup(&tr, f)
				final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)

				reqs := p.requests()
				if len(reqs) != len(tc.script)+1 || read.runs()+tx.runs() != tc.reads {
					t.Fatalf("%d requests, %d runs; final %+v", len(reqs), read.runs()+tx.runs(), final)
				}
				h := reqs[len(reqs)-1].History
				if notice := h[len(h)-1]; notice.Role != model.RoleUser || notice.Text != budgetNotice {
					t.Fatalf("last step history ends with %+v", notice)
				}
				if len(reqs[len(reqs)-1].Catalog) != 2 {
					t.Fatal("the last step changed the tool list")
				}
				_, steps := f.turn(t, "conv-a", tr.ID)
				tools := toolSteps(steps)
				if got := resultOf(t, tools[len(tools)-1]); got.Status != StatusNotRun || got.Code != CodeBudgetEnded {
					t.Fatalf("call of the last step = %+v", got)
				}
				if lastText != "" {
					if final.State != store.TurnAnswered || final.Text != lastText {
						t.Fatalf("final = %+v", final)
					}
					return
				}
				if final.State != store.TurnFailed || final.Code != CodeBudget {
					t.Fatalf("final = %+v; a last step with no text is a hard stop", final)
				}
			})
		}
	}
}

func TestEngineLoopGuard(t *testing.T) {
	t.Run("a call repeated with the same result does not run again", func(t *testing.T) {
		f := newTurnFixture(t)
		read := readTool()
		again := toolDecision("wallet_overview", `{}`)
		p := newScripted(again, toolDecision("wallet_overview", ` { } `), again, scriptStep{chunks: []string{"Done."}})
		tr := f.start(t, "conv-a", p, nil)
		tr.Catalog = Catalog{read}
		final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
		if final.State != store.TurnAnswered || read.runs() != 2 {
			t.Fatalf("final = %+v, runs %d", final, read.runs())
		}
		if got := lastResult(t, p.requests()[3]); got.Status != StatusNotRun || got.Code != CodeRepeatedCall {
			t.Fatalf("third call = %+v", got)
		}
	})

	t.Run("a run of failed calls pauses the tool", func(t *testing.T) {
		f := newTurnFixture(t)
		tx := patternTool()
		busy := Fail("network_busy", RetryLater, "The network is busy.")
		tx.res = &busy
		p := newScripted(
			toolDecision("explain_tx", `{"tx":"[TX_1]"}`),
			toolDecision("explain_tx", `{"tx":"[TX_2]"}`),
			toolDecision("explain_tx", `{"tx":"[TX_3]"}`),
			toolDecision("explain_tx", `{"tx":"[TX_4]"}`),
			scriptStep{chunks: []string{"The network is busy."}},
		)
		tr := f.start(t, "conv-a", p, nil)
		tr.Catalog = Catalog{tx}
		final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
		if final.State != store.TurnAnswered || tx.runs() != failLimit {
			t.Fatalf("final = %+v, runs %d", final, tx.runs())
		}
		if got := lastResult(t, p.requests()[4]); got.Status != StatusNotRun || got.Code != CodeToolPaused {
			t.Fatalf("call after the failures = %+v", got)
		}
	})

	t.Run("a run of refused dialogs pauses the tool", func(t *testing.T) {
		f := newTurnFixture(t)
		web := webTool()
		declined := Declined("The user declined to read the page.")
		web.res, web.webEvidence = &declined, false
		p := newScripted(
			toolDecision("fetch_page", `{"url":"[URL_1]"}`),
			toolDecision("fetch_page", `{"url":"[URL_2]"}`),
			toolDecision("fetch_page", `{"url":"[URL_3]"}`),
			toolDecision("fetch_page", `{"url":"[URL_4]"}`),
			scriptStep{chunks: []string{"I did not read the pages."}},
		)
		tr := f.start(t, "conv-a", p, nil)
		tr.Catalog = Catalog{web}
		final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
		if final.State != store.TurnAnswered || web.runs() != failLimit {
			t.Fatalf("final = %+v, runs %d", final, web.runs())
		}
		if got := lastResult(t, p.requests()[4]); got.Status != StatusNotRun || got.Code != CodeToolPaused {
			t.Fatalf("call after the refusals = %+v", got)
		}
	})
}

// The flags change after each call, so a call reads what an earlier call of the same step
// did. A draft of a step that also read a page would be saved in a turn that holds page text.
func TestEngineRulesHoldInsideOneStep(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second model.Call
		code          string
	}{
		{"draft after a fetch", call("fetch_page", `{"url":"[URL_1]"}`), call("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`), CodePageTextInTurn},
		{"search after a read", call("wallet_overview", `{}`), call("search", `{"query":"gas"}`), CodeSearchNotFirst},
		{"fetch after a draft", call("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`), call("fetch_page", `{"url":"[URL_1]"}`), CodeDraftInTurn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTurnFixture(t)
			tools := map[string]*fakeTool{"search": searchTool(), "fetch_page": webTool(), "wallet_overview": readTool(), "propose_transfer": proposeTool()}
			p := newScripted(callsDecision(tc.first, tc.second), scriptStep{out: model.Outcome{Text: "Done."}})
			tr := f.start(t, "conv-a", p, nil)
			tr.Catalog = Catalog{tools["search"], tools["fetch_page"], tools["wallet_overview"], tools["propose_transfer"]}
			NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
			got := lastResult(t, p.requests()[1])
			if got.Status != StatusDenied || got.Code != tc.code || tools[tc.second.Name].runs() != 0 {
				t.Fatalf("second call of the step = %+v, runs %d; want denied %s and no run", got, tools[tc.second.Name].runs(), tc.code)
			}
		})
	}
}

type finishStepFault struct {
	*store.Store
	kind store.StepKind
}

func (s finishStepFault) FinishStep(ctx context.Context, turnID string, step store.TurnStep) error {
	if step.Kind == s.kind {
		return errors.New("internal write failure")
	}
	return s.Store.FinishStep(ctx, turnID, step)
}

func TestEngineStopsOnStepFinishFailure(t *testing.T) {
	for _, tc := range []struct {
		kind           store.StepKind
		wantExecutions int
	}{
		{store.StepModel, 0},
		{store.StepTool, 1},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			f := newTurnFixture(t)
			tool := readTool()
			p := newScripted(toolDecision(tool.Name(), "{}"), scriptStep{out: model.Outcome{Text: "No tool result should reach this request."}})
			tr := f.start(t, "conv-a", p, nil)
			tr.Catalog = Catalog{tool}
			final := NewEngine(finishStepFault{Store: f.st, kind: tc.kind}, f.clock.Now).Run(context.Background(), tr)
			if final.Code != CodeHistoryWrite || final.WriteFailures != 1 || len(p.requests()) != 1 || tool.runs() != tc.wantExecutions {
				t.Fatalf("executions = %d, model calls = %d, final %+v", tool.runs(), len(p.requests()), final)
			}
		})
	}
}

func TestEngineDoesNotPublishAnUnsavedProposal(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(toolDecision("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`), scriptStep{chunks: []string{"Draft ready."}})
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{proposeTool()}
	final := NewEngine(&faultyStore{Store: f.st, failFinish: true}, f.clock.Now).Run(context.Background(), tr)
	if final.State == store.TurnProposed || final.OutcomeJSON != "" || final.Code != CodeHistoryWrite || !final.FinalWriteFailed {
		t.Fatalf("final = %+v", final)
	}
}

// A draft is saved before the turn's last step; a stop or a model failure after it still
// ends the turn proposed, so the draft reaches review.
func TestEngineDraftSurvivesALaterFailure(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(toolDecision("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`), scriptStep{err: errors.New("provider down")})
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{proposeTool()}
	tr.ProposalText = func() string { return "Payment proposal for user review." }
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnProposed || final.Status != store.StatusError || final.Code != "provider_error" ||
		final.Text != "Payment proposal for user review." {
		t.Fatalf("final = %+v", final)
	}
}

func TestEngineReplaysOnlySafeRecoveryDataAndConditionallyLocksProposals(t *testing.T) {
	for _, lock := range []bool{false, true} {
		name := "leave proposals eligible"
		if lock {
			name = "lock proposals"
		}
		t.Run(name, func(t *testing.T) {
			f := newTurnFixture(t)
			proposal := proposeTool()
			res := RecoverableError{Code: "MISSING_FIELD", Data: map[string]string{"field": "asset"}, DisableProposals: lock}.Result()
			proposal.res = &res
			p := newScripted(toolDecision(proposal.Name(), `{"to":"[ADDR_1]","amount":"0.1"}`),
				toolDecision(proposal.Name(), `{"to":"[ADDR_1]","amount":"0.2"}`),
				scriptStep{out: model.Outcome{Text: "Which asset?"}})
			tr := f.start(t, "conv-a", p, nil)
			tr.Catalog, tr.Environment = Catalog{proposal, readTool()}, "Mode: Prepare"
			final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)

			want := `{"status":"error","code":"MISSING_FIELD","retry":"fix_arguments","data":{"field":"asset"}}`
			if lock {
				want = `{"status":"error","code":"MISSING_FIELD","retry":"never","data":{"field":"asset"}}`
			}
			rec, steps := f.turn(t, "conv-a", tr.ID)
			if final.State != store.TurnAnswered || final.Text != "Which asset?" || len(steps) != 5 ||
				steps[1].Outcome != string(StatusError) || steps[1].Code != "MISSING_FIELD" || steps[1].ResultJSON != want {
				t.Fatalf("final = %+v, steps = %+v", final, steps)
			}
			if rec.ScreenedUserText != "What is gas?" {
				t.Fatalf("stored user text = %q", rec.ScreenedUserText)
			}
			second := resultOf(t, steps[3])
			if lock != (second.Status == StatusDenied && second.Code == CodeDraftsOffInTurn) || lock == (proposal.runs() == 2) {
				t.Fatalf("second draft after the refusal = %+v, runs %d", second, proposal.runs())
			}
			reqs := p.requests()
			for _, req := range reqs {
				if req.History[0].Text != "What is gas?\n\nMode: Prepare" || req.System != reqs[0].System {
					t.Fatalf("context or prefix changed: %+v", req)
				}
			}
			history := reqs[1].History
			if len(history) != 3 || len(history[1].Calls) != 1 || history[2].Role != model.RoleTool ||
				history[1].Calls[0].ID != history[2].CallID || string(history[2].Result) != want {
				t.Fatalf("replayed history = %+v", history)
			}
		})
	}
}

func TestEngineRejectsACallReturnedAfterModelDeadline(t *testing.T) {
	f := newTurnFixture(t)
	read := readTool()
	tr := f.start(t, "conv-a", newScripted(), nil)
	tr.CallTimeout = 10 * time.Millisecond
	tr.Catalog = Catalog{read}
	tr.Classify = func(err error) (string, string) {
		if errors.Is(err, context.DeadlineExceeded) {
			return "timeout", "Model deadline elapsed."
		}
		return "unexpected", "Unexpected model error."
	}
	calls := 0
	tr.Step = func(ctx context.Context, _ model.Request, _ func(string)) (model.Outcome, error) {
		calls++
		if calls > 1 {
			return model.Outcome{Text: "unexpected follow-up"}, nil
		}
		<-ctx.Done()
		return toolDecision(read.Name(), "{}").out, nil
	}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	_, steps := f.turn(t, "conv-a", tr.ID)
	if final.Code != "timeout" || read.runs() != 0 || len(steps) != 1 || steps[0].Outcome != outcomeError {
		t.Fatalf("executions = %d, steps = %+v, final %+v", read.runs(), steps, final)
	}
}

type cancelOnAppendStore struct {
	*store.Store
	cancel context.CancelFunc
}

func (s cancelOnAppendStore) AppendStep(ctx context.Context, turnID string, step store.TurnStep) error {
	err := s.Store.AppendStep(ctx, turnID, step)
	s.cancel()
	return err
}

func TestEngineSkipsProviderIfCanceledDuringStepAppend(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(scriptStep{out: model.Outcome{Text: "unexpected model call"}})
	tr := f.start(t, "conv-a", p, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	final := NewEngine(cancelOnAppendStore{Store: f.st, cancel: cancel}, f.clock.Now).Run(ctx, tr)
	_, steps := f.turn(t, "conv-a", tr.ID)
	if final.State != store.TurnStopped || len(p.requests()) != 0 || len(steps) != 1 || steps[0].Outcome != outcomeStopped {
		t.Fatalf("model calls = %d, steps = %+v, final = %+v", len(p.requests()), steps, final)
	}
}

// A web call that returns no page text leaves the turn untainted: a later draft runs.
func TestEngineDeclinedWebAttemptsLeaveTheTurnUntainted(t *testing.T) {
	f := newTurnFixture(t)
	web, proposal := webTool(), proposeTool()
	declined := Declined("The user declined to read the page.")
	web.res, web.webEvidence = &declined, false
	p := newScripted(toolDecision(web.Name(), `{"url":"[URL_1]"}`), toolDecision(proposal.Name(), `{"to":"[ADDR_1]","amount":"0.1"}`),
		scriptStep{out: model.Outcome{Text: "Draft ready."}})
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{web, proposal}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	rec, _ := f.turn(t, "conv-a", tr.ID)
	if final.Tainted || rec.Tainted || final.State != store.TurnProposed || proposal.runs() != 1 {
		t.Fatalf("final = %+v, persisted taint %t, drafts %d", final, rec.Tainted, proposal.runs())
	}
	if got := lastResult(t, p.requests()[1]); got.Status != StatusDeclined {
		t.Fatalf("declined fetch = %+v", got)
	}
}

// After page text entered the turn a draft is denied, never run, and the turn goes on;
// a read still runs.
func TestEngineDeniesADraftAfterPageText(t *testing.T) {
	f := newTurnFixture(t)
	web, proposal, read := webTool(), proposeTool(), readTool()
	p := newScripted(
		toolDecision(web.Name(), `{"url":"[URL_1]"}`),
		toolDecision(proposal.Name(), `{"to":"[ADDR_1]","amount":"0.1"}`),
		toolDecision(read.Name(), `{}`),
		scriptStep{out: model.Outcome{Text: "Ask me again in a new message to pay."}},
	)
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{web, proposal, read}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || !final.Tainted || proposal.runs() != 0 || read.runs() != 1 {
		t.Fatalf("final = %+v, drafts %d, reads %d", final, proposal.runs(), read.runs())
	}
	if got := lastResult(t, p.requests()[2]); got.Status != StatusDenied || got.Code != CodePageTextInTurn || got.Message == "" {
		t.Fatalf("draft after page text = %+v", got)
	}
}

// A search runs only first in a turn; page text never follows a draft; a second draft
// runs in a later step while one_effect_in_a_step still bounds each step.
func TestEngineWebAndDraftRulesOfTheTurn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		first  model.Call
		second model.Call
		code   string
	}{
		{"search after page text", call("fetch_page", `{"url":"[URL_1]"}`), call("search", `{"query":"gas"}`), CodeSearchNotFirst},
		{"search after a search", call("search", `{"query":"gas"}`), call("search", `{"query":"fees"}`), CodeSearchNotFirst},
		{"search after a read", call("wallet_overview", `{}`), call("search", `{"query":"gas"}`), CodeSearchNotFirst},
		{"fetch after a draft", call("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`), call("fetch_page", `{"url":"[URL_1]"}`), CodeDraftInTurn},
		{"second draft in a later step", call("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`), call("propose_transfer", `{"to":"[ADDR_1]","amount":"0.2"}`), ""},
		{"search first", call("search", `{"query":"gas"}`), call("wallet_overview", `{}`), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTurnFixture(t)
			search, web, read, propose := searchTool(), webTool(), readTool(), proposeTool()
			// Each call in its own step, so the rule reads the flags the first call set.
			p := newScripted(callsDecision(tc.first), callsDecision(tc.second), scriptStep{out: model.Outcome{Text: "Done."}})
			tr := f.start(t, "conv-a", p, nil)
			tr.Catalog = Catalog{search, web, read, propose}
			NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
			got := lastResult(t, p.requests()[2])
			if tc.code == "" {
				if got.Status != StatusOK {
					t.Fatalf("second call = %+v", got)
				}
				return
			}
			if got.Status != StatusDenied || got.Code != tc.code {
				t.Fatalf("second call = %+v, want denied %s", got, tc.code)
			}
		})
	}
}

// With Explain only on, a call with an effect is denied explain_only and never runs, the
// turn goes on, and a read still runs.
func TestEngineExplainOnlyDeniesEffects(t *testing.T) {
	f := newTurnFixture(t)
	proposal, read := proposeTool(), readTool()
	p := newScripted(
		toolDecision(proposal.Name(), `{"to":"[ADDR_1]","amount":"0.1"}`),
		toolDecision(read.Name(), `{}`),
		scriptStep{out: model.Outcome{Text: "Explain only is on, so I made no draft."}},
	)
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{proposal, read}
	tr.ExplainOnly = true
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || proposal.runs() != 0 || read.runs() != 1 {
		t.Fatalf("final = %+v, drafts %d, reads %d", final, proposal.runs(), read.runs())
	}
	if got := lastResult(t, p.requests()[1]); got.Status != StatusDenied || got.Code != CodeExplainOnly || got.Message == "" {
		t.Fatalf("draft under explain only = %+v", got)
	}
}

// Only a result marked DraftSaved ends the turn proposed. A tool with a draft effect whose
// result is not marked, such as a discard, leaves the turn free to save one draft after it.
func TestEngineOnlyAMarkedResultIsADraft(t *testing.T) {
	f := newTurnFixture(t)
	proposal := proposeTool()
	discard := &fakeTool{
		name: "discard", spec: proposal.spec,
		params: json.RawMessage(`{"type":"object","properties":{"ref":{"type":"string"}},"required":["ref"],"additionalProperties":false}`),
		result: json.RawMessage(`{"discarded":"D1"}`),
	}
	p := newScripted(
		toolDecision(discard.Name(), `{"ref":"D1"}`),
		toolDecision(proposal.Name(), `{"to":"[ADDR_1]","amount":"0.2"}`),
		scriptStep{out: model.Outcome{Text: "I replaced the draft."}},
	)
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{discard, proposal}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnProposed || discard.runs() != 1 || proposal.runs() != 1 || final.OutcomeJSON != string(proposal.result) {
		t.Fatalf("final = %+v, discards %d, drafts %d", final, discard.runs(), proposal.runs())
	}

	g := newTurnFixture(t)
	only := &fakeTool{name: "discard", spec: proposal.spec, params: discard.params, result: discard.result}
	q := newScripted(toolDecision(only.Name(), `{"ref":"D1"}`), scriptStep{out: model.Outcome{Text: "Discarded."}})
	tq := g.start(t, "conv-a", q, nil)
	tq.Catalog = Catalog{only}
	if final := NewEngine(g.st, g.clock.Now).Run(context.Background(), tq); final.State != store.TurnAnswered {
		t.Fatalf("a turn that only discarded = %+v", final)
	}
}

// A turn's budgets rise to its web budgets once page text entered it, and never fall below
// the plain budgets; a turn that reads no page, or whose fetch was declined, keeps them.
func TestWebTurnsGetTheWebBudget(t *testing.T) {
	for _, tc := range []struct {
		plain, web int
		pageText   bool
		want       int
	}{
		{0, 0, false, DefaultMaxModelSteps},
		{0, 24, false, DefaultMaxModelSteps},
		{0, 24, true, 24},
		{0, 0, true, DefaultMaxModelSteps},
		{5, 10, true, 10},
		{30, 10, true, 30},
	} {
		if got := budget(tc.plain, DefaultMaxModelSteps, tc.web, tc.pageText); got != tc.want {
			t.Errorf("budget(%d, web %d, pageText %v) = %d, want %d", tc.plain, tc.web, tc.pageText, got, tc.want)
		}
	}

	for _, kind := range []string{"no fetch", "fetch", "declined fetch"} {
		fetch := kind == "fetch"
		f := newTurnFixture(t)
		web, read := webTool(), readTool()
		first := toolDecision("wallet_overview", `{}`)
		if kind != "no fetch" {
			first = toolDecision(web.Name(), `{"url":"[URL_1]"}`)
		}
		if kind == "declined fetch" {
			declined := Declined("The user declined to read the page.")
			web.res, web.webEvidence = &declined, false
		}
		p := newScripted(first, toolDecision("wallet_overview", `{"a":1}`), toolDecision("wallet_overview", `{"a":2}`),
			scriptStep{out: model.Outcome{Text: "Done."}})
		tr := f.start(t, "conv-a", p, nil)
		tr.Catalog = Catalog{web, read}
		tr.MaxModelSteps, tr.WebMaxModelSteps = 2, 4
		final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
		reqs := p.requests()
		notice := false
		for _, m := range reqs[len(reqs)-1].History {
			notice = notice || m.Text == budgetNotice
		}
		// Without a page the turn ends after its second step with the budget notice; with a
		// page it runs all four steps and answers.
		if fetch && (final.State != store.TurnAnswered || final.Text != "Done." || len(reqs) != 4 || notice) {
			t.Fatalf("%s: final %+v, %d requests, notice %v", kind, final, len(reqs), notice)
		}
		if !fetch && (len(reqs) != 3 || !notice) {
			t.Fatalf("%s: final %+v, %d requests, notice %v", kind, final, len(reqs), notice)
		}
	}
}

type extractTool struct {
	*fakeTool
	extract func(context.Context, json.RawMessage) ([]Field, error)
}

func (e extractTool) ExtractFields(ctx context.Context, args json.RawMessage) ([]Field, error) {
	return e.extract(ctx, args)
}

// FieldExtractor passes semantic fields to Decide and PolicyTrace before Exec runs.
func TestEngineFieldExtractorEnforcesTrifectaAndTracesFields(t *testing.T) {
	f := newTurnFixture(t)
	web := webTool()
	extractor := extractTool{
		fakeTool: web,
		extract: func(_ context.Context, raw json.RawMessage) ([]Field, error) {
			var args struct{ URL string }
			_ = json.Unmarshal(raw, &args)
			if args.URL == "[URL_1]" {
				return []Field{{Name: "url", Role: RoleURL, Origin: OriginUser, Authority: AuthUser, InRequest: true}}, nil
			}
			return []Field{{Name: "url", Role: RoleURL, Origin: OriginPage, Authority: AuthUntrusted}}, nil
		},
	}
	p := newScripted(
		toolDecision("fetch_page", `{"url":"[EXT_URL_1]"}`),
		toolDecision("fetch_page", `{"url":"[URL_1]"}`),
		scriptStep{out: model.Outcome{Text: "Read user link only."}},
	)
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{extractor}
	tr.ConvPrivate, tr.ConvUntrusted = true, true
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || !final.ConvPrivate || !final.ConvUntrusted || web.runs() != 1 {
		t.Fatalf("final = %+v, runs = %d", final, web.runs())
	}
	reqs := p.requests()
	if denied := lastResult(t, reqs[1]); denied.Status != StatusDenied || denied.Code != CodeTrifectaEgress {
		t.Fatalf("external url under trifecta = %+v, want denied %s", denied, CodeTrifectaEgress)
	}
	if okRes := lastResult(t, reqs[2]); okRes.Status != StatusOK {
		t.Fatalf("user url under trifecta = %+v, want ok", okRes)
	}
	diags, err := f.st.ListStepDiagnostics(context.Background(), tr.ID)
	if err != nil {
		t.Fatal(err)
	}
	checkClosedTrace(t, diags[2].PolicyTraceJSON)
	trDenied := decodeTrace(t, diags[2].PolicyTraceJSON)
	if trDenied.Policy == nil || len(trDenied.Policy.Fields) != 1 || trDenied.Policy.Fields[0].Origin != "page" || trDenied.Policy.Fields[0].Authority != "untrusted" {
		t.Fatalf("denied trace fields = %+v", trDenied.Policy)
	}
	checkClosedTrace(t, diags[4].PolicyTraceJSON)
	trOK := decodeTrace(t, diags[4].PolicyTraceJSON)
	if trOK.Policy == nil || len(trOK.Policy.Fields) != 1 || trOK.Policy.Fields[0].Origin != "user" || trOK.Policy.Fields[0].Authority != "user" {
		t.Fatalf("allowed trace fields = %+v", trOK.Policy)
	}
}

// Discarding the turn's only draft clears Drafted (ending TurnAnswered instead of
// TurnProposed); discarding and saving a revised draft ends TurnProposed with the new draft.
func TestEngineDraftDiscardAndRevisionLifecycle(t *testing.T) {
	discardTool := func() *fakeTool {
		return &fakeTool{
			name:   "discard_draft",
			spec:   Spec{Reads: ReadsPrivate, Egress: EgressResolved, Effect: EffectDraft},
			params: json.RawMessage(`{"type":"object","properties":{"draft":{"type":"string"}},"required":["draft"],"additionalProperties":false}`),
			res:    &Result{Status: StatusOK, Data: json.RawMessage(`{"discarded":"D1"}`), DraftDiscarded: true},
		}
	}

	// Case 1: save then discard -> ends TurnAnswered, not TurnProposed.
	f1 := newTurnFixture(t)
	prop1, disc1 := proposeTool(), discardTool()
	p1 := newScripted(
		toolDecision("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`),
		toolDecision("discard_draft", `{"draft":"D1"}`),
		scriptStep{out: model.Outcome{Text: "Cancelled the draft."}},
	)
	tr1 := f1.start(t, "conv-a", p1, nil)
	tr1.Catalog = Catalog{prop1, disc1}
	fin1 := NewEngine(f1.st, f1.clock.Now).Run(context.Background(), tr1)
	if fin1.State != store.TurnAnswered || fin1.OutcomeJSON != "" {
		t.Fatalf("draft+discard final = %+v, want TurnAnswered with empty outcome", fin1)
	}

	// Case 2: save -> discard -> revised save -> ends TurnProposed.
	f2 := newTurnFixture(t)
	prop2, disc2 := proposeTool(), discardTool()
	p2 := newScripted(
		toolDecision("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`),
		toolDecision("discard_draft", `{"draft":"D1"}`),
		toolDecision("propose_transfer", `{"to":"[ADDR_1]","amount":"0.2"}`),
		scriptStep{out: model.Outcome{Text: "Prepared revised draft."}},
	)
	tr2 := f2.start(t, "conv-b", p2, nil)
	tr2.Catalog = Catalog{prop2, disc2}
	fin2 := NewEngine(f2.st, f2.clock.Now).Run(context.Background(), tr2)
	if fin2.State != store.TurnProposed || prop2.runs() != 2 || disc2.runs() != 1 {
		t.Fatalf("draft+discard+draft final = %+v (prop=%d, disc=%d)", fin2, prop2.runs(), disc2.runs())
	}

	// Case 3: save D1, save D2, discard D2 -> ends TurnProposed with D1's outcome JSON (not discarded D2).
	f3 := newTurnFixture(t)
	prop3 := &seqDraftTool{params: proposeTool().Params()}
	disc3 := &fakeTool{
		name:   "discard_draft",
		spec:   Spec{Reads: ReadsPrivate, Egress: EgressResolved, Effect: EffectDraft},
		params: json.RawMessage(`{"type":"object","properties":{"draft":{"type":"string"}},"required":["draft"],"additionalProperties":false}`),
		res:    &Result{Status: StatusOK, Data: json.RawMessage(`{"discarded":"D2"}`), DraftDiscarded: true, DraftID: "D2"},
	}
	p3 := newScripted(
		toolDecision("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`),
		toolDecision("propose_transfer", `{"to":"[ADDR_1]","amount":"0.2"}`),
		toolDecision("discard_draft", `{"draft":"D2"}`),
		scriptStep{out: model.Outcome{Text: "Kept D1."}},
	)
	tr3 := f3.start(t, "conv-c", p3, nil)
	tr3.Catalog = Catalog{prop3, disc3}
	fin3 := NewEngine(f3.st, f3.clock.Now).Run(context.Background(), tr3)
	if fin3.State != store.TurnProposed || fin3.OutcomeJSON != `{"draft":"D1"}` {
		t.Fatalf("multi-draft partial discard final = %+v, want TurnProposed with D1 outcome", fin3)
	}
}

type seqDraftTool struct {
	params json.RawMessage
	n      int
}

func (s *seqDraftTool) Name() string            { return "propose_transfer" }
func (s *seqDraftTool) Description() string     { return "propose" }
func (s *seqDraftTool) Params() json.RawMessage { return s.params }
func (s *seqDraftTool) Spec() Spec {
	return Spec{Reads: ReadsPrivate, Egress: EgressResolved, Effect: EffectDraft}
}
func (s *seqDraftTool) Exec(_ context.Context, _ model.Call) (Result, error) {
	s.n++
	id := fmt.Sprintf("D%d", s.n)
	return Result{Status: StatusOK, Data: json.RawMessage(`{"draft":"` + id + `"}`), DraftSaved: true, DraftID: id}, nil
}

// A FieldExtractor returning RecoverableError{DisableProposals: true} records GateTool and
// turns drafts off for the rest of the turn.
func TestEngineFieldExtractorRecoverableErrorDisablesDrafts(t *testing.T) {
	f := newTurnFixture(t)
	prop := proposeTool()
	calls := 0
	failing := extractTool{
		fakeTool: prop,
		extract: func(_ context.Context, _ json.RawMessage) ([]Field, error) {
			calls++
			if calls == 1 {
				return nil, RecoverableError{Code: "recipient_lookalike", DisableProposals: true, Data: "Refused."}
			}
			return []Field{{Name: "to", Role: RoleRecipient, Origin: OriginUser, Authority: AuthUser}}, nil
		},
	}
	p := newScripted(
		toolDecision("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`),
		toolDecision("propose_transfer", `{"to":"[ADDR_1]","amount":"0.2"}`),
		scriptStep{out: model.Outcome{Text: "Stopped."}},
	)
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{failing}
	NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	reqs := p.requests()
	if got := lastResult(t, reqs[2]); got.Status != StatusDenied || got.Code != CodeDraftsOffInTurn {
		t.Fatalf("second draft after DisableProposals = %+v, want denied %s", got, CodeDraftsOffInTurn)
	}
	diags, err := f.st.ListStepDiagnostics(context.Background(), tr.ID)
	if err != nil {
		t.Fatal(err)
	}
	tr1 := decodeTrace(t, diags[2].PolicyTraceJSON)
	if tr1.Gate != GateTool || tr1.Ran || !tr1.FlagsAfter.DraftsOff {
		t.Fatalf("extractor error trace = %+v, want GateTool, Ran=false, DraftsOff=true", tr1)
	}
}

type publicOrPrivateReadTool struct {
	params json.RawMessage
}

func (t *publicOrPrivateReadTool) Name() string            { return "market_or_account_read" }
func (t *publicOrPrivateReadTool) Description() string     { return "read" }
func (t *publicOrPrivateReadTool) Params() json.RawMessage { return t.params }
func (t *publicOrPrivateReadTool) Spec() Spec {
	return Spec{Reads: ReadsPrivate, Egress: EgressResolved}
}
func (t *publicOrPrivateReadTool) Exec(ctx context.Context, call model.Call) (Result, error) {
	var args struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(call.Args, &args)
	if args.Kind == "public" {
		MarkPublicRead(ctx)
	}
	return OK(json.RawMessage(`{"kind":"` + args.Kind + `"}`)), nil
}

// MarkPublicRead prevents a ReadsPrivate tool from tainting PrivateRead or ConvPrivate on
// strictly public market reads, while private calls on the same tool still taint both.
func TestEngineMarkPublicReadDoesNotSetPrivateTaint(t *testing.T) {
	readTool := &publicOrPrivateReadTool{
		params: json.RawMessage(`{"type":"object","properties":{"kind":{"type":"string"}},"required":["kind"],"additionalProperties":false}`),
	}
	searchTool := &fakeTool{
		name:   "web_search",
		spec:   Spec{Ingests: true, Egress: EgressFreeText},
		params: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
		res:    &Result{Status: StatusOK, Data: json.RawMessage(`{"hits":1}`)},
	}

	// Public read in a conversation with prior untrusted text does NOT set ConvPrivate,
	// so web_search remains allowed (no trifecta_egress, no search_not_first).
	f1 := newTurnFixture(t)
	p1 := newScripted(
		toolDecision("market_or_account_read", `{"kind":"public"}`),
		toolDecision("web_search", `{"query":"best uniswap pool"}`),
		scriptStep{out: model.Outcome{Text: "Compared pools."}},
	)
	tr1 := f1.start(t, "conv-a", p1, nil)
	tr1.Catalog = Catalog{readTool, searchTool}
	tr1.ConvUntrusted = true
	fin1 := NewEngine(f1.st, f1.clock.Now).Run(context.Background(), tr1)
	if fin1.State != store.TurnAnswered || fin1.ConvPrivate || !fin1.ConvUntrusted || searchTool.runs() != 1 {
		t.Fatalf("public read + search final = %+v, search runs = %d", fin1, searchTool.runs())
	}

	// Private read on the same tool sets PrivateRead and ConvPrivate, so web_search is denied
	// with trifecta_egress when ConvUntrusted is true.
	f2 := newTurnFixture(t)
	searchTool2 := &fakeTool{
		name:   "web_search",
		spec:   Spec{Ingests: true, Egress: EgressFreeText},
		params: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
		res:    &Result{Status: StatusOK, Data: json.RawMessage(`{"hits":1}`)},
	}
	p2 := newScripted(
		toolDecision("market_or_account_read", `{"kind":"private"}`),
		toolDecision("web_search", `{"query":"leak"}`),
		scriptStep{out: model.Outcome{Text: "Stopped."}},
	)
	tr2 := f2.start(t, "conv-b", p2, nil)
	tr2.Catalog = Catalog{readTool, searchTool2}
	tr2.ConvUntrusted = true
	fin2 := NewEngine(f2.st, f2.clock.Now).Run(context.Background(), tr2)
	if fin2.State != store.TurnAnswered || !fin2.ConvPrivate || !fin2.ConvUntrusted || searchTool2.runs() != 0 {
		t.Fatalf("private read + search final = %+v, search runs = %d", fin2, searchTool2.runs())
	}
	if got := lastResult(t, p2.requests()[2]); got.Status != StatusDenied || got.Code != CodeTrifectaEgress {
		t.Fatalf("search after private read under untrusted = %+v, want denied %s", got, CodeTrifectaEgress)
	}

	// PolicyTrace records PublicRead=true even when an earlier private read already set PrivateRead.
	f3 := newTurnFixture(t)
	p3 := newScripted(
		toolDecision("market_or_account_read", `{"kind":"private"}`),
		toolDecision("market_or_account_read", `{"kind":"public"}`),
		scriptStep{out: model.Outcome{Text: "Done."}},
	)
	tr3 := f3.start(t, "conv-c", p3, nil)
	tr3.Catalog = Catalog{readTool}
	NewEngine(f3.st, f3.clock.Now).Run(context.Background(), tr3)
	diags3, err := f3.st.ListStepDiagnostics(context.Background(), tr3.ID)
	if err != nil {
		t.Fatal(err)
	}
	checkClosedTrace(t, diags3[2].PolicyTraceJSON)
	checkClosedTrace(t, diags3[4].PolicyTraceJSON)
	privTrace := decodeTrace(t, diags3[2].PolicyTraceJSON)
	pubTrace := decodeTrace(t, diags3[4].PolicyTraceJSON)
	if privTrace.PublicRead || !pubTrace.PublicRead {
		t.Fatalf("traces public_read: private=%t, public=%t (want false, true)", privTrace.PublicRead, pubTrace.PublicRead)
	}
}
