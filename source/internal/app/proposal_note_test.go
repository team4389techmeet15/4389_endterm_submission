package app

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

// TestFollowUpSeesTheProposalNote checks that a proposed turn replays as a redacted note,
// so a follow-up that changes the proposal reaches the model with the request it changes.
func TestFollowUpSeesTheProposalNote(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	addrRe := regexp.MustCompile(`\[ADDR_[1-9][0-9]*\]`)
	llama := newFakeLlama(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		msgs := chatMessages(t, body)
		last := msgs[len(msgs)-1]
		if strings.HasPrefix(last, toolResultPrefix) {
			// No words after the draft, so the turn keeps the app's note.
			writeSSE(w, `{"tool":"reply","args":{"text":""}}`)
			return
		}
		if strings.Contains(last, "send 0.01 ETH to ") {
			args := oneTransfer(addrRe.FindString(last), "0.01", "ETH", "")
			writeSSE(w, `{"tool":"`+draftTransferTool+`","args":`+string(args)+`}`)
			return
		}
		writeSSE(w, `{"tool":"reply","args":{"text":"OK"}}`)
	})
	activateLoopbackModel(t, h, llama.srv)
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: "sepolia", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: "http://127.0.0.1:8545",
		SecretRef: "00000000000000000000000000000001", CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: (core.Address{0x12}).Checksum()}); err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)

	const typed = "0x52908400098527886E0F7030069857D2E4169EE7"
	done := sendAndWait(t, h, conv, "send 0.01 ETH to "+typed, "first")
	if done.State != "proposed" || len(llama.requests()) != 2 {
		t.Fatalf("first turn = %+v, model calls %d", done, len(llama.requests()))
	}
	recipient := addrRe.FindString(turnsOf(t, h.store, conv)[0].ScreenedUserText)
	if recipient == "" {
		t.Fatalf("screened user text %q has no typed address handle", turnsOf(t, h.store, conv)[0].ScreenedUserText)
	}
	note := "Draft D1 for user review on Sepolia: 0.01 ETH to " + recipient + ". " +
		"It is not signed or sent; the user approves or rejects it in the app."

	sendAndWait(t, h, conv, "make it 0.02 instead", "second")
	reqs := llama.requests()
	if len(reqs) != 3 {
		t.Fatalf("%d model requests, want 3", len(reqs))
	}
	// The proposed turn replays its user message, its draft call and result, then the note.
	// The next user message opens with the app event of the saved draft (spec 11.4).
	msgs := chatMessages(t, reqs[2])
	env := turnsOf(t, h.store, conv)[0].Environment
	saved := "[EVENT]Draft D1 was saved and waits for the user's review: transfer 0.01 ETH to " + recipient + " on Sepolia.[/EVENT]"
	if len(msgs) != 6 || msgs[1] != "user:send 0.01 ETH to "+recipient+"\n\n"+env ||
		!strings.HasPrefix(msgs[2], `assistant:{"tool":"`+draftTransferTool+`"`) ||
		!strings.HasPrefix(msgs[3], toolResultPrefix+draftTransferTool+"] ") ||
		msgs[4] != "assistant:"+note || !strings.HasPrefix(msgs[5], "user:"+saved+"\n\nmake it 0.02 instead\n\n[Environment]\n") {
		t.Fatalf("follow-up request messages:\n%s", strings.Join(msgs, "\n"))
	}
	for i, body := range reqs {
		if strings.Contains(strings.ToLower(body), strings.ToLower(typed[:6])) {
			t.Errorf("model request %d holds the typed address: %s", i+1, body)
		}
	}
}

// A draft's note names its reference, each call with the recipient's handle and the amount
// as the mode shows a draft amount, and never an address.
func TestDraftNoteNamesNoAddress(t *testing.T) {
	h := newTestHarness(t)
	to := core.Address{0x52, 0x90}
	calls := []admittedPayment{
		{Proposal: paymentProposal{Kind: "admit", Asset: "USDC", Amount: "5", Recipient: to.Checksum()},
			Payment: &chain.Payment{ChainID: core.Sepolia, To: to}, Recipient: "[CONTACT_4]"},
		{Proposal: paymentProposal{Kind: "admit", Asset: "ETH", Amount: "0.01", SwapFor: "USDC"},
			Payment: &chain.Payment{ChainID: core.Sepolia}},
	}
	for _, hosted := range []bool{false, true} {
		b, _ := newTestBuilder(t, h, testMode(hosted))
		tail, err := draftNote(t.Context(), calls, b)
		got := "Draft D4" + tail
		want := "Draft D4 for user review on Sepolia: 5 USDC to [CONTACT_4], swap 0.01 ETH for USDC. It is not signed or sent; the user approves or rejects it in the app."
		if hosted {
			want = regexp.MustCompile(`\b5 USDC`).ReplaceAllString(want, "[AMT_1] USDC")
			want = strings.Replace(want, "0.01 ETH", "[AMT_2] ETH", 1)
		}
		if err != nil || got != want {
			t.Errorf("hosted %v: draftNote = %q, %v; want %q", hosted, got, err, want)
		}
		if strings.Contains(got, to.Checksum()) {
			t.Errorf("the note names the address: %q", got)
		}
	}
}
