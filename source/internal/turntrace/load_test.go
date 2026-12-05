package turntrace

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

type storeTurn struct {
	t     *testing.T
	s     *store.Store
	id    string
	clock int64
}

func startStoreTurn(t *testing.T, s *store.Store, id, hash string, diag *store.NewTurnDiagnostics, at int64) *storeTurn {
	t.Helper()
	if _, _, err := s.StartTurn(context.Background(), store.TurnStart{
		ConversationID: "conv",
		User:           store.Message{Role: store.RoleUser, TurnID: id, Text: "typed text", Status: store.StatusComplete, CreatedAtMs: at, UpdatedAtMs: at},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: id, Status: store.StatusStreaming, CreatedAtMs: at, UpdatedAtMs: at},
		Turn:           &store.NewTurn{ConfigHash: hash, ScreenedUserText: "screened " + id, Environment: "[Environment]", Diagnostics: diag},
	}); err != nil {
		t.Fatalf("StartTurn(%s): %v", id, err)
	}
	return &storeTurn{t: t, s: s, id: id, clock: at}
}

// step records one step that lasts ms, as the engine does: AppendStep, then FinishStep.
func (st *storeTurn) step(step store.TurnStep, ms int64, diag *store.StepDiagnostics) {
	st.t.Helper()
	ctx := context.Background()
	step.StartedMs = st.clock
	if err := st.s.AppendStep(ctx, st.id, step); err != nil {
		st.t.Fatal(err)
	}
	st.clock += ms
	step.EndedMs, step.Diag = st.clock, diag
	if err := st.s.FinishStep(ctx, st.id, step); err != nil {
		st.t.Fatal(err)
	}
}

func (st *storeTurn) finish(state store.TurnState, code string, tainted bool) {
	st.t.Helper()
	if err := st.s.FinishTurn(context.Background(), store.TurnFinish{TurnID: st.id, Text: "reply", Status: store.StatusComplete,
		State: state, Tainted: tainted, OutcomeCode: code, NowMs: st.clock}); err != nil {
		st.t.Fatal(err)
	}
}

func (st *storeTurn) egress(id string, purpose store.EgressPurpose, party store.EgressParty, start, end int64, summary string) {
	st.t.Helper()
	ctx := context.Background()
	if err := st.s.RecordEgressStart(ctx, store.EgressAttempt{AttemptID: id, Purpose: purpose, DestinationLabel: "dest", CorrelationID: core.CorrelationID("corr_" + id),
		StartedAtMs: start, Scope: st.id, Party: party, RequestBytes: 10, Summary: summary}); err != nil {
		st.t.Fatal(err)
	}
	if err := st.s.FinishEgressAttempt(ctx, id, store.EgressOutcomeOK, end); err != nil {
		st.t.Fatal(err)
	}
}

