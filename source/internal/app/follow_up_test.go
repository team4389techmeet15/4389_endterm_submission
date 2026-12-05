package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/model"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// followUpTurn is the turn that ran for event e, with its tool steps as tool:outcome:code.
func (f *followFixture) followUpTurn(t *testing.T, e store.Event) (store.TurnRecord, []string) {
	t.Helper()
	if e.FollowUpTurnID == "" {
		t.Fatalf("event %s has no follow-up turn: %+v", e.ID, e)
	}
	for _, r := range turnsOf(t, f.h.store, f.conv) {
		if r.ID != e.FollowUpTurnID {
			continue
		}
		steps, err := f.h.store.ListTurnSteps(t.Context(), r.ID)
		if err != nil {
			t.Fatal(err)
		}
		var tools []string
		for _, st := range steps {
			if st.Kind == store.StepTool {
				tools = append(tools, st.Tool+":"+st.Outcome+":"+st.Code)
			}
		}
		return r, tools
	}
	t.Fatalf("follow-up turn %s not found", e.FollowUpTurnID)
	return store.TurnRecord{}, nil
}

// waitSkipNotice waits for the notice that the conversation's pending follow-ups were skipped.
func (f *followFixture) waitSkipNotice(t *testing.T) {
	t.Helper()
	waitNotice(t, f.h.notifier, func(n Notice) bool {
		p, ok := n.Payload.(ChatFollowUpSkippedNotice)
		return n.Kind == "chat.follow_up_skipped" && ok && p.ConversationID == f.conv
	})
}

// A local model follows up on a confirmed transaction on its own: one turn of one step that
// carries the event, ends with the model's words, and runs no tool. A call that the model makes
// anyway is denied with event_turn and runs nothing.
func TestLocalConfirmedFollowUpRunsOneStepAndNoTool(t *testing.T) {
	f := newFollowFixture(t, false)
	first, second := f.pay(t, 1), f.pay(t, 2)
	f.m.add(says("Your payment of 0.5 ETH is confirmed."))
	before := len(f.m.requests())
	e := f.settle(t, first, store.EventConfirmed, true)
	if done := f.h.notifier.waitDone(t); done.State != "answered" {
		t.Fatalf("follow-up turn = %+v", done)
	}
	e = f.waitFollowUp(t, e.ID, store.FollowUpDone)
	reqs := f.m.requests()
	if len(reqs) != before+1 {
		t.Fatalf("the follow-up turn made %d model requests, want 1", len(reqs)-before)
	}
	r, tools := f.followUpTurn(t, e)
	if user := reqs[len(reqs)-1].History[len(reqs[len(reqs)-1].History)-1]; user.Role != model.RoleUser || user.Text != e.ModelText+"\n\n"+r.Environment {
		t.Fatalf("follow-up user message = %q", user.Text)
	}
	if r.State != store.TurnAnswered || r.AssistantText != "Your payment of 0.5 ETH is confirmed." || len(tools) != 0 {
		t.Fatalf("follow-up turn = %+v, tools %v", r, tools)
	}

	f.m.add(callsStep(model.Call{Name: chainBalanceTool, Args: json.RawMessage(ethBalanceArgs)}), says("Confirmed."))
	e2 := f.settle(t, second, store.EventConfirmed, true)
	f.h.notifier.waitDone(t)
	e2 = f.waitFollowUp(t, e2.ID, store.FollowUpDone)
	if _, tools := f.followUpTurn(t, e2); !reflect.DeepEqual(tools, []string{chainBalanceTool + ":denied:" + turn.CodeEventTurn}) {
		t.Fatalf("tool steps of the second follow-up = %v", tools)
	}
}

