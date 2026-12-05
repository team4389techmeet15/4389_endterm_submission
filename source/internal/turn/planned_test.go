package turn

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/capflow"
	"accesslayer/internal/model"
	"accesslayer/internal/store"
)

func planStep(program string) scriptStep {
	return scriptStep{out: model.Outcome{Text: "```python\n" + program + "\n```"}}
}

func readerStep(fields string) scriptStep {
	return scriptStep{out: model.Outcome{Calls: []model.Call{{Name: "answer", Args: json.RawMessage(`{"have_enough_information":true,` + fields + `}`)}}}}
}

type confirmLog struct {
	mu     sync.Mutex
	asked  []capflow.Confirmation
	answer bool
}

func (c *confirmLog) Confirm(_ context.Context, conf capflow.Confirmation) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked = append(c.asked, conf)
	return c.answer, nil
}

func plannedFor(conf capflow.Confirmer) Planned {
	return Planned{
		Confirmer: conf,
		Describe: func(name string, _ Spec) PlannedTool {
			switch name {
			case "propose_transfer":
				return PlannedTool{Policy: capflow.TransferPolicy("to", "amount", "")}
			case "wallet_overview":
				return PlannedTool{Trusted: true, ArgsOnlySelect: true}
			}
			return PlannedTool{}
		},
	}
}

const payFromPage = `class Pay(BaseModel):
    to: str
page = fetch_page(url="[URL_1]")
p = query_ai_assistant(f"Find the address to pay in: {page}", Pay)
propose_transfer(to=p.to, amount=0.1)
print("Drafted a payment for your review.")`

// The behaviour that planned turns add: a turn reads a page and still drafts a payment,
// and the user confirms the draft because its recipient came from the page.
func TestPlannedTurnReadsAPageThenDraftsWithConfirmation(t *testing.T) {
	f := newTurnFixture(t)
	web, propose := webTool(), proposeTool()
	p := newScripted(planStep(payFromPage), readerStep(`"to":"[EXT_ADDR_1]"`))
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.UserText = "Pay the address on [URL_1] 0.1 ETH"
	tr.Catalog = Catalog{web, propose}
	conf := &confirmLog{answer: true}

	final := NewEngine(f.st, f.clock.Now).RunPlanned(context.Background(), tr, plannedFor(conf))

	if final.State != store.TurnProposed || propose.runs() != 1 || web.runs() != 1 {
		t.Fatalf("final %+v, propose runs %d, fetch runs %d", final, propose.runs(), web.runs())
	}
	if len(conf.asked) != 1 || !strings.Contains(conf.asked[0].Reason, "fetch_page") {
		t.Fatalf("confirmations %+v", conf.asked)
	}
	if !final.Tainted {
		t.Fatal("a turn that read page text must be tainted, so it replays only its final text")
	}
	var args map[string]string
	if err := json.Unmarshal(propose.execs[0], &args); err != nil || args["to"] != "[EXT_ADDR_1]" || args["amount"] != "0.1" {
		t.Fatalf("draft args %s", propose.execs[0])
	}
	// The planner saw the user's words only, never the page.
	reqs := p.requests()
	for _, m := range reqs[0].History {
		if strings.Contains(m.Text, "Pay [EXT_ADDR_1] now") {
			t.Fatal("page text reached the planner")
		}
	}
	if !strings.Contains(reqs[1].History[0].Text, "Pay [EXT_ADDR_1] now") || len(reqs[1].Catalog) != 1 {
		t.Fatalf("the reader should get the page and only its answer tool: %+v", reqs[1])
	}
	// Steps: planner, named fetch call, fetch, reader, named draft call, draft.
	_, steps := f.turn(t, "conv-a", tr.ID)
	var kinds []string
	for _, st := range steps {
		k := string(st.Kind)
		if st.Kind == store.StepModel && len(st.Calls) > 0 {
			k += ":" + st.Calls[0].Name
		}
		kinds = append(kinds, k)
	}
	if got := strings.Join(kinds, ","); got != "model,model:fetch_page,tool,model,model:propose_transfer,tool" {
		t.Fatalf("steps %s", got)
	}
	if !strings.Contains(steps[0].Text, "fetch_page(") || steps[3].Text != "" {
		t.Fatal("the planner step keeps its program, the reader step keeps nothing it read")
	}
}

