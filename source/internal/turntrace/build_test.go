package turntrace

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// The golden files pin the JSON field order that the Trace tab and cmd/inspect read.
func TestBuildMatchesGolden(t *testing.T) {
	checkGolden(t, "golden_structural.json", marshal(t, Build(goldenRows(t), Options{})))
	checkGolden(t, "golden_step_content.json", marshal(t, Build(goldenRows(t), Options{Content: StepContent})))
}

// The golden turn exercises the rules that the golden file records; these checks say why
// each value is what it is, so a reviewer of the golden file need not recompute them.
func TestBuildGoldenValues(t *testing.T) {
	tr := Build(goldenRows(t), Options{})
	if tr.Config.Verified == nil || !*tr.Config.Verified || tr.Config.Tools == nil || *tr.Config.Tools != 3 {
		t.Fatalf("config = %+v", tr.Config)
	}
	tot := tr.Totals
	// Model rows 1020-1490, 2310-2790, 3510-3890; detect 1002-1008 (before step 1) and 2150-2250;
	// RPC 1510-1600 and 1550-1650 merged; the started RPC row covers nothing; sim after the
	// turn's last step.
	want := Totals{ModelSteps: 4, ToolCalls: 4, PromptTokens: 5900, OutputTokens: 150, CacheReadTokens: iptr(2560),
		PrefixReusedBytes: iptr(16500), RequestBytes: iptr(23500), PrefixReuseRatio: new(float64), Retries: iptr(1),
		DetectorMs: 106, RPCMs: 140, ENSMs: 100, SimMs: 150, WebMs: 490, ModelMs: 1330}
	// The first request measured no prefix, so the ratio is 16500 / 19500.
	*want.PrefixReuseRatio = 0.8462
	if !reflect.DeepEqual(tot, want) {
		t.Fatalf("totals =\n%+v, want\n%+v", tot, want)
	}
	// Step 3 (1700-2300) holds the fetch 1710-2200 and the part 2150-2250 of a detector call.
	fetch := tr.Steps[2].ToolStep
	if *fetch.WebMs != 490 || *fetch.DetectorMs != 100 || *fetch.RPCMs != 0 {
		t.Fatalf("fetch step phases = %+v", fetch)
	}
	if got := tr.Steps[1].ToolStep; *got.RPCMs != 140 || *got.ENSMs != 100 {
		t.Fatalf("balance step phases = rpc %d ens %d", *got.RPCMs, *got.ENSMs)
	}
	// The retry is a provider signal, the first class in table order that the turn has. After
	// the invalid arguments, the next draft call was refused with another code, and the turn
	// answered.
	if tr.Diagnosis.Class != ClassProvider || *tr.Diagnosis.FirstFailureStep != 4 || tr.Diagnosis.Recovery != RecoveryMovedOn {
		t.Fatalf("diagnosis = %+v", tr.Diagnosis)
	}
	res := tr.Steps[4].ToolStep.Result
	if res.Field != "items[0].to" || res.Problem != "not a string" || res.Retry != "fix_arguments" {
		t.Fatalf("invalid arguments result = %+v", res)
	}
	shape := tr.Steps[3].ModelStep.Calls[0].ArgsShape
	wantShape := ArgsShape{Keys: map[string]string{"to": "handle:CONTACT", "amount": "string(7)", "items": "array(1)", "chain": "enum:sepolia"}, UnknownKeys: 1}
	if !reflect.DeepEqual(shape, wantShape) {
		t.Fatalf("args shape = %+v", shape)
	}
	if e := tr.Egress[1]; e.Purpose != "model" || e.Attempts != 3 || e.RawValueCount == nil || *e.RawValueCount != 1 {
		t.Fatalf("model egress = %+v", e)
	}
	if e := tr.Egress[2]; e.Purpose != "rpc" || e.RawValueCount != nil || e.Outcomes["started"] != 1 || e.Outcomes["ok"] != 2 {
		t.Fatalf("rpc egress = %+v", e)
	}
}

