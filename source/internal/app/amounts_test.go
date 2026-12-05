package app

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
)

const (
	typedPayee = "0x52908400098527886E0F7030069857D2E4169EE7"
	// toolResultPrefix starts a tool result that the grammar wire sends as a user message.
	toolResultPrefix = "user:[tool result from "
)

var (
	typedAddrRe = regexp.MustCompile(`\[ADDR_[0-9]+\]`)
	typedAmtRe  = regexp.MustCompile(`\[AMT_[0-9]+\]`)
)

// amountFixture is a Sepolia wallet with a loopback model, marked as forwarding when hosted.
// decide picks the model's answer from the current user message, and from whether the last
// message is a tool result.
type amountFixture struct {
	h      *testHarness
	llama  *fakeLlama
	conv   string
	mu     sync.Mutex
	decide func(user string, afterTool bool) string
}

func newAmountFixture(t *testing.T, hosted bool) *amountFixture {
	t.Helper()
	ctx := context.Background()
	f := &amountFixture{h: newTestHarness(t)}
	if hosted {
		f.h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{}}
	}
	f.llama = newFakeLlama(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		msgs := chatMessages(t, body)
		user := ""
		for _, m := range msgs {
			if strings.HasPrefix(m, "user:") && !strings.HasPrefix(m, toolResultPrefix) {
				user = m
			}
		}
		f.mu.Lock()
		decide := f.decide
		f.mu.Unlock()
		answer := `{"tool":"reply","args":{"text":"OK"}}`
		if decide != nil {
			if a := decide(user, strings.HasPrefix(msgs[len(msgs)-1], toolResultPrefix)); a != "" {
				answer = a
			}
		}
		writeSSE(w, answer)
	})
	streamOn := true
	// The fake model answers on the JSON fallback wire.
	f.h.api.jsonWire = true
	activateDraft(t, f.h, ModelDraftRequest{
		Preset: "llama-server", BaseURL: f.llama.srv.URL + "/v1", ModelID: "qwen-test",
		StreamEnabled: &streamOn, SetDefault: true, ForwardsRemote: hosted,
	})
	if err := f.h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: "sepolia", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: "http://127.0.0.1:8545",
		SecretRef: "00000000000000000000000000000001", CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: (core.Address{0x12}).Checksum()}); err != nil {
		t.Fatal(err)
	}
	f.conv = newConversation(t, f.h)
	return f
}

// turnMessages joins the messages of a request after the system prompt, which lists the
// tool schemas.
func turnMessages(t *testing.T, body string) string {
	t.Helper()
	return strings.Join(chatMessages(t, body)[1:], "\n")
}

func (f *amountFixture) model(decide func(user string, afterTool bool) string) {
	f.mu.Lock()
	f.decide = decide
	f.mu.Unlock()
}

func proposeCall(to, amount string) string {
	args := oneTransfer(to, amount, "ETH", "")
	return `{"tool":"` + draftTransferTool + `","args":` + string(args) + `}`
}

// proposeTyped proposes the recipient and the amount reference of the user's message, and
// answers in words after a tool result.
func proposeTyped(user string, afterTool bool) string {
	if afterTool {
		return `{"tool":"reply","args":{"text":"Done."}}`
	}
	return proposeCall(typedAddrRe.FindString(user), typedAmtRe.FindString(user))
}

func (f *amountFixture) steps(t *testing.T, turnID string) []store.TurnStep {
	t.Helper()
	steps, err := f.h.store.ListTurnSteps(t.Context(), turnID)
	if err != nil {
		t.Fatal(err)
	}
	return steps
}

func (f *amountFixture) payments(t *testing.T) []paymentProposal {
	t.Helper()
	out, err := f.h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: f.conv})
	if err != nil {
		t.Fatal(err)
	}
	return out.Proposals
}