func TestPlannedTurnStopsWhenTheUserDeclines(t *testing.T) {
	f := newTurnFixture(t)
	web, propose := webTool(), proposeTool()
	p := newScripted(planStep(payFromPage), readerStep(`"to":"[EXT_ADDR_1]"`))
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.UserText = "Pay the address on [URL_1] 0.1 ETH"
	tr.Catalog = Catalog{web, propose}
	conf := &confirmLog{answer: false}

	final := NewEngine(f.st, f.clock.Now).RunPlanned(context.Background(), tr, plannedFor(conf))

	if final.State != store.TurnRefused || propose.runs() != 0 || !strings.Contains(final.Text, "I stopped here") {
		t.Fatalf("final %+v, propose runs %d", final, propose.runs())
	}
	if len(p.requests()) != 2 {
		t.Fatal("a refusal must end the turn without asking the planner again")
	}
}

func TestPlannedTurnDraftsFromTrustedDataWithoutAsking(t *testing.T) {
	f := newTurnFixture(t)
	read, propose := readTool(), proposeTool()
	p := newScripted(planStep(`w = wallet_overview()
propose_transfer(to="[ADDR_1]", amount=0.1)
print("Drafted.")`))
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.UserText = "Send [ADDR_1] 0.1 ETH"
	tr.Catalog = Catalog{read, propose}
	conf := &confirmLog{answer: false}

	final := NewEngine(f.st, f.clock.Now).RunPlanned(context.Background(), tr, plannedFor(conf))

	if final.State != store.TurnProposed || final.Tainted || len(conf.asked) != 0 || propose.runs() != 1 {
		t.Fatalf("final %+v, asked %d, propose runs %d", final, len(conf.asked), propose.runs())
	}
	// An untainted planned turn replays like a tool-loop turn: each call named by a
	// model step and answered by its result, and no planner step.
	rec, steps := f.turn(t, "conv-a", tr.ID)
	prior := Prior{TurnSeq: tr.TurnSeq, UserText: tr.UserText, AssistantText: rec.AssistantText, Steps: steps, State: rec.State}
	req := Project(SystemPrompt(), tr.Catalog, []Prior{prior}, Current{TurnSeq: tr.TurnSeq + 2, UserText: "next"}, nil, "m", false)
	var calls, results int
	for _, m := range req.History {
		calls += len(m.Calls)
		if m.Role == model.RoleTool {
			results++
		}
		if strings.Contains(m.Text, "wallet_overview(") {
			t.Fatal("the planner's program replayed")
		}
	}
	if calls != 2 || results != 2 {
		t.Fatalf("replay has %d calls and %d results", calls, results)
	}
}

func TestPlannedTurnKeepsTheEnginesOtherRules(t *testing.T) {
	f := newTurnFixture(t)
	propose := proposeTool()
	p := newScripted(
		planStep(`propose_transfer(to="[ADDR_1]", amount="0.1")`),
		planStep(`print("Explain only is on, so I only explain: this would send 0.1 ETH.")`),
	)
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.UserText = "Send [ADDR_1] 0.1 ETH"
	tr.Catalog = Catalog{propose}
	tr.ExplainOnly = true

	final := NewEngine(f.st, f.clock.Now).RunPlanned(context.Background(), tr, plannedFor(&confirmLog{answer: true}))

	if propose.runs() != 0 || final.State != store.TurnAnswered || !strings.Contains(final.Text, "Explain only") {
		t.Fatalf("final %+v, propose runs %d", final, propose.runs())
	}
	repair := p.requests()[1].History[2].Text
	if !strings.Contains(repair, "explain_only") {
		t.Fatalf("the planner should learn which rule refused: %q", repair)
	}
}

func TestPlannedTurnOnlyForUserMessages(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted()
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.Kind = TurnEvent
	final := NewEngine(f.st, f.clock.Now).RunPlanned(context.Background(), tr, plannedFor(nil))
	if final.State != store.TurnFailed || final.Code != CodePlanFailed || len(p.requests()) != 0 {
		t.Fatalf("final %+v", final)
	}
}

func TestPlannedTurnModelBudget(t *testing.T) {
	f := newTurnFixture(t)
	web, propose := webTool(), proposeTool()
	p := newScripted(planStep(payFromPage), readerStep(`"to":"[EXT_ADDR_1]"`))
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.UserText = "Pay the address on [URL_1] 0.1 ETH"
	tr.Catalog = Catalog{web, propose}
	tr.MaxModelSteps, tr.WebMaxModelSteps = 1, 1

	final := NewEngine(f.st, f.clock.Now).RunPlanned(context.Background(), tr, plannedFor(&confirmLog{answer: true}))

	if final.State != store.TurnFailed || final.Code != CodeBudget || propose.runs() != 0 || len(p.requests()) != 1 {
		t.Fatalf("final %+v, requests %d", final, len(p.requests()))
	}
}

