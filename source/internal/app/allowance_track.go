package app

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/session"
	"accesslayer/internal/store"

	"github.com/ethereum/go-ethereum/core/types"
)

// grantPayment is one allowance payment of a draft (DA-57): the review the click checked, and
// the session key's transaction with the redemption payload it carries. unacked says that no
// node acknowledged the transaction, which the session key signed at stagedAt.
type grantPayment struct {
	grantID     string
	observation *observe.Observation
	reviewID    string
	draftID     string
	payload     chain.Payload
	nonce       uint64
	tx          [32]byte
	unacked     bool
	stagedAt    time.Time
}

// allowanceResends is how many times the tracker of a click sends a transaction that no node
// acknowledged again, one tracking pass apart. After that, and after a restart, only "Retry
// sending" sends it again.
const allowanceResends = 3

// startGrantPaymentTracker follows an allowance payment that a click just sent. The user saw
// it start, so its settlement is live for the follow-up rules (spec 11.5).
func (a *API) startGrantPaymentTracker(gp grantPayment) { a.trackGrantInBackground(gp, true) }

// resumeGrantPaymentTrackers follows, at startup, each allowance payment of a draft whose
// settlement no event records yet. A settlement found after a restart is not live, and a
// resumed tracker never sends a transaction again.
func (a *API) resumeGrantPaymentTrackers(ctx context.Context) {
	staged, err := a.executionStore.DraftGrantPayments(ctx)
	if err != nil {
		logCause("allowance tracking", err)
		return
	}
	for _, p := range staged {
		link, err := a.store.PaymentLinkForRecord(ctx, p.RecordID)
		if err != nil {
			continue
		}
		gp, ok := stagedGrantPayment(link.ReviewID, p)
		if !ok {
			continue
		}
		if settled, err := a.grantPaymentSettled(ctx, gp); err != nil || settled {
			continue
		}
		a.trackGrantInBackground(gp, false)
	}
}

// stagedGrantPayment rebuilds the payment from its staged signed bytes. Bytes that do not
// carry the approved payload are not followed.
func stagedGrantPayment(reviewID string, p session.PendingTx) (grantPayment, bool) {
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(p.RawTx); err != nil || [32]byte(tx.Hash()) != p.TxHash || tx.To() == nil {
		return grantPayment{}, false
	}
	payload := chain.Payload{ChainID: p.ChainID, From: p.Signer, To: core.Address(*tx.To()), Value: core.ZeroUnits(), Data: tx.Data()}
	if payload.Hash() != p.PayloadHash {
		return grantPayment{}, false
	}
	return grantPayment{reviewID: reviewID, draftID: p.RecordID, payload: payload, nonce: p.Nonce, tx: p.TxHash,
		unacked: !p.Acknowledged, stagedAt: p.StagedAt}, true
}

// grantPaymentSettled reports whether the conversation of the payment's draft already holds
// the event that ends it.
func (a *API) grantPaymentSettled(ctx context.Context, gp grantPayment) (bool, error) {
	d, err := a.store.GetDraft(ctx, gp.draftID)
	if err != nil {
		return false, err
	}
	events, err := a.store.ListEvents(ctx, d.ConversationID)
	if err != nil {
		return false, err
	}
	subject := eventSubject(gp.reviewID, "0x"+hex.EncodeToString(gp.tx[:]))
	return slices.ContainsFunc(events, func(e store.Event) bool {
		return e.SubjectID == subject && terminalGrantEvent(e.Kind)
	}), nil
}

func terminalGrantEvent(k store.EventKind) bool {
	return k == store.EventConfirmed || k == store.EventReverted || k == store.EventDropped
}

func (a *API) trackGrantInBackground(gp grantPayment, live bool) {
	p := a.paymentWork
	key := "grant:" + gp.draftID
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() != nil || p.track[key] {
		return
	}
	p.track[key] = true
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer func() {
			p.mu.Lock()
			delete(p.track, key)
			p.mu.Unlock()
		}()
		a.followGrantPayment(p.ctx, gp, live)
	}()
}

// followGrantPayment records, through the events of the wallet path, what each pass finds:
// submitted while the transaction waits for finality, then confirmed, reverted or dropped.
// A transaction that no node acknowledged records submitted only once a resend is
// acknowledged or a pass finds it. Only a live tracker resends it, at most allowanceResends
// times. It is watched as the wallet path watches a payment that the wallet reported as not
// sent: off Anvil at most once a minute, and only until the replay window after its signing
// ends. "Retry sending" can still send it after that.
func (a *API) followGrantPayment(ctx context.Context, gp grantPayment, live bool) {
	review, err := a.executionStore.GetExecutionReview(ctx, gp.reviewID)
	if err != nil || len(review.Members) != 1 {
		return
	}
	ctx = workerContext(ctx, reviewScope(review))
	delay, ceiling := 3*time.Second, 15*time.Second
	if gp.payload.ChainID == core.Anvil {
		delay, ceiling = time.Second, 5*time.Second
	}
	ackedCeiling := ceiling
	resends := 0
	if gp.unacked {
		if live {
			resends = allowanceResends
		}
		if gp.payload.ChainID != core.Anvil {
			ceiling = time.Minute
		}
	}
	deadline := gp.stagedAt.Add(observe.DefaultReplayWindow)
	var last store.EventKind
	record := func(kind store.EventKind) {
		if kind != last {
			a.recordGrantPaymentEvent(ctx, kind, review, gp, live)
			last = kind
		}
	}
	for first := true; ; first = false {
		if gp.unacked && !first && resends > 0 {
			resends--
			send, stop := context.WithTimeout(ctx, paymentPassTimeout)
			ok, err := a.resendGrantPayment(send, gp, review)
			stop()
			logCause("allowance resend", err)
			if ok {
				gp.unacked, ceiling = false, ackedCeiling
				record(store.EventSubmitted)
			}
		}
		pass, stop := context.WithTimeout(ctx, paymentPassTimeout)
		var observed observe.Observation
		gp.observation = &observed
		kind, err := a.paymentWork.grantPass(pass, gp)
		stop()
		if err == nil && kind != "" {
			if gp.unacked && kind != store.EventDropped {
				// A node knows the transaction, so it received it.
				gp.unacked, ceiling = false, ackedCeiling
				a.acknowledgeGrantPayment(ctx, gp)
				record(store.EventSubmitted)
			}
			record(kind)
			if terminalGrantEvent(kind) {
				if gp.payload.ChainID == core.Anvil {
					a.saveLocalnetCopy(ctx)
				}
				return
			}
		}
		if gp.unacked && !a.clock().Before(deadline) {
			return
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			delay = min(delay*2, ceiling)
		}
	}
}