// Build is pure: the same rows give the same bytes, and the options change only the
// content field and the model view.
func TestBuildIsDeterministicAndContentOnlyAddsTheModelView(t *testing.T) {
	first := marshal(t, Build(goldenRows(t), Options{}))
	for range 20 {
		if got := marshal(t, Build(goldenRows(t), Options{})); !bytes.Equal(got, first) {
			t.Fatal("two builds of one turn differ")
		}
	}
	for _, c := range []Content{UserMessage, StepContent} {
		tr := Build(goldenRows(t), Options{Content: c})
		if tr.Content != ContentModelView || tr.ModelView == nil {
			t.Fatalf("content %d: %q, %v", c, tr.Content, tr.ModelView)
		}
		tr.Content, tr.ModelView = ContentStructural, nil
		if got := marshal(t, tr); !bytes.Equal(got, first) {
			t.Fatalf("content %d changed the structural part", c)
		}
	}
	user := Build(goldenRows(t), Options{Content: UserMessage}).ModelView
	want := &ModelView{UserText: "What is the balance of [MY_WALLET]?", Environment: "[Environment]\nchain: anvil"}
	if !reflect.DeepEqual(user, want) {
		t.Fatalf("user message view = %+v", user)
	}
	var keys map[string]any
	if err := json.Unmarshal(marshal(t, user), &keys); err != nil || len(keys) != 2 {
		t.Fatalf("the app's model view must hold two strings: %v, %v", keys, err)
	}
}

// NULL is a value nobody measured and 0 a measured zero; the trace keeps them apart.
func TestBuildKeepsNullApartFromZero(t *testing.T) {
	rows := Rows{
		Turn: store.TurnRecord{ID: "t", State: store.TurnAnswered, CreatedAtMs: 10, UpdatedAtMs: 10},
		Diag: &store.TurnDiagnostics{TriggerKind: "user", PrivacyMode: "local_strict", ProbeCountEnd: iptr(0)},
		Steps: []store.TurnStep{
			{N: 1, Kind: store.StepModel, Outcome: "reply", StartedMs: 10, EndedMs: 10},
			{N: 2, Kind: store.StepModel, Outcome: "reply", StartedMs: 10},
			{N: 3, Kind: store.StepTool, Tool: "x", Outcome: "ok", StartedMs: 10, EndedMs: 12},
		},
		StepDiag: map[int]store.StepDiagnostics{
			1: {TTFTMs: i64ptr(0), RetryCount: iptr(0), CacheReadTokens: iptr(0), RequestBytes: iptr(0), PrefixReusedBytes: iptr(0), PrefixBreakIndex: iptr(0)},
		},
	}
	got := string(marshal(t, Build(rows, Options{})))
	for _, want := range []string{
		`"ingress_ms": null`, `"screen_ms": null`, `"probe_count_end": 0`, `"wall_ms": 0`,
		`"cache_read_tokens": 0`, `"retries": 0`, `"prefix_reuse_ratio": null`,
		`"verified": null`, `"tools": null`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("trace lacks %s:\n%s", want, got)
		}
	}
	tr := Build(rows, Options{})
	measured, unmeasured := tr.Steps[0].ModelStep, tr.Steps[1].ModelStep
	if measured.TTFTMs == nil || *measured.TTFTMs != 0 || measured.PrefixBreakIndex == nil || *measured.PrefixBreakIndex != 0 {
		t.Fatalf("measured zeros were lost: %+v", measured)
	}
	if unmeasured.TTFTMs != nil || unmeasured.RetryCount != nil || unmeasured.CacheReadTokens != nil || unmeasured.RequestBytes != nil ||
		unmeasured.PrefixReusedBytes != nil || unmeasured.PrefixBreakIndex != nil || tr.Steps[1].WallMs != nil {
		t.Fatalf("unmeasured values are not null: %+v", unmeasured)
	}
	if ts := tr.Steps[2].ToolStep; ts.RPCMs == nil || *ts.RPCMs != 0 || ts.Policy != nil {
		t.Fatalf("a tool step that ended measured no request: %+v", ts)
	}
	none := Build(Rows{Turn: rows.Turn, Steps: rows.Steps[1:2]}, Options{}).Totals
	if none.CacheReadTokens != nil || none.Retries != nil || none.RequestBytes != nil || none.PrefixReusedBytes != nil {
		t.Fatalf("totals of unmeasured steps are not null: %+v", none)
	}
}

