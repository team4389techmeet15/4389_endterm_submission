package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"accesslayer/internal/store"
)

// draftRef is the short reference of a draft that the model and the page use: D and the
// draft's number in its conversation.
func draftRef(n int) string { return "D" + strconv.Itoa(n) }

// draftRecordID is the record id of call i of a draft. The first call's record has the
// draft's id, so the store's open and closed rules read one record per draft.
func draftRecordID(draftID string, i int) string {
	if i == 0 {
		return draftID
	}
	return fmt.Sprintf("%s-%d", draftID, i)
}

// draftCallOf is the draft id and call index of a record id that draftRecordID made.
func draftCallOf(recordID string) (string, int, bool) {
	draftID, n, found := strings.Cut(recordID, "-")
	if !found {
		return recordID, 0, recordID != ""
	}
	i, err := strconv.Atoi(n)
	if err != nil || i < 1 || draftRecordID(draftID, i) != recordID {
		return "", 0, false
	}
	return draftID, i, true
}

// loadedDraft is a stored draft with its calls in order. A closed draft has one call whose
// proposal is closed and no payment. A call draft (call_drafts.go) has CallDraft set and one
// call of kind call with no payment, so the payment paths refuse it.
type loadedDraft struct {
	store.Draft
	Calls     []admittedPayment
	CallDraft *callDraft
}

// encodeDraftCalls is the snapshot of a draft: its calls as one JSON array.
func encodeDraftCalls(calls []admittedPayment) ([]byte, error) {
	if len(calls) == 0 {
		return nil, errors.New("app: a draft needs a call")
	}
	return json.Marshal(calls)
}

// decodeDraft reads the calls of a stored draft. A draft that migration 0024 copied from an
// intent request holds its one call as a JSON object instead of an array.
func decodeDraft(row store.Draft) (loadedDraft, error) {
	d := loadedDraft{Draft: row}
	if cd, ok := decodeCallDraft(row.Snapshot); ok {
		d.CallDraft = cd
		d.Calls = []admittedPayment{{Proposal: paymentProposal{ID: row.ID, Kind: "call", Mode: cd.Action, Asset: cd.Asset, Amount: cd.Amount},
			AmountHandle: cd.AmountHandle}}
		if row.Closed {
			d.Calls = []admittedPayment{{Proposal: paymentProposal{ID: row.ID, Kind: "closed"}}}
		}
		return d, nil
	}
	if raw := bytes.TrimSpace(row.Snapshot); len(raw) > 0 && raw[0] == '[' {
		if err := json.Unmarshal(raw, &d.Calls); err != nil {
			return d, err
		}
	} else {
		var call admittedPayment
		if err := json.Unmarshal(raw, &call); err != nil {
			return d, err
		}
		d.Calls = []admittedPayment{call}
	}
	if len(d.Calls) == 0 {
		return d, errors.New("intent: stored draft has no call")
	}
	for i := range d.Calls {
		call := &d.Calls[i]
		if call.Proposal.ID != row.ID {
			return d, errors.New("intent: stored review id mismatch")
		}
		// Older exact snapshots lack evidence of local admission for delegated grants.
		if call.Proposal.Tier == "exact" && !call.LocalExact {
			call.Proposal.Tier = "reviewed"
		}
	}
	if row.Closed {
		d.Calls = []admittedPayment{{Proposal: paymentProposal{ID: row.ID, Kind: "closed"}}}
	}
	return d, nil
}

func (a *API) loadDraft(ctx context.Context, id string) (loadedDraft, error) {
	row, err := a.store.GetDraft(ctx, id)
	if err != nil {
		return loadedDraft{Draft: row}, err
	}
	return decodeDraft(row)
}

// view is the draft as the page lists it: the fields of its first call, its reference, and
// all its calls in order.
func (d loadedDraft) view() paymentProposal {
	p := d.Calls[0].Proposal
	p.Ref = draftRef(d.Ref)
	p.Calls = make([]paymentProposal, len(d.Calls))
	for i, call := range d.Calls {
		p.Calls[i] = call.Proposal
	}
	if d.CallDraft != nil && !d.Closed {
		p.Call = d.CallDraft.view()
	}
	return p
}

// saveDraft stores snapshot, the encoded calls of a draft whose proposals carry id, as a new
// draft of the turn and returns its reference.
func (s *toolScope) saveDraft(ctx context.Context, id string, snapshot []byte) (string, error) {
	ref, err := s.api.store.SaveDraft(ctx, id, s.turnID, snapshot, s.api.clock().UnixMilli())
	if err != nil {
		return "", err
	}
	return draftRef(ref), nil
}

// Draft states in the environment block.
const (
	draftWaiting  = "waiting for review"
	draftReviewed = "reviewed"
	draftExpired  = "review expired"
)

// draftState names the review of an open draft for the environment block: none yet, a
// review the user can approve, or one too old to approve without a fresh simulation.
func (a *API) draftState(ctx context.Context, d store.Draft) (string, error) {
	link, err := a.store.PaymentLinkForRecord(ctx, d.ID)
	if errors.Is(err, store.ErrNotFound) {
		return draftWaiting, nil
	}
	if err != nil {
		return "", err
	}
	review, err := a.executionStore.GetExecutionReview(ctx, link.ReviewID)
	if err != nil {
		return "", err
	}
	if review.Expired(a.clock()) {
		a.recordDraftEvent(ctx, store.EventDraftExpired, d, link.ReviewID)
		return draftExpired, nil
	}
	return draftReviewed, nil
}
