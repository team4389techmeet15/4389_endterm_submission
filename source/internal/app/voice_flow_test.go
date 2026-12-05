package app

import (
	"encoding/hex"
	"slices"
	"testing"

	"accesslayer/internal/core"
)

// A payment whose amount came from voice carries the spoken-amount warning, for hosted and
// local models alike; the same message typed by hand does not (DA-58).
func TestSpokenAmountMarksTheProposal(t *testing.T) {
	for _, hosted := range []bool{true, false} {
		for _, spoken := range []bool{true, false} {
			f := newAmountFixture(t, hosted)
			f.model(func(user string, afterTool bool) string {
				// A hosted model sees the amount as a reference; a local model sees the digits.
				amount := "15"
				if hosted {
					amount = typedAmtRe.FindString(user)
				}
				args := oneTransfer(typedAddrRe.FindString(user), amount, "USDC", "")
				return `{"tool":"` + draftTransferTool + `","args":` + string(args) + `}`
			})
			msg := "Send 15 USDC to " + typedPayee + " on Sepolia."
			if spoken {
				f.h.api.handleVoiceEvent(VoiceEvent{Type: "final", Engine: VoiceEngineAppleNew, Text: msg})
			}
			done := sendAndWait(t, f.h, f.conv, msg, "r")
			_, action, err := f.h.api.reloadPayment(t.Context(), turnDraft(t, f.h, done.TurnID))
			if err != nil || action.Proposal.Amount != "15" {
				t.Fatalf("hosted=%v spoken=%v: turn %+v, proposal %+v, %v", hosted, spoken, done, action.Proposal, err)
			}
			if got := slices.Contains(action.Proposal.Warnings, warnSpokenAmount); got != spoken {
				t.Fatalf("hosted=%v spoken=%v: spoken warning = %v, warnings %v", hosted, spoken, got, action.Proposal.Warnings)
			}
		}
	}
}

// The wallet dialog does not open for a spoken leg until the user types its amount.
func TestSpokenAmountNeedsTypingBeforeTheWallet(t *testing.T) {
	w := &accountWorld{ens: map[string]ensRecord{"alice.eth": {addr: aliceENS, primary: "alice.eth"}}}
	h, _, conv := newENSFixture(t, w, false, nil)
	// The draft tool's simulation reads the nonce that the world's node serves.
	h.payments.nonce = 4
	// The fixture model proposes 1 for a local model, so the spoken amount is 1.
	msg := "send 1 USDC to alice.eth"
	h.api.handleVoiceEvent(VoiceEvent{Type: "final", Engine: VoiceEngineAppleNew, Text: msg})
	done := sendAndWait(t, h, conv, msg, "voice")
	profile, err := h.store.GetRPCProfile(t.Context(), "account-"+core.Anvil.Hex())
	if err != nil {
		t.Fatal(err)
	}
	member, _, err := h.api.paymentMember(t.Context(), profile, turnDraft(t, h, done.TurnID))
	if err != nil || !slices.Contains(member.Warnings, warnSpokenAmount) {
		t.Fatalf("member = %+v, %v", member, err)
	}
	// The draft tool simulated the draft and saved its review.
	review := savedDraftReview(t, h, member.IntentID)
	view := toReviewView(review)
	if len(view.Legs) != 1 || !view.Legs[0].Spoken || !slices.Contains(view.WarningCodes, warnSpokenAmount) {
		t.Fatalf("view = %+v", view)
	}
	setBridgeWallet(t, h, accountOwner, core.Anvil)
	h.api.actionBridge = stubActionBridge{}
	risk := review.RiskHash()
	req := ApprovePaymentRequest{ID: review.ID, RiskHash: hex.EncodeToString(risk[:])}
	dialogs := len(h.prompter.confirmReqs)
	for _, typed := range [][]string{nil, {"10"}, {"0.1"}} {
		req.ConfirmSpokenAmounts = typed
		if _, err := h.api.ApprovePayment(t.Context(), req); apiCode(err) != "spoken_amount_unconfirmed" {
			t.Fatalf("approval with typed %v: %v", typed, err)
		}
	}
	if n := len(h.prompter.confirmReqs) - dialogs; n != 0 {
		t.Fatalf("the wallet dialog opened %d times without the typed amount", n)
	}
	// The typed amount, written another way, reaches the dialog.
	h.prompter.confirmAllow = false
	req.ConfirmSpokenAmounts = []string{"1.0"}
	if _, err := h.api.ApprovePayment(t.Context(), req); apiCode(err) != "approval_declined" {
		t.Fatalf("approval with the typed amount did not reach the dialog: %v", err)
	}
}