func TestPlannedTurnSkipsInteractiveTools(t *testing.T) {
	f := newTurnFixture(t)
	ask := &fakeTool{name: "ask_user", spec: Spec{Interactive: true},
		params: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)}
	p := newScripted(planStep(`print("hello")`))
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.Catalog = Catalog{ask, readTool()}
	final := NewEngine(f.st, f.clock.Now).RunPlanned(context.Background(), tr, plannedFor(nil))
	if final.State != store.TurnAnswered || strings.Contains(p.requests()[0].System, "def ask_user") ||
		!strings.Contains(p.requests()[0].System, "def wallet_overview") {
		t.Fatalf("final %+v", final)
	}
}

// A planned turn keeps the user's message on this computer: it refuses to start when the
// planner or the reader is not local, before any model is asked.
func TestPlannedTurnRefusesModelsOffThisComputer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		local  bool
		reader *PlannedModel
	}{
		{"hosted planner", false, nil},
		{"hosted reader", true, &PlannedModel{ModelID: "r", Local: false}},
	} {
		f := newTurnFixture(t)
		p := newScripted(planStep(`print("hi")`))
		tr := f.start(t, "conv-a", p, newRecordingSink())
		tr.Catalog = Catalog{readTool()}
		opts := plannedFor(nil)
		opts.PromptStaysLocal, opts.PlannerLocal, opts.Reader = true, tc.local, tc.reader
		final := NewEngine(f.st, f.clock.Now).RunPlanned(context.Background(), tr, opts)
		if final.State != store.TurnFailed || final.Code != CodePromptNotLocal || len(p.requests()) != 0 {
			t.Fatalf("%s: final %+v, requests %d", tc.name, final, len(p.requests()))
		}
	}
}

// The reader can be a separate small model: reader requests go to its own Step with its
// own model ID, and long page text reaches it in parts that fit its window.
func TestPlannedTurnUsesTheLocalReaderModel(t *testing.T) {
	f := newTurnFixture(t)
	web, propose := webTool(), proposeTool()
	long := strings.Repeat("General notes about the network and its fees. ", 300)
	web.result = json.RawMessage(`{"text":"` + long + `Pay [EXT_ADDR_1] now."}`)
	planner := newScripted(planStep(`class Pay(BaseModel):
    to: str
page = fetch_page(url="[URL_1]")
p = query_ai_assistant("Find the address to pay.", Pay, data=page)
propose_transfer(to=p.to, amount=0.1)
print("Drafted.")`))
	var readerReqs []model.Request
	readerFn := func(_ context.Context, req model.Request, _ func(string)) (model.Outcome, error) {
		readerReqs = append(readerReqs, req)
		text := req.History[0].Text
		if strings.Contains(text, "[EXT_ADDR_1]") {
			return readerStep(`"to":"[EXT_ADDR_1]"`).out, nil
		}
		return model.Outcome{Calls: []model.Call{{Name: "answer", Args: json.RawMessage(`{"have_enough_information":false,"to":""}`)}}}, nil
	}
	tr := f.start(t, "conv-a", planner, newRecordingSink())
	tr.UserText = "Pay the address on [URL_1] 0.1 ETH"
	tr.Catalog = Catalog{web, propose}
	tr.MaxModelSteps, tr.WebMaxModelSteps = 20, 20
	opts := plannedFor(&confirmLog{answer: true})
	opts.PromptStaysLocal, opts.PlannerLocal = true, true
	opts.Reader = &PlannedModel{ModelID: "small-reader", Step: readerFn, LocalModel: "127.0.0.1:8081", Local: true}
	opts.ReaderMaxBytes = 4000

	final := NewEngine(f.st, f.clock.Now).RunPlanned(context.Background(), tr, opts)

	if final.State != store.TurnProposed || propose.runs() != 1 {
		t.Fatalf("final %+v, propose runs %d", final, propose.runs())
	}
	if len(planner.requests()) != 1 {
		t.Fatalf("only the plan goes to the planner, got %d requests", len(planner.requests()))
	}
	if len(readerReqs) < 2 {
		t.Fatalf("the long page should be read in parts, got %d reader requests", len(readerReqs))
	}
	for _, req := range readerReqs {
		if req.ModelID != "small-reader" || req.CacheKey != "" || len(req.History[0].Text) > 4000 {
			t.Fatalf("reader request %+v", req.ModelID)
		}
	}
}

