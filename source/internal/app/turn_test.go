package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// activateLoopbackModel tests and activates a llama-server-style connection at srv, on the
// JSON fallback wire that the fake servers answer.
func activateLoopbackModel(t *testing.T, h *testHarness, srv *httptest.Server) {
	t.Helper()
	ctx := context.Background()
	h.api.jsonWire = true
	draft := ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1", ModelID: "qwen-test", SetDefault: true}
	res, err := h.api.TestModelDraft(ctx, draft)
	if err != nil {
		t.Fatal(err)
	}
	draft.DraftID, draft.Revision = res.DraftID, res.Revision
	if _, err := h.api.ActivateModel(ctx, draft); err != nil {
		t.Fatal(err)
	}
}

func TestDuplicateSendWithoutReplyRecordIsCorruptNotSuccess(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	activateLoopbackModel(t, h, newLoopbackModelServer(t))
	conv, err := h.api.CreateConversation(ctx, CreateConversationRequest{})
	if err != nil {
		t.Fatal(err)
	}
	// A lone user row, as the pre-StartTurn code could leave after a crash between writes.
	if _, err := h.store.AppendMessage(ctx, store.Message{
		ConversationID: conv.Conversation.ID, Role: store.RoleUser, TurnID: "turn-x",
		RequestID: "req-1", Text: "hi", Status: store.StatusComplete,
	}); err != nil {
		t.Fatal(err)
	}
	_, err = h.api.SendChat(ctx, SendChatRequest{ConversationID: conv.Conversation.ID, Text: "hi", RequestID: "req-1"})
	if apiCode(err) != "corrupt_history" {
		t.Fatalf("SendChat retry over a lone user row: err=%v, want corrupt_history", err)
	}
}

// pageNotifier stands in for the desktop page. It hands each chat.done to the test and holds
// the turn inside Notify until the test has acted on it, so anything the turn does after
// posting chat.done happens after the page's next send, never before it.
type pageNotifier struct {
	*recordingNotifier
	done chan pageDone
	gone chan struct{}
}

type pageDone struct {
	notice ChatDoneNotice
	acted  chan struct{}
}

func newPageNotifier(t *testing.T, h *testHarness) *pageNotifier {
	n := &pageNotifier{recordingNotifier: h.notifier, done: make(chan pageDone), gone: make(chan struct{})}
	h.api.notifier = n
	// Runs before the harness shuts the API down, which waits for every turn.
	t.Cleanup(func() { close(n.gone) })
	return n
}

func (n *pageNotifier) Notify(notice Notice) {
	d, ok := notice.Payload.(ChatDoneNotice)
	if notice.Kind != "chat.done" || !ok {
		n.recordingNotifier.Notify(notice)
		return
	}
	acted := make(chan struct{})
	select {
	case n.done <- pageDone{notice: d, acted: acted}:
	case <-n.gone:
		return
	}
	select {
	case <-acted:
	case <-n.gone:
	}
}

// next waits for a chat.done and runs act while the turn is still posting it.
func (n *pageNotifier) next(t *testing.T, act func()) ChatDoneNotice {
	t.Helper()
	select {
	case d := <-n.done:
		defer close(d.acted)
		act()
		return d.notice
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for chat.done")
		return ChatDoneNotice{}
	}
}

