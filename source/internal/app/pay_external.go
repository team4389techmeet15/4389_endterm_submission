package app

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
)

// warnExternalRecipient flags a payment draft whose recipient address previously appeared in
// an external document or web page (either promoted via PayExternalAddress or copy-pasted),
// so the review card and approval flow always surface its untrusted provenance (G1/G2).
const warnExternalRecipient = "external_recipient"

var externalWarningText = map[string]string{
	warnExternalRecipient: "This recipient address came from an attached document or external page and is not a saved contact. Check every character before signing.",
}

// extAddrHandleRe matches one external address handle, such as [EXT_ADDR_4].
var extAddrHandleRe = regexp.MustCompile(`^\[EXT_ADDR_[0-9]{1,9}\]$`)

// PayExternalAddress is the "Pay this address" click on an address that a reply showed as
// not verified. Before promoting the handle (DA-16), Go checks it against excluded contracts
// and saved-contact lookalikes and requires explicit native confirmation showing the full
// checksummed address and external provenance (G1). Only after native approval does Go
// promote the external handle and start a turn to prepare the payment.
func (a *API) PayExternalAddress(ctx context.Context, req PayExternalAddressRequest) (SendChatResponse, error) {
	if err := a.requireStore(); err != nil {
		return SendChatResponse{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return SendChatResponse{}, err
	}
	convID := strings.TrimSpace(req.ConversationID)
	handle := strings.TrimSpace(req.Handle)
	if convID == "" || !extAddrHandleRe.MatchString(handle) {
		return SendChatResponse{}, NewError("invalid_params", "conversationId and an external address handle are required")
	}
	if a.turnRunning(convID) {
		return SendChatResponse{}, NewError("turn_in_progress", "a reply is already generating in this conversation")
	}
	mode, err := a.conversationMode(ctx, convID)
	if err != nil {
		return SendChatResponse{}, err
	}
	seq, err := a.store.LatestTurnSeq(ctx, convID)
	if err != nil {
		return SendChatResponse{}, err
	}
	// First resolve and pre-check lookalikes / excluded contracts before opening a dialog.
	var candidate core.Address
	err = a.vaults.with(convID, func() (*thread.Coordinator, error) {
		return a.openCoordinator(ctx, convID, nil, nil, false, userScreen{mode: mode})
	}, func(coord *thread.Coordinator) error {
		ref, ok := coord.LookupExternalHandle(handle)
		if !ok {
			return NewError("unknown_address", "This address is no longer in this conversation.")
		}
		entry, err := coord.ResolveExternal(ref)
		if err != nil {
			return err
		}
		if entry.Kind != vault.KindAddress {
			return NewError("invalid_params", "This handle is not an address.")
		}
		// The same rule as the reply's rows (DA-145): an address read from the chain is not
		// offered for payment, so a click on one is refused before any dialog.
		if !payableExternal(entry) {
			return NewError("address_not_payable", "Only an address from an attached document or a web page can be paid from a reply. If you trust this address, save it as a contact first.")
		}
		addr, err := entry.Address()
		if err != nil {
			return err
		}
		candidate = addr
		return nil
	})
	if err != nil {
		return SendChatResponse{}, err
	}
	if _, found, err := a.lookalikeContact(ctx, candidate); err != nil {
		return SendChatResponse{}, err
	} else if found {
		return SendChatResponse{}, NewError("recipient_lookalike", "This address closely resembles a saved contact but differs, so it was not used. Check the full address.")
	}
	confirmed, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:        "Pay an address from outside this app?",
		Message:      "Allow Verity to prepare a payment to " + candidate.Checksum() + "?",
		Detail:       "This address came from an attached document or external page and is not in your saved contacts. Check every character against a source you trust before continuing.",
		ConfirmLabel: "Continue",
		CancelLabel:  "Cancel",
	})
	if err != nil {
		return SendChatResponse{}, NewError("prompt_failed", "native confirmation failed")
	}
	if !confirmed {
		return SendChatResponse{}, NewError("canceled", "Address was not promoted. No payment was prepared.")
	}
	var address string
	err = a.vaults.with(convID, func() (*thread.Coordinator, error) {
		return a.openCoordinator(ctx, convID, nil, nil, false, userScreen{mode: mode})
	}, func(coord *thread.Coordinator) error {
		ref, ok := coord.LookupExternalHandle(handle)
		if !ok {
			return NewError("unknown_address", "This address is no longer in this conversation.")
		}
		trusted, err := coord.PromoteExternal(ctx, ref, vault.UIPromotion{
			Reason:     "user confirmed Pay this address in native dialog",
			TargetKind: vault.KindAddress,
			TurnSeq:    seq,
		})
		if err != nil {
			return err
		}
		e, err := coord.ResolveTrusted(trusted)
		if err != nil {
			return err
		}
		address = e.CanonicalValue
		return nil
	})
	switch {
	case errors.Is(err, vault.ErrLookalikeAddress):
		return SendChatResponse{}, NewError("recipient_lookalike", "This address closely resembles a saved contact but differs, so it was not used. Check the full address.")
	case errors.Is(err, vault.ErrExcludedAddress):
		return SendChatResponse{}, NewError("recipient_excluded", "This address is a token or system contract and cannot receive a payment.")
	case err != nil:
		return SendChatResponse{}, err
	}
	text := "Make the payment from my earlier request to " + address + "."
	return a.startTurn(ctx, turnInput{convID: convID, text: text})
}

// turnRunning reports whether a turn holds the conversation's slot.
func (a *API) turnRunning(convID string) bool {
	a.turnsMu.Lock()
	defer a.turnsMu.Unlock()
	_, ok := a.activeTurns[convID]
	return ok
}