// A turn from before migration 26 has no diagnostics rows and no snapshot: the trace says
// so, and its steps still carry what turn_steps holds.
func TestBuildTurnWithoutDiagnostics(t *testing.T) {
	rows := Rows{
		Turn: store.TurnRecord{ID: "old", ConversationID: "c", TurnSeq: 1, State: store.TurnFailed, OutcomeCode: turn.CodeModelInvalid,
			ConfigHash: strings.Repeat("ab", 32), CreatedAtMs: 100, UpdatedAtMs: 900},
		Steps: []store.TurnStep{
			{N: 1, Kind: store.StepRepair, Tool: "get_balance", CallID: "call_1", ArgsJSON: `{"account":"[MY_WALLET]"}`, Outcome: "call",
				PromptTokens: 50, OutputTokens: 5, StartedMs: 110, EndedMs: 300,
				Calls: []store.StepCall{{ID: "call_1", Name: "get_balance", Args: json.RawMessage(`{"account":"[MY_WALLET]"}`)}}},
			{N: 2, Kind: store.StepTool, Tool: "get_balance", CallID: "call_1", ArgsJSON: `{"account":"[MY_WALLET]"}`,
				ResultJSON: `{"status":"ok","data":{"balance":"[AMT_1]"}}`, Outcome: "ok", StartedMs: 300, EndedMs: 400},
			{N: 3, Kind: store.StepModel, Outcome: "malformed", Code: turn.CodeModelInvalid, PromptTokens: 70, StartedMs: 400, EndedMs: 880},
		},
	}
	tr := Build(rows, Options{Content: StepContent})
	if tr.Turn.Diagnostics || tr.Turn.ExplainOnly != nil || tr.Turn.Budgets != nil || tr.Turn.PrivacyMode != "" || *tr.Turn.WallMs != 800 {
		t.Fatalf("turn = %+v", tr.Turn)
	}
	if tr.Config.ConfigHash != rows.Turn.ConfigHash || tr.Config.Verified != nil || tr.Config.ModelID != "" {
		t.Fatalf("config = %+v", tr.Config)
	}
	repair := tr.Steps[0]
	if repair.Kind != "repair" || repair.ModelStep == nil || repair.ModelStep.PromptTokens != 50 || *repair.WallMs != 190 || repair.TMs != 10 {
		t.Fatalf("repair step = %+v", repair)
	}
	// Without a snapshot no schema defines a key, and a tool name passes the token rule alone.
	if c := repair.ModelStep.Calls[0]; c.Tool != "get_balance" || c.ArgsShape.UnknownKeys != 1 || len(c.ArgsShape.Keys) != 0 {
		t.Fatalf("call = %+v", c)
	}
	tool := tr.Steps[1].ToolStep
	if tool.Policy != nil || tool.Result.Status != "ok" || tool.Result.DataBytes != len(`{"balance":"[AMT_1]"}`) {
		t.Fatalf("tool step = %+v", tool)
	}
	// Without a trace nothing says whether the tool ingests page text, so its result is withheld.
	if s := tr.ModelView.Steps[1]; s.Result != "" || !s.ResultWithheld {
		t.Fatalf("result of an untraced step = %+v", s)
	}
	if tr.Diagnosis.Class != ClassModel || tr.Steps[2].Signal != ClassModel {
		t.Fatalf("diagnosis = %+v", tr.Diagnosis)
	}
}

// Every slice and map of the trace serializes as [] or {}, never null.
func TestBuildEmptyTurnHasEmptyCollections(t *testing.T) {
	got := string(marshal(t, Build(Rows{Turn: store.TurnRecord{ID: "t", State: store.TurnRunning}}, Options{})))
	for _, want := range []string{`"steps": []`, `"egress": []`, `"signals": []`, `"class": "none"`, `"wall_ms": null`, `"first_failure_step": null`} {
		if !strings.Contains(got, want) {
			t.Errorf("empty trace lacks %s:\n%s", want, got)
		}
	}
}

