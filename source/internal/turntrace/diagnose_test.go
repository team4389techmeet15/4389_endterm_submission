package turntrace

import (
	"reflect"
	"strings"
	"testing"

	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

func modelStepRow(n int, outcome, code string) store.TurnStep {
	return store.TurnStep{N: n, Kind: store.StepModel, Outcome: outcome, Code: code, StartedMs: int64(n), EndedMs: int64(n)}
}

func toolStepRow(n int, tool, outcome, code string) store.TurnStep {
	return store.TurnStep{N: n, Kind: store.StepTool, Tool: tool, Outcome: outcome, Code: code, StartedMs: int64(n), EndedMs: int64(n)}
}

func sig(step int, tool, code, class string) Signal {
	s := Signal{Tool: tool, Code: code, Class: class}
	if step > 0 {
		s.Step = &step
	}
	return s
}

func TestDiagnosisSignals(t *testing.T) {
	snap := testSnapshot(t)
	bad := *snap
	bad.SystemPrompt = "another prompt"
	gateTrace := func(tool, gate string) map[int]store.StepDiagnostics {
		return map[int]store.StepDiagnostics{1: {PolicyTraceJSON: traceJSON(t, tool, gate, "", nil)}}
	}
	for _, tc := range []struct {
		name    string
		rows    Rows
		class   string
		signals []Signal
	}{
		{name: "none", rows: Rows{Steps: []store.TurnStep{modelStepRow(1, "reply", "")}}, class: ClassNone, signals: []Signal{}},
		{name: "turn history write", rows: Rows{Turn: store.TurnRecord{OutcomeCode: turn.CodeHistoryWrite}}, class: ClassHarness,
			signals: []Signal{sig(0, "", turn.CodeHistoryWrite, ClassHarness)}},
		{name: "turn tool failed", rows: Rows{Turn: store.TurnRecord{OutcomeCode: turn.CodeToolFailed}}, class: ClassHarness,
			signals: []Signal{sig(0, "", turn.CodeToolFailed, ClassHarness)}},
		{name: "reply screen on a model step is not a provider failure",
			rows:  Rows{Turn: store.TurnRecord{OutcomeCode: turn.CodeReplyScreen}, Steps: []store.TurnStep{modelStepRow(1, "error", turn.CodeReplyScreen)}},
			class: ClassHarness, signals: []Signal{sig(0, "", turn.CodeReplyScreen, ClassHarness), sig(1, "", turn.CodeReplyScreen, ClassHarness)}},
		{name: "tool code internal", rows: Rows{Steps: []store.TurnStep{toolStepRow(1, "x", "error", turn.CodeInternal)}}, class: ClassHarness,
			signals: []Signal{sig(1, Unknown, turn.CodeInternal, ClassHarness)}},
		{name: "snapshot that fails its hash", rows: Rows{Turn: store.TurnRecord{ConfigHash: snap.ConfigHash}, Snapshot: &bad}, class: ClassHarness,
			signals: []Signal{sig(0, "", CodeConfigUnverified, ClassHarness)}},
		{name: "provider error", rows: Rows{Steps: []store.TurnStep{modelStepRow(1, "error", "timeout")}}, class: ClassProvider,
			signals: []Signal{sig(1, "", "timeout", ClassProvider)}},
		{name: "retries", rows: Rows{Steps: []store.TurnStep{modelStepRow(1, "reply", "")}, StepDiag: map[int]store.StepDiagnostics{1: {RetryCount: iptr(2)}}},
			class: ClassProvider, signals: []Signal{sig(1, "", CodeRetried, ClassProvider)}},
		{name: "no retry is no signal", rows: Rows{Steps: []store.TurnStep{modelStepRow(1, "reply", "")}, StepDiag: map[int]store.StepDiagnostics{1: {RetryCount: iptr(0)}}},
			class: ClassNone, signals: []Signal{}},
		{name: "malformed", rows: Rows{Steps: []store.TurnStep{modelStepRow(1, "malformed", turn.CodeModelInvalid)}}, class: ClassModel,
			signals: []Signal{sig(1, "", turn.CodeModelInvalid, ClassModel)}},
		{name: "empty", rows: Rows{Steps: []store.TurnStep{modelStepRow(1, "empty", turn.CodeModelInvalid)}}, class: ClassModel,
			signals: []Signal{sig(1, "", turn.CodeModelInvalid, ClassModel)}},
		{name: "finish length", rows: Rows{Steps: []store.TurnStep{modelStepRow(1, "reply", "")}, StepDiag: map[int]store.StepDiagnostics{1: {FinishReason: "length"}}},
			class: ClassModel, signals: []Signal{sig(1, "", CodeFinishLength, ClassModel)}},
		{name: "turn budget", rows: Rows{Turn: store.TurnRecord{OutcomeCode: turn.CodeBudget}}, class: ClassModel,
			signals: []Signal{sig(0, "", turn.CodeBudget, ClassModel)}},
		{name: "policy by trace", rows: Rows{Steps: []store.TurnStep{toolStepRow(1, "draft_payment", "denied", turn.CodeExplainOnly)}, StepDiag: gateTrace("draft_payment", turn.GatePolicy)},
			class: ClassPolicy, signals: []Signal{sig(1, "draft_payment", turn.CodeExplainOnly, ClassPolicy)}},
		{name: "policy without a trace", rows: Rows{Steps: []store.TurnStep{toolStepRow(1, "draft_payment", "denied", turn.CodeSearchNotFirst)}},
			class: ClassPolicy, signals: []Signal{sig(1, Unknown, turn.CodeSearchNotFirst, ClassPolicy)}},
		{name: "tool error", rows: Rows{Steps: []store.TurnStep{toolStepRow(1, "get_balance", "error", "rpc_unavailable")}, StepDiag: gateTrace("get_balance", turn.GateTool)},
			class: ClassTool, signals: []Signal{sig(1, "get_balance", "rpc_unavailable", ClassTool)}},
		{name: "tool denied by the tool itself", rows: Rows{Steps: []store.TurnStep{toolStepRow(1, "get_balance", "denied", "not_allowed")}}, class: ClassTool,
			signals: []Signal{sig(1, Unknown, "not_allowed", ClassTool)}},
		{name: "tool ok is no signal", rows: Rows{Steps: []store.TurnStep{toolStepRow(1, "get_balance", "ok", "")}}, class: ClassNone, signals: []Signal{}},
		{name: "stopped", rows: Rows{Steps: []store.TurnStep{modelStepRow(1, "stopped", "")}}, class: ClassUser, signals: []Signal{sig(1, "", "stopped", ClassUser)}},
		{name: "declined", rows: Rows{Steps: []store.TurnStep{toolStepRow(1, "ask_user", "declined", "user_declined")}}, class: ClassUser,
			signals: []Signal{sig(1, Unknown, "user_declined", ClassUser)}},
		{name: "first class in table order wins, every signal listed",
			rows: Rows{Turn: store.TurnRecord{OutcomeCode: turn.CodeBudget}, Steps: []store.TurnStep{
				toolStepRow(1, "get_balance", "stopped", ""), modelStepRow(2, "error", "rate_limited"), toolStepRow(3, "fetch_page", "error", "fetch_failed"),
			}},
			class: ClassProvider,
			signals: []Signal{sig(0, "", turn.CodeBudget, ClassModel), sig(1, Unknown, "stopped", ClassUser),
				sig(2, "", "rate_limited", ClassProvider), sig(3, Unknown, "fetch_failed", ClassTool)}},
		{name: "a code that fails the token rule prints as other", rows: Rows{Steps: []store.TurnStep{toolStepRow(1, "get_balance", "error", "bad code")}},
			class: ClassTool, signals: []Signal{sig(1, Unknown, Other, ClassTool)}},
		{name: "an asked question is no signal", rows: Rows{Turn: store.TurnRecord{State: store.TurnAwaitingUser},
			Steps: []store.TurnStep{toolStepRow(1, "ask_user", "awaiting_user", "")}, StepDiag: gateTrace("ask_user", turn.GateTool)},
			class: ClassNone, signals: []Signal{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Build(tc.rows, Options{}).Diagnosis
			if d.Class != tc.class || !reflect.DeepEqual(d.Signals, tc.signals) {
				t.Fatalf("diagnosis = %s %+v, want %s %+v", d.Class, d.Signals, tc.class, tc.signals)
			}
		})
	}
	// Each engine code of a call that broke a loop or schema rule is a model signal.
	for code := range modelCodes {
		d := Build(Rows{Steps: []store.TurnStep{toolStepRow(1, "get_balance", "not_run", code)}}, Options{}).Diagnosis
		if d.Class != ClassModel || len(d.Signals) != 1 || d.Signals[0].Code != code {
			t.Errorf("code %s: diagnosis = %+v", code, d)
		}
	}
	// Each code of Decide is a policy signal, with or without a trace.
	for _, code := range []string{turn.CodePageTextInTurn, turn.CodeDraftsOffInTurn, turn.CodeSearchNotFirst,
		turn.CodeDraftInTurn, turn.CodeExplainOnly, turn.CodeQuestionDraft, turn.CodeQuestionPage, turn.CodeEventTurn} {
		d := Build(Rows{Steps: []store.TurnStep{toolStepRow(1, "get_balance", "denied", code)}}, Options{}).Diagnosis
		if d.Class != ClassPolicy || len(d.Signals) != 1 || d.Signals[0].Code != code {
			t.Errorf("code %s: diagnosis = %+v", code, d)
		}
	}
}

// The step of an interactive call that opened its question prints its outcome, not Other.
func TestAskedQuestionOutcome(t *testing.T) {
	tr := Build(Rows{Steps: []store.TurnStep{modelStepRow(1, "call", ""), toolStepRow(2, "ask_user", "awaiting_user", "")}}, Options{})
	if got := tr.Steps[1].Outcome; got != "awaiting_user" {
		t.Fatalf("outcome = %q", got)
	}
}

func TestDiagnosisRecovery(t *testing.T) {
	invalid := toolStepRow(2, "draft_payment", "error", turn.CodeInvalidArguments)
	for _, tc := range []struct {
		name  string
		rows  Rows
		want  string
		first *int
	}{
		{name: "recovered", want: RecoveryRecovered, first: iptr(2), rows: Rows{Turn: store.TurnRecord{State: store.TurnProposed}, Steps: []store.TurnStep{
			modelStepRow(1, "call", ""), invalid, modelStepRow(3, "call", ""), toolStepRow(4, "draft_payment", "ok", "")}}},
		{name: "recovered after a repeat", want: RecoveryRecovered, first: iptr(2), rows: Rows{Turn: store.TurnRecord{State: store.TurnFailed}, Steps: []store.TurnStep{
			invalid, toolStepRow(3, "draft_payment", "error", turn.CodeInvalidArguments), toolStepRow(4, "draft_payment", "ok", "")}}},
		{name: "repeated", want: RecoveryRepeated, first: iptr(2), rows: Rows{Turn: store.TurnRecord{State: store.TurnAnswered}, Steps: []store.TurnStep{
			invalid, toolStepRow(3, "get_balance", "ok", ""), toolStepRow(4, "draft_payment", "error", turn.CodeInvalidArguments)}}},
		{name: "moved on", want: RecoveryMovedOn, first: iptr(2), rows: Rows{Turn: store.TurnRecord{State: store.TurnAnswered}, Steps: []store.TurnStep{
			invalid, toolStepRow(3, "get_balance", "ok", ""), modelStepRow(4, "reply", "")}}},
		{name: "stalled on failure", want: RecoveryStalled, first: iptr(2), rows: Rows{Turn: store.TurnRecord{State: store.TurnFailed, OutcomeCode: turn.CodeModelInvalid},
			Steps: []store.TurnStep{invalid, modelStepRow(3, "malformed", turn.CodeModelInvalid)}}},
		{name: "stalled on the budget", want: RecoveryStalled, first: iptr(2), rows: Rows{Turn: store.TurnRecord{State: store.TurnStopped},
			Steps:    []store.TurnStep{invalid, modelStepRow(3, "stopped", "")},
			StepDiag: map[int]store.StepDiagnostics{3: {BudgetNotice: bptr(true)}}}},
		{name: "a stopped turn with no budget end has no value", want: "", first: iptr(2), rows: Rows{Turn: store.TurnRecord{State: store.TurnStopped},
			Steps: []store.TurnStep{invalid, modelStepRow(3, "stopped", "")}}},
		{name: "a provider signal is not one the model can act on", want: "", first: iptr(1), rows: Rows{Turn: store.TurnRecord{State: store.TurnFailed},
			Steps: []store.TurnStep{modelStepRow(1, "error", "timeout")}}},
		{name: "no signal", want: "", rows: Rows{Turn: store.TurnRecord{State: store.TurnAnswered}, Steps: []store.TurnStep{modelStepRow(1, "reply", "")}}},
		{name: "recovered by a question that opened", want: RecoveryRecovered, first: iptr(2), rows: Rows{Turn: store.TurnRecord{State: store.TurnAwaitingUser},
			Steps: []store.TurnStep{toolStepRow(2, "ask_user", "error", turn.CodeInvalidArguments), toolStepRow(4, "ask_user", "awaiting_user", "")}}},
		{name: "moved on to a question", want: RecoveryMovedOn, first: iptr(2), rows: Rows{Turn: store.TurnRecord{State: store.TurnAwaitingUser},
			Steps: []store.TurnStep{invalid, toolStepRow(4, "ask_user", "awaiting_user", "")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Build(tc.rows, Options{}).Diagnosis
			if d.Recovery != tc.want || !reflect.DeepEqual(d.FirstFailureStep, tc.first) {
				t.Fatalf("recovery = %q, first failure step %v; want %q, %v", d.Recovery, d.FirstFailureStep, tc.want, tc.first)
			}
		})
	}
}

func TestPrefixBreakReasons(t *testing.T) {
	broke := store.StepDiagnostics{PrefixBreakIndex: iptr(2), PrefixReusedBytes: iptr(10), BudgetNotice: bptr(false)}
	firstBroke := func(prior *PriorTurn) Rows {
		return Rows{Prior: prior, Steps: []store.TurnStep{modelStepRow(1, "reply", "")}, StepDiag: map[int]store.StepDiagnostics{1: broke}}
	}
	for _, tc := range []struct {
		name   string
		rows   Rows
		reason string
		signal bool
	}{
		{"no break", Rows{Prior: &PriorTurn{State: store.TurnAnswered, Tainted: true}, Steps: []store.TurnStep{modelStepRow(1, "reply", "")},
			StepDiag: map[int]store.StepDiagnostics{1: {PrefixReusedBytes: iptr(10)}}}, "", false},
		{"the previous request carried the budget notice", firstBroke(&PriorTurn{State: store.TurnAnswered, BudgetNotice: true}), BreakBudgetNotice, false},
		{"the previous turn holds page text", firstBroke(&PriorTurn{State: store.TurnAnswered, Tainted: true}), BreakTaintedPrior, false},
		{"the previous turn was interrupted", firstBroke(&PriorTurn{State: store.TurnInterrupted}), BreakUnfinishedPrior, false},
		{"the previous turn is still running", firstBroke(&PriorTurn{State: store.TurnRunning}), BreakUnfinishedPrior, false},
		{"a clean previous turn", firstBroke(&PriorTurn{State: store.TurnAnswered}), "", true},
		{"the previous turn ran with another config", firstBroke(&PriorTurn{State: store.TurnAnswered, ConfigHash: strings.Repeat("a", 64)}), BreakConfigChanged, false},
		{"page text comes before a config change", firstBroke(&PriorTurn{State: store.TurnAnswered, Tainted: true, ConfigHash: strings.Repeat("a", 64)}), BreakTaintedPrior, false},
		{"an unfinished turn comes before a config change", firstBroke(&PriorTurn{State: store.TurnInterrupted, ConfigHash: strings.Repeat("a", 64)}), BreakUnfinishedPrior, false},
		{"no previous turn", firstBroke(nil), "", true},
		{"a break inside the turn", Rows{Prior: &PriorTurn{State: store.TurnAnswered, Tainted: true},
			Steps:    []store.TurnStep{modelStepRow(1, "call", ""), toolStepRow(2, "get_balance", "ok", ""), modelStepRow(3, "reply", "")},
			StepDiag: map[int]store.StepDiagnostics{1: {BudgetNotice: bptr(false)}, 3: broke}}, "", true},
		{"a break after a step with the budget notice", Rows{
			Steps:    []store.TurnStep{modelStepRow(1, "call", ""), modelStepRow(2, "reply", "")},
			StepDiag: map[int]store.StepDiagnostics{1: {BudgetNotice: bptr(true)}, 2: broke}}, BreakBudgetNotice, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := Build(tc.rows, Options{})
			last := tr.Steps[len(tr.Steps)-1]
			if last.ModelStep.PrefixBreakReason != tc.reason {
				t.Fatalf("reason = %q, want %q", last.ModelStep.PrefixBreakReason, tc.reason)
			}
			unexpected := len(tr.Diagnosis.Signals) == 1 && tr.Diagnosis.Signals[0].Code == CodePrefixBreak && tr.Diagnosis.Class == ClassHarness
			if unexpected != tc.signal || (!tc.signal && len(tr.Diagnosis.Signals) != 0) {
				t.Fatalf("signals = %+v, want an unexpected break: %v", tr.Diagnosis.Signals, tc.signal)
			}
		})
	}
}
