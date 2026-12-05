package turn

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"accesslayer/internal/model"
	"accesslayer/internal/store"
)

// A follow-up turn after a confirmed transaction runs no tool. One that diagnoses a revert runs
// only tools that read: no effect, no page text, no question, nothing sent but resolved
// values. Every refusal is event_turn, whatever the turn's other flags.
func TestDecideOnFollowUpTurns(t *testing.T) {
	read := Spec{Reads: ReadsPrivate, Egress: EgressResolved}
	local := Spec{}
	for _, tc := range []struct {
		name     string
		spec     Spec
		diagnose bool
		allow    bool
	}{
		{"read after confirmed", read, false, false},
		{"local read after confirmed", local, false, false},
		{"read after reverted", read, true, true},
		{"local read after reverted", local, true, true},
		{"page read after reverted", Spec{Ingests: true, Egress: EgressURL}, true, false},
		{"search after reverted", Spec{Ingests: true, Egress: EgressFreeText}, true, false},
		{"free text out after reverted", Spec{Egress: EgressFreeText}, true, false},
		{"url out after reverted", Spec{Egress: EgressURL}, true, false},
		{"service read after reverted", Spec{Reads: ReadsPrivate, Egress: EgressService}, true, false},
		{"service read after confirmed", Spec{Reads: ReadsPrivate, Egress: EgressService}, false, false},
		{"draft after reverted", Spec{Reads: ReadsPrivate, Egress: EgressResolved, Effect: EffectDraft}, true, false},
		{"permission after reverted", Spec{Effect: EffectPermission}, true, false},
		{"local write after reverted", Spec{Effect: EffectLocalWrite}, true, false},
		{"question after reverted", Spec{Interactive: true}, true, false},
		{"question after confirmed", Spec{Interactive: true}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, flags := range []Flags{{Diagnose: tc.diagnose}, {Diagnose: tc.diagnose, PrivateRead: true, WebCall: true}} {
				d := Decide(tc.spec, nil, flags, TurnEvent, false)
				if tc.allow && d.Answer != Allow || !tc.allow && (d.Answer != Deny || d.Code != CodeEventTurn) {
					t.Fatalf("Decide(%+v, %+v) = %+v, allow %v", tc.spec, flags, d, tc.allow)
				}
			}
		})
	}
	if denyMessages[CodeEventTurn] == "" {
		t.Fatal("event_turn has no message")
	}
	// The flag means nothing outside a follow-up turn.
	for _, kind := range []TurnKind{TurnUser, TurnAnswer} {
		if d := Decide(Spec{Effect: EffectDraft}, nil, Flags{Diagnose: true}, kind, false); d.Answer != Allow {
			t.Fatalf("a draft in turn kind %d with Diagnose = %+v", kind, d)
		}
	}
}

// A follow-up turn never pays from the x402 budget (DA-51), even with a tool that otherwise
// only reads; a user turn may.
func TestFollowUpTurnNeverPaysX402(t *testing.T) {
	paying := Spec{Reads: ReadsPrivate, Egress: EgressResolved, Spends: SpendX402Budget}
	if d := Decide(paying, nil, Flags{Diagnose: true}, TurnEvent, false); d.Answer != Deny || d.Code != CodeEventTurn {
		t.Fatalf("x402 spend in a follow-up turn = %+v", d)
	}
	if d := Decide(paying, nil, Flags{}, TurnUser, false); d.Answer != Allow {
		t.Fatalf("the same tool in a user turn = %+v", d)
	}
}

// eventFixtureTurn is a follow-up turn whose catalog holds a read, a page fetch, a draft and a
// question.
func eventFixtureTurn(t *testing.T, f *turnFixture, p *scripted, diagnose bool) (Turn, map[string]*fakeTool) {
	t.Helper()
	tools := map[string]*fakeTool{"read": readTool(), "web": webTool(), "draft": proposeTool(), "ask": askTool()}
	tr := f.start(t, "conv-a", p, nil)
	tr.Catalog = Catalog{tools["read"], tools["web"], tools["draft"], tools["ask"]}
	tr.Kind, tr.Diagnose, tr.UserText = TurnEvent, diagnose, ""
	tr.Events = []string{"[EVENT]Transaction [EXT_TX_1] of the payment of draft D1 is confirmed on chain.[/EVENT]"}
	return tr, tools
}