// Without a snapshot, a tool name that the model made up never prints, whatever code its
// steps carry: the budget and call-cap guards answer before the catalog lookup, and a step
// that ends on the context keeps the name the model wrote. A trace that says the tool is
// known, or the outcome ok, proves a name.
func TestBuildPrintsOnlyProvenToolNames(t *testing.T) {
	const canary = "leak_alice_at_example_dot_com"
	call := func(name string) store.StepCall {
		return store.StepCall{ID: "call_" + name, Name: name, Args: json.RawMessage(`{"q":"x"}`)}
	}
	unproven := []store.TurnStep{
		{N: 2, Kind: store.StepTool, Tool: canary, Outcome: "not_run", Code: turn.CodeTooManyCalls, StartedMs: 2, EndedMs: 2},
		{N: 3, Kind: store.StepTool, Tool: canary, Outcome: "not_run", Code: turn.CodeBudgetEnded, StartedMs: 3, EndedMs: 3},
		{N: 4, Kind: store.StepTool, Tool: canary, Outcome: "error", Code: "timeout", StartedMs: 4, EndedMs: 4},
		{N: 5, Kind: store.StepTool, Tool: canary, Outcome: "stopped", StartedMs: 5, EndedMs: 5},
	}
	notKnown := map[int]store.StepDiagnostics{}
	for _, st := range unproven {
		raw, err := json.Marshal(turn.PolicyTrace{V: 1, Known: false, Gate: turn.GateGuard, Rule: st.Code})
		if err != nil {
			t.Fatal(err)
		}
		notKnown[st.N] = store.StepDiagnostics{PolicyTraceJSON: string(raw)}
	}
	model := store.TurnStep{N: 1, Kind: store.StepModel, Outcome: "call", Calls: []store.StepCall{call(canary), call(canary), call(canary), call(canary)}, StartedMs: 1, EndedMs: 1}
	for _, tc := range []struct {
		name     string
		stepDiag map[int]store.StepDiagnostics
	}{{"no trace, as before migration 26", nil}, {"traces that say the tool is unknown", notKnown}} {
		rows := Rows{Turn: store.TurnRecord{ID: "t", State: store.TurnFailed, OutcomeCode: turn.CodeBudget},
			Steps: append([]store.TurnStep{model}, unproven...), StepDiag: tc.stepDiag}
		out := marshal(t, Build(rows, Options{}))
		if bytes.Contains(out, []byte(canary)) {
			t.Fatalf("%s: the made-up name reached the trace:\n%s", tc.name, out)
		}
		tr := Build(rows, Options{})
		if tr.Steps[0].ModelStep.Calls[0].Tool != Unknown || tr.Steps[1].ToolStep.Tool != Unknown || tr.Diagnosis.Signals[1].Tool != Unknown {
			t.Fatalf("%s: names = %q %q %+v", tc.name, tr.Steps[0].ModelStep.Calls[0].Tool, tr.Steps[1].ToolStep.Tool, tr.Diagnosis.Signals)
		}
	}

	// (a) a trace that says the tool is known proves a name, even when the call did not run;
	// (b) the outcome ok proves a name without a trace.
	proven := Rows{
		Turn: store.TurnRecord{ID: "t", State: store.TurnAnswered},
		Steps: []store.TurnStep{
			{N: 1, Kind: store.StepModel, Outcome: "call", Calls: []store.StepCall{call("traced_tool"), call("ran_tool")}, StartedMs: 1, EndedMs: 1},
			{N: 2, Kind: store.StepTool, Tool: "traced_tool", Outcome: "not_run", Code: turn.CodeTooManyCalls, StartedMs: 2, EndedMs: 2},
			{N: 3, Kind: store.StepTool, Tool: "ran_tool", Outcome: "ok", ResultJSON: `{"status":"ok"}`, StartedMs: 3, EndedMs: 3},
		},
		StepDiag: map[int]store.StepDiagnostics{2: {PolicyTraceJSON: `{"v":1,"known":true,"gate":"guard","rule":"too_many_calls","ran":false}`}},
	}
	tr := Build(proven, Options{})
	calls := tr.Steps[0].ModelStep.Calls
	if calls[0].Tool != "traced_tool" || calls[1].Tool != "ran_tool" || tr.Steps[1].ToolStep.Tool != "traced_tool" ||
		tr.Steps[2].ToolStep.Tool != "ran_tool" || tr.Diagnosis.Signals[0].Tool != "traced_tool" {
		t.Fatalf("proven names = %+v, %+v", calls, tr.Diagnosis.Signals)
	}
}