func TestCanonicalDecimal(t *testing.T) {
	for in, want := range map[string]string{"1,200": "1200", "1.50": "1.5", "15.0": "15", "0.05": "0.05", " 15 ": "15", "10": "10"} {
		if got := canonicalDecimal(in); got != want {
			t.Errorf("canonicalDecimal(%q) = %q, want %q", in, got, want)
		}
	}
	legs := []reviewLegView{{Amount: "15", Spoken: true}, {Amount: "2", Spoken: false}}
	if spokenAmountsConfirmed(legs, nil) || spokenAmountsConfirmed(legs, []string{"2"}) {
		t.Fatal("an unconfirmed spoken leg passed")
	}
	if !spokenAmountsConfirmed(legs, []string{"15.00"}) || !spokenAmountsConfirmed(legs[1:], nil) {
		t.Fatal("a confirmed or typed leg failed")
	}
}

// A spoken 15 that the user meant as 50 changes to 50 on the review; the typed 50 needs no
// second check, and only a spoken amount can change this way.
func TestRevisePaymentAmount(t *testing.T) {
	f := newAmountFixture(t, true)
	f.model(func(user string, afterTool bool) string {
		args := oneTransfer(typedAddrRe.FindString(user), typedAmtRe.FindString(user), "USDC", "")
		return `{"tool":"` + draftTransferTool + `","args":` + string(args) + `}`
	})
	msg := "Send 15 USDC to " + typedPayee + " on Sepolia."
	f.h.api.handleVoiceEvent(VoiceEvent{Type: "final", Engine: VoiceEngineAppleNew, Text: msg})
	done := sendAndWait(t, f.h, f.conv, msg, "r")
	ctx := t.Context()

	for _, bad := range []string{"", "abc", "0", "-5", "1.1234567"} {
		if _, err := f.h.api.RevisePaymentAmount(ctx, RevisePaymentAmountRequest{ID: turnDraft(t, f.h, done.TurnID), Amount: bad}); apiCode(err) != "invalid_amount" {
			t.Fatalf("amount %q: %v", bad, err)
		}
	}
	res, err := f.h.api.RevisePaymentAmount(ctx, RevisePaymentAmountRequest{ID: turnDraft(t, f.h, done.TurnID), Amount: "50"})
	if err != nil || res.Proposal.Amount != "50" || slices.Contains(res.Proposal.Warnings, warnSpokenAmount) {
		t.Fatalf("revise = %+v, %v", res.Proposal, err)
	}
	_, action, err := f.h.api.reloadPayment(ctx, turnDraft(t, f.h, done.TurnID))
	if err != nil || action.Payment == nil || action.Payment.Amount.FormatDecimals(action.Payment.Decimals) != "50" ||
		slices.Contains(action.Proposal.Warnings, warnSpokenAmount) {
		t.Fatalf("stored payment = %+v %+v, %v", action.Proposal, action.Payment, err)
	}
	// The amount is now typed, so it cannot change this way again.
	if _, err := f.h.api.RevisePaymentAmount(ctx, RevisePaymentAmountRequest{ID: turnDraft(t, f.h, done.TurnID), Amount: "60"}); apiCode(err) != "amount_not_spoken" {
		t.Fatalf("second revise: %v", err)
	}

	// A typed payment cannot change this way either, and neither can a discarded one. The
	// fixture model answers one turn per conversation, so each case gets its own fixture.
	newPayment := func(spoken bool) (*amountFixture, string) {
		g := newAmountFixture(t, true)
		g.model(func(user string, afterTool bool) string {
			args := oneTransfer(typedAddrRe.FindString(user), typedAmtRe.FindString(user), "USDC", "")
			return `{"tool":"` + draftTransferTool + `","args":` + string(args) + `}`
		})
		if spoken {
			g.h.api.handleVoiceEvent(VoiceEvent{Type: "final", Engine: VoiceEngineAppleNew, Text: msg})
		}
		turn := sendAndWait(t, g.h, g.conv, msg, "x")
		return g, turnDraft(t, g.h, turn.TurnID)
	}
	g, typedID := newPayment(false)
	if _, err := g.h.api.RevisePaymentAmount(ctx, RevisePaymentAmountRequest{ID: typedID, Amount: "50"}); apiCode(err) != "amount_not_spoken" {
		t.Fatalf("typed payment revise: %v", err)
	}
	g, goneID := newPayment(true)
	if _, err := g.h.api.DiscardPayment(ctx, PaymentIDRequest{ID: goneID}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.h.api.RevisePaymentAmount(ctx, RevisePaymentAmountRequest{ID: goneID, Amount: "50"}); apiCode(err) != "review_changed" {
		t.Fatalf("discarded payment revise: %v", err)
	}
}

func TestReviseTypedTransfer(t *testing.T) {
	f := newDraftFixture(t)
	done := f.draft(t, "Send 0.01 ETH to "+typedPayee, "0.01")
	id := turnDraft(t, f.h, done.TurnID)
	oldReview := f.prepare(t, id)
	for _, amount := range []string{"0", "-1", "abc", "1.1234567890123456789"} {
		if _, err := f.h.api.RevisePaymentTransfer(t.Context(), RevisePaymentTransferRequest{ID: id, Amount: amount}); apiCode(err) != "invalid_amount" {
			t.Fatalf("amount %s: %v", amount, err)
		}
	}
	if _, err := f.h.api.RevisePaymentTransfer(t.Context(), RevisePaymentTransferRequest{ID: id, ContactID: "missing"}); apiCode(err) != "invalid_params" {
		t.Fatalf("unknown contact: %v", err)
	}
	result, err := f.h.api.RevisePaymentTransfer(t.Context(), RevisePaymentTransferRequest{ID: id, Amount: "0.02"})
	if err != nil || result.Proposal.Amount != "0.02" {
		t.Fatalf("edit: %+v, %v", result, err)
	}
	if _, err := f.approve(t, oldReview); err == nil {
		t.Fatal("old review approved after editing")
	}
	if _, err := f.h.api.RevisePaymentTransfer(t.Context(), RevisePaymentTransferRequest{ID: id, Amount: "30"}); apiCode(err) != "review_changed" {
		t.Fatalf("old draft still editable: %v", err)
	}
	contacts, err := f.h.api.AddContact(t.Context(), AddContactRequest{Label: "Edited recipient", Address: (core.Address{0x56, 0x78}).Checksum()})
	if err != nil {
		t.Fatal(err)
	}
	result, err = f.h.api.RevisePaymentTransfer(t.Context(), RevisePaymentTransferRequest{ID: result.Proposal.ID, ContactID: contacts.Contacts[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	draft, err := f.h.api.loadDraft(t.Context(), result.Proposal.ID)
	if err != nil || draft.Calls[0].ContactID != contacts.Contacts[0].ID {
		t.Fatalf("contact binding: %+v %v", draft, err)
	}
	if _, err := f.h.api.PreparePayment(t.Context(), PreparePaymentRequest{IDs: []string{result.Proposal.ID}}); err != nil {
		t.Fatalf("edited payment simulation: %v", err)
	}
}
