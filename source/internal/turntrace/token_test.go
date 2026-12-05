package turntrace

import (
	"strings"
	"testing"

	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

func TestTokenRule(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"", ""},
		{"invalid_arguments", "invalid_arguments"},
		{"one_effect_in_a_step", "one_effect_in_a_step"},
		{"HISTORY_WRITE_FAILED", "HISTORY_WRITE_FAILED"},
		{"get_balance", "get_balance"},
		{"x402_payment_required", "x402_payment_required"},
		{"x402_no_budget", "x402_no_budget"},
		{"invalid_x402_budget", "invalid_x402_budget"},
		{"eip1898_unsupported", "eip1898_unsupported"},
		{"erc20_transfer", "erc20_transfer"},
		{strings.Repeat("a", 48), Other}, // a, all hex: a run of 48
		{strings.Repeat("z", 48), strings.Repeat("z", 48)},
		{strings.Repeat("z", 49), Other},
		{strings.Repeat("f", 31), strings.Repeat("f", 31)},
		{strings.Repeat("f", 32), Other},
		// A letter past f ends a hex run: runs of 31 and 15 in 48 characters pass.
		{"x" + strings.Repeat("abcd", 7) + "abcg" + strings.Repeat("e", 15), "x" + strings.Repeat("abcd", 7) + "abcg" + strings.Repeat("e", 15)},
		{"call_" + strings.Repeat("deadbeef", 4), Other},
		{"a1234", "a1234"},
		{"a12345", Other},
		{"a1234_5678", "a1234_5678"},
		{"amount_7654321000000000000", Other},
		{"7654321000000000000", Other},
		{"_code", Other},
		{"1code", Other},
		{"0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", Other},
		{"with space", Other},
		{"dash-ed", Other},
		{"dot.ted", Other},
		{"émoji", Other},
		{"a@b", Other},
	} {
		if got := token(tc.in); got != tc.want {
			t.Errorf("token(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// A tool name prints only when the catalog held it: the snapshot's catalog or, without a
// snapshot, a tool step that proves it, by a trace that says the tool is known or by the
// outcome ok, which only a tool that ran returns.
func TestToolNameNeedsTheCatalog(t *testing.T) {
	cat := newCatalog(testSnapshot(t), nil, nil)
	steps := []store.TurnStep{
		{N: 1, Kind: store.StepTool, Tool: "ran_tool", Outcome: "ok"},
		{N: 2, Kind: store.StepTool, Tool: "missing_tool", Outcome: "error", Code: turn.CodeUnknownTool},
		{N: 3, Kind: store.StepTool, Tool: "bad name", Outcome: "ok"},
		{N: 4, Kind: store.StepModel, Calls: []store.StepCall{{Name: "called_only"}}},
		{N: 5, Kind: store.StepTool, Tool: "traced_tool", Outcome: "error", Code: turn.CodeInvalidArguments},
		{N: 6, Kind: store.StepTool, Tool: "capped_tool", Outcome: "not_run", Code: turn.CodeTooManyCalls},
		{N: 7, Kind: store.StepTool, Tool: "budget_tool", Outcome: "not_run", Code: turn.CodeBudgetEnded},
		{N: 8, Kind: store.StepTool, Tool: "ended_tool", Outcome: "error", Code: "timeout"},
		{N: 9, Kind: store.StepTool, Tool: "stopped_tool", Outcome: "stopped"},
		{N: 10, Kind: store.StepTool, Tool: "unknown_traced", Outcome: "error", Code: turn.CodeUnknownTool},
	}
	traces := map[int]*turn.PolicyTrace{
		5:  {V: 1, Known: true, Gate: turn.GateSchema, Rule: turn.CodeInvalidArguments},
		6:  {V: 1, Known: false, Gate: turn.GateGuard, Rule: turn.CodeTooManyCalls},
		10: {V: 1, Known: false, Gate: turn.GateGuard, Rule: turn.CodeUnknownTool},
	}
	fromSteps := newCatalog(nil, steps, traces)
	for _, tc := range []struct {
		label      string
		cat        *catalog
		name, want string
	}{
		{"snapshot", cat, "get_balance", "get_balance"},
		{"snapshot", cat, "not_in_catalog", Unknown},
		{"snapshot", cat, "ran_tool", Unknown},
		{"snapshot", cat, "", Unknown},
		{"steps: a tool that returned ok", fromSteps, "ran_tool", "ran_tool"},
		{"steps: a trace that says known", fromSteps, "traced_tool", "traced_tool"},
		{"steps", fromSteps, "missing_tool", Unknown},
		{"steps", fromSteps, "called_only", Unknown},
		{"steps: the call cap answers before the catalog lookup", fromSteps, "capped_tool", Unknown},
		{"steps: the budget answers before the catalog lookup", fromSteps, "budget_tool", Unknown},
		{"steps: a step that ended on the context", fromSteps, "ended_tool", Unknown},
		{"steps: a stopped step", fromSteps, "stopped_tool", Unknown},
		{"steps: a trace that says unknown", fromSteps, "unknown_traced", Unknown},
		{"steps", fromSteps, "never_seen", Unknown},
		{"steps: a proven name still passes the token rule", fromSteps, "bad name", Other},
		{"steps", fromSteps, "", Unknown},
	} {
		if got := tc.cat.toolName(tc.name); got != tc.want {
			t.Errorf("toolName(%q) from %s = %q, want %q", tc.name, tc.label, got, tc.want)
		}
	}
	if got := fromSteps.stepToolName(steps[1]); got != Unknown {
		t.Errorf("a step answered unknown_tool prints %q", got)
	}
	if got := cat.stepToolName(store.TurnStep{Tool: "get_balance", Code: turn.CodeUnknownTool}); got != Unknown {
		t.Errorf("a step answered unknown_tool prints %q", got)
	}
}
