package turn

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/model"
	"accesslayer/internal/store"
)

type staticTool struct {
	name, desc, params string
}

func (t staticTool) Name() string            { return t.name }
func (t staticTool) Description() string     { return t.desc }
func (t staticTool) Params() json.RawMessage { return json.RawMessage(t.params) }
func (t staticTool) Spec() Spec              { return Spec{} }
func (t staticTool) Exec(context.Context, model.Call) (Result, error) {
	return OK(nil), nil
}

// TestConfigHashIsUnchanged pins ConfigHash and Catalog.Bytes to the values the code before
// ConfigHashOf produced for this catalog (commit 6a8d1e61).
func TestConfigHashIsUnchanged(t *testing.T) {
	cat := Catalog{
		staticTool{"alpha", "Reads <things> & more.", "{ \"type\": \"object\", \"properties\": { \"q\": {\"type\":\"string\"} } }"},
		staticTool{"beta", "Second.", `{"type":"object","properties":{},"additionalProperties":false}`},
	}
	const (
		wantBytesSum = "7ed0fa924441cb59f15785fab1edb6511b856b956532546a3976b799fa5eb2fd"
		wantHash     = "6ef7c5a86c811383fe2611435bc757762276e5c98d16f142f39173289e86964b"
	)
	b, err := cat.Bytes()
	if sum := sha256.Sum256(b); err != nil || hex.EncodeToString(sum[:]) != wantBytesSum {
		t.Fatalf("Catalog.Bytes = %s, %v", b, err)
	}
	h, err := ConfigHash("System prompt.\nLine two.", cat, "native", "fp-1")
	if err != nil || h != wantHash {
		t.Fatalf("ConfigHash = %s, %v", h, err)
	}
	if got := ConfigHashOf("System prompt.\nLine two.", b, "native", "fp-1"); got != wantHash {
		t.Fatalf("ConfigHashOf over the stored catalog bytes = %s", got)
	}
	if got := ConfigHashOf("System prompt.\nLine two.", b, "json_fallback", "fp-1"); got == wantHash {
		t.Fatal("ConfigHashOf ignores the wire")
	}
}