// The page sends the next message as soon as it sees chat.done, or as soon as a send that
// failed in setup returns. However the turn ended, the conversation must take that message.
func TestSendOnChatDoneStartsTheNextTurn(t *testing.T) {
	addr := (core.Address{0xab, 0xcd}).Checksum()
	var calls atomic.Int32
	holdFirst := func(w http.ResponseWriter, r *http.Request, body string) {
		if calls.Add(1) == 1 {
			<-r.Context().Done()
			return
		}
		replyWith("A nonce counts your transactions.")(w, r, body)
	}
	askAmount := func(w http.ResponseWriter, _ *http.Request, body string) {
		history := chatMessages(t, body)
		user := history[len(history)-1]
		if strings.Contains(user, "Send 1 ETH") {
			writeSSE(w, `{"tool":"reply","args":{"text":"Choose the amount in the open question."}}`)
			return
		}
		args := oneTransfer(vault.TrustedAddressHandleRe.FindString(user), "1", "ETH", "")
		writeSSE(w, `{"tool":"`+draftTransferTool+`","args":`+string(args)+`}`)
	}
	for _, tc := range []struct {
		name        string
		reply       func(http.ResponseWriter, *http.Request, string)
		wallet      bool
		first, next string
		stop        bool
		// state is the first turn's chat.done state; blocked is its setup error instead.
		state, blocked string
		nextState      string
	}{
		{name: "answered", reply: replyWith("Gas is the fee you pay."), first: "What is gas?", next: "And a nonce?", state: "answered", nextState: "answered"},
		{name: "failed", reply: replyWith(), first: "What is gas?", next: "And a nonce?", state: "failed", nextState: "failed"},
		{name: "stopped", reply: holdFirst, first: "What is gas?", next: "And a nonce?", stop: true, state: "stopped", nextState: "answered"},
		// The open question must be saved by then: without it this exact request would be
		// planned locally and proposed instead of going to the model.
		{name: "question", reply: askAmount, wallet: true, first: "Send one ETH to " + addr, next: "Send 1 ETH to " + addr, state: "proposed", nextState: "answered"},
		{name: "setup failed", reply: replyWith("Gas is the fee you pay."), first: "Send 1 ETH to 0x70997970C51812DC3a010C7d01b50e0d17dc79C8", next: "What is gas?", blocked: "input_blocked", nextState: "answered"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var h *testHarness
			var llama *fakeLlama
			if tc.wallet {
				h, llama = newGroundingFixture(t, tc.reply)
			} else {
				h = newTestHarness(t)
				llama = newFakeLlama(t, tc.reply)
				activateLoopbackModel(t, h, llama.srv)
			}
			page := newPageNotifier(t, h)
			convID := newConversation(t, h)
			first := SendChatRequest{ConversationID: convID, Text: tc.first, RequestID: "first"}
			next := SendChatRequest{ConversationID: convID, Text: tc.next, RequestID: "next"}

			_, err := h.api.SendChat(ctx, first)
			switch {
			case tc.blocked != "":
				if apiCode(err) != tc.blocked {
					t.Fatalf("first send = %v, want %s", err, tc.blocked)
				}
				if _, err := h.api.SendChat(ctx, next); err != nil {
					t.Fatalf("send right after a failed setup = %v", err)
				}
			case err != nil:
				t.Fatal(err)
			default:
				if tc.stop {
					<-llama.arrived
					if res, err := h.api.StopChat(ctx, StopChatRequest{ConversationID: convID}); err != nil || !res.Stopped {
						t.Fatalf("StopChat = %+v, %v", res, err)
					}
				}
				var nextErr error
				done := page.next(t, func() { _, nextErr = h.api.SendChat(ctx, next) })
				if done.State != tc.state {
					t.Fatalf("first turn chat.done = %+v, want state %s", done, tc.state)
				}
				if nextErr != nil {
					t.Fatalf("send on chat.done = %v", nextErr)
				}
			}
			if done := page.next(t, func() {}); done.State != tc.nextState {
				t.Fatalf("next turn chat.done = %+v, want state %s", done, tc.nextState)
			}
		})
	}
}

func TestHistoryWriteFailureDuringReplyFailsClosed(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	var hold atomic.Bool
	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/chat/completions" && hold.Load() {
			arrived <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"OK"}}]}`))
	}))
	t.Cleanup(srv.Close)
	draft := ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1", ModelID: "qwen-test", StreamEnabled: new(bool), SetDefault: true}
	res, err := h.api.TestModelDraft(ctx, draft)
	if err != nil {
		t.Fatal(err)
	}
	draft.DraftID, draft.Revision = res.DraftID, res.Revision
	if _, err := h.api.ActivateModel(ctx, draft); err != nil {
		t.Fatal(err)
	}
	hold.Store(true)

	conv, err := h.api.CreateConversation(ctx, CreateConversationRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: conv.Conversation.ID, Text: "hello", RequestID: "req-1"}); err != nil {
		t.Fatal(err)
	}
	// Close the database after the request starts so its step and turn cannot finish.
	<-arrived
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	close(release)
	done := h.notifier.waitDone(t)
	if !done.HistoryWriteFailed || done.WriteFailures != 1 || done.Status != "error" ||
		done.State != "failed" || done.ErrorCode != turn.CodeHistoryWrite || done.Text != "" {
		t.Fatalf("chat.done = %+v", done)
	}
}
