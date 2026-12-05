package app

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/turn"
)

// seedExternalAddress registers addr as a page-sourced [EXT_ADDR_N] in conv and returns the
// handle.
func seedExternalAddress(t *testing.T, h *testHarness, conv string, addr core.Address) string {
	t.Helper()
	ctx := t.Context()
	mode, err := h.api.conversationMode(ctx, conv)
	if err != nil {
		t.Fatal(err)
	}
	var handle string
	err = h.api.vaults.with(conv, func() (*thread.Coordinator, error) {
		return h.api.openCoordinator(ctx, conv, nil, nil, false, userScreen{mode: mode})
	}, func(coord *thread.Coordinator) error {
		res, err := coord.ScreenWebText(ctx, 1, addr.Checksum())
		if err != nil {
			return err
		}
		if len(res.ExternalHandles) != 1 {
			t.Fatalf("screen gave %d external handles", len(res.ExternalHandles))
		}
		e, err := coord.ResolveExternal(res.ExternalHandles[0])
		if err != nil {
			return err
		}
		handle = e.Handle
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return handle
}

var trustedAddrRe = regexp.MustCompile(`\[ADDR_[0-9]+\]`)

// A reply that shows a page address offers it for payment. The click promotes the address
// (DA-16) and starts the payment turn: the user types nothing, the new turn has no page
// text, and its draft to the promoted [ADDR_N] is allowed.
func TestPayExternalAddressPromotesAndDrafts(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	conv := newConversation(t, h)
	payee := core.Address{0x6a, 0xe4, 19: 0x51}

	// The first turn's reply names the page address by its handle.
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) { return model.Outcome{Text: "Hello."}, nil },
	}}
	if done := sendAndWait(t, h, conv, "hello", "setup"); done.State != "answered" {
		t.Fatalf("setup turn = %+v", done)
	}
	handle := seedExternalAddress(t, h, conv, payee)
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Text: "The page lists " + handle + ". Send 0.01 ETH there?"}, nil
		},
	}}
	if done := sendAndWait(t, h, conv, "Send 0.01 ETH to the address on that page.", "ask"); done.State != "answered" {
		t.Fatalf("ask turn = %+v", done)
	}
	got, err := h.api.GetConversation(t.Context(), GetConversationRequest{ConversationID: conv})
	if err != nil {
		t.Fatal(err)
	}
	last := got.Messages[len(got.Messages)-1]
	if len(last.ExternalAddresses) != 1 || last.ExternalAddresses[0].Handle != handle || last.ExternalAddresses[0].Address != payee.Checksum() {
		t.Fatalf("external addresses = %+v", last.ExternalAddresses)
	}
	if !strings.Contains(last.Text, payee.Checksum()+" (not verified)") {
		t.Fatalf("reply text = %q", last.Text)
	}

	// The click: the payment turn drafts to the promoted address.
	var proposal turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			user := req.History[len(req.History)-1].Text
			to := trustedAddrRe.FindString(user)
			if to == "" {
				t.Errorf("payment turn names no trusted address: %q", user)
			}
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: proposeArgs(to, "0.01", "ETH", "")}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			proposal = lastToolResult(t, req)
			return model.Outcome{Text: "Review the draft."}, nil
		},
	}}
	res, err := h.api.PayExternalAddress(context.Background(), PayExternalAddressRequest{ConversationID: conv, Handle: handle})
	if err != nil {
		t.Fatalf("PayExternalAddress: %v", err)
	}
	if !strings.Contains(res.UserMessage.Text, payee.Checksum()) {
		t.Fatalf("user message = %q", res.UserMessage.Text)
	}
	done := h.notifier.waitDone(t)
	if done.State != "proposed" {
		t.Fatalf("payment turn = %+v", done)
	}
	if proposal.Status != turn.StatusOK {
		t.Fatalf("draft = %+v", proposal)
	}
	// G1: PayExternalAddress must have prompted natively with the checksummed address and
	// the drafted payment must carry external_recipient provenance warning.
	if len(h.prompter.confirmReqs) == 0 || !strings.Contains(h.prompter.confirmReqs[len(h.prompter.confirmReqs)-1].Message, payee.Checksum()) {
		t.Fatalf("expected native confirmation prompt naming %s, got %+v", payee.Checksum(), h.prompter.confirmReqs)
	}
	if _, action, err := turnPayment(t.Context(), h, done.TurnID); err != nil || !slices.Contains(action.Proposal.Warnings, warnExternalRecipient) {
		t.Fatalf("expected %q warning on promoted external payment, got %+v (err=%v)", warnExternalRecipient, action.Proposal.Warnings, err)
	}
}