// A follow-up turn's diagnostics row records the budgets that the turn ran with, which its
// start sets from the follow-ups it claimed: one step and no call after a confirmed payment,
// the read-only budget after a reverted one. A user turn records its profile's budgets.
func TestFollowUpTurnRecordsTheBudgetsItRanWith(t *testing.T) {
	f := newFollowFixture(t, false)
	first, second := f.pay(t, 1), f.pay(t, 2)
	f.m.add(says("Your payment is confirmed."))
	confirmed := f.settle(t, first, store.EventConfirmed, true)
	f.h.notifier.waitDone(t)
	confirmed = f.waitFollowUp(t, confirmed.ID, store.FollowUpDone)
	f.m.add(says("The transfer reverted."))
	reverted := f.settle(t, second, store.EventReverted, true)
	f.h.notifier.waitDone(t)
	reverted = f.waitFollowUp(t, reverted.ID, store.FollowUpDone)

	user := turnsOf(t, f.h.store, f.conv)[0]
	cases := []struct {
		turnID, trigger string
		steps, calls    int
	}{
		{confirmed.FollowUpTurnID, "event", confirmedFollowUpSteps, 0},
		{reverted.FollowUpTurnID, "event", diagnoseSteps, diagnoseToolCalls},
		{user.ID, "user", model.LocalNative().Budgets.MaxModelSteps, model.LocalNative().Budgets.MaxToolCalls},
	}
	for _, c := range cases {
		d, err := f.h.store.GetTurnDiagnostics(t.Context(), c.turnID)
		if err != nil || d.TriggerKind != c.trigger || d.MaxModelSteps != c.steps || d.MaxToolCalls != c.calls {
			t.Errorf("turn %s diagnostics = %+v, %v; want %s with %d steps and %d calls", c.turnID, d, err, c.trigger, c.steps, c.calls)
		}
	}
}

// A local model diagnoses a reverted transaction on its own, with a small read-only budget: a
// chain read runs, while a draft, a web search (which ingests page text and pays from the
// x402 budget) and a question are denied with event_turn.
func TestLocalRevertedFollowUpRunsOnlyReads(t *testing.T) {
	f := newFollowFixture(t, false)
	search := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("the follow-up turn reached the search service")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
	}))
	defer search.Close()
	setSearchURL(t, f.h, search.URL)
	d := f.pay(t, 1)
	f.m.add(
		callsStep(
			model.Call{Name: chainBalanceTool, Args: json.RawMessage(ethBalanceArgs)},
			model.Call{Name: draftTransferTool, Args: oneTransfer(f.payeeHandle(t), "0.1", "ETH", "")},
			model.Call{Name: webSearchTool, Args: json.RawMessage(`{"query":"why did my transfer revert"}`)},
		),
		callsStep(model.Call{Name: askUserTool, Args: askArgs("Try again?", "confirm")}),
		says("The transfer reverted. Your balance still covers it."),
	)
	e := f.settle(t, d, store.EventReverted, true)
	f.h.notifier.waitDone(t)
	e = f.waitFollowUp(t, e.ID, store.FollowUpDone)
	r, tools := f.followUpTurn(t, e)
	want := []string{
		chainBalanceTool + ":ok:",
		draftTransferTool + ":denied:" + turn.CodeEventTurn,
		webSearchTool + ":denied:" + turn.CodeEventTurn,
		askUserTool + ":denied:" + turn.CodeEventTurn,
	}
	if r.State != store.TurnAnswered || !reflect.DeepEqual(tools, want) {
		t.Fatalf("follow-up turn = %+v, tools %v, want %v", r, tools, want)
	}
	if n := tableRows(t, f.h.store, "drafts"); n != 1 {
		t.Fatalf("%d drafts, want only the seeded one", n)
	}
}

// A hosted model follows up on a settlement on its own, as a model on this Mac does (spec 11.5):
// one follow-up turn, one model request, and a click afterwards is refused.
func TestHostedFollowUpRunsOnItsOwn(t *testing.T) {
	f := newFollowFixture(t, true)
	d := f.pay(t, 1)
	f.m.add(says("Your payment is confirmed."))
	before := len(f.m.requests())
	e := f.settle(t, d, store.EventConfirmed, true)
	if done := f.h.notifier.waitDone(t); done.State != "answered" {
		t.Fatalf("follow-up turn = %+v", done)
	}
	if e = f.waitFollowUp(t, e.ID, store.FollowUpDone); e.FollowUpTurnID == "" || len(f.m.requests()) != before+1 {
		t.Fatalf("event %+v after %d model requests", e, len(f.m.requests())-before)
	}
	if _, err := f.h.api.TriggerEventFollowUp(t.Context(), TriggerEventFollowUpRequest{ConversationID: f.conv, EventID: e.ID}); apiCode(err) != "follow_up_unavailable" {
		t.Fatalf("click after the follow-up = %v", err)
	}
}