// A confirmed follow-up turn that answers in words ends after its one step with no budget
// notice in the request.
func TestConfirmedFollowUpEndsAfterOneStep(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(scriptStep{chunks: []string{"Your payment is confirmed."}})
	tr, _ := eventFixtureTurn(t, f, p, false)
	tr.MaxModelSteps = 1
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || final.Text != "Your payment is confirmed." || len(p.requests()) != 1 {
		t.Fatalf("final = %+v after %d requests", final, len(p.requests()))
	}
	for _, m := range p.requests()[0].History {
		if strings.Contains(m.Text, budgetNotice) {
			t.Fatalf("the one step carried the budget notice: %q", m.Text)
		}
	}
}

// When a confirmed follow-up turn calls a tool anyway, no tool runs: the call is denied with
// event_turn, and the model answers in words in the wrap-up step.
func TestConfirmedFollowUpRunsNoTool(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(toolDecision("wallet_overview", `{}`), scriptStep{chunks: []string{"Your payment is confirmed."}})
	tr, tools := eventFixtureTurn(t, f, p, false)
	tr.MaxModelSteps = 1
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || tools["read"].runs() != 0 {
		t.Fatalf("final = %+v, reads %d", final, tools["read"].runs())
	}
	if got := lastResult(t, p.requests()[1]); got.Status != StatusDenied || got.Code != CodeEventTurn {
		t.Fatalf("the model read %+v", got)
	}
}

