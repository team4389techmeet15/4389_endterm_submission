package main

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"accesslayer/internal/model"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// Canaries that the events fixture plants in the columns of conversation_events and
// turn_questions that no output may print: the local-only columns and the model text of an
// event. Each is letters only, so it passes the token rule, and only the reader's fixed
// columns keep it out.
const (
	eventModelCanary      = "EventModelTextCanary"
	eventDisplayCanary    = "EventDisplayTextCanary"
	eventPayloadCanary    = "EventPayloadCanary"
	eventSubjectCanary    = "EventSubjectCanary"
	questionChoicesCanary = "QuestionChoicesCanary"
	questionAnswerCanary  = "QuestionAnswerCanary"
	questionScopeCanary   = "QuestionScopeCanary"
)

func eventCanaries() []string {
	return []string{eventModelCanary, eventDisplayCanary, eventPayloadCanary, eventSubjectCanary, questionChoicesCanary, questionAnswerCanary, questionScopeCanary}
}

const (
	askParams    = `{"type":"object","properties":{"question":{"type":"string"},"kind":{"type":"string","enum":["confirm","choice"]}},"required":["question","kind"],"additionalProperties":false}`
	searchParams = `{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`
	askArgs      = `{"question":"Shall I go on?","kind":"confirm"}`
	searchArgs   = `{"query":"network fees"}`
	// declinedResult is the stored result of the question's call that the answer turn's start
	// writes when the user closes the question, as the app's questionDeclinedResult.
	declinedResult = `{"status":"declined","message":"The user closed the question without answering."}`
)

// eventsCatalog is the fixture catalog with an interactive ask_user tool and a web search.
// get_balance writes the running turn's mid-turn events, as a watcher records a settlement
// while a turn runs, and ask_user stores its question as the app's tool does.
func eventsCatalog(b *builder) turn.Catalog {
	base := catalog(`{"balance":"[AMT_1]"}`, `{"text":"page words"}`)
	balance := base[0].(fixtureTool)
	balance.exec = func(context.Context, model.Call) turn.Result {
		for _, e := range b.midEvents {
			if err := b.insertEvent(b.conv, e); err != nil {
				return turn.Fail(turn.CodeInternal, turn.RetryNever, "The fixture could not write an event.")
			}
		}
		b.midEvents = nil
		return okData(`{"balance":"[AMT_1]"}`)
	}
	ask := fixtureTool{"ask_user", askParams, turn.Spec{Interactive: true}, func(ctx context.Context, call model.Call) turn.Result {
		q := store.Question{ID: id("q_", b.turnID), ConversationID: b.conv, TurnID: b.turnID, CallID: call.ID, Kind: store.QuestionConfirm,
			Text: "Shall I go on?", ChoicesJSON: `[{"token":"` + questionChoicesCanary + `","label":"` + questionChoicesCanary + `"}]`,
			ScopeJSON: `{"privateRead":true,"bindings":{"[PERSON_1]":"` + questionScopeCanary + `"}}`, CreatedAtMs: b.ms}
		if err := b.s.InsertQuestion(ctx, q, `{"status":"error","code":"superseded"}`); err != nil {
			return turn.Fail(turn.CodeInternal, turn.RetryNever, "The fixture could not store the question.")
		}
		b.question, b.carry = q, turn.CarryOf(ctx)
		return turn.OK(nil)
	}}
	search := fixtureTool{"web_search", searchParams, turn.Spec{Ingests: true, Egress: turn.EgressFreeText}, func(ctx context.Context, _ model.Call) turn.Result {
		turn.MarkWebEvidence(ctx)
		return okData(`{"results":[]}`)
	}}
	return turn.Catalog{balance, base[1], base[2], base[3], ask, search}
}

// fixtureEvent is the nth event of the fixture, with a canary in each column that no output
// may print.
func fixtureEvent(kind store.EventKind, n int, state store.FollowUpState) store.Event {
	return store.Event{Kind: kind, SubjectID: eventSubjectCanary + "_" + strconv.Itoa(n), PayloadJSON: `{"note":"` + eventPayloadCanary + `"}`,
		ModelText: "[EVENT]" + eventModelCanary + " " + string(kind) + "[/EVENT]", DisplayText: eventDisplayCanary + " " + string(kind), FollowUpState: state}
}