// A user message stops a running follow-up turn at once, and the user turn goes on.
func TestUserMessageStopsARunningFollowUp(t *testing.T) {
	f := newFollowFixture(t, false)
	d := f.pay(t, 1)
	running := make(chan struct{})
	f.m.add(
		func(ctx context.Context, _ model.Request) (model.Outcome, error) {
			close(running)
			<-ctx.Done()
			return model.Outcome{Stopped: true}, nil
		},
		says("Here is what happened."),
	)
	e := f.settle(t, d, store.EventReverted, true)
	select {
	case <-running:
	case <-time.After(5 * time.Second):
		t.Fatal("the follow-up turn did not start")
	}
	res, err := f.h.api.SendChat(t.Context(), SendChatRequest{ConversationID: f.conv, Text: "what went wrong?", RequestID: "user"})
	if err != nil {
		t.Fatalf("SendChat during a follow-up turn = %v", err)
	}
	stopped, answered := f.h.notifier.waitDone(t), f.h.notifier.waitDone(t)
	if stopped.State != string(store.TurnStopped) || answered.TurnID != res.TurnID || answered.State != "answered" {
		t.Fatalf("follow-up %+v, user turn %+v", stopped, answered)
	}
	if e = f.waitFollowUp(t, e.ID, store.FollowUpDone); e.FollowUpTurnID != stopped.TurnID {
		t.Fatalf("event = %+v", e)
	}
}

// A user message that stops a running follow-up turn but ends before it takes the slot, here
// because its request was cancelled, still lets the pending follow-ups run once the stopped
// turn ends.
func TestAbandonedUserMessageStillStartsPendingFollowUps(t *testing.T) {
	f := newFollowFixture(t, false)
	first, second := f.pay(t, 1), f.pay(t, 2)
	running, stopping, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	f.m.add(
		func(ctx context.Context, _ model.Request) (model.Outcome, error) {
			close(running)
			<-ctx.Done()
			close(stopping)
			<-release
			return model.Outcome{Stopped: true}, nil
		},
		says("The second payment is confirmed."),
	)
	f.settle(t, first, store.EventReverted, true)
	select {
	case <-running:
	case <-time.After(5 * time.Second):
		t.Fatal("the follow-up turn did not start")
	}
	e := f.settle(t, second, store.EventConfirmed, true)
	if e.FollowUpState != store.FollowUpPending {
		t.Fatalf("event behind the follow-up turn = %+v", e)
	}
	ctx, cancel := context.WithCancel(t.Context())
	sent := make(chan error, 1)
	go func() {
		_, err := f.h.api.SendChat(ctx, SendChatRequest{ConversationID: f.conv, Text: "what happened?", RequestID: "abandoned"})
		sent <- err
	}()
	<-stopping
	cancel()
	if err := <-sent; !errors.Is(err, context.Canceled) {
		t.Fatalf("SendChat = %v, want its cancelled request", err)
	}
	close(release)
	if done := f.h.notifier.waitDone(t); done.State != string(store.TurnStopped) {
		t.Fatalf("stopped follow-up turn = %+v", done)
	}
	e = f.waitFollowUp(t, e.ID, store.FollowUpDone)
	if done := f.h.notifier.waitDone(t); done.TurnID != e.FollowUpTurnID || done.State != string(store.TurnAnswered) {
		t.Fatalf("next follow-up turn = %+v, event %+v", done, e)
	}
}

// Deleting a conversation stops its running turn first, and that turn's end starts none of the
// follow-ups that waited behind it. The stop alone keeps the conversation, so a follow-up that
// started would show; with the delete, no model request and no follow-up turn follow.
func TestDeletingAConversationStartsNoFollowUp(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(f *followFixture) error
	}{
		{"the stop before the delete", func(f *followFixture) error { f.h.api.stopAndWaitTurn(f.conv); return nil }},
		{"the delete", func(f *followFixture) error {
			_, err := f.h.api.DeleteConversation(context.Background(), DeleteConversationRequest{ConversationID: f.conv})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFollowFixture(t, false)
			d := f.pay(t, 1)
			running := make(chan struct{})
			f.m.add(func(ctx context.Context, _ model.Request) (model.Outcome, error) {
				close(running)
				<-ctx.Done()
				return model.Outcome{Stopped: true}, nil
			})
			if _, err := f.h.api.SendChat(t.Context(), SendChatRequest{ConversationID: f.conv, Text: "wait", RequestID: "busy"}); err != nil {
				t.Fatal(err)
			}
			<-running
			if e := f.settle(t, d, store.EventConfirmed, true); e.FollowUpState != store.FollowUpPending {
				t.Fatalf("event behind a running turn = %+v", e)
			}
			before := len(f.m.requests())
			if err := tc.stop(f); err != nil {
				t.Fatal(err)
			}
			// A follow-up that the stopped turn's end kicked has started or given up by now.
			f.h.api.paymentWork.wg.Wait()
			f.h.notifier.mu.Lock()
			defer f.h.notifier.mu.Unlock()
			for _, n := range f.h.notifier.notices {
				if n.Kind == "chat.follow_up" {
					t.Fatalf("a follow-up turn started: %+v", n)
				}
			}
			if n := len(f.m.requests()); n != before {
				t.Fatalf("%d model requests after the stop", n-before)
			}
		})
	}
}