func TestHostedRequestCarriesNoTypedAmount(t *testing.T) {
	ctx := t.Context()
	f := newAmountFixture(t, true)
	f.model(func(user string, afterTool bool) string {
		switch {
		case strings.Contains(user, "What does the draft say"):
			return `{"tool":"reply","args":{"text":"It is a draft."}}`
		case strings.Contains(user, "again") && !afterTool:
			return proposeCall(typedAddrRe.FindString(user), "[AMT_99]")
		}
		return proposeTyped(user, afterTool)
	})

	// 1. The model proposes the typed amount by its reference.
	first := sendAndWait(t, f.h, f.conv, "Send 0.0137 ETH to "+typedPayee+" on Sepolia.", "model")
	if first.State != "proposed" {
		t.Fatalf("first turn = %+v", first)
	}
	// 2. The open draft reaches the model as a reference in the turn context.
	if done := sendAndWait(t, f.h, f.conv, "What does the draft say?", "draft"); done.State != "answered" {
		t.Fatalf("draft turn = %+v", done)
	}
	if _, err := f.h.api.DiscardPayment(ctx, PaymentIDRequest{ID: turnDraft(t, f.h, first.TurnID)}); err != nil {
		t.Fatal(err)
	}
	// 3. A second request also routes through the model and keeps its amount as a reference.
	before := len(f.llama.requests())
	second := sendAndWait(t, f.h, f.conv, "Send 0.0137 ETH to "+typedPayee, "second")
	if second.State != "proposed" || len(f.llama.requests()) != before+2 {
		t.Fatalf("second turn = %+v, model calls %d", second, len(f.llama.requests())-before)
	}
	steps := f.steps(t, second.TurnID)
	if len(steps) < 2 || !typedAmtRe.MatchString(steps[1].ArgsJSON) || strings.Contains(steps[1].ArgsJSON, "0.0137") {
		t.Fatalf("second proposal steps = %+v", steps)
	}
	if _, err := f.h.api.DiscardPayment(ctx, PaymentIDRequest{ID: turnDraft(t, f.h, second.TurnID)}); err != nil {
		t.Fatal(err)
	}
	// 4. An invented reference comes back to the model as a recoverable error.
	again := sendAndWait(t, f.h, f.conv, "Send 0.0137 ETH to "+typedPayee+" on Sepolia again.", "again")
	if again.State != "answered" {
		t.Fatalf("invented reference turn = %+v", again)
	}

	// Each draft turn asks the model twice: for the call, and for its words after the result.
	reqs := f.llama.requests()
	if len(reqs) != 7 {
		t.Fatalf("%d model requests, want 7", len(reqs))
	}
	for i, body := range reqs {
		// The amount schema names the reference form, so only the turn's messages show one.
		msgs := turnMessages(t, body)
		if strings.Contains(body, "0.0137") || !strings.Contains(msgs, "[AMT_") {
			t.Errorf("request %d: holds the typed amount %t, a reference %t:\n%s", i, strings.Contains(body, "0.0137"), strings.Contains(msgs, "[AMT_"), body)
		}
	}
	turns, err := f.h.store.ListTurns(ctx, f.conv)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := f.h.store.ListMessages(ctx, f.conv)
	if err != nil {
		t.Fatal(err)
	}
	if !typedAmtRe.MatchString(turns[0].ScreenedUserText) || strings.Contains(turns[0].ScreenedUserText, "0.0137") || !strings.Contains(msgs[0].Text, "0.0137") {
		t.Fatalf("stored screened text %q, message text %q", turns[0].ScreenedUserText, msgs[0].Text)
	}
}

