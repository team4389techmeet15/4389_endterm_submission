package app

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
)

func TestAmountReplyAtEveryStreamBoundary(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"known", "Try swapping [AMT_1] USDC.", "Try swapping 10 USDC."},
		{"invented", "Try swapping [AMOUNT_RED] USDC.", "Try swapping (amount unavailable) USDC."},
		{"unknown", "Try swapping [AMT_99] USDC.", "Try swapping (amount unavailable) USDC."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			var split atomic.Int64
			llama := newFakeLlama(t, func(w http.ResponseWriter, r *http.Request, body string) {
				i := int(split.Load())
				replyWith(tc.text[:i], tc.text[i:])(w, r, body)
			})
			activateLoopbackModel(t, h, llama.srv)
			for i := 0; i <= len(tc.text); i++ {
				split.Store(int64(i))
				conv := newConversation(t, h)
				coord, err := thread.Open(t.Context(), h.store, conv, thread.Config{})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := coord.RegisterAmounts(t.Context(), 1, []string{"10 USDC"}); err != nil {
					t.Fatal(err)
				}
				before := len(h.notifier.allDeltas())
				done := sendAndWait(t, h, conv, "Explain a swap.", fmt.Sprint(i))
				<-llama.arrived
				shown := h.notifier.allDeltas()[before:]
				if done.State != "answered" || done.Text != tc.want || shown != tc.want {
					t.Fatalf("split %d: done=%+v, stream=%q, want %q", i, done, shown, tc.want)
				}
			}
		})
	}
}

func TestTypedAmountDisplayAcrossPrivacyModesAndRestart(t *testing.T) {
	for _, mode := range allModes {
		t.Run(string(mode), func(t *testing.T) {
			h := newTestHarness(t)
			setupHarnessCleanupRuntime(t, h, core.Sepolia, mode == thread.ModeHostedStrict, "")
			if mode == thread.ModeLocalStrict {
				h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{}}
			}
			var modelText string
			h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
				func(req model.Request) (model.Outcome, error) {
					user := lastUserText(req)
					amount := "10"
					if mode != thread.ModeLocalStandard {
						amount = amtRe.FindString(user)
						if amount == "" || strings.Contains(user, "10 USDC") {
							return model.Outcome{}, fmt.Errorf("typed amount was not protected")
						}
					}
					modelText = "Try swapping " + amount + " USDC."
					return model.Outcome{Text: modelText}, nil
				},
			}}
			conv := newConversation(t, h)
			done := sendAndWait(t, h, conv, "Explain swapping 10 USDC.", "typed")
			want := "Try swapping 10 USDC."
			if done.State != "answered" || done.Text != want || h.notifier.allDeltas() != want {
				t.Fatalf("non-streamed reply = %+v, want %q", done, want)
			}
			next := reopen(t, h, func(req model.Request) (model.Outcome, error) {
				for _, msg := range req.History {
					if msg.Role == model.RoleAssistant && msg.Text == modelText {
						return model.Outcome{Text: "Understood."}, nil
					}
				}
				return model.Outcome{}, fmt.Errorf("stored model reply changed after restart")
			})
			shown, err := next.api.GetConversation(t.Context(), GetConversationRequest{ConversationID: conv})
			if err != nil || len(shown.Messages) != 2 || shown.Messages[1].Text != want {
				t.Fatalf("reopened history = %+v, %v", shown, err)
			}
			if mode != thread.ModeLocalStandard {
				next.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{}}
			}
			if got := sendAndWait(t, next, conv, "Thanks.", "after-restart"); got.State != "answered" || got.Text != "Understood." {
				t.Fatalf("follow-up = %+v", got)
			}
		})
	}
}