// readGrantPayment reads where an allowance payment stands: the event its state calls for, or
// "" while no node knows the transaction. It observes the transaction as the wallet path does,
// so a reverted receipt settles at once and a successful one once it is final. A transaction
// that no node knows while the session key's nonce has moved past it was dropped.
func (a *API) readGrantPayment(ctx context.Context, gp grantPayment) (store.EventKind, error) {
	rt, err := a.openChain(context.WithValue(ctx, passiveChainKey{}, true), gp.payload.ChainID)
	if err != nil {
		return "", err
	}
	defer rt.close()
	kind, err := observedGrantPayment(ctx, rt, gp)
	if err != nil || kind != "" {
		return kind, err
	}
	var latest uint64
	if _, err := rt.reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		var err error
		latest, err = pass.Nonce(ctx, gp.payload.From)
		return err
	}); err != nil {
		return "", err
	}
	if latest <= gp.nonce {
		return "", nil
	}
	// The transaction may have been mined between the two reads.
	if kind, err := observedGrantPayment(ctx, rt, gp); err != nil || kind != "" {
		return kind, err
	}
	return store.EventDropped, nil
}

// resendGrantPayment sends the staged signed bytes of gp again through the session signer of
// the owner that review pays from, and reports whether the transaction is now resolved: a node
// acknowledged it, or the chain's nonce of the session key passed it. RetryPending never signs:
// it refuses bytes that do not hash to gp.tx, and it drops the staged row, without sending,
// only once the chain's nonce passed it. No other transaction of the key can take that nonce
// while the row is unresolved (session.NonceState.CheckStage), so the chain holds this one.
func (a *API) resendGrantPayment(ctx context.Context, gp grantPayment, review execution.Review) (bool, error) {
	rt, err := a.openChain(ctx, gp.payload.ChainID)
	if err != nil {
		return false, err
	}
	defer rt.close()
	signer, err := a.grantSigner(ctx, rt)
	if err != nil {
		return false, err
	}
	if err := signer.RetryPending(ctx, gp.payload.ChainID, review.Members[0].Record.Payment.From, "", gp.tx); err != nil {
		return false, err
	}
	state, err := a.executionStore.LoadNonceState(ctx, gp.payload.ChainID, gp.payload.From)
	if err != nil {
		return false, err
	}
	for _, p := range state.Pending {
		if p.TxHash == gp.tx {
			return p.Acknowledged, nil
		}
	}
	return true, nil
}

// acknowledgeGrantPayment marks gp acknowledged once a pass finds it, so the session key can
// stage its next transaction.
func (a *API) acknowledgeGrantPayment(ctx context.Context, gp grantPayment) {
	if err := a.executionStore.AcknowledgeTransaction(ctx, gp.payload.ChainID, gp.payload.From, gp.nonce, gp.tx); err != nil {
		logCause("allowance tracking", err)
	}
}

func observedGrantPayment(ctx context.Context, rt *chainRuntime, gp grantPayment) (store.EventKind, error) {
	obs, err := rt.observer.Observe(ctx, observe.VerifyPayload(gp.payload), gp.tx, nil)
	if err == nil && gp.observation != nil {
		*gp.observation = obs
	}
	switch {
	case errors.Is(err, observe.ErrNotFound):
		return "", nil
	case err != nil:
		return "", err
	case obs.Status == observe.Reverted:
		return store.EventReverted, nil
	case obs.Status == observe.Succeeded && obs.Finalized:
		return store.EventConfirmed, nil
	default:
		return store.EventSubmitted, nil
	}
}

// recordGrantPaymentEvent stores the observation already verified by the allowance tracker.
func (a *API) recordGrantPaymentEvent(ctx context.Context, kind store.EventKind, review execution.Review, gp grantPayment, live bool) {
	details := paymentDetails(execution.Dispatch{Review: review})
	details.Allowance, details.GrantID, details.UpdatedAtMs = true, gp.grantID, a.clock().UnixMilli()
	state := string(kind)
	if kind == store.EventConfirmed {
		state = "confirmed"
	}
	pending := &pendingPaymentView{ReviewID: review.ID, TxHash: "0x" + hex.EncodeToString(gp.tx[:]), State: state, Details: details}
	var receipt *receiptView
	if gp.observation != nil && (kind == store.EventConfirmed || kind == store.EventReverted) && gp.observation.TxHash == gp.tx && (gp.observation.Status == observe.Succeeded || gp.observation.Status == observe.Reverted) {
		r := toReceiptView(review.ID, review.Quote.MaxFee.String(), execution.Receipt{ChainID: gp.payload.ChainID, Observation: *gp.observation})
		r.Details = details
		receipt = &r
	}
	a.recordReviewPaymentEvent(ctx, kind, review, pending.TxHash, "", live, pending, receipt)
}