func TestLocalRequestKeepsTypedAmount(t *testing.T) {
	f := newAmountFixture(t, false)
	f.model(func(user string, afterTool bool) string {
		if afterTool {
			return `{"tool":"reply","args":{"text":"Done."}}`
		}
		return proposeCall(typedAddrRe.FindString(user), "0.0137")
	})
	if done := sendAndWait(t, f.h, f.conv, "Send 0.0137 ETH to "+typedPayee+" on Sepolia.", "r"); done.State != "proposed" {
		t.Fatalf("turn = %+v", done)
	}
	reqs := f.llama.requests()
	if len(reqs) != 2 || !strings.Contains(reqs[0], "0.0137 ETH") || strings.Contains(turnMessages(t, reqs[0]), "[AMT_") {
		t.Fatalf("local model request:\n%s", reqs)
	}
	if p := f.payments(t); len(p) != 1 || p[0].Kind != "admit" || p[0].Amount != "0.0137" {
		t.Fatalf("proposals = %+v", p)
	}
}

func TestHostedProposalResolvesTypedReference(t *testing.T) {
	f := newAmountFixture(t, true)
	f.model(proposeTyped)
	done := sendAndWait(t, f.h, f.conv, "Send 0.0137 ETH to "+typedPayee+" on Sepolia.", "r")
	if done.State != "proposed" {
		t.Fatalf("turn = %+v", done)
	}
	p := f.payments(t)
	if len(p) != 1 || p[0].Kind != "admit" || p[0].Amount != "0.0137" || p[0].Asset != "ETH" || p[0].Recipient != typedPayee {
		t.Fatalf("proposals = %+v", p)
	}
	steps := f.steps(t, done.TurnID)
	if len(steps) < 2 || !strings.Contains(steps[1].ArgsJSON, `"amount":"[AMT_`) {
		t.Fatalf("the model's call did not carry a reference: %+v", steps)
	}
}

// The note of a hosted proposal replays to the model, so it names the amount by the reference
// in the proposal arguments, whether the model or Go wrote them.
func TestProposalNoteUsesTheAmountReference(t *testing.T) {
	for _, tc := range []struct{ name, text string }{
		{"model proposal", "Send 0.0137 ETH to " + typedPayee + " on Sepolia."},
		{"local proposal", "Send 0.0137 ETH to " + typedPayee},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAmountFixture(t, true)
			// The model writes no text after the draft, so the turn keeps the app's note.
			f.model(func(user string, afterTool bool) string {
				if afterTool {
					return `{"tool":"reply","args":{"text":""}}`
				}
				return proposeTyped(user, false)
			})
			done := sendAndWait(t, f.h, f.conv, tc.text, "r")
			steps := f.steps(t, done.TurnID)
			if done.State != "proposed" || len(steps) < 2 {
				t.Fatalf("turn %+v, steps %+v", done, steps)
			}
			ref := typedAmtRe.FindString(steps[1].ArgsJSON)
			msgs, err := f.h.store.ListMessages(t.Context(), f.conv)
			if err != nil {
				t.Fatal(err)
			}
			want := "Draft D1 for user review on Sepolia: " + ref + " ETH to "
			if ref == "" || len(msgs) != 2 || !strings.HasPrefix(msgs[1].Text, want) || strings.Contains(msgs[1].Text, "0.0137") {
				t.Fatalf("stored note %q, want prefix %q and no typed digits", msgs[len(msgs)-1].Text, want)
			}
		})
	}
}

func TestChainReferenceIsNotAPaymentAmount(t *testing.T) {
	ctx := t.Context()
	f := newAmountFixture(t, true)
	coord, err := thread.Open(ctx, f.h.store, f.conv, thread.Config{})
	if err != nil {
		t.Fatal(err)
	}
	chain, err := coord.RegisterAmounts(ctx, 1, []string{"0.0137 ETH"})
	if err != nil {
		t.Fatal(err)
	}
	f.model(func(user string, afterTool bool) string {
		if afterTool {
			return `{"tool":"reply","args":{"text":"I cannot use that amount."}}`
		}
		return proposeCall(typedAddrRe.FindString(user), chain[0])
	})
	done := sendAndWait(t, f.h, f.conv, "Send 0.0137 ETH to "+typedPayee+" on Sepolia.", "r")
	steps := f.steps(t, done.TurnID)
	var codes []string
	for _, st := range steps {
		codes = append(codes, st.Code)
	}
	if done.State != "answered" || !strings.Contains(strings.Join(codes, ","), "amount_not_typed") {
		t.Fatalf("turn %+v, step codes %q", done, codes)
	}
	if p := f.payments(t); len(p) != 0 {
		t.Fatalf("a chain amount became a proposal: %+v", p)
	}
}