func TestPayExternalAddressDeclinedDoesNotPromoteAndPastedAddressKeepsWarning(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	conv := newConversation(t, h)
	payee := core.Address{0x6a, 0xe4, 19: 0x52}
	handle := seedExternalAddress(t, h, conv, payee)

	// G1: Declining the native confirmation dialog cancels without promoting or starting a turn.
	h.prompter.confirmAllow = false
	if _, err := h.api.PayExternalAddress(t.Context(), PayExternalAddressRequest{ConversationID: conv, Handle: handle}); apiErrorCode(err) != "canceled" {
		t.Fatalf("declined PayExternalAddress err = %v, want canceled", err)
	}
	// G2: Even when the user manually pastes the same address in chat, the drafted payment
	// still preserves the external_recipient provenance warning on the review card.
	h.prompter.confirmAllow = true
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			user := req.History[len(req.History)-1].Text
			to := trustedAddrRe.FindString(user)
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: proposeArgs(to, "0.01", "ETH", "")}}}, nil
		},
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Text: "Draft ready."}, nil
		},
	}}
	done := sendAndWait(t, h, conv, "Send 0.01 ETH to "+payee.Checksum(), "paste")
	if done.State != "proposed" {
		t.Fatalf("pasted external address turn = %+v", done)
	}
	if _, action, err := turnPayment(t.Context(), h, done.TurnID); err != nil || !slices.Contains(action.Proposal.Warnings, warnExternalRecipient) {
		t.Fatalf("G2: pasted external address missing %q warning: %+v (err=%v)", warnExternalRecipient, action.Proposal.Warnings, err)
	}
}

func TestPayExternalAddressRejectsBadInput(t *testing.T) {
	h := newTestHarness(t)
	conv := newConversation(t, h)
	for _, handle := range []string{"", "[ADDR_1]", "[EXT_URL_2]", "0x0000000000000000000000000000000000000001"} {
		_, err := h.api.PayExternalAddress(t.Context(), PayExternalAddressRequest{ConversationID: conv, Handle: handle})
		if code := apiErrorCode(err); code != "invalid_params" {
			t.Errorf("handle %q: code %q (%v)", handle, code, err)
		}
	}
	_, err := h.api.PayExternalAddress(t.Context(), PayExternalAddressRequest{ConversationID: conv, Handle: "[EXT_ADDR_9]"})
	if code := apiErrorCode(err); code != "unknown_address" {
		t.Errorf("unknown handle: code %q (%v)", code, err)
	}
}

// An address the app read from the chain, such as a counterparty in the user's activity, is
// not offered for payment (DA-145): the reply shows no row for it, only for the page
// address, and a click on it is refused before any dialog.
func TestPayExternalAddressSkipsChainReadAddresses(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	conv := newConversation(t, h)
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) { return model.Outcome{Text: "Hello."}, nil },
	}}
	if done := sendAndWait(t, h, conv, "hello", "setup"); done.State != "answered" {
		t.Fatalf("setup turn = %+v", done)
	}
	ctx := t.Context()
	mode, err := h.api.conversationMode(ctx, conv)
	if err != nil {
		t.Fatal(err)
	}
	var chainHandle string
	err = h.api.vaults.with(conv, func() (*thread.Coordinator, error) {
		return h.api.openCoordinator(ctx, conv, nil, nil, false, userScreen{mode: mode})
	}, func(coord *thread.Coordinator) error {
		chainHandle, err = coord.ScreenChainAddress(ctx, 1, core.Address{0x0d, 0xce, 19: 0xaf})
		return err
	})
	if err != nil || !strings.HasPrefix(chainHandle, "[EXT_ADDR_") {
		t.Fatalf("chain address handle %q: %v", chainHandle, err)
	}
	pageHandle := seedExternalAddress(t, h, conv, core.Address{0x6a, 0xe4, 19: 0x51})

	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Text: "You received tokens from " + chainHandle + ". The page lists " + pageHandle + "."}, nil
		},
	}}
	if done := sendAndWait(t, h, conv, "What is my activity?", "ask"); done.State != "answered" {
		t.Fatalf("ask turn = %+v", done)
	}
	got, err := h.api.GetConversation(ctx, GetConversationRequest{ConversationID: conv})
	if err != nil {
		t.Fatal(err)
	}
	last := got.Messages[len(got.Messages)-1]
	if len(last.ExternalAddresses) != 1 || last.ExternalAddresses[0].Handle != pageHandle {
		t.Fatalf("external addresses = %+v, want only the page address %s", last.ExternalAddresses, pageHandle)
	}
	_, err = h.api.PayExternalAddress(ctx, PayExternalAddressRequest{ConversationID: conv, Handle: chainHandle})
	if code := apiErrorCode(err); code != "address_not_payable" {
		t.Fatalf("click on a chain-read address: code %q (%v)", code, err)
	}
}
