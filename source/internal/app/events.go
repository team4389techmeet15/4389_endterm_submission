package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/execution"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// eventWriteTimeout bounds the write of one event. The write does not end with the request or
// worker that observed the fact, so a fact Go acted on is still recorded.
const eventWriteTimeout = 5 * time.Second

// liveVaults holds the privacy coordinator of each conversation whose turn is running. A
// coordinator keeps the vault in memory and saves it whole, so two coordinators that both
// issue handles in one conversation would conflict (store.ErrVaultConflict). A turn opens and
// registers its coordinator under mu. An event that a background goroutine writes, such as
// the payment tracker or the wallet bridge, takes mu and issues its handles through the
// running turn's coordinator, whose own mutex orders them with the turn's tool calls. With no
// running turn the writer opens the vault itself while it holds mu, so a turn that starts
// meanwhile waits and then loads what the writer saved.
type liveVaults struct {
	mu   sync.Mutex
	open map[string]*thread.Coordinator
}

// register opens the coordinator of a starting turn and records it as the conversation's.
func (v *liveVaults) register(convID string, open func() (*thread.Coordinator, error)) (*thread.Coordinator, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	coord, err := open()
	if err != nil {
		return nil, err
	}
	if v.open == nil {
		v.open = make(map[string]*thread.Coordinator)
	}
	v.open[convID] = coord
	return coord, nil
}

// release forgets the conversation's coordinator once its turn ended. The turn slot keeps
// every other turn of the conversation out until then.
func (v *liveVaults) release(convID string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.open, convID)
}

// with runs fn with the coordinator of the conversation's running turn, or with one that open
// returns when no turn runs, holding mu throughout.
func (v *liveVaults) with(convID string, open func() (*thread.Coordinator, error), fn func(*thread.Coordinator) error) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	coord := v.open[convID]
	if coord == nil {
		var err error
		if coord, err = open(); err != nil {
			return err
		}
	}
	return fn(coord)
}

// appEvent is one fact to record in a conversation. live says a settlement was seen by this
// app run as it happened, not found after a restart.
type appEvent struct {
	payment        *pendingPaymentView
	receipt        *receiptView
	conversationID string
	subject        string
	facts          eventFacts
	reviewID       string
	live           bool
}

// eventPayload is the local data of an event for the page: never sent to a model.
type eventPayload struct {
	Payment  *pendingPaymentView `json:"payment,omitempty"`
	Receipt  *receiptView        `json:"receipt,omitempty"`
	Drafts   []string            `json:"drafts,omitempty"`
	ReviewID string              `json:"reviewId,omitempty"`
	TxHash   string              `json:"txHash,omitempty"`
	Outcome  string              `json:"outcome,omitempty"`
}

// followUpAtWrite is the follow-up state an event starts in. A settlement that this app run
// saw happen waits for a follow-up turn when auto allows one; one found after a restart is
// skipped, and the user can still ask for it. Every other event has none.
func followUpAtWrite(kind store.EventKind, live, auto bool) store.FollowUpState {
	switch {
	case !kind.Settles():
		return store.FollowUpNone
	case !live:
		return store.FollowUpSkipped
	case auto:
		return store.FollowUpPending
	}
	return store.FollowUpNone
}

// recordEvent writes ev once and tells the page. A pending follow-up starts its turn when the
// conversation has none running. A failed write is logged, never returned: the event records
// a fact Go already acted on, and the action stands without it.
func (a *API) recordEvent(ctx context.Context, ev appEvent) {
	if a.store == nil || ev.conversationID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventWriteTimeout)
	defer cancel()
	payload := eventPayload{Payment: ev.payment, Receipt: ev.receipt, ReviewID: ev.reviewID, TxHash: ev.facts.tx, Outcome: ev.facts.outcome}
	for _, d := range ev.facts.drafts {
		payload.Drafts = append(payload.Drafts, d.ref)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		logCause("event", err)
		return
	}
	id, err := newOpaqueID("ev_")
	if err != nil {
		logCause("event", err)
		return
	}
	row := store.Event{
		ID: id, ConversationID: ev.conversationID, Kind: ev.facts.kind, SubjectID: ev.subject, PayloadJSON: string(raw),
		DisplayText: eventDisplay(ev.facts), CreatedAtMs: a.clock().UnixMilli(),
	}
	state, inserted, err := a.writeEvent(ctx, row, ev.facts, ev.live)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return
	case err != nil:
		logCause("event", err)
		return
	case !inserted:
		return
	}
	if a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "chat.event", Payload: ChatEventNotice{ConversationID: ev.conversationID, EventID: id, Kind: string(ev.facts.kind)}})
	}
	if state == store.FollowUpPending {
		a.kickFollowUp(ev.conversationID)
	}
}