// A follow-up never runs again after a restart: one pending at shutdown is skipped at the next
// start, so a later follow-up turn does not take it; and a settlement that the tracker finds
// after a restart is written skipped and starts no turn.
func TestNoFollowUpRunsAgainAfterARestart(t *testing.T) {
	f := newFollowFixture(t, false)
	first, second, third := f.pay(t, 1), f.pay(t, 2), f.pay(t, 3)
	hold := make(chan struct{})
	f.m.add(func(ctx context.Context, _ model.Request) (model.Outcome, error) {
		close(hold)
		<-ctx.Done()
		return model.Outcome{Stopped: true}, nil
	})
	if _, err := f.h.api.SendChat(t.Context(), SendChatRequest{ConversationID: f.conv, Text: "wait", RequestID: "busy"}); err != nil {
		t.Fatal(err)
	}
	<-hold
	queued := f.settle(t, first, store.EventConfirmed, true)
	if queued.FollowUpState != store.FollowUpPending {
		t.Fatalf("event behind a running turn = %+v", queued)
	}

	f.h = reopen(t, f.h)
	m := &stepModel{}
	f.h.api.modelAdapter = m
	if e, err := f.h.store.GetEvent(t.Context(), f.conv, queued.ID); err != nil || e.FollowUpState != store.FollowUpSkipped || e.FollowUpTurnID != "" {
		t.Fatalf("pending follow-up after a restart = %+v, %v", e, err)
	}
	f.h.api.paymentWork.pass = func(_ context.Context, id string) (TrackPaymentResponse, error) {
		if id != second.Review.ID {
			return TrackPaymentResponse{}, errors.New("still pending")
		}
		return TrackPaymentResponse{State: attempt.Final, Receipt: &receiptView{ReviewID: id, TxHash: txOf(second), Status: "succeeded"}}, nil
	}
	StartExecutionTracking(f.h.api)
	found := f.waitEvent(t, store.EventConfirmed, second.Review.ID+"/"+txOf(second))
	if found.FollowUpState != store.FollowUpSkipped {
		t.Fatalf("settlement found after a restart = %+v", found)
	}

	m.add(says("The third payment is confirmed."))
	live := f.settle(t, third, store.EventConfirmed, true)
	f.h.notifier.waitDone(t)
	live = f.waitFollowUp(t, live.ID, store.FollowUpDone)
	for _, id := range []string{queued.ID, found.ID} {
		if e, err := f.h.store.GetEvent(t.Context(), f.conv, id); err != nil || e.FollowUpState != store.FollowUpSkipped || e.FollowUpTurnID != "" {
			t.Fatalf("event %s after the live follow-up = %+v, %v", id, e, err)
		}
	}
	if n := len(m.requests()); n != 1 {
		t.Fatalf("%d model requests after the restart, want the live follow-up's 1", n)
	}
}