func TestAmountReplyDisplayAcrossStreamHistoryAndRepeatedSend(t *testing.T) {
	for _, tc := range []struct{ name, reply, want string }{
		{"known", "Try swapping [AMT_1] USDC.", "Try swapping 10 USDC."},
		{"invented", "Try swapping [AMOUNT_RED] USDC.", "Try swapping (amount unavailable) USDC."},
		{"unknown", "Try swapping [AMT_99] USDC.", "Try swapping (amount unavailable) USDC."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			llama := newFakeLlama(t, replyWith(tc.reply[:18], tc.reply[18:]))
			activateLoopbackModel(t, h, llama.srv)
			conv := newConversation(t, h)
			coord, err := thread.Open(t.Context(), h.store, conv, thread.Config{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := coord.RegisterAmounts(t.Context(), 1, []string{"10 USDC"}); err != nil {
				t.Fatal(err)
			}
			done := sendAndWait(t, h, conv, "Explain what a swap does.", "amount")
			if done.State != "answered" || done.Text != tc.want {
				t.Fatalf("done = %+v, want %q", done, tc.want)
			}
			if got := h.notifier.allDeltas(); got != tc.want {
				t.Fatalf("stream = %q, want %q", got, tc.want)
			}
			shown, err := h.api.GetConversation(t.Context(), GetConversationRequest{ConversationID: conv})
			if err != nil || len(shown.Messages) != 2 || shown.Messages[1].Text != tc.want {
				t.Fatalf("history = %+v, %v", shown, err)
			}
			again, err := h.api.SendChat(t.Context(), SendChatRequest{ConversationID: conv, Text: "Explain what a swap does.", RequestID: "amount"})
			if err != nil || !again.Deduplicated || again.AssistantMessage.Text != tc.want {
				t.Fatalf("repeated send = %+v, %v", again, err)
			}
			stored, err := h.store.ListMessages(t.Context(), conv)
			if err != nil || len(stored) != 2 || strings.Contains(stored[1].Text, "10 USDC") || strings.Contains(stored[1].Text, "amount unavailable") {
				t.Fatalf("display text entered stored history: %+v, %v", stored, err)
			}
			sendAndWait(t, h, conv, "Thanks.", "next")
			requests := llama.requests()
			if len(requests) != 2 || strings.Contains(requests[1], "10 USDC") || strings.Contains(requests[1], unavailableAmountText) {
				t.Fatal("local display values entered the next model request")
			}
		})
	}
}

func TestConversationHistoryShowsRevealedValues(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	llama := newFakeLlama(t, replyWith("You typed [ADDR_1]."))
	activateLoopbackModel(t, h, llama.srv)
	conv := newConversation(t, h)
	typed := core.Address{0xb0, 0xb5, 19: 0x01}

	done := sendAndWait(t, h, conv, "Is "+typed.Checksum()+" the right format?", "first")
	want := "You typed " + typed.Checksum() + "."
	if done.State != "answered" || done.Text != want {
		t.Fatalf("chat.done = %+v, want text %q", done, want)
	}
	shown, err := h.api.GetConversation(ctx, GetConversationRequest{ConversationID: conv})
	if err != nil {
		t.Fatal(err)
	}
	if len(shown.Messages) != 2 || shown.Messages[1].Text != want {
		t.Fatalf("GetConversation messages = %+v, want the reply %q", shown.Messages, want)
	}
	stored, err := h.store.ListMessages(ctx, conv)
	if err != nil {
		t.Fatal(err)
	}
	if stored[1].Text != "You typed [ADDR_1]." || turnsOf(t, h.store, conv)[0].AssistantText != "You typed [ADDR_1]." {
		t.Fatalf("stored reply = %q", stored[1].Text)
	}

	sendAndWait(t, h, conv, "Thanks", "second")
	reqs := llama.requests()
	if len(reqs) != 2 {
		t.Fatalf("%d model requests, want 2", len(reqs))
	}
	msgs := chatMessages(t, reqs[1])
	if len(msgs) != 4 || msgs[2] != "assistant:You typed [ADDR_1]." {
		t.Fatalf("second request messages:\n%s", strings.Join(msgs, "\n"))
	}
	for i, body := range reqs {
		if strings.Contains(strings.ToLower(body), typed.LowerHex()[2:]) {
			t.Errorf("model request %d holds the typed address: %s", i+1, body)
		}
	}
}

func TestChatDeltaAndDoneAreRevealed(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	llama := newFakeLlama(t, replyWith("Your wallet is ", "[MY_WALLET]."))
	activateLoopbackModel(t, h, llama.srv)
	wallet := core.Address{0x32}
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: wallet.Checksum()}); err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)

	done := sendAndWait(t, h, conv, "Tell me a fact about gas.", "first")
	reqs := llama.requests()
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	want := "Your wallet is your wallet (" + wallet.Checksum() + ")."
	if done.State != "answered" || done.Text != want {
		t.Fatalf("chat.done = %+v, want text %q", done, want)
	}
	if got := h.notifier.allDeltas(); got != want {
		t.Fatalf("joined chat.delta = %q, want %q", got, want)
	}
	if stored := turnsOf(t, h.store, conv)[0].AssistantText; stored != "Your wallet is [MY_WALLET]." {
		t.Fatalf("stored reply = %q", stored)
	}
}

// A repeated send returns the stored reply as the screen showed it the first time, and the
// stored text keeps its handles.
func TestRepeatedSendShowsRevealedValues(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	llama := newFakeLlama(t, replyWith("You typed [ADDR_1]."))
	activateLoopbackModel(t, h, llama.srv)
	conv := newConversation(t, h)
	typed := core.Address{0xb0, 0xb5, 19: 0x01}
	text := "Is " + typed.Checksum() + " the right format?"
	want := "You typed " + typed.Checksum() + "."

	if done := sendAndWait(t, h, conv, text, "same"); done.Text != want {
		t.Fatalf("chat.done text = %q, want %q", done.Text, want)
	}
	again, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: conv, Text: text, RequestID: "same"})
	if err != nil || !again.Deduplicated {
		t.Fatalf("repeated send = %+v, %v", again, err)
	}
	if again.AssistantMessage.Text != want || again.UserMessage.Text != text {
		t.Fatalf("repeated send shows user %q and reply %q, want %q and %q", again.UserMessage.Text, again.AssistantMessage.Text, text, want)
	}
	stored, err := h.store.ListMessages(ctx, conv)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 2 || stored[1].Text != "You typed [ADDR_1]." {
		t.Fatalf("stored messages = %+v, want the reply with its handle", stored)
	}
	if n := len(llama.requests()); n != 1 {
		t.Fatalf("%d model requests, want 1", n)
	}
}