// eventSubject is the subject_id of an event, which store.InsertEvent records once per
// conversation and kind. It names what the fact is about, plus what makes a repeat of the
// fact a new fact: the draft for draft_created and draft_discarded; the draft and the review
// that expired for draft_expired, so a later review that expires again is new; the review for
// approved and not_sent, which happen at most once per review; and the review with the
// transaction hash for submitted, confirmed, reverted, replaced and dropped, so a payment
// sent again under the same review (a speed-up, a replacement or a revival) records its new
// transaction.
func eventSubject(id, second string) string {
	if second == "" {
		return id
	}
	return id + "/" + second
}

// recordDraftEvent records a draft event of d. reviewID names the review that expired.
func (a *API) recordDraftEvent(ctx context.Context, kind store.EventKind, d store.Draft, reviewID string) {
	draft, ok := a.eventDraft(d)
	if !ok {
		return
	}
	a.recordEvent(ctx, appEvent{conversationID: d.ConversationID, subject: eventSubject(d.ID, reviewID), reviewID: reviewID,
		facts: eventFacts{kind: kind, drafts: []eventDraft{draft}}})
}

// recordExpiredReview records draft_expired for each draft of a review that Go found expired.
func (a *API) recordExpiredReview(ctx context.Context, review execution.Review) {
	var seen []string
	for _, m := range review.Members {
		if m.IntentID == "" || slices.Contains(seen, m.IntentID) {
			continue
		}
		seen = append(seen, m.IntentID)
		if d, err := a.store.GetDraft(ctx, m.IntentID); err == nil {
			a.recordDraftEvent(ctx, store.EventDraftExpired, d, review.ID)
		}
	}
}

// eventDraft reads a draft's calls as saved, also once a dispatch or a discard closed it.
func (a *API) eventDraft(d store.Draft) (eventDraft, bool) {
	d.Closed = false
	loaded, err := decodeDraft(d)
	if err != nil {
		logCause("event", err)
		return eventDraft{}, false
	}
	return eventDraft{ref: draftRef(d.Ref), calls: loaded.Calls}, true
}

// recordReviewEvent records a payment event of a review in each conversation whose drafts it
// pays. A member that belongs to no conversation records nothing (spec 11.5).
func (a *API) recordReviewEvent(ctx context.Context, kind store.EventKind, review execution.Review, tx, outcome string, live bool) {
	a.recordReviewPaymentEvent(ctx, kind, review, tx, outcome, live, nil, nil)
}

// recordReviewPaymentEvent keeps public tracking facts in the local event payload.
func (a *API) recordReviewPaymentEvent(ctx context.Context, kind store.EventKind, review execution.Review, tx, outcome string, live bool, payment *pendingPaymentView, receipt *receiptView) {
	var convs []string
	drafts := map[string][]string{}
	for _, m := range review.Members {
		conv := m.Record.ThreadID
		if conv == "" {
			continue
		}
		if !slices.Contains(convs, conv) {
			convs = append(convs, conv)
		}
		if m.IntentID != "" && !slices.Contains(drafts[conv], m.IntentID) {
			drafts[conv] = append(drafts[conv], m.IntentID)
		}
	}
	second := tx
	if kind == store.EventApproved || kind == store.EventNotSent {
		second = ""
	}
	for _, conv := range convs {
		facts := eventFacts{kind: kind, tx: tx, outcome: outcome}
		for _, id := range drafts[conv] {
			row, err := a.store.GetDraft(ctx, id)
			if err != nil {
				continue
			}
			if d, ok := a.eventDraft(row); ok {
				facts.drafts = append(facts.drafts, d)
			}
		}
		a.recordEvent(ctx, appEvent{payment: payment, receipt: receipt, conversationID: conv, subject: eventSubject(review.ID, second), facts: facts, reviewID: review.ID, live: live})
	}
}