func TestInventedAmountReferenceRefused(t *testing.T) {
	for _, tc := range []struct {
		name, amount, outcome, code string
	}{
		{"invented reference", "[AMT_99]", "error", "amount_unknown"},
		// A hosted model's amount must be a reference: the static schema takes plain digits,
		// and the tool refuses them (spec 7.2 rule 3).
		{"plain digits", "0.0137", "error", "amount_not_typed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAmountFixture(t, true)
			f.model(func(user string, afterTool bool) string {
				if afterTool {
					return `{"tool":"reply","args":{"text":"OK"}}`
				}
				return proposeCall(typedAddrRe.FindString(user), tc.amount)
			})
			done, err := f.h.api.SendChat(t.Context(), SendChatRequest{ConversationID: f.conv, Text: "Send 0.0137 ETH to " + typedPayee + " on Sepolia.", RequestID: "r"})
			if err != nil {
				t.Fatal(err)
			}
			f.h.notifier.waitDone(t)
			found := false
			for _, st := range f.steps(t, done.TurnID) {
				found = found || st.Outcome == tc.outcome && st.Code == tc.code
			}
			if !found {
				t.Fatalf("no %s step with code %q: %+v", tc.outcome, tc.code, f.steps(t, done.TurnID))
			}
			if p := f.payments(t); len(p) != 0 {
				t.Fatalf("proposals = %+v", p)
			}
		})
	}
}

func TestActiveDraftContextUsesAReference(t *testing.T) {
	f := newAmountFixture(t, true)
	f.model(func(user string, afterTool bool) string {
		if strings.Contains(user, "Is the draft ready") {
			return `{"tool":"reply","args":{"text":"OK"}}`
		}
		return proposeTyped(user, afterTool)
	})
	sendAndWait(t, f.h, f.conv, "Send 0.0137 ETH to "+typedPayee+" on Sepolia.", "r1")
	sendAndWait(t, f.h, f.conv, "Is the draft ready?", "r2")
	reqs := f.llama.requests()
	msgs := chatMessages(t, reqs[len(reqs)-1])
	last := msgs[len(msgs)-1]
	if !regexp.MustCompile(`\ndrafts: D1 \(reviewed\): transfer \[AMT_[0-9]+\] ETH to \[ADDR_[0-9]+\] on Sepolia\n`).MatchString(last) || strings.Contains(last, "0.0137") {
		t.Fatalf("environment = %q", last)
	}
}

// A local model sees the exact draft amount in the environment block (spec 7.2).
func TestActiveDraftContextShowsALocalModelTheExactAmount(t *testing.T) {
	f := newAmountFixture(t, false)
	f.model(func(user string, afterTool bool) string {
		switch {
		case strings.Contains(user, "Is the draft ready"):
			return `{"tool":"reply","args":{"text":"OK"}}`
		case afterTool:
			return `{"tool":"reply","args":{"text":"Done."}}`
		}
		return proposeCall(typedAddrRe.FindString(user), "0.0137")
	})
	if done := sendAndWait(t, f.h, f.conv, "Send 0.0137 ETH to "+typedPayee+" on Sepolia.", "r1"); done.State != "proposed" {
		t.Fatalf("draft turn = %+v", done)
	}
	sendAndWait(t, f.h, f.conv, "Is the draft ready?", "r2")
	reqs := f.llama.requests()
	msgs := chatMessages(t, reqs[len(reqs)-1])
	last := msgs[len(msgs)-1]
	if !regexp.MustCompile(`\ndrafts: D1 \(reviewed\): transfer 0\.0137 ETH to \[ADDR_[0-9]+\] on Sepolia\n`).MatchString(last) || typedAmtRe.MatchString(last) {
		t.Fatalf("environment = %q", last)
	}
}

