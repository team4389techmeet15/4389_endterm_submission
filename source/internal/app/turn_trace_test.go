package app

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/turntrace"
)

func TestGetTurnTraceRefusesBadAndUnknownIDs(t *testing.T) {
	h := newTestHarness(t)
	for id, code := range map[string]string{"": "invalid_params", "turn x": "invalid_params", strings.Repeat("t", 65): "invalid_params", "turn_unknown": "not_found"} {
		if _, err := h.api.GetTurnTrace(t.Context(), GetTurnTraceRequest{TurnID: id}); errCode(err) != code {
			t.Errorf("GetTurnTrace(%q) = %v, want %s", id, err, code)
		}
	}
	if _, err := New(Dependencies{}).GetTurnTrace(t.Context(), GetTurnTraceRequest{TurnID: "turn_x"}); errCode(err) != "storage_unavailable" {
		t.Fatalf("a trace was read without a store: %v", err)
	}
}

// A turn recorded with diagnostics returns its header, its steps, the policy trace of each
// tool step and the sentences for it, and the model view of the user message only.
func TestGetTurnTraceOfARecordedTurn(t *testing.T) {
	h := newRecorderHarness(t)
	done, row, steps := recorderTurn(t, h)
	resp, err := h.api.GetTurnTrace(t.Context(), GetTurnTraceRequest{TurnID: " " + done.TurnID + " "})
	if err != nil {
		t.Fatal(err)
	}
	tr := resp.Trace
	profile := model.LocalNative()
	if tr.Kind != turntrace.Kind || tr.Content != turntrace.ContentModelView || tr.Turn.ID != row.ID || !tr.Turn.Diagnostics ||
		tr.Turn.State != "answered" || tr.Turn.PrivacyMode != "local_standard" || tr.Turn.ProfileName != profile.Name || tr.Turn.WallMs == nil {
		t.Fatalf("turn = %+v", tr.Turn)
	}
	if tr.Config.ConfigHash != row.ConfigHash || tr.Config.ModelID != "qwen" || tr.Config.Wire != string(profile.Wire) ||
		tr.Config.Verified == nil || !*tr.Config.Verified || tr.Config.Tools == nil || *tr.Config.Tools == 0 {
		t.Fatalf("config = %+v", tr.Config)
	}
	if tr.Totals.ModelSteps != 2 || tr.Totals.ToolCalls != 2 || tr.Totals.RequestBytes == nil || tr.Totals.PrefixReuseRatio == nil {
		t.Fatalf("totals = %+v", tr.Totals)
	}
	if len(tr.Steps) != len(steps) || len(steps) != 4 {
		t.Fatalf("steps = %+v", tr.Steps)
	}
	for i, kind := range []string{"model", "tool", "tool", "model"} {
		if s := tr.Steps[i]; s.N != steps[i].N || s.Kind != kind || (s.ModelStep == nil) != (kind != "model") || (s.ToolStep == nil) != (kind != "tool") {
			t.Fatalf("step %d = %+v", i, s)
		}
	}
	ran, unknown := tr.Steps[1].ToolStep, tr.Steps[2].ToolStep
	if ran.Tool != chainBalanceTool || ran.Policy == nil || ran.Policy.Gate != turn.GateTool || tr.Steps[1].Outcome != "ok" {
		t.Fatalf("tool step = %+v", ran)
	}
	if unknown.Tool != turntrace.Unknown || unknown.Policy == nil || unknown.Policy.Rule != turn.CodeUnknownTool || tr.Steps[2].Signal != turntrace.ClassModel {
		t.Fatalf("unknown tool step = %+v", unknown)
	}
	want := map[string][]string{"2": turntrace.PolicyLines(*ran.Policy), "3": turntrace.PolicyLines(*unknown.Policy)}
	if !reflect.DeepEqual(resp.PolicyLines, want) || !strings.Contains(strings.Join(want["2"], " "), "the tool ran") {
		t.Fatalf("policy lines = %q, want %q", resp.PolicyLines, want)
	}
	if mv := tr.ModelView; mv == nil || mv.UserText != row.ScreenedUserText || mv.Environment != row.Environment || mv.UserText == "" ||
		mv.Environment == "" || mv.AssistantText != "" || mv.Steps != nil {
		t.Fatalf("model view = %+v", tr.ModelView)
	}

	// The router serves the same JSON, with the keys the Trace tab reads.
	out := NewRouter(h.api).Dispatch(t.Context(), []byte(`{"method":"GetTurnTrace","params":{"turnId":"`+done.TurnID+`"}}`))
	var env struct {
		OK     bool
		Result map[string]json.RawMessage
	}
	if err := json.Unmarshal(out, &env); err != nil || !env.OK || len(env.Result) != 2 || env.Result["trace"] == nil || env.Result["policyLines"] == nil {
		t.Fatalf("router response = %s", out)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(env.Result["trace"]), `"schema_version":1`) || !strings.Contains(string(raw), string(env.Result["trace"])) {
		t.Fatalf("router trace differs from the method's:\n%s\n%s", env.Result["trace"], raw)
	}

	// Reading the trace changes nothing and gives the same trace again.
	again, err := h.api.GetTurnTrace(t.Context(), GetTurnTraceRequest{TurnID: done.TurnID})
	if err != nil {
		t.Fatal(err)
	}
	if rawAgain, _ := json.Marshal(again); string(rawAgain) != string(raw) {
		t.Fatalf("two reads differ:\n%s\n%s", raw, rawAgain)
	}
}