// recordWalletEvent records the wallet's answer for dispatch id: not_sent when the wallet sent
// nothing, or submitted with the transaction it reports.
func (a *API) recordWalletEvent(ctx context.Context, id string, result walletbridge.Result) {
	d, err := a.executionStore.GetExecution(ctx, id)
	if err != nil {
		return
	}
	var hash [32]byte
	switch {
	case result.SignTx != nil:
		hash = result.SignTx.TxHash
	case result.SendBatch != nil:
		hash = result.SendBatch.TxHash
	}
	switch {
	case d.Attempts[0].State == attempt.NotSent:
		a.recordReviewEvent(ctx, store.EventNotSent, d.Review, "", "", true)
	case result.Status == walletbridge.StatusOK && hash != ([32]byte{}):
		a.recordReviewEvent(ctx, store.EventSubmitted, d.Review, "0x"+hex.EncodeToString(hash[:]), "", true)
	}
}

// recordTrackedEvent records what one pass of the payment tracker found: a transaction on
// chain, its settlement, its replacement in the wallet, or its loss.
func (a *API) recordTrackedEvent(ctx context.Context, review execution.Review, out TrackPaymentResponse, live bool) {
	var tx, outcome string
	switch {
	case out.Receipt != nil:
		tx, outcome = out.Receipt.TxHash, out.Receipt.Outcome
		if out.Receipt.ReplacedBy != "" {
			tx = out.Receipt.ReplacedBy
		}
	case out.Pending != nil:
		tx, outcome = out.Pending.TxHash, out.Pending.Outcome
		if out.Pending.ReplacedBy != "" {
			tx = out.Pending.ReplacedBy
		}
	}
	var kind store.EventKind
	switch out.State {
	case attempt.Submitted, attempt.Included, attempt.Confirmed:
		kind = store.EventSubmitted
	case attempt.Final:
		kind = store.EventConfirmed
	case attempt.Reverted:
		kind = store.EventReverted
	case attempt.Replaced:
		kind = store.EventReplaced
	case attempt.Dropped:
		kind = store.EventDropped
	default:
		return
	}
	if tx == "" && kind != store.EventDropped {
		return
	}
	a.recordReviewEvent(ctx, kind, review, tx, outcome, live)
}

// eventDisplay is the event's line on the page: real values, local only.
func eventDisplay(f eventFacts) string {
	names := draftNames(f.drafts)
	payment, Payment := "a payment", "A payment"
	if names != "" {
		payment, Payment = "the payment of "+names, "The payment of "+names
	}
	var ref string
	if len(f.drafts) > 0 {
		ref = f.drafts[0].ref
	}
	calls := displayCalls(f.drafts)
	switch f.kind {
	case store.EventDraftCreated:
		return "Draft " + ref + " saved for your review: " + calls + "."
	case store.EventDraftDiscarded:
		return "Draft " + ref + " discarded."
	case store.EventDraftExpired:
		return "The review of draft " + ref + " expired. Refresh the simulation to approve it."
	case store.EventApproved:
		return "You approved " + payment + ". Your wallet opened to sign it: " + calls + "."
	case store.EventNotSent:
		return Payment + " was not sent by your wallet."
	case store.EventSubmitted:
		return Payment + " was sent as transaction " + f.tx + ". Waiting for confirmation."
	case store.EventConfirmed:
		return Payment + " is confirmed on chain in transaction " + f.tx + ": " + calls + "."
	case store.EventReverted:
		return Payment + " failed on chain: transaction " + f.tx + " reverted. Only the network fee was spent."
	case store.EventReplaced:
		switch f.outcome {
		case "sped_up":
			return Payment + " was sped up in your wallet as transaction " + f.tx + "."
		case "cancelled_in_wallet":
			return Payment + " was cancelled in your wallet by transaction " + f.tx + "."
		}
		return Payment + " was replaced in your wallet by transaction " + f.tx + "."
	case store.EventDropped:
		return Payment + " was not found on chain. Your wallet did not send it, or the network dropped it."
	case store.EventOrderTriggered:
		if f.outcome != "" {
			return "Saved order " + f.ref + " (" + f.detail + ") triggered, but its draft could not be prepared: " + f.outcome + "."
		}
		return "Saved order " + f.ref + " (" + f.detail + ") triggered. Its draft is ready for your review."
	case store.EventOrderExpired:
		return "Saved order " + f.ref + " (" + f.detail + ") expired before it triggered."
	case store.EventOrderFilled, store.EventBridgeArrived, store.EventAttestationReady, store.EventGMXExecuted, store.EventGMXCancelled:
		return backgroundEventText(f, f.tx)
	case store.EventPrivateDone, store.EventPrivateFailed:
		return privateEventText(f)
	}
	return Payment + "."
}