func (b *builder) insertEvent(conv string, e store.Event) error {
	e.ID, e.ConversationID, e.CreatedAtMs = id("ev_", conv+e.SubjectID), conv, b.ms
	inserted, err := b.s.InsertEvent(b.ctx, e)
	if err == nil && !inserted {
		err = fmt.Errorf("event %s was not written", e.SubjectID)
	}
	return err
}

// followUpLimits are the policy data and the budgets of a follow-up turn, as the app's
// followUpBudget sets them: a small read-only budget after a reverted payment, else one step
// that runs no tool.
func followUpLimits(claimed []store.Event) (diagnose bool, maxModelSteps, maxToolCalls int) {
	if slices.ContainsFunc(claimed, func(e store.Event) bool { return e.Kind == store.EventReverted }) {
		return true, 4, 4
	}
	return false, 1, 0
}

// eventTurns is one conversation: a first turn that carries an event written before any
// turn; a turn that carries two events, reads private data, records an event while it runs,
// and asks a question; the answer turn of the user's click that closes the question, which
// carries the mid-turn event and starts with the asking turn's private read, so its web search
// is refused; a follow-up turn after a reverted
// payment, which reads and is refused a draft; a user turn; and a follow-up turn after a
// confirmed payment, whose one step budget ends after a refused call.
func eventTurns() []turnSpec {
	p := hosted
	env := "[Environment]\nchain: anvil"
	return []turnSpec{
		{name: "ev_first", conv: "ev", p: p, user: "What is my balance?", env: env,
			events: []store.Event{fixtureEvent(store.EventDraftDiscarded, 1, store.FollowUpNone)},
			script: []out{calls("", call("get_balance", walletArgs)), reply("Your balance is [AMT_1].")}},
		{name: "ev_ask", conv: "ev", p: p, user: "Send [AMT_2] to [CONTACT_1].", env: env,
			events:    []store.Event{fixtureEvent(store.EventDraftCreated, 2, store.FollowUpNone), fixtureEvent(store.EventApproved, 3, store.FollowUpNone)},
			midEvents: []store.Event{fixtureEvent(store.EventSubmitted, 4, store.FollowUpNone)},
			script:    []out{calls("", call("get_balance", walletArgs)), calls("Shall I go on?", call("ask_user", askArgs))}},
		{name: "ev_answer", conv: "ev", p: p, kind: turn.TurnAnswer, env: env,
			answer: &store.QuestionClose{Status: store.QuestionDeclined, AnswerJSON: `{"note":"` + questionAnswerCanary + `"}`, ResultJSON: declinedResult},
			script: []out{calls("", call("web_search", searchArgs)), reply("I cannot search now. The payment is on its way.")}},
		{name: "ev_follow", conv: "ev", p: p, kind: turn.TurnEvent, followUp: true, env: env,
			events: []store.Event{fixtureEvent(store.EventReverted, 5, store.FollowUpPending)},
			script: []out{calls("", call("get_balance", walletArgs), call("draft_payment", draftArgs)), reply("The payment reverted. Your balance covers a retry.")}},
		{name: "ev_after", conv: "ev", p: p, user: "Thanks.", env: env, script: []out{reply("You are welcome.")}},
		{name: "ev_confirmed", conv: "ev", p: p, kind: turn.TurnEvent, followUp: true, env: env,
			events: []store.Event{fixtureEvent(store.EventConfirmed, 6, store.FollowUpPending)},
			script: []out{calls("", call("get_balance", walletArgs)), reply("The payment is confirmed.")}},
	}
}

func buildEventsDB(dir, path string) error {
	b, err := newBuilder(dir, nil)
	if err != nil {
		return err
	}
	b.cat = eventsCatalog(b)
	for _, ts := range eventTurns() {
		if _, err := b.run(ts); err != nil {
			_ = b.s.Close()
			return fmt.Errorf("%s: %w", ts.name, err)
		}
	}
	return b.finish(path)
}