// vaultSize returns the number of the conversation's vault entries and its next handle number.
func vaultSize(t *testing.T, s *store.Store, convID string) (entries, next int) {
	t.Helper()
	next, rows, err := s.LoadVaultEntries(t.Context(), convID)
	if err != nil {
		t.Fatal(err)
	}
	return len(rows), next
}

// An open draft and a chat from before the turns table pass a typed amount through the
// amount screen on every turn. An equal typed value reuses its reference, so the vault
// keeps its size after the first turn.
func TestVaultKeepsItsSizeAcrossTurns(t *testing.T) {
	const typed = "Send 0.0137 ETH to " + typedPayee + " on Sepolia."
	for _, tc := range []struct {
		name  string
		first func(t *testing.T, f *amountFixture)
		// reference says that later requests name the amount: the open draft's line in the
		// environment block does, and a chat from before turns is never replayed.
		reference bool
	}{
		{"open draft", func(t *testing.T, f *amountFixture) {
			if done := sendAndWait(t, f.h, f.conv, typed, "first"); done.State != "proposed" {
				t.Fatalf("first turn = %+v", done)
			}
		}, true},
		{"legacy chat", func(t *testing.T, f *amountFixture) {
			ctx := t.Context()
			st, err := f.h.store.GetSettings(ctx)
			if err != nil {
				t.Fatal(err)
			}
			mc, err := f.h.store.GetModelConnection(ctx, st.DefaultModelID)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := f.h.store.StartTurn(ctx, store.TurnStart{
				ConversationID: f.conv,
				Bind:           &store.ConversationBinding{ConnectionID: mc.ID, Fingerprint: computeDestinationFingerprint(mc.Adapter, mc.BaseURL, mc.ModelID), Label: "Hosted"},
				User:           store.Message{Role: store.RoleUser, TurnID: "turn-old", Text: typed, Status: store.StatusComplete, CreatedAtMs: 1, UpdatedAtMs: 1},
				Assistant:      store.Message{Role: store.RoleAssistant, TurnID: "turn-old", Text: "I can prepare it.", Status: store.StatusComplete, CreatedAtMs: 1, UpdatedAtMs: 1},
			}); err != nil {
				t.Fatal(err)
			}
			if done := sendAndWait(t, f.h, f.conv, "Anything new?", "first"); done.State != "answered" {
				t.Fatalf("first turn = %+v", done)
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAmountFixture(t, true)
			f.model(func(user string, afterTool bool) string {
				if strings.Contains(user, "Send [AMT_") {
					return proposeTyped(user, afterTool)
				}
				return `{"tool":"reply","args":{"text":"OK"}}`
			})
			tc.first(t, f)
			entries, next := vaultSize(t, f.h.store, f.conv)
			for i := range 10 {
				if done := sendAndWait(t, f.h, f.conv, "Anything new?", fmt.Sprint("r", i)); done.State != "answered" {
					t.Fatalf("turn %d = %+v", i+2, done)
				}
				if e, n := vaultSize(t, f.h.store, f.conv); e != entries || n != next {
					t.Fatalf("turn %d: %d vault entries and next handle %d, want %d and %d as after the first turn", i+2, e, n, entries, next)
				}
			}
			reqs := f.llama.requests()
			if last := reqs[len(reqs)-1]; strings.Contains(turnMessages(t, last), "[AMT_") != tc.reference || strings.Contains(last, "0.0137") {
				t.Fatalf("last request does not name the amount by a reference:\n%s", last)
			}
		})
	}
}