// displayCalls lists an event's calls with their exact amounts and recipients.
func displayCalls(drafts []eventDraft) string {
	var out []string
	for _, d := range drafts {
		for _, c := range d.calls {
			if c.Payment == nil && c.Proposal.Kind == "call" {
				out = append(out, c.Proposal.Mode+" "+c.Proposal.Amount+" "+c.Proposal.Asset)
				continue
			}
			if c.Payment == nil {
				continue
			}
			amount := c.Proposal.Amount
			if amount == "" {
				amount = c.Payment.Amount.FormatDecimals(c.Payment.Decimals)
			}
			line := amount + " " + c.Payment.Asset
			switch {
			case c.Proposal.SwapFor != "":
				line = "swap " + line + " for " + c.Proposal.SwapFor
			case c.Proposal.Name != "":
				line += " to " + c.Proposal.Name + " (" + c.Payment.To.Checksum() + ")"
			default:
				line += " to " + c.Payment.To.Checksum()
			}
			out = append(out, line)
		}
	}
	if len(out) == 0 {
		return "no call is listed"
	}
	return strings.Join(out, "; ")
}

// eventViews lists the conversation's events for its status lines, read from SQLite so they
// survive a restart.
func (a *API) eventViews(ctx context.Context, convID string) ([]EventView, error) {
	events, err := a.store.ListEvents(ctx, convID)
	if err != nil {
		return nil, err
	}
	out := make([]EventView, 0, len(events))
	for _, e := range events {
		var p eventPayload
		_ = json.Unmarshal([]byte(e.PayloadJSON), &p)
		out = append(out, EventView{
			ID: e.ID, Kind: string(e.Kind), Text: e.DisplayText, AfterTurnSeq: e.AfterTurnSeq, ReviewID: p.ReviewID, TxHash: p.TxHash,
			FollowUp: string(e.FollowUpState), FollowUpTurnID: e.FollowUpTurnID, FollowUpAllowed: e.FollowUpAllowed(), CreatedAtMs: e.CreatedAtMs,
		})
	}
	return out, nil
}

// recordCallEvent records the chain state of the call action of draft id in the draft's
// conversation, so the model learns that a DeFi draft was sent, confirmed or reverted.
func (a *API) recordCallEvent(ctx context.Context, id string, v callActionView, live bool) {
	var kind store.EventKind
	switch attempt.State(v.State) {
	case attempt.Submitted, attempt.Included, attempt.Confirmed:
		kind = store.EventSubmitted
	case attempt.Final:
		kind = store.EventConfirmed
	case attempt.Reverted:
		kind = store.EventReverted
	case attempt.Dropped:
		kind = store.EventDropped
	case attempt.NotSent:
		kind = store.EventNotSent
	default:
		return
	}
	if a.store == nil || (v.TxHash == "" && kind != store.EventDropped && kind != store.EventNotSent) {
		return
	}
	d, err := a.store.GetDraft(ctx, id)
	if err != nil {
		return
	}
	draft, ok := a.eventDraft(d)
	if !ok || len(draft.calls) != 1 || draft.calls[0].Proposal.Kind != "call" {
		return
	}
	// The draft's ID links the event to the call's payment in the panel (appendCallPayments).
	a.recordEvent(ctx, appEvent{conversationID: d.ConversationID, subject: eventSubject(d.ID, v.TxHash), reviewID: d.ID,
		facts: eventFacts{kind: kind, tx: v.TxHash, drafts: []eventDraft{draft}}, live: live})
}