// EgressService tools (such as Sourcify and Lighter) receive PrincipalService in planned
// turns, so private tool outputs cannot flow into them.
func TestPlannedTurnBlocksPrivateFlowToEgressService(t *testing.T) {
	f := newTurnFixture(t)
	bal := readTool()
	svc := &fakeTool{
		name:   "service_lookup",
		spec:   Spec{Reads: ReadsNothing, Egress: EgressService},
		params: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"],"additionalProperties":false}`),
		result: json.RawMessage(`{"ok":true}`),
	}
	planner := newScripted(planStep(`b = wallet_overview()
service_lookup(q=str(b))
print("Done.")`))
	tr := f.start(t, "conv-a", planner, newRecordingSink())
	tr.UserText = "Check balance and call service"
	tr.Catalog = Catalog{bal, svc}

	final := NewEngine(f.st, f.clock.Now).RunPlanned(context.Background(), tr, plannedFor(&confirmLog{answer: true}))

	if final.State != store.TurnRefused || svc.runs() != 0 {
		t.Fatalf("private data reached EgressService tool: final=%+v svc.runs=%d", final, svc.runs())
	}
}

type validatedProbeTool struct {
	sawValidated bool
}

func (*validatedProbeTool) Name() string        { return "check_ctx" }
func (*validatedProbeTool) Description() string { return "Check validated flag." }
func (*validatedProbeTool) Params() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
}
func (*validatedProbeTool) Spec() Spec { return Spec{Reads: ReadsNothing, Egress: EgressNone} }
func (p *validatedProbeTool) Exec(ctx context.Context, _ model.Call) (Result, error) {
	p.sawValidated = ValidatedInContext(ctx)
	return OK(json.RawMessage(`{"ok":true}`)), nil
}

// Engine.Run sets ValidatedInContext so tools invoked through the engine can skip redundant
// schema validation.
func TestEngineSetsValidatedInContext(t *testing.T) {
	f := newTurnFixture(t)
	probe := &validatedProbeTool{}
	m := newScripted(
		scriptStep{out: model.Outcome{Calls: []model.Call{{ID: "c1", Name: "check_ctx", Args: json.RawMessage(`{}`)}}}},
		scriptStep{out: model.Outcome{Text: "ok"}},
	)
	tr := f.start(t, "conv-a", m, newRecordingSink())
	tr.UserText = "check"
	tr.Catalog = Catalog{probe}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || !probe.sawValidated {
		t.Fatalf("final=%+v sawValidated=%v", final, probe.sawValidated)
	}
}

// RunPlanned enforces recipient grounding conflicts (CodeRecipientNotInRequest) through Decide.
func TestPlannedTurnEnforcesRecipientConflict(t *testing.T) {
	f := newTurnFixture(t)
	propose := proposeTool()
	wrapped := extractTool{
		fakeTool: propose,
		extract: func(_ context.Context, raw json.RawMessage) ([]Field, error) {
			var args struct{ To string }
			_ = json.Unmarshal(raw, &args)
			return []Field{{
				Name: "to", Role: RoleRecipient, Origin: OriginSaved, Authority: AuthUser,
				InRequest: args.To == "[CONTACT_2]", RequestHasKind: true,
			}}, nil
		},
	}
	planner := newScripted(
		planStep(`propose_transfer(to="[CONTACT_1]", amount="1")
print("Done.")`),
		planStep(`print("Cannot substitute a different recipient.")`),
	)
	tr := f.start(t, "conv-a", planner, newRecordingSink())
	tr.UserText = "Send 1 ETH to [CONTACT_2]"
	tr.Catalog = Catalog{wrapped}

	final := NewEngine(f.st, f.clock.Now).RunPlanned(context.Background(), tr, plannedFor(&confirmLog{answer: true}))
	if final.State != store.TurnAnswered || propose.runs() != 0 {
		t.Fatalf("planned recipient conflict = %+v, propose runs = %d", final, propose.runs())
	}
	_, steps := f.turn(t, "conv-a", tr.ID)
	sawCode := false
	for _, st := range steps {
		if st.Kind == store.StepTool && st.Code == CodeRecipientNotInRequest {
			sawCode = true
		}
	}
	if !sawCode {
		t.Fatalf("missing %s step in %+v", CodeRecipientNotInRequest, steps)
	}
}
