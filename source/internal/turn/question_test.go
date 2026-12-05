package turn

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"accesslayer/internal/model"
	"accesslayer/internal/store"
)

// An interactive call whose tool refuses it (invalid arguments, a screen refusal) gets its
// result like any call and the turn goes on; only an ok result opens a question.
func TestEngineContinuesWhenAQuestionIsRefused(t *testing.T) {
	f := newTurnFixture(t)
	ask := askTool()
	refused := Fail(CodeInvalidArguments, RetryFixArguments, "The arguments break a rule of this tool.")
	ask.res = &refused
	p := newScripted(toolDecision("ask_user", `{"question":"Which one?"}`), scriptStep{chunks: []string{"Send to which address?"}})
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{ask}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || final.Text != "Send to which address?" || ask.runs() != 1 {
		t.Fatalf("final = %+v, questions %d", final, ask.runs())
	}
	if got := lastResult(t, p.requests()[1]); got.Code != CodeInvalidArguments {
		t.Fatalf("the model read %+v", got)
	}
}

// A question after a draft in the same turn is denied: the turn ends proposed, so its draft
// reaches review, and the model asks in words.
func TestEngineDeniesAQuestionAfterADraft(t *testing.T) {
	f := newTurnFixture(t)
	ask, propose := askTool(), proposeTool()
	p := newScripted(
		toolDecision("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`),
		toolDecision("ask_user", `{"question":"Anything else?"}`),
		scriptStep{chunks: []string{"The draft waits for review."}},
	)
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{ask, propose}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnProposed || ask.runs() != 0 {
		t.Fatalf("final = %+v, questions %d", final, ask.runs())
	}
	if got := lastResult(t, p.requests()[2]); got.Status != StatusDenied || got.Code != CodeQuestionDraft {
		t.Fatalf("question after a draft = %+v", got)
	}
}

// A question and a page read in one step: the read runs first and brings page text, so the
// question is denied with question_after_page_text, and the turn answers in words instead of
// waiting for the user.
func TestQuestionAfterPageTextInOneStepIsDenied(t *testing.T) {
	f := newTurnFixture(t)
	ask, web := askTool(), webTool()
	p := newScripted(
		callsDecision(call("ask_user", `{"question":"Pay this address?"}`), call("fetch_page", `{"url":"[EXT_URL_1]"}`)),
		scriptStep{chunks: []string{"The page names an address. Tell me if you want to pay it."}},
	)
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{ask, web}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || !final.Tainted || ask.runs() != 0 || web.runs() != 1 {
		t.Fatalf("final = %+v, questions %d, fetches %d", final, ask.runs(), web.runs())
	}
	_, steps := f.turn(t, "conv-a", tr.ID)
	var codes []string
	for _, st := range toolSteps(steps) {
		codes = append(codes, st.Tool+":"+st.Outcome+":"+st.Code)
	}
	if want := []string{"fetch_page:ok:", "ask_user:denied:" + CodeQuestionPage}; !reflect.DeepEqual(codes, want) {
		t.Fatalf("tool steps = %v, want %v", codes, want)
	}
}

// carryProbe is an interactive tool that records what an answer turn would take from the turn.
type carryProbe struct {
	*fakeTool
	seen []Carry
}

func (c *carryProbe) Exec(ctx context.Context, call model.Call) (Result, error) {
	c.seen = append(c.seen, CarryOf(ctx))
	return c.fakeTool.Exec(ctx, call)
}

// A question sees the flags of its turn so far, the reads of its own step included. An answer
// turn starts with the carried flags: a search is denied with search_not_first, while a
// question still runs, since no draft or page text carries.
func TestAnswerTurnStartsWithTheCarriedFlags(t *testing.T) {
	f := newTurnFixture(t)
	ask := &carryProbe{fakeTool: askTool()}
	p := newScripted(callsDecision(call("ask_user", `{"question":"Which one?"}`), call("wallet_overview", `{}`)))
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{ask, readTool()}
	if final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr); final.State != store.TurnAwaitingUser ||
		!reflect.DeepEqual(ask.seen, []Carry{{PrivateRead: true}}) {
		t.Fatalf("asking turn = %+v, carry %+v", final, ask.seen)
	}

	for conv, carry := range map[string]Carry{"conv-b": {PrivateRead: true}, "conv-c": {WebCall: true}} {
		ask := &carryProbe{fakeTool: askTool()}
		search := searchTool()
		p := newScripted(toolDecision("search", `{"query":"gas"}`), toolDecision("ask_user", `{"question":"Which one?"}`))
		tr := f.start(t, conv, p, nil)
		tr.Catalog, tr.Kind, tr.Carry, tr.UserText = Catalog{ask, search}, TurnAnswer, carry, ""
		final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
		if got := lastResult(t, p.requests()[1]); got.Status != StatusDenied || got.Code != CodeSearchNotFirst || search.runs() != 0 {
			t.Fatalf("search in an answer turn carrying %+v = %+v", carry, got)
		}
		if final.State != store.TurnAwaitingUser || !reflect.DeepEqual(ask.seen, []Carry{carry}) {
			t.Fatalf("answer turn carrying %+v = %+v, carry %+v", carry, final, ask.seen)
		}
	}
}

// askedPrior is an earlier turn that asked a question: its step called a read and ask_user,
// and the question's call holds result.
func askedPrior(seq int, result string) Prior {
	return Prior{
		TurnSeq:     seq,
		UserText:    "Send [AMT_1] USDC to [CONTACT_1] or [CONTACT_2]",
		Environment: "[Environment]\nwallet: [MY_WALLET]",
		State:       store.TurnAwaitingUser,
		Steps: []store.TurnStep{
			{N: 1, Kind: store.StepModel, Outcome: outcomeCall, Calls: []store.StepCall{
				{ID: "call_1", Name: "ask_user", Args: json.RawMessage(`{"question":"Which one?","kind":"choice","choices":["[CONTACT_1]","[CONTACT_2]"]}`)},
			}},
			{N: 2, Kind: store.StepTool, Tool: "ask_user", CallID: "call_1", Outcome: outcomeAwaiting, ResultJSON: result},
		},
	}
}

// A turn that asked replays its call and the call's result with no closing line, and an answer
// turn started by a click sends only its [Environment] block as its user message.
func TestProjectReplaysAQuestionAndAClickAnswer(t *testing.T) {
	const answer = `{"status":"ok","data":{"answer":"[CONTACT_2]"}}`
	cur := Current{TurnSeq: 3, Environment: "[Environment]\nwallet: [MY_WALLET]"}
	req := Project(systemPrompt, nil, []Prior{askedPrior(1, answer)}, cur, nil, "m", false)
	want := []model.Message{
		{Role: model.RoleUser, Text: "Send [AMT_1] USDC to [CONTACT_1] or [CONTACT_2]\n\n[Environment]\nwallet: [MY_WALLET]"},
		{Role: model.RoleAssistant, Calls: []model.Call{{ID: "t1_call_1", Name: "ask_user",
			Args: json.RawMessage(`{"question":"Which one?","kind":"choice","choices":["[CONTACT_1]","[CONTACT_2]"]}`)}}},
		{Role: model.RoleTool, CallID: "t1_call_1", Result: json.RawMessage(answer)},
		{Role: model.RoleUser, Text: "[Environment]\nwallet: [MY_WALLET]"},
	}
	if !reflect.DeepEqual(req.History, want) {
		t.Fatalf("history:\n%s", history(req))
	}
	checkPairing(t, req)
}