func shapeRequest(t *testing.T, req model.Request) RequestShape {
	t.Helper()
	s, err := ShapeRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func digestReq(history ...model.Message) model.Request {
	return model.Request{
		ModelID: "m", System: "sys", Stream: true, History: history,
		Catalog: []model.Tool{{Name: "wallet_overview", Description: "d", Params: json.RawMessage(`{"type":"object"}`)}},
	}
}

func userMsg(text string) model.Message { return model.Message{Role: model.RoleUser, Text: text} }

func TestEncodeRequestCoversThePromptOnly(t *testing.T) {
	call := model.Message{Role: model.RoleAssistant, Text: "x", Calls: []model.Call{{ID: "t1_call_1", Name: "wallet_overview", Args: json.RawMessage(`{}`)}}}
	result := model.Message{Role: model.RoleTool, CallID: "t1_call_1", Result: json.RawMessage(`{"status":"ok"}`)}
	req := digestReq(userMsg("hi"), call, result)
	enc, err := EncodeRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	s := shapeRequest(t, req)
	sum := sha256.Sum256(enc)
	if s.Bytes != len(enc) || s.Digest != hex.EncodeToString(sum[:]) || len(s.Digest) != 64 {
		t.Fatalf("shape %d %s, encoding %d bytes", s.Bytes, s.Digest, len(enc))
	}
	if !strings.HasPrefix(string(enc), "3:sys|") {
		t.Fatalf("encoding starts %q", enc[:16])
	}

	same := req
	same.ModelID, same.Stream, same.MaxOutputBytes = "other-model", false, 99
	same.Catalog = []model.Tool{{Name: "wallet_overview", Description: "d", Params: json.RawMessage("{ \"type\" : \"object\" }")}}
	if got := shapeRequest(t, same); got.Digest != s.Digest {
		t.Fatal("the model ID, stream flag, output cap or params whitespace changed the digest")
	}
	for name, change := range map[string]func(*model.Request){
		"system":    func(r *model.Request) { r.System = "sys2" },
		"catalog":   func(r *model.Request) { r.Catalog = nil },
		"user text": func(r *model.Request) { r.History = []model.Message{userMsg("hi!"), call, result} },
		"call args": func(r *model.Request) {
			r.History = []model.Message{userMsg("hi"), {Role: model.RoleAssistant, Text: "x", Calls: []model.Call{{ID: "t1_call_1", Name: "wallet_overview", Args: json.RawMessage(`{ }`)}}}, result}
		},
		"result": func(r *model.Request) {
			r.History = []model.Message{userMsg("hi"), call, {Role: model.RoleTool, CallID: "t1_call_1", Result: json.RawMessage(`{"status":"error"}`)}}
		},
		"part border": func(r *model.Request) {
			r.History = []model.Message{userMsg("hi"), {Role: model.RoleAssistant, Text: "", Calls: call.Calls}, result}
		},
	} {
		r := req
		change(&r)
		if got := shapeRequest(t, r); got.Digest == s.Digest {
			t.Errorf("a change of the %s kept the digest", name)
		}
	}
	bad := req
	bad.Catalog = []model.Tool{{Name: "x", Params: json.RawMessage(`{`)}}
	if _, err := ShapeRequest(bad); err == nil {
		t.Fatal("a catalog that is not JSON was encoded")
	}
}

func TestPrefixMeasurement(t *testing.T) {
	u0, a0, u1 := userMsg("first"), model.Message{Role: model.RoleAssistant, Text: "answer"}, userMsg("second")
	notice := userMsg(budgetNotice)
	prev := shapeRequest(t, digestReq(u0))
	ext := shapeRequest(t, digestReq(u0, a0, u1))

	// A full extension reuses every byte of the previous request and has no break.
	if reused, _, extends := ext.Prefix(prev); !extends || reused != prev.Bytes {
		t.Fatalf("extension: reused %d of %d, extends %v", reused, prev.Bytes, extends)
	}
	if reused, _, extends := prev.Prefix(prev); !extends || reused != prev.Bytes {
		t.Fatalf("same request: reused %d, extends %v", reused, extends)
	}
	// A request that differs from message 1 on reuses the header and message 0.
	withNotice := shapeRequest(t, digestReq(u0, notice))
	reused, breakIndex, extends := ext.Prefix(withNotice)
	if extends || breakIndex != 1 || reused != prev.Bytes {
		t.Fatalf("break after a notice: reused %d (want %d), index %d, extends %v", reused, prev.Bytes, breakIndex, extends)
	}
	// A request shorter than the previous one breaks where it ends.
	if reused, breakIndex, extends := prev.Prefix(ext); extends || breakIndex != 1 || reused != prev.Bytes {
		t.Fatalf("shorter request: reused %d, index %d, extends %v", reused, breakIndex, extends)
	}
	// A new system prompt or catalog reuses nothing.
	other := digestReq(u0, a0, u1)
	other.System = "changed"
	if reused, breakIndex, extends := shapeRequest(t, other).Prefix(prev); extends || breakIndex != 0 || reused != 0 {
		t.Fatalf("new header: reused %d, index %d, extends %v", reused, breakIndex, extends)
	}
}

func TestPrefixCacheKeepsTheLatestSixtyFourConversations(t *testing.T) {
	var c prefixCache
	shape := shapeRequest(t, digestReq(userMsg("x")))
	if _, ok := c.swap("", shape); ok {
		t.Fatal("an empty conversation has a baseline")
	}
	if _, ok := c.swap("", shape); ok || len(c.last) != 0 {
		t.Fatal("an empty conversation was stored")
	}
	for i := range maxPrefixConversations {
		if _, ok := c.swap(fmt.Sprintf("c%d", i), shape); ok {
			t.Fatalf("c%d had a baseline before its first request", i)
		}
	}
	// Storing c0 again makes it the latest, so the next new conversation drops c1.
	if _, ok := c.swap("c0", shape); !ok {
		t.Fatal("c0 lost its baseline within the bound")
	}
	c.swap("new", shape)
	if len(c.last) != maxPrefixConversations || len(c.order) != maxPrefixConversations {
		t.Fatalf("cache holds %d conversations (%d ordered)", len(c.last), len(c.order))
	}
	if _, ok := c.last["c1"]; ok {
		t.Fatal("the conversation stored longest ago was kept")
	}
	for _, kept := range []string{"c0", "c2", "c63", "new"} {
		if _, ok := c.last[kept]; !ok {
			t.Fatalf("%s was dropped", kept)
		}
	}
}

// stepDiagnostics returns the step_diagnostics rows of a turn.
func stepDiagnostics(t *testing.T, f *turnFixture, turnID string) map[int]store.StepDiagnostics {
	t.Helper()
	rows, err := f.st.ListStepDiagnostics(context.Background(), turnID)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func ptr[T any](v T) *T { return &v }

func TestEngineRecordsModelStepDiagnostics(t *testing.T) {
	f := newTurnFixture(t)
	eng := NewEngine(f.st, f.clock.Now)
	adapter := model.Diag{FirstByteMs: ptr(int64(42)), Retries: ptr(1), CachedTokens: ptr(0)}
	p := newScripted(
		scriptStep{out: model.Outcome{Calls: []model.Call{call("wallet_overview", `{}`)}, Finish: "tool_use", Diag: adapter}},
		scriptStep{chunks: []string{"You have 1.2 ETH."}, out: model.Outcome{Finish: "provider-specific"}},
		scriptStep{chunks: []string{"Still 1.2 ETH."}},
	)
	tr := f.start(t, "conv-a", p, nil)
	tr.ConversationID, tr.Catalog = "conv-a", Catalog{readTool()}
	if final := eng.Run(context.Background(), tr); final.State != store.TurnAnswered {
		t.Fatalf("final = %+v", final)
	}
	reqs := p.requests()
	rows := stepDiagnostics(t, f, tr.ID)
	first, second := shapeRequest(t, reqs[0]), shapeRequest(t, reqs[1])
	want1 := store.StepDiagnostics{TTFTMs: ptr(int64(42)), RetryCount: ptr(1), CacheReadTokens: ptr(0), FinishReason: model.FinishToolCalls,
		RequestBytes: ptr(first.Bytes), RequestDigest: first.Digest, BudgetNotice: ptr(false)}
	if !reflect.DeepEqual(rows[1], want1) {
		t.Fatalf("first model step = %+v\nwant %+v", rows[1], want1)
	}
	want3 := store.StepDiagnostics{FinishReason: model.FinishOther, RequestBytes: ptr(second.Bytes), RequestDigest: second.Digest,
		PrefixReusedBytes: ptr(first.Bytes), BudgetNotice: ptr(false)}
	if !reflect.DeepEqual(rows[3], want3) {
		t.Fatalf("second model step = %+v\nwant %+v", rows[3], want3)
	}
	if rows[2].PolicyTraceJSON == "" || rows[2].RequestDigest != "" || rows[2].FinishReason != "" {
		t.Fatalf("tool step = %+v", rows[2])
	}

	// The engine keeps the last request across turns: the next turn's first request extends it.
	tr2 := f.start(t, "conv-a", p, nil)
	tr2.ConversationID, tr2.Catalog, tr2.TurnSeq = "conv-a", Catalog{readTool()}, tr.TurnSeq+2
	tr2.Prior = []Prior{{TurnSeq: tr.TurnSeq, UserText: tr.UserText, AssistantText: "You have 1.2 ETH.", State: store.TurnAnswered, Steps: f.steps(t, tr.ID)}}
	if final := eng.Run(context.Background(), tr2); final.State != store.TurnAnswered {
		t.Fatalf("second turn = %+v", final)
	}
	next := stepDiagnostics(t, f, tr2.ID)[1]
	if next.PrefixReusedBytes == nil || *next.PrefixReusedBytes != second.Bytes || next.PrefixBreakIndex != nil || next.FinishReason != "" {
		t.Fatalf("next turn's first step = %+v (previous request %d bytes)", next, second.Bytes)
	}
	// Another engine, as after an app start, has no previous request.
	other := f.start(t, "conv-a", newScripted(scriptStep{chunks: []string{"Hi."}}), nil)
	other.ConversationID = "conv-a"
	NewEngine(f.st, f.clock.Now).Run(context.Background(), other)
	if d := stepDiagnostics(t, f, other.ID)[1]; d.PrefixReusedBytes != nil || d.PrefixBreakIndex != nil || d.RequestBytes == nil {
		t.Fatalf("first request after a start = %+v", d)
	}
	// A turn without a conversation measures no prefix.
	bare := f.start(t, "conv-b", newScripted(scriptStep{chunks: []string{"Hi."}}, scriptStep{chunks: []string{"Hi."}}), nil)
	eng.Run(context.Background(), bare)
	if d := stepDiagnostics(t, f, bare.ID)[1]; d.PrefixReusedBytes != nil || d.RequestDigest == "" {
		t.Fatalf("turn without a conversation = %+v", d)
	}
}

func (f *turnFixture) steps(t *testing.T, turnID string) []store.TurnStep {
	t.Helper()
	steps, err := f.st.ListTurnSteps(context.Background(), turnID)
	if err != nil {
		t.Fatal(err)
	}
	return steps
}

// The budget notice is not stored, so the request after a step that carried it breaks the
// prefix at the notice.
func TestBudgetNoticeIsRecordedAndBreaksThePrefix(t *testing.T) {
	f := newTurnFixture(t)
	eng := NewEngine(f.st, f.clock.Now)
	p := newScripted(toolDecision("wallet_overview", `{}`), scriptStep{chunks: []string{"Done."}}, scriptStep{chunks: []string{"Again."}})
	tr := f.start(t, "conv-a", p, nil)
	tr.ConversationID, tr.Catalog, tr.MaxModelSteps = "conv-a", Catalog{readTool()}, 1
	eng.Run(context.Background(), tr)
	rows := stepDiagnostics(t, f, tr.ID)
	if *rows[1].BudgetNotice || !*rows[3].BudgetNotice {
		t.Fatalf("budget notices = %v, %v", *rows[1].BudgetNotice, *rows[3].BudgetNotice)
	}
	last := p.requests()[1]
	if got := last.History[len(last.History)-1].Text; got != budgetNotice {
		t.Fatalf("last request ends with %q", got)
	}
	tr2 := f.start(t, "conv-a", p, nil)
	tr2.ConversationID, tr2.Catalog, tr2.TurnSeq = "conv-a", Catalog{readTool()}, tr.TurnSeq+2
	tr2.Prior = []Prior{{TurnSeq: tr.TurnSeq, UserText: tr.UserText, AssistantText: "Done.", State: store.TurnAnswered, Steps: f.steps(t, tr.ID)}}
	eng.Run(context.Background(), tr2)
	d := stepDiagnostics(t, f, tr2.ID)[1]
	noticeAt := len(last.History) - 1
	withoutNotice := last
	withoutNotice.History = last.History[:noticeAt]
	if d.PrefixBreakIndex == nil || *d.PrefixBreakIndex != noticeAt || *d.PrefixReusedBytes != shapeRequest(t, withoutNotice).Bytes {
		t.Fatalf("after the notice: %+v, want break at %d", d, noticeAt)
	}
}

// Diag on a stored step changes nothing that Project builds.
func TestProjectIgnoresStepDiagnostics(t *testing.T) {
	steps := []store.TurnStep{
		{N: 1, Kind: store.StepModel, Text: "Reading.", Calls: []store.StepCall{{ID: "call_1", Name: "wallet_overview", Args: json.RawMessage(`{}`)}}, Outcome: "call"},
		{N: 2, Kind: store.StepTool, Tool: "wallet_overview", CallID: "call_1", ArgsJSON: `{}`, ResultJSON: `{"status":"ok"}`, Outcome: "ok"},
	}
	withDiag := make([]store.TurnStep, len(steps))
	copy(withDiag, steps)
	withDiag[0].Diag = &store.StepDiagnostics{RequestDigest: strings.Repeat("a", 64), FinishReason: "tool_calls"}
	withDiag[1].Diag = &store.StepDiagnostics{PolicyTraceJSON: `{"v":1}`}
	build := func(s []store.TurnStep) model.Request {
		prior := []Prior{{TurnSeq: 1, UserText: "u", AssistantText: "Reading.\n\nDone.", State: store.TurnAnswered, Steps: s}}
		return Project(systemPrompt, Catalog{readTool()}, prior, Current{TurnSeq: 3, UserText: "v", Steps: s}, nil, "m", true)
	}
	if a, b := build(steps), build(withDiag); !reflect.DeepEqual(a, b) {
		t.Fatalf("Diag changed the request:\n%+v\n%+v", a, b)
	}
}

func decodeTrace(t *testing.T, raw string) PolicyTrace {
	t.Helper()
	var tr PolicyTrace
	if err := json.Unmarshal([]byte(raw), &tr); err != nil {
		t.Fatalf("trace %q: %v", raw, err)
	}
	return tr
}

func TestPolicyTraceRecordsTheGateThatDecided(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(
		callsDecision(
			call("no_such_tool", `{}`),
			call("wallet_overview", `{"x":1}`),
			call("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`),
			call("wallet_overview", `{}`),
			call("fetch_page", `{"url":"[URL_1]"}`),
		),
		scriptStep{chunks: []string{"Read."}},
	)
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog, tr.ExplainOnly = Catalog{readTool(), proposeTool(), webTool()}, true
	if final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr); final.State != store.TurnAnswered {
		t.Fatalf("final = %+v", final)
	}
	rows := stepDiagnostics(t, f, tr.ID)
	traces := make([]PolicyTrace, 0, 5)
	for n := 2; n <= 6; n++ {
		traces = append(traces, decodeTrace(t, rows[n].PolicyTraceJSON))
	}
	readSpec := &SpecTrace{Reads: "private", Egress: "resolved", Effect: "none", Spends: "none"}
	want := []PolicyTrace{
		{V: 1, Gate: GateGuard, Rule: CodeUnknownTool, Counters: Counters{ModelSteps: 1}},
		{V: 1, Known: true, Spec: readSpec, Gate: GateSchema, Rule: CodeInvalidArguments, Counters: Counters{ModelSteps: 1}},
		{V: 1, Known: true, Spec: &SpecTrace{Reads: "private", Egress: "resolved", Effect: "draft", Spends: "none"}, Gate: GatePolicy, Rule: CodeExplainOnly,
			Counters: Counters{ModelSteps: 1},
			Policy:   &PolicyInput{Fields: []FieldTrace{}, TurnKind: "user", ExplainOnly: true, Answer: "deny", Code: CodeExplainOnly}},
		{V: 1, Known: true, Spec: readSpec, Gate: GateTool, Ran: true, Counters: Counters{ModelSteps: 1, ToolCalls: 1, FailStreak: 1},
			Policy:     &PolicyInput{Fields: []FieldTrace{}, TurnKind: "user", ExplainOnly: true, Answer: "allow"},
			FlagsAfter: FlagsTrace{PrivateRead: true, ConvPrivate: true}},
		{V: 1, Known: true, Spec: &SpecTrace{Reads: "nothing", Ingests: true, Egress: "url", Effect: "none", Spends: "x402_budget"}, Gate: GateTool, Ran: true,
			Counters:   Counters{ModelSteps: 1, ToolCalls: 2},
			Policy:     &PolicyInput{Fields: []FieldTrace{}, FlagsBefore: FlagsTrace{PrivateRead: true, ConvPrivate: true}, TurnKind: "user", ExplainOnly: true, Answer: "allow"},
			FlagsAfter: FlagsTrace{PageText: true, WebCall: true, PrivateRead: true, ConvPrivate: true, ConvUntrusted: true}},
	}
	for i := range want {
		if !reflect.DeepEqual(traces[i], want[i]) {
			t.Errorf("call %d trace = %+v\nwant %+v", i+1, traces[i], want[i])
		}
	}
	if strings.Contains(rows[2].PolicyTraceJSON, "no_such_tool") || strings.Contains(rows[3].PolicyTraceJSON, "wallet_overview") {
		t.Fatal("a trace holds a tool name")
	}
}

// The code of a result that a tool returned belongs to the tool, so the trace of a call that
// ran names no rule.
func TestPolicyTraceOfAToolThatRanHasNoRule(t *testing.T) {
	f := newTurnFixture(t)
	failing := readTool()
	failing.res = ptr(Fail("node_unreachable", RetryLater, "The node did not answer."))
	p := newScripted(toolDecision("wallet_overview", `{}`), scriptStep{chunks: []string{"Done."}})
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{failing}
	NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if steps := f.steps(t, tr.ID); len(steps) < 2 || steps[1].Kind != store.StepTool || steps[1].Code != "node_unreachable" {
		t.Fatalf("steps = %+v", steps)
	}
	raw := stepDiagnostics(t, f, tr.ID)[2].PolicyTraceJSON
	checkClosedTrace(t, raw)
	if got := decodeTrace(t, raw); got.Gate != GateTool || !got.Ran || got.Rule != "" {
		t.Fatalf("trace of a tool that ran = %s", raw)
	}
}

// Each field value of a trace is in the closed list of its key, and a field name is a
// top-level property of the called tool's schema. A lowercase word, as a model could write
// one, is written as other in each of them.
func TestPolicyInputFieldsAreClosed(t *testing.T) {
	const canary = "zorbleflax"
	var fields []Field
	var want []FieldTrace
	for _, role := range []FieldRole{RoleRecipient, RoleSpender, RoleDelegate, RoleAmount, RoleAsset, RoleTarget, RoleURL} {
		fields = append(fields, Field{Name: "to", Role: role, Origin: "user"})
		want = append(want, FieldTrace{Name: "to", Role: string(role), Kind: "other", Origin: "user"})
	}
	for _, origin := range []string{"user", "saved", "chain", "page", "derived", "model"} {
		fields = append(fields, Field{Name: "amount", Role: RoleAmount, Origin: Origin(origin), InRequest: true, RequestHasKind: true})
		want = append(want, FieldTrace{Name: "amount", Role: "amount", Kind: "other", Origin: origin, InRequest: true, RequestHasKind: true})
	}
	fields = append(fields,
		Field{Name: canary, Role: RoleRecipient, Origin: "user"},
		Field{Name: "to", Role: FieldRole(canary), Origin: "user"},
		Field{Name: "to", Role: RoleRecipient, Kind: ValueKind(canary), Origin: "user"},
		Field{Name: "to", Role: RoleRecipient, Origin: Origin(canary)},
		Field{Name: canary, Role: FieldRole(canary), Kind: ValueKind(canary), Origin: Origin(canary)},
		// url is a property of another tool's schema.
		Field{Name: "url", Role: RoleURL, Origin: "page"},
	)
	want = append(want,
		FieldTrace{Name: "other", Role: "recipient", Kind: "other", Origin: "user"},
		FieldTrace{Name: "to", Role: "other", Kind: "other", Origin: "user"},
		FieldTrace{Name: "to", Role: "recipient", Kind: "other", Origin: "user"},
		FieldTrace{Name: "to", Role: "recipient", Kind: "other", Origin: "other"},
		FieldTrace{Name: "other", Role: "other", Kind: "other", Origin: "other"},
		FieldTrace{Name: "other", Role: "url", Kind: "other", Origin: "page"},
	)
	in := policyInput(proposeTool().Params(), fields, Flags{}, TurnUser, false, Decision{Answer: Allow})
	if !reflect.DeepEqual(in.Fields, want) {
		t.Fatalf("fields = %+v\nwant %+v", in.Fields, want)
	}
	raw, err := json.Marshal(PolicyTrace{V: 1, Gate: GatePolicy, Policy: in})
	if err != nil {
		t.Fatal(err)
	}
	checkClosedTrace(t, string(raw))
	if strings.Contains(string(raw), canary) {
		t.Fatalf("the trace holds the canary: %s", raw)
	}
}

// memStore is an in-memory engine store that keeps the diagnostics of every finished step.
type memStore struct {
	mu    sync.Mutex
	diags []store.StepDiagnostics
	kinds []store.StepKind
}

func (m *memStore) AppendStep(context.Context, string, store.TurnStep) error { return nil }
func (m *memStore) FinishStep(_ context.Context, _ string, st store.TurnStep) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st.Diag != nil {
		m.diags, m.kinds = append(m.diags, *st.Diag), append(m.kinds, st.Kind)
	}
	return nil
}
func (m *memStore) UpdateMessage(context.Context, int64, string, store.MessageStatus, int64) error {
	return nil
}
func (m *memStore) FinishTurn(context.Context, store.TurnFinish) error { return nil }

var (
	hex64        = regexp.MustCompile(`^[0-9a-f]{64}$`)
	traceCodeSet = []string{CodeBudgetEnded, CodeTooManyCalls, CodeUnknownTool, CodeEffectWithInteractive, CodeOneEffect, CodeOneInteractive,
		CodeToolPaused, CodeRepeatedCall, CodeInvalidArguments, CodePageTextInTurn, CodeDraftsOffInTurn,
		CodeSearchNotFirst, CodeDraftInTurn, CodeExplainOnly, CodeQuestionDraft, CodeQuestionPage, CodeEventTurn,
		CodeTrifectaEgress, CodeUntrustedWrite, CodeUntrustedPermission, CodeRecipientNotInRequest, "other"}
	// traceFieldNames are the top-level properties of the schemas of readTool, proposeTool,
	// webTool and patternTool.
	traceFieldNames = []string{"to", "amount", "url", "tx", "other"}
)

// traceStrings lists the closed values of each string key of a trace (Section 4.4).
var traceStrings = map[string]func(string) bool{
	"gate":  func(s string) bool { return slices.Contains([]string{"guard", "schema", "policy", "tool"}, s) },
	"rule":  func(s string) bool { return slices.Contains(traceCodeSet, s) },
	"code":  func(s string) bool { return slices.Contains(traceCodeSet, s) },
	"reads": func(s string) bool { return slices.Contains([]string{"nothing", "private", "other"}, s) },
	"egress": func(s string) bool {
		return slices.Contains([]string{"none", "resolved", "free_text", "url", "service", "other"}, s)
	},
	"effect": func(s string) bool {
		return slices.Contains([]string{"none", "draft", "permission", "local_write", "other"}, s)
	},
	"spends":    func(s string) bool { return slices.Contains([]string{"none", "x402_budget", "other"}, s) },
	"turn_kind": func(s string) bool { return slices.Contains([]string{"user", "answer", "event", "other"}, s) },
	"answer":    func(s string) bool { return slices.Contains([]string{"allow", "ask", "deny", "other"}, s) },
	"name":      func(s string) bool { return slices.Contains(traceFieldNames, s) },
	"role": func(s string) bool {
		return slices.Contains([]string{"recipient", "spender", "delegate", "amount", "asset", "target", "url", "other"}, s)
	},
	"kind": func(s string) bool { return s == "other" },
	"origin": func(s string) bool {
		return slices.Contains([]string{"user", "saved", "chain", "page", "derived", "model", "document", "public_contract", "other"}, s)
	},
	"authority": func(s string) bool {
		return slices.Contains([]string{"user", "protocol", "untrusted", "other"}, s)
	},
}

// traceKeys lists the keys of each object of a trace: the top level, then each nested object
// by the key that holds it. Every other key is a number or a flag.
var traceKeys = map[string][]string{
	"":             {"v", "known", "spec", "gate", "rule", "ran", "public_read", "counters", "policy", "flags_after"},
	"spec":         {"reads", "ingests", "egress", "effect", "spends", "interactive", "confirms"},
	"counters":     {"model_steps", "tool_calls", "repeat_count", "fail_streak", "effect_latched", "has_interactive", "interactive_ran", "over_cap", "last_step"},
	"policy":       {"fields", "flags_before", "turn_kind", "explain_only", "answer", "code"},
	"fields":       {"name", "role", "kind", "origin", "authority", "in_request", "request_has_kind"},
	"flags_after":  {"page_text", "web_call", "private_read", "drafted", "active_drafts", "drafts_off", "diagnose", "conv_private", "conv_untrusted"},
	"flags_before": {"page_text", "web_call", "private_read", "drafted", "active_drafts", "drafts_off", "diagnose", "conv_private", "conv_untrusted"},
}

// checkClosedTrace fails unless raw is a trace whose keys are all in traceKeys and whose
// strings are all in traceStrings.
func checkClosedTrace(t *testing.T, raw string) {
	t.Helper()
	if len(raw) > maxPolicyTraceBytes {
		t.Fatalf("trace of %d bytes", len(raw))
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("trace %q: %v", raw, err)
	}
	var walk func(parent string, obj map[string]any)
	walk = func(parent string, obj map[string]any) {
		for k, v := range obj {
			if !slices.Contains(traceKeys[parent], k) {
				t.Fatalf("key %q under %q is not in the fixed list: %s", k, parent, raw)
			}
			switch val := v.(type) {
			case string:
				if ok := traceStrings[k]; ok == nil || !ok(val) {
					t.Fatalf("value %q of %q is not in its closed list: %s", val, k, raw)
				}
			case float64, bool:
				if traceStrings[k] != nil {
					t.Fatalf("%q holds %v, not a string: %s", k, val, raw)
				}
			case map[string]any:
				walk(k, val)
			case []any:
				for _, item := range val {
					m, isObj := item.(map[string]any)
					if !isObj {
						t.Fatalf("%q holds %v: %s", k, item, raw)
					}
					walk(k, m)
				}
			default:
				t.Fatalf("%q holds %v: %s", k, val, raw)
			}
		}
	}
	walk("", doc)
}

// FuzzPolicyTraceIsClosedVocabulary feeds arbitrary tool names, arguments, finish strings and
// field values to the trace writer. Each key of a trace is in a fixed list, each string value
// is in a closed list, and a finish string is stored only as its class.
func FuzzPolicyTraceIsClosedVocabulary(f *testing.F) {
	// canary is a lowercase word that a model could write, as a contact label.
	const canary = "zorbleflax"
	f.Add("wallet_overview", []byte(`{}`), "stop", "recipient")
	f.Add("propose_transfer", []byte(`{"to":"[ADDR_1]","amount":"0.1"}`), "tool_use", "Origin-From-Page")
	f.Add("sk-canary-0123456789abcdef", []byte(`{"seed":"test test test test test test test test test test test junk"}`), "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", "")
	f.Add("", []byte(`not json`), "", strings.Repeat("a", 25))
	f.Add(canary, []byte(`{"`+canary+`":"`+canary+`"}`), canary, canary)
	f.Add("propose_transfer", []byte(`{"to":"`+canary+`","amount":"`+canary+`"}`), canary, canary)
	f.Fuzz(func(t *testing.T, name string, args []byte, finish, field string) {
		mem := &memStore{}
		p := newScripted(
			scriptStep{out: model.Outcome{Finish: finish, Calls: []model.Call{
				{Name: name, Args: args}, {Name: "wallet_overview", Args: args}, {Name: "explain_tx", Args: args},
				{Name: "propose_transfer", Args: args}, {Name: name, Args: args}, {Name: canary, Args: args},
			}}},
			scriptStep{chunks: []string{"Done."}, out: model.Outcome{Finish: finish}},
		)
		catalog := Catalog{readTool(), proposeTool(), webTool(), patternTool()}
		tr := Turn{
			ID: "t", ConversationID: "c", TurnSeq: 1, ModelID: "m", UserText: "u", Step: p.step,
			Catalog:     catalog,
			ScreenReply: func(_ context.Context, s string) (string, error) { return s, nil },
			Classify:    func(error) (string, string) { return "provider_error", "error" },
		}
		NewEngine(mem, nil).Run(context.Background(), tr)
		for i, d := range mem.diags {
			if mem.kinds[i] == store.StepTool {
				if d.PolicyTraceJSON == "" {
					t.Fatalf("tool step %d has no trace", i)
				}
				checkClosedTrace(t, d.PolicyTraceJSON)
				continue
			}
			if !slices.Contains([]string{"", "stop", "length", "tool_calls", "content_filter", "other"}, d.FinishReason) {
				t.Fatalf("finish reason %q", d.FinishReason)
			}
			if !hex64.MatchString(d.RequestDigest) || d.PolicyTraceJSON != "" {
				t.Fatalf("model step diagnostics %+v", d)
			}
		}
		fields := []Field{
			{Name: field, Role: FieldRole(field), Kind: ValueKind(field), Origin: Origin(field), Authority: AuthorityClass(field)},
			{Name: canary, Role: FieldRole(canary), Kind: ValueKind(canary), Origin: Origin(canary), Authority: AuthorityClass(canary)},
		}
		in := policyInput(catalog[len(name)%len(catalog)].Params(), fields, Flags{}, TurnKind(len(field)%4), false, Decision{Answer: Answer(len(field) % 4), Code: field})
		raw, err := json.Marshal(PolicyTrace{V: 1, Gate: GatePolicy, Policy: in, Spec: specTrace(Spec{Reads: Reads(len(name)), Egress: Egress(len(name)), Effect: Effect(len(name)), Spends: Spend(len(name))})})
		if err != nil {
			t.Fatal(err)
		}
		checkClosedTrace(t, string(raw))
	})
}