// Settlements that arrive while a turn runs wait behind it and start one follow-up turn,
// which carries every one of them and takes the reverted rules when any reverted.
func TestFollowUpsCoalesceBehindARunningTurn(t *testing.T) {
	f := newFollowFixture(t, false)
	ok, bad := f.pay(t, 1), f.pay(t, 2)
	release := make(chan struct{})
	f.m.add(
		func(ctx context.Context, _ model.Request) (model.Outcome, error) {
			<-release
			return model.Outcome{Text: "Still here."}, nil
		},
		callsStep(model.Call{Name: chainBalanceTool, Args: json.RawMessage(ethBalanceArgs)}),
		says("One payment is confirmed and one reverted."),
	)
	if _, err := f.h.api.SendChat(t.Context(), SendChatRequest{ConversationID: f.conv, Text: "anything new?", RequestID: "busy"}); err != nil {
		t.Fatal(err)
	}
	e1 := f.settle(t, ok, store.EventConfirmed, true)
	e2 := f.settle(t, bad, store.EventReverted, true)
	if e1.FollowUpState != store.FollowUpPending || e2.FollowUpState != store.FollowUpPending {
		t.Fatalf("events behind a running turn = %+v, %+v", e1, e2)
	}
	close(release)
	if done := f.h.notifier.waitDone(t); done.State != "answered" {
		t.Fatalf("user turn = %+v", done)
	}
	if done := f.h.notifier.waitDone(t); done.State != "answered" {
		t.Fatalf("follow-up turn = %+v", done)
	}
	e1, e2 = f.waitFollowUp(t, e1.ID, store.FollowUpDone), f.waitFollowUp(t, e2.ID, store.FollowUpDone)
	r, tools := f.followUpTurn(t, e2)
	if e1.FollowUpTurnID != e2.FollowUpTurnID || !reflect.DeepEqual(tools, []string{chainBalanceTool + ":ok:"}) {
		t.Fatalf("follow-ups %q and %q, tools %v", e1.FollowUpTurnID, e2.FollowUpTurnID, tools)
	}
	reqs := f.m.requests()
	user := reqs[len(reqs)-2].History[len(reqs[len(reqs)-2].History)-1].Text
	if user != e1.ModelText+"\n\n"+e2.ModelText+"\n\n"+r.Environment {
		t.Fatalf("follow-up user message = %q", user)
	}
}

// No follow-up runs while a question waits for the user, nor in a read-only conversation:
// each is skipped, an open chat is told to read its status lines again, the click is refused
// with a closed code, and the model is not asked.
func TestFollowUpIsSkippedWithAnOpenQuestionOrAReadOnlyChat(t *testing.T) {
	t.Run("open question", func(t *testing.T) {
		f := newFollowFixture(t, false)
		d := f.pay(t, 1)
		f.m.add(callsStep(model.Call{Name: askUserTool, Args: askArgs("Which network?", "confirm")}))
		if done := sendAndWait(t, f.h, f.conv, "pay again", "ask"); done.State != string(store.TurnAwaitingUser) {
			t.Fatalf("asking turn = %+v", done)
		}
		before := len(f.m.requests())
		e := f.waitFollowUp(t, f.settle(t, d, store.EventConfirmed, true).ID, store.FollowUpSkipped)
		f.waitSkipNotice(t)
		if _, err := f.h.api.TriggerEventFollowUp(t.Context(), TriggerEventFollowUpRequest{ConversationID: f.conv, EventID: e.ID}); apiCode(err) != "question_open" {
			t.Fatalf("click with an open question = %v", err)
		}
		if n := len(f.m.requests()); n != before || e.FollowUpTurnID != "" {
			t.Fatalf("%d model requests, event %+v", n-before, e)
		}
		if q, err := f.h.store.OpenQuestion(t.Context(), f.conv); err != nil || !q.Answerable() {
			t.Fatalf("the question did not stay open: %+v, %v", q, err)
		}
	})
	t.Run("read-only", func(t *testing.T) {
		f := newFollowFixture(t, false)
		d := f.pay(t, 1)
		// The connection now points at another model on this Mac, so the chat is read-only.
		if err := f.h.store.UpsertModelConnection(t.Context(), store.ModelConnection{
			ID: "model", Label: "Local", Adapter: "openai", Preset: "llama-server", SafeOrigin: "http://127.0.0.1:8090",
			BaseURL: "http://127.0.0.1:8090/v1", ModelID: "qwen", AuthKind: store.AuthNone, CreatedAtMs: 300, UpdatedAtMs: 300,
		}, true); err != nil {
			t.Fatal(err)
		}
		before := len(f.m.requests())
		e := f.waitFollowUp(t, f.settle(t, d, store.EventConfirmed, true).ID, store.FollowUpSkipped)
		f.waitSkipNotice(t)
		if _, err := f.h.api.TriggerEventFollowUp(t.Context(), TriggerEventFollowUpRequest{ConversationID: f.conv, EventID: e.ID}); apiCode(err) != "conversation_read_only" {
			t.Fatalf("click in a read-only chat = %v", err)
		}
		if n := len(f.m.requests()); n != before || !strings.Contains(e.ModelText, "is confirmed on chain") {
			t.Fatalf("%d model requests, event %+v", n-before, e)
		}
	})
}