// Load reads a turn written through the store API, and Build traces it: the diagnostics
// rows, the snapshot, the egress journal, the mandates, and the earlier turn that explains
// a prefix break.
func TestLoadAndBuildFromTheStore(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.CreateConversation(ctx, store.Conversation{ID: "conv", Name: "conv", DestinationFingerprint: "fingerprint", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	snap := testSnapshot(t)
	diag := func() *store.NewTurnDiagnostics {
		return &store.NewTurnDiagnostics{
			Turn:     store.TurnDiagnostics{TriggerKind: "user", PrivacyMode: "hosted_strict", ProfileName: "hosted_native", Stream: true, MaxModelSteps: 8, MaxToolCalls: 12, MaxCallsPerStep: 4, ScreenMs: i64ptr(2)},
			Snapshot: *snap,
		}
	}
	notice := bptr(false)
	reqBytes := func(n int) *store.StepDiagnostics {
		return &store.StepDiagnostics{RetryCount: iptr(0), FinishReason: "stop", RequestBytes: iptr(n), RequestDigest: strings.Repeat("d", 64), BudgetNotice: notice}
	}

	// t1 read a page, so it is tainted and replays without its steps.
	t1 := startStoreTurn(t, s, "t1", snap.ConfigHash, diag(), 100)
	t1.step(store.TurnStep{N: 1, Kind: store.StepModel, Outcome: "call", Calls: []store.StepCall{{ID: "call_1", Name: "fetch_page", Args: json.RawMessage(`{"url":"[URL_1]"}`)}}}, 50, reqBytes(1000))
	t1.step(store.TurnStep{N: 2, Kind: store.StepTool, Tool: "fetch_page", CallID: "call_1", ArgsJSON: `{"url":"[URL_1]"}`, Outcome: "ok",
		ResultJSON: result(t, turn.OK(json.RawMessage(`{"text":"page"}`)))}, 50, &store.StepDiagnostics{PolicyTraceJSON: traceJSON(t, "fetch_page", turn.GateTool, "", nil)})
	t1.step(store.TurnStep{N: 3, Kind: store.StepModel, Outcome: "reply"}, 50, reqBytes(1200))
	t1.finish(store.TurnAnswered, "", true)
	// t2 failed before it asked the model, so the request before t3 is still t1's last one.
	startStoreTurn(t, s, "t2", snap.ConfigHash, diag(), 300).finish(store.TurnFailed, turn.CodeHistoryWrite, false)

	t3 := startStoreTurn(t, s, "t3", snap.ConfigHash, diag(), 400)
	first := reqBytes(900)
	first.PrefixReusedBytes, first.PrefixBreakIndex = iptr(300), iptr(1)
	t3.egress("e1", store.EgressPurposeDetect, store.EgressPartyLocal, 401, 405, `{}`)
	t3.step(store.TurnStep{N: 1, Kind: store.StepModel, Outcome: "call", PromptTokens: 80, OutputTokens: 8,
		Calls: []store.StepCall{{ID: "call_1", Name: "get_balance", Args: json.RawMessage(`{"account":"[MY_WALLET]"}`)}}}, 100, first)
	t3.egress("e2", store.EgressPurposeModel, store.EgressPartyRemote, 410, 490, `{"messages":4,"rawAddresses":0,"rawHex64":0}`)
	t3.egress("e3", store.EgressPurposeRPC, store.EgressPartyRemote, 520, 560, `{"methods":{"eth_call":1},"nameLookups":1}`)
	t3.step(store.TurnStep{N: 2, Kind: store.StepTool, Tool: "get_balance", CallID: "call_1", ArgsJSON: `{"account":"[MY_WALLET]"}`, Outcome: "ok",
		ResultJSON: result(t, turn.OK(json.RawMessage(`{"balance":"[AMT_1]"}`)))}, 100, &store.StepDiagnostics{PolicyTraceJSON: traceJSON(t, "get_balance", turn.GateTool, "", nil)})
	t3.step(store.TurnStep{N: 3, Kind: store.StepModel, Outcome: "reply", PromptTokens: 120, OutputTokens: 12}, 100, reqBytes(1100))
	if err := s.AppendMandateEntries(ctx, []store.MandateEntry{
		{TurnID: "t3", Kind: store.MandateAsked, ActionID: "t3", Body: `{"kind":"asked"}`, CreatedAtMs: 700},
		{TurnID: "t3", Kind: store.MandateApproved, ActionID: "review_1", Body: `{"kind":"approved"}`, CreatedAtMs: 701},
	}); err != nil {
		t.Fatal(err)
	}
	t3.finish(store.TurnAnswered, "", false)

	rows, err := Load(ctx, s, "t3")
	if err != nil {
		t.Fatal(err)
	}
	if rows.Diag == nil || rows.Snapshot == nil || len(rows.Steps) != 3 || len(rows.StepDiag) != 3 || len(rows.Egress) != 3 || len(rows.Mandates) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	if rows.Prior == nil || *rows.Prior != (PriorTurn{State: store.TurnAnswered, Tainted: true, ConfigHash: snap.ConfigHash}) {
		t.Fatalf("prior = %+v, want t1", rows.Prior)
	}
	tr := Build(rows, Options{})
	if !tr.Turn.Diagnostics || tr.Turn.ID != "t3" || tr.Turn.TurnSeq != 5 || *tr.Turn.WallMs != 300 || tr.Turn.PrivacyMode != "hosted_strict" || *tr.Turn.ScreenMs != 2 {
		t.Fatalf("turn = %+v", tr.Turn)
	}
	if tr.Config.Verified == nil || !*tr.Config.Verified || *tr.Config.Tools != 3 || tr.Config.ModelID != "test-model" {
		t.Fatalf("config = %+v", tr.Config)
	}
	if m := tr.Steps[0].ModelStep; m.PrefixBreakReason != BreakTaintedPrior || *m.PrefixBreakIndex != 1 || m.Calls[0].ArgsShape.Keys["account"] != "handle:MY_WALLET" {
		t.Fatalf("first model step = %+v", m)
	}
	if ts := tr.Steps[1].ToolStep; ts.Tool != "get_balance" || *ts.RPCMs != 40 || *ts.ENSMs != 40 || ts.Policy == nil || ts.Result.Status != "ok" {
		t.Fatalf("tool step = %+v", ts)
	}
	if tr.Totals.DetectorMs != 4 || tr.Totals.ModelMs != 80 || *tr.Totals.RequestBytes != 2000 || tr.Totals.PromptTokens != 200 {
		t.Fatalf("totals = %+v", tr.Totals)
	}
	if len(tr.Egress) != 3 || tr.Egress[1].Purpose != "model" || *tr.Egress[1].RawValueCount != 0 || tr.Mandates != (Mandates{Asked: 1, Approved: 1}) {
		t.Fatalf("egress = %+v, mandates = %+v", tr.Egress, tr.Mandates)
	}
	if tr.Diagnosis.Class != ClassNone {
		t.Fatalf("an expected prefix break is not a signal: %+v", tr.Diagnosis)
	}

	// The first turn's first request broke nothing, so Load reads no earlier turn.
	if rows, err := Load(ctx, s, "t1"); err != nil || rows.Prior != nil {
		t.Fatalf("t1 rows = %+v, %v", rows, err)
	}
	if _, err := Load(ctx, s, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing turn: %v", err)
	}
}

// Load reads the kinds of the events that a turn carries and of the follow-ups that it
// claimed, with the rule of turn.Carries, and Build passes each through the closed list of
// event kinds. A turn without events has neither field.
func TestLoadAndBuildTheEventsOfATurn(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.CreateConversation(ctx, store.Conversation{ID: "conv", Name: "conv", DestinationFingerprint: "fingerprint", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	event := func(id string, kind store.EventKind, state store.FollowUpState) {
		t.Helper()
		if _, err := s.InsertEvent(ctx, store.Event{ID: id, ConversationID: "conv", Kind: kind, SubjectID: id, ModelText: "[EVENT]" + id + "[/EVENT]",
			DisplayText: id, FollowUpState: state, CreatedAtMs: 1}); err != nil {
			t.Fatal(err)
		}
	}
	event("e1", store.EventDraftCreated, store.FollowUpNone)
	t1 := startStoreTurn(t, s, "t1", strings.Repeat("c", 64), nil, 100)
	event("e2", store.EventSubmitted, store.FollowUpNone)
	t1.finish(store.TurnAnswered, "", false)
	event("e3", store.EventReverted, store.FollowUpPending)
	if _, err := s.StartTurnEvents(ctx, store.TurnStart{ConversationID: "conv",
		User:      store.Message{Role: store.RoleUser, TurnID: "t2", Status: store.StatusComplete, CreatedAtMs: 200, UpdatedAtMs: 200},
		Assistant: store.Message{Role: store.RoleAssistant, TurnID: "t2", Status: store.StatusStreaming, CreatedAtMs: 200, UpdatedAtMs: 200},
		Turn:      &store.NewTurn{ConfigHash: strings.Repeat("c", 64)}, FollowUp: &store.FollowUpClaim{}}); err != nil {
		t.Fatal(err)
	}
	startStoreTurn(t, s, "t3", strings.Repeat("c", 64), nil, 300)

	for _, tc := range []struct {
		id                string
		events, followUps []string
	}{
		{"t1", []string{"draft_created"}, nil},
		{"t2", []string{"submitted", "reverted"}, []string{"reverted"}},
		{"t3", nil, nil},
	} {
		rows, err := Load(ctx, s, tc.id)
		if err != nil {
			t.Fatal(err)
		}
		tr := Build(rows, Options{})
		if !reflect.DeepEqual(tr.Events, tc.events) || !reflect.DeepEqual(tr.FollowUps, tc.followUps) {
			t.Errorf("turn %s: events %v, follow-ups %v; want %v, %v", tc.id, tr.Events, tr.FollowUps, tc.events, tc.followUps)
		}
		raw, err := json.Marshal(tr)
		if err != nil {
			t.Fatal(err)
		}
		if hasEvents := strings.Contains(string(raw), `"events":`); hasEvents != (tc.events != nil) || strings.Contains(string(raw), "[EVENT]") {
			t.Errorf("turn %s JSON: %s", tc.id, raw)
		}
	}
	tr := Build(Rows{Events: []store.EventKind{store.EventApproved, "PlantedCanaryKind"}, FollowUps: []store.EventKind{"zorble"}}, Options{})
	if !reflect.DeepEqual(tr.Events, []string{"approved", Other}) || !reflect.DeepEqual(tr.FollowUps, []string{Other}) {
		t.Fatalf("a kind outside the closed list: events %v, follow-ups %v", tr.Events, tr.FollowUps)
	}
}

// A turn recorded without diagnostics, as before migration 26, loads with none.
func TestLoadTurnWithoutDiagnostics(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.CreateConversation(ctx, store.Conversation{ID: "conv", Name: "conv", DestinationFingerprint: "fingerprint", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	old := startStoreTurn(t, s, "old", strings.Repeat("c", 64), nil, 100)
	old.step(store.TurnStep{N: 1, Kind: store.StepModel, Outcome: "reply", PromptTokens: 10}, 30, nil)
	old.finish(store.TurnAnswered, "", false)

	rows, err := Load(ctx, s, "old")
	if err != nil {
		t.Fatal(err)
	}
	if rows.Diag != nil || rows.Snapshot != nil || len(rows.StepDiag) != 0 || len(rows.Steps) != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	tr := Build(rows, Options{})
	if tr.Turn.Diagnostics || tr.Config.Verified != nil || tr.Steps[0].ModelStep.PromptTokens != 10 || *tr.Steps[0].WallMs != 30 {
		t.Fatalf("trace = %+v", tr)
	}
}