// A turn with no diagnostics rows, such as one from before migration 26, still returns its
// steps, and no policy sentences.
func TestGetTurnTraceOfATurnWithoutDiagnostics(t *testing.T) {
	h := newRecorderHarness(t)
	for _, table := range recorderTables {
		if _, err := store.ExecutionDB(h.store).ExecContext(t.Context(),
			`CREATE TRIGGER fail_`+table+` BEFORE INSERT ON `+table+` BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
			t.Fatal(err)
		}
	}
	done, _, steps := recorderTurn(t, h)
	resp, err := h.api.GetTurnTrace(t.Context(), GetTurnTraceRequest{TurnID: done.TurnID})
	if err != nil {
		t.Fatal(err)
	}
	tr := resp.Trace
	if tr.Turn.Diagnostics || tr.Turn.PrivacyMode != "" || tr.Turn.Budgets != nil || tr.Config.ModelID != "" || tr.Config.Verified != nil {
		t.Fatalf("turn = %+v, config = %+v", tr.Turn, tr.Config)
	}
	if len(tr.Steps) != len(steps) || len(steps) != 4 || tr.Steps[1].Kind != "tool" || tr.Steps[1].ToolStep.Tool != chainBalanceTool ||
		tr.Steps[1].ToolStep.Policy != nil || tr.Steps[2].Code != turn.CodeUnknownTool {
		t.Fatalf("steps = %+v", tr.Steps)
	}
	if resp.PolicyLines == nil || len(resp.PolicyLines) != 0 {
		t.Fatalf("policy lines = %q", resp.PolicyLines)
	}
}

// The trace of a turn that carried app events names the kinds of the events, in order, and
// never their text or a column that only this Mac reads. A question stored for the turn adds
// nothing to it. The canaries go straight into the rows, so no screen changed them.
func TestGetTurnTraceHoldsNoEventOrQuestionText(t *testing.T) {
	h := newRecorderHarness(t)
	ctx := t.Context()
	conv := newConversation(t, h)
	canaries := []string{"EventModelTextCanary", "EventDisplayTextCanary", "EventPayloadCanary", "EventSubjectCanary",
		"QuestionChoicesCanary", "QuestionAnswerCanary", "QuestionScopeCanary"}
	for i, kind := range []store.EventKind{store.EventDraftCreated, store.EventReverted} {
		if _, err := h.store.InsertEvent(ctx, store.Event{ID: "ev_canary_" + string(kind), ConversationID: conv, Kind: kind,
			SubjectID: canaries[3] + "_" + string(kind), PayloadJSON: `{"note":"` + canaries[2] + `"}`, ModelText: "[EVENT]" + canaries[0] + "[/EVENT]",
			DisplayText: canaries[1], CreatedAtMs: int64(i + 1)}); err != nil {
			t.Fatal(err)
		}
	}
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			if last := req.History[len(req.History)-1].Text; !strings.Contains(last, canaries[0]) {
				t.Errorf("the model did not receive the events: %q", last)
			}
			return model.Outcome{Text: "Noted.", Finish: "stop"}, nil
		},
	}}
	if done := sendAndWait(t, h, conv, "what happened?", "canary-events"); done.State != "answered" {
		t.Fatalf("turn = %+v", done)
	}
	row := turnsOf(t, h.store, conv)[0]
	if _, err := store.ExecutionDB(h.store).ExecContext(ctx, `
		INSERT INTO turn_questions (id, conversation_id, turn_id, call_id, kind, question, choices_json, scope_json, status, answer_json,
			created_at_ms, resolved_at_ms)
		VALUES ('q_canary', ?, ?, 'call_1', 'confirm', 'Go on?', ?, ?, 'answered', ?, 1, 2)
	`, conv, row.ID, `[{"token":"`+canaries[4]+`"}]`, `{"bindings":{"[PERSON_1]":"`+canaries[6]+`"}}`, `{"note":"`+canaries[5]+`"}`); err != nil {
		t.Fatal(err)
	}
	resp, err := h.api.GetTurnTrace(ctx, GetTurnTraceRequest{TurnID: row.ID})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(resp.Trace.Events, []string{"draft_created", "reverted"}) || resp.Trace.FollowUps != nil {
		t.Fatalf("events %v, follow-ups %v", resp.Trace.Events, resp.Trace.FollowUps)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range canaries {
		if strings.Contains(string(raw), c) {
			t.Errorf("the response holds the canary %s", c)
		}
	}
}

// The response holds no tool argument, no tool result, no step or reply text and not the
// message as the user typed it. A local model is used, so the stored result holds the exact
// planted balance, and the user text holds a raw address, which the screened text replaces
// with a handle. The screened text and the environment may appear.
func TestGetTurnTraceHoldsNoArgumentResultOrTypedText(t *testing.T) {
	p := newPlantedValues()
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, plantedRPC(t, p).URL)
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Text: "Checking " + p.word + ".", Finish: "tool_calls", Calls: []model.Call{
				{Name: p.apiKey, Args: p.args()},
				{Name: chainBalanceTool, Args: p.args()},
				{Name: chainBalanceTool, Args: json.RawMessage(`{"account":"[MY_WALLET]","assets":["ETH"]}`)},
			}}, nil
		},
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Text: "Done, " + p.word + ".", Finish: "stop"}, nil
		},
	}}
	conv := newConversation(t, h)
	typed := "Check the balance of " + p.address + " for me"
	done := sendAndWait(t, h, conv, typed, "planted-trace")
	if done.State != "answered" {
		t.Fatalf("turn = %+v", done)
	}

	// The planted values reached the stored rows that the response must not carry.
	msgs, err := h.store.ListMessages(t.Context(), conv)
	if err != nil || len(msgs) == 0 || msgs[0].Text != typed {
		t.Fatalf("messages = %+v, %v", msgs, err)
	}
	row := turnsOf(t, h.store, conv)[0]
	steps, err := h.store.ListTurnSteps(t.Context(), row.ID)
	if err != nil {
		t.Fatal(err)
	}
	var args, results string
	for _, st := range steps {
		args += st.Tool + st.ArgsJSON
		results += st.ResultJSON
	}
	for _, needle := range []string{p.seed, p.privateKey, p.apiKey, p.address, p.email, p.amount, p.word} {
		if !strings.Contains(args, needle) {
			t.Fatalf("the stored arguments lack the planted value %q: %s", needle, args)
		}
	}
	if !strings.Contains(results, p.amount+" ETH") || !strings.Contains(steps[0].Text, p.word) || !strings.Contains(row.AssistantText, p.word) {
		t.Fatalf("the planted values did not reach the stored results %s, step text %q or reply %q", results, steps[0].Text, row.AssistantText)
	}
	if !strings.Contains(row.ScreenedUserText, "[ADDR_") || strings.Contains(strings.ToLower(row.ScreenedUserText), strings.ToLower(p.address[2:])) {
		t.Fatalf("screened text = %q", row.ScreenedUserText)
	}

	resp, err := h.api.GetTurnTrace(t.Context(), GetTurnTraceRequest{TurnID: row.ID})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Trace.ModelView == nil || resp.Trace.ModelView.UserText != row.ScreenedUserText || len(resp.PolicyLines) != 3 {
		t.Fatalf("trace = %+v, policy lines %q", resp.Trace.ModelView, resp.PolicyLines)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	low := strings.ToLower(string(raw))
	for _, needle := range append(p.needles(), typed) {
		if strings.Contains(low, strings.ToLower(needle)) {
			t.Errorf("the response holds the planted value %q", needle)
		}
	}
}