// A reverted follow-up turn runs a read, and is denied a page fetch, a draft and a question,
// each with event_turn.
func TestRevertedFollowUpRunsOnlyReads(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(
		callsDecision(call("wallet_overview", `{}`), call("fetch_page", `{"url":"[EXT_URL_1]"}`),
			call("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`)),
		toolDecision("ask_user", `{"question":"Try again?"}`),
		scriptStep{chunks: []string{"The transfer reverted; your balance covers a retry."}},
	)
	tr, tools := eventFixtureTurn(t, f, p, true)
	tr.MaxModelSteps, tr.MaxToolCalls = 4, 4
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || tools["read"].runs() != 1 || tools["web"].runs() != 0 || tools["draft"].runs() != 0 || tools["ask"].runs() != 0 {
		t.Fatalf("final = %+v, runs read %d web %d draft %d ask %d", final, tools["read"].runs(), tools["web"].runs(), tools["draft"].runs(), tools["ask"].runs())
	}
	_, steps := f.turn(t, "conv-a", tr.ID)
	var codes []string
	for _, st := range toolSteps(steps) {
		codes = append(codes, st.Tool+":"+st.Outcome+":"+st.Code)
	}
	want := []string{"wallet_overview:ok:", "fetch_page:denied:event_turn", "propose_transfer:denied:event_turn", "ask_user:denied:event_turn"}
	if !reflect.DeepEqual(codes, want) {
		t.Fatalf("tool steps = %v, want %v", codes, want)
	}
}

// The traces of a reverted follow-up turn say what Decide read and answered: the turn kind
// event, the Diagnose flag before and after each call, and event_turn as the code and the rule
// of each refusal, so an offline replay of Decide gives the recorded answer.
func TestFollowUpTraceRecordsDiagnoseAndEventTurn(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(
		callsDecision(call("wallet_overview", `{}`), call("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`)),
		scriptStep{chunks: []string{"The transfer reverted."}},
	)
	tr, _ := eventFixtureTurn(t, f, p, true)
	tr.MaxModelSteps, tr.MaxToolCalls = 4, 4
	if final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr); final.State != store.TurnAnswered {
		t.Fatalf("final = %+v", final)
	}
	diags, err := f.st.ListStepDiagnostics(context.Background(), tr.ID)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, n := range []int{2, 3} {
		var pt PolicyTrace
		if err := json.Unmarshal([]byte(diags[n].PolicyTraceJSON), &pt); err != nil || pt.Policy == nil {
			t.Fatalf("step %d trace %q: %v", n, diags[n].PolicyTraceJSON, err)
		}
		in := pt.Policy
		if in.TurnKind != "event" || !in.FlagsBefore.Diagnose || !pt.FlagsAfter.Diagnose {
			t.Fatalf("step %d trace = %+v, policy %+v", n, pt, in)
		}
		got = append(got, pt.Gate+":"+pt.Rule+":"+in.Answer+":"+in.Code)
	}
	if want := []string{"tool::allow:", "policy:event_turn:deny:event_turn"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("traces = %v, want %v", got, want)
	}
	for _, k := range []TurnKind{TurnUser, TurnAnswer, TurnEvent} {
		if back, ok := KindOf(k.Name()); !ok || back != k {
			t.Fatalf("KindOf(%q) = %d, %v", k.Name(), back, ok)
		}
	}
	if _, ok := KindOf(traceOther); ok {
		t.Fatal("KindOf names a kind for other")
	}
}

// Events travel at the head of their turn's one user message, each in its own block, before
// the user text and the environment block. A turn with no text sends its events and its block.
func TestEventsLeadTheirTurnsUserMessage(t *testing.T) {
	e1 := "[EVENT]Draft D1 was saved and waits for the user's review: transfer 1 ETH to [ADDR_1] on Sepolia.[/EVENT]"
	e2 := "[EVENT]Draft D1 was discarded.[/EVENT]"
	e3 := "[EVENT]Transaction [EXT_TX_1] of the payment of draft D2 reverted on chain.[/EVENT]"
	prior := []Prior{
		{TurnSeq: 1, UserText: "pay", Environment: "[Environment]\nwallet: [MY_WALLET]", AssistantText: "Draft D1 waits.", State: store.TurnProposed},
		{TurnSeq: 3, Events: []string{e1, e2}, UserText: "thanks", Environment: "[Environment]\nwallet: none", AssistantText: "OK.", State: store.TurnAnswered},
	}
	cur := Current{TurnSeq: 5, Events: []string{e3}, Environment: "[Environment]\nwallet: [MY_WALLET]"}
	req := Project(systemPrompt, nil, prior, cur, nil, "m", false)
	want := []model.Message{
		{Role: model.RoleUser, Text: "pay\n\n[Environment]\nwallet: [MY_WALLET]"},
		{Role: model.RoleAssistant, Text: "Draft D1 waits."},
		{Role: model.RoleUser, Text: e1 + "\n\n" + e2 + "\n\nthanks\n\n[Environment]\nwallet: none"},
		{Role: model.RoleAssistant, Text: "OK."},
		{Role: model.RoleUser, Text: e3 + "\n\n[Environment]\nwallet: [MY_WALLET]"},
	}
	if !reflect.DeepEqual(req.History, want) {
		t.Fatalf("history:\n%+v\nwant:\n%+v", req.History, want)
	}
}

// The last request of a follow-up turn is a prefix of the next turn's first request: its
// events replay with the same bytes once it is an earlier turn.
func TestFollowUpTurnReplaysAsAPrefix(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(scriptStep{chunks: []string{"Your payment is confirmed."}})
	tr, _ := eventFixtureTurn(t, f, p, false)
	tr.MaxModelSteps = 1
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered {
		t.Fatalf("final = %+v", final)
	}
	rec, steps := f.turn(t, "conv-a", tr.ID)
	next := Project(systemPrompt, tr.Catalog, []Prior{{
		TurnSeq: tr.TurnSeq, Events: tr.Events, Environment: tr.Environment, AssistantText: rec.AssistantText, Steps: steps, State: rec.State,
	}}, Current{TurnSeq: tr.TurnSeq + 2, UserText: "and now?"}, nil, tr.ModelID, false)
	last := p.requests()[0].History
	if len(next.History) <= len(last) || !reflect.DeepEqual(next.History[:len(last)], last) {
		t.Fatalf("the follow-up turn's request is no prefix of the next one:\n%+v\n%+v", last, next.History)
	}
}

// A diagnose turn runs only reads whose values Go resolved to the user's own services, so a
// call to a fixed third-party service (EgressService) is refused there; a user turn may make it.
func TestDiagnoseTurnRefusesAServiceCall(t *testing.T) {
	service := Spec{Reads: ReadsPrivate, Egress: EgressService}
	if d := Decide(service, nil, Flags{Diagnose: true}, TurnEvent, false); d.Answer != Deny || d.Code != CodeEventTurn {
		t.Fatalf("service call in a diagnose turn = %+v", d)
	}
	if d := Decide(service, nil, Flags{}, TurnUser, false); d.Answer != Allow {
		t.Fatalf("service call in a user turn = %+v", d)
	}
}
