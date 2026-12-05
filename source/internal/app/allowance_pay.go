package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/price"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/grants"
	"accesslayer/internal/session"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
)

// A reviewed draft may be paid from a verified allowance with one click on its card (DA-57,
// spec 11.2). Go decides whether a draft is eligible and which allowance pays it; the page
// only shows the offer and names the draft. Nothing here reaches a model.

// PayDraftWithGrantRequest names the draft, and the review that the card shows, whose risk
// hash must still be the stored one.
type PayDraftWithGrantRequest struct {
	ID       string `json:"id"`
	ReviewID string `json:"reviewId"`
	RiskHash string `json:"riskHash"`
}

// allowanceOffer says that a click may pay the review's one draft from a verified allowance,
// and which. Remaining is what the allowance can still pay, in whole units of Asset, read from
// the chain when the review opened. MaxFeeETH caps the network fee that the allowance's session
// key pays.
type allowanceOffer struct {
	GrantID   string `json:"grantId"`
	Asset     string `json:"asset"`
	Remaining string `json:"remaining"`
	ExpiresAt uint64 `json:"expiresAt"`
	MaxFeeETH string `json:"maxFeeEth"`
}

// allowanceFeeCapETH caps the network fee of one allowance payment that a click starts. The
// session key pays it, never the owner, and the dialog shows it.
const allowanceFeeCapETH = "0.005"

var (
	errAllowanceUnavailable = NewError("allowance_unavailable", "This draft cannot be paid from an allowance now. It changed, was discarded or sent, or no allowance covers it.")
	errAllowanceDeclined    = NewError("allowance_declined", "The allowance payment was canceled. Nothing was sent.")
	errAllowanceBusy        = NewError("allowance_busy", "A payment of this draft is already in progress.")
	errUnresolvedBroadcast  = NewError("unresolved_broadcast", "An earlier payment of the session key is signed, but the network has not confirmed that it received it. Retry sending it, or wait until it settles, then try again.")
	errNothingToResend      = NewError("allowance_resend_unavailable", "This allowance payment has nothing to send again. The network received it, or it settled.")
)

// allowanceDraft returns the payment of draft d when its shape lets a click pay it from an
// allowance under review r: an open draft of one plain transfer, and a fresh review of exactly
// that call that asks the user for nothing the allowance dialog cannot carry. A spoken amount
// is typed on the card (DA-58), an ENS name is resolved again by the wallet path, a contract
// recipient needs a tick, and a swap or a batch is more than one transfer.
func allowanceDraft(d loadedDraft, r execution.Review, now time.Time) (chain.Payment, bool) {
	if d.Closed || len(d.Calls) != 1 || len(r.Members) != 1 || r.Expired(now) {
		return chain.Payment{}, false
	}
	call, m := d.Calls[0], r.Members[0]
	if call.Payment == nil || call.Proposal.Kind != "admit" || call.Proposal.Mode != "send" || call.Proposal.SwapFor != "" ||
		call.ENSName != "" || call.Proposal.Name != "" || slices.Contains(call.Proposal.Warnings, warnSpokenAmount) ||
		slices.Contains(call.Proposal.Warnings, warnPastedAmount) {
		return chain.Payment{}, false
	}
	if m.IntentID != d.ID || m.Evidence != d.Evidence || m.Record.ID != draftRecordID(d.ID, 0) || m.Record.Payment != *call.Payment ||
		m.Swap != nil || m.ENSName != "" || slices.Contains(m.Warnings, warnSpokenAmount) || slices.Contains(m.Warnings, warnPastedAmount) ||
		slices.Contains(m.Warnings, warnENSNotReverse) {
		return chain.Payment{}, false
	}
	if view := toReviewView(r); len(view.ContractRecipients) > 0 {
		return chain.Payment{}, false
	}
	return *call.Payment, true
}

// allowanceMatch is the verified allowance that pays a draft's payment, and what it can still
// pay at the head that was read.
type allowanceMatch struct {
	stored    executionstore.StoredGrant
	payment   chain.Payment
	remaining core.Units
}

func (m allowanceMatch) offer() *allowanceOffer {
	vg := m.stored.Grant
	return &allowanceOffer{GrantID: vg.ID, Asset: vg.Asset, Remaining: m.remaining.FormatDecimals(vg.Decimals),
		ExpiresAt: vg.Grant.Expiry, MaxFeeETH: allowanceFeeCapETH}
}

// draftAllowance finds the allowance that may pay draft d under review r. Beyond the shape of
// allowanceDraft, the payment must be from the connected wallet on its network, and a verified
// one-time allowance of that owner must cover it: the same token, the recipient among its
// recipients, no revoke on its way, inside its window, within its total and per-payment caps,
// active on chain, and within what the chain says is left less the spends of it that the
// session key has in flight. The first allowance in stored order that covers it pays. ok is
// false when none may. err is errUnresolvedBroadcast when only an unresolved broadcast of the
// session key stops it, because the signer would refuse the payment after its dialog.
func (a *API) draftAllowance(ctx context.Context, scope grantScope, d loadedDraft, r execution.Review) (allowanceMatch, bool, error) {
	now := a.clock()
	p, ok := allowanceDraft(d, r, now)
	if !ok || p.From != scope.owner || p.ChainID != scope.profile.ChainID {
		return allowanceMatch{}, false, nil
	}
	saved, err := a.executionStore.ListVerifiedGrants(ctx, p.ChainID, p.From)
	if err != nil {
		return allowanceMatch{}, false, err
	}
	revokes, err := a.grantRevokes(ctx)
	if err != nil {
		return allowanceMatch{}, false, err
	}
	at := uint64(now.Unix())
	var candidates []executionstore.StoredGrant
	for _, s := range saved {
		g := s.Grant.Grant
		if grants.KindOf(g) != grants.KindAllowance || revokes[s.Grant.ID].pending ||
			g.Token != p.Token || !slices.Contains(g.Recipients, p.To) || !inGrantWindow(g, at) ||
			p.Amount.Cmp(g.Total) > 0 || (!g.PerPayment.IsZero() && p.Amount.Cmp(g.PerPayment) > 0) {
			continue
		}
		candidates = append(candidates, s)
	}
	if len(candidates) == 0 {
		return allowanceMatch{}, false, nil
	}
	vgs := make([]grants.VerifiedGrant, len(candidates))
	for i, s := range candidates {
		vgs[i] = s.Grant
	}
	states, err := a.grantStates(ctx, scope, vgs)
	if err != nil {
		return allowanceMatch{}, false, err
	}
	if len(states) != len(candidates) {
		return allowanceMatch{}, false, grants.ErrInvalidGrant
	}
	loads := map[core.Address]sessionLoad{}
	blocked := false
	for i, s := range candidates {
		st, g := states[i], s.Grant.Grant
		load, seen := loads[g.Session]
		if !seen {
			if load, err = a.sessionInFlight(ctx, scope, g.Session); err != nil {
				return allowanceMatch{}, false, err
			}
			loads[g.Session] = load
		}
		if load.unresolved {
			blocked = true
			continue
		}
		// The executor pays at most the smaller of what the chain says is left and the total,
		// less what is in flight (session.NonceState.CheckStage).
		remaining := st.Available
		if g.Total.Cmp(remaining) < 0 {
			remaining = g.Total
		}
		if spent := load.spends[s.Grant.DelegationHash]; spent != nil {
			left := new(big.Int).Sub(remaining.BigInt(), spent)
			if left.Sign() < 0 {
				left.SetInt64(0)
			}
			if remaining, err = core.UnitsFromBigInt(left); err != nil {
				return allowanceMatch{}, false, err
			}
		}
		if st.Active() && inGrantWindow(g, st.Head.TimeUnix) && p.Amount.Cmp(remaining) <= 0 {
			return allowanceMatch{stored: s, payment: p, remaining: remaining}, true, nil
		}
	}
	if blocked {
		return allowanceMatch{}, false, errUnresolvedBroadcast
	}
	return allowanceMatch{}, false, nil
}

// sessionLoad is what a session key has signed that the chain has not mined.
type sessionLoad struct {
	// unresolved says that a node has not acknowledged one of its transactions, so the signer
	// stages no other until it is resolved.
	unresolved bool
	// spends is the pending spend of each allowance, by its delegation hash.
	spends map[[32]byte]*big.Int
}

// sessionInFlight reads the load of session key signer as session.NonceState.CheckStage counts
// it when the signer stages its next transaction: the transactions at or above the key's
// latest nonce. It reads the chain only when the key has staged transactions.
func (a *API) sessionInFlight(ctx context.Context, scope grantScope, signer core.Address) (sessionLoad, error) {
	state, err := a.executionStore.LoadNonceState(ctx, scope.profile.ChainID, signer)
	if err != nil || len(state.Pending) == 0 {
		return sessionLoad{}, err
	}
	rt, err := a.openChainAtProfile(ctx, scope.profile.ChainID, &scope.profile)
	if err != nil {
		return sessionLoad{}, err
	}
	defer rt.close()
	var latest uint64
	if _, err := rt.reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		var err error
		latest, err = pass.Nonce(ctx, signer)
		return err
	}); err != nil {
		return sessionLoad{}, err
	}
	load := sessionLoad{spends: map[[32]byte]*big.Int{}}
	for _, p := range state.Pending {
		if p.Nonce < latest {
			continue
		}
		load.unresolved = load.unresolved || !p.Acknowledged
		if spend := p.Allowance; spend != nil {
			if load.spends[spend.GrantHash] == nil {
				load.spends[spend.GrantHash] = new(big.Int)
			}
			load.spends[spend.GrantHash].Add(load.spends[spend.GrantHash], spend.Amount.BigInt())
		}
	}
	return load, nil
}

// inGrantWindow reports whether t lies inside the grant's window, short of the executor's
// expiry margin.
func inGrantWindow(g build.Grant, t uint64) bool {
	return t >= g.Start && t+grants.DefaultExpiryMargin < g.Expiry
}

// reviewAllowance is the offer that the review card shows, or nil. A review of anything but
// one eligible draft, a wallet that is not connected and a failed read all offer nothing: the
// review and the wallet path stay as they are. The read files under the draft's turn.
func (a *API) reviewAllowance(ctx context.Context, r execution.Review) *allowanceOffer {
	if len(r.Members) != 1 {
		return nil
	}
	d, err := a.loadDraft(ctx, r.Members[0].IntentID)
	if err != nil {
		return nil
	}
	if _, ok := allowanceDraft(d, r, a.clock()); !ok {
		return nil
	}
	scope, err := a.grantScope(ctx)
	if err != nil {
		return nil
	}
	match, ok, err := a.draftAllowance(core.WithScope(ctx, d.TurnID), scope, d, r)
	if err != nil {
		logCause("allowance", err)
		return nil
	}
	if !ok {
		return nil
	}
	return match.offer()
}

// PayDraftWithGrant pays one reviewed draft from a verified allowance after the user clicked
// "Use allowance" on its card. Only this API method reaches it: no tool, turn, follow-up or
// background tick does. It finds the allowance again, runs the checks that ApprovePayment
// runs before its dialog (spec 11.3, Option A), stores the request entries, asks in a native
// dialog, and sends through the grant executor and the session key. A second click on the
// same draft while one runs is refused, and the store lets one payment of a draft through,
// by the allowance or by the wallet.
func (a *API) PayDraftWithGrant(ctx context.Context, req PayDraftWithGrantRequest) (GrantPaymentView, error) {
	if err := a.requireStore(); err != nil {
		return GrantPaymentView{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return GrantPaymentView{}, err
	}
	if _, running := a.allowanceClicks.LoadOrStore(req.ID, struct{}{}); running {
		return GrantPaymentView{}, errAllowanceBusy
	}
	defer a.allowanceClicks.Delete(req.ID)
	return a.payDraftWithGrant(ctx, req)
}

func (a *API) payDraftWithGrant(ctx context.Context, req PayDraftWithGrantRequest) (GrantPaymentView, error) {
	scope, err := a.grantScope(ctx)
	if err != nil {
		return GrantPaymentView{}, err
	}
	review, err := a.executionStore.GetExecutionReview(ctx, req.ReviewID)
	if err != nil {
		return GrantPaymentView{}, paymentError(err)
	}
	ctx = paymentScope(ctx, review.Members)
	// The card's review must be the latest review of this one draft.
	link, err := a.store.PaymentLinkForRecord(ctx, req.ID)
	if err != nil || link.ReviewID != review.ID || len(review.Members) != 1 || review.Members[0].IntentID != req.ID {
		return GrantPaymentView{}, paymentError(execution.ErrReviewChanged)
	}
	risk := review.RiskHash()
	expired := review.Expired(a.clock())
	if expired {
		a.recordExpiredReview(ctx, review)
	}
	if req.RiskHash != hex.EncodeToString(risk[:]) || expired {
		return GrantPaymentView{}, paymentError(execution.ErrReviewExpired)
	}
	d, err := a.loadDraft(ctx, req.ID)
	if err != nil {
		return GrantPaymentView{}, paymentError(err)
	}
	if d.Closed {
		return GrantPaymentView{}, errAllowanceUnavailable
	}
	if err := a.checkPaymentWallet(ctx, review.Members[0].Record.Payment); err != nil {
		return GrantPaymentView{}, paymentError(err)
	}
	// A draft that changed after its review is refused as the wallet path refuses it.
	mandate, err := a.preparePaymentMandate(ctx, review)
	if err != nil {
		return GrantPaymentView{}, paymentError(err)
	}
	match, ok, err := a.draftAllowance(ctx, scope, d, review)
	if err != nil {
		return GrantPaymentView{}, mapGrantError(err)
	}
	if !ok {
		return GrantPaymentView{}, errAllowanceUnavailable
	}
	if err := a.recheckReview(ctx, review); err != nil {
		return GrantPaymentView{}, paymentError(err)
	}
	feeCap, err := parseGrantAmount(allowanceFeeCapETH, 18)
	if err != nil {
		return GrantPaymentView{}, err
	}
	if fc := d.Calls[0].FeeCap; fc != nil && fc.Cmp(feeCap) < 0 {
		feeCap = *fc
	}
	cfg, err := a.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		return GrantPaymentView{}, mapGrantError(err)
	}
	dialog := allowanceDialog(scope, review, d, match, feeCap, cfg)
	// A dialog that cannot be recorded with handles is not shown, and the request entries are
	// stored before it opens.
	recorded, err := recordDialog(dialog, mandate.resolve)
	if err != nil {
		return GrantPaymentView{}, errMandateRecord()
	}
	if err := a.store.AppendMandateEntries(ctx, mandate.asked); err != nil {
		return GrantPaymentView{}, errMandateRecord()
	}
	yes, err := a.prompter.Confirm(ctx, dialog)
	if err != nil {
		return GrantPaymentView{}, NewError("prompt_failed", "The confirmation dialog failed.")
	}
	if err := a.recordPaymentDecision(ctx, mandate, recorded, yes); err != nil && yes {
		return GrantPaymentView{}, errMandateRecord()
	}
	if !yes {
		return GrantPaymentView{}, errAllowanceDeclined
	}
	return a.sendDraftWithGrant(ctx, scope, cfg, review, d, match, feeCap)
}

// sendDraftWithGrant sends the payment the user approved in the dialog. A revoke dispatched
// while the dialog was open stops it, so the payment cannot land before the disable. The
// checks before the dialog run again on the chain the payment uses, as BeginDispatch runs
// them after the wallet path's dialog, and the executor reads the allowance again.
func (a *API) sendDraftWithGrant(ctx context.Context, scope grantScope, cfg executionstore.ExecutionConfig, review execution.Review,
	d loadedDraft, match allowanceMatch, feeCap core.Units,
) (GrantPaymentView, error) {
	vg := match.stored.Grant
	if revokes, err := a.grantRevokes(ctx); err != nil {
		return GrantPaymentView{}, err
	} else if revokes[vg.ID].pending {
		return GrantPaymentView{}, errGrantRevoking
	}
	rt, err := a.openChain(ctx, scope.profile.ChainID)
	if err != nil {
		return GrantPaymentView{}, err
	}
	defer rt.close()
	current, err := a.grantScope(ctx)
	if err != nil {
		return GrantPaymentView{}, err
	}
	if current != scope || rt.profile != scope.profile || rt.config != cfg {
		return GrantPaymentView{}, grantScopeChanged()
	}
	if revokes, err := a.grantRevokes(ctx); err != nil {
		return GrantPaymentView{}, err
	} else if revokes[vg.ID].pending {
		return GrantPaymentView{}, errGrantRevoking
	}
	exec := a.executionFor(rt)
	exec.ResolveName = ensResolverFor(rt)
	if err := exec.Recheck(ctx, review, a.memberEvidence(rt.profile), a.clock()); err != nil {
		return GrantPaymentView{}, paymentError(err)
	}
	if err := a.checkDelegateFunds(ctx, rt, vg.Grant.Session); err != nil {
		return GrantPaymentView{}, err
	}
	executor, err := a.grantExecutor(ctx, rt)
	if err != nil {
		return GrantPaymentView{}, mapGrantError(err)
	}
	risk := review.RiskHash()
	proof := sha256.New()
	_, _ = proof.Write(d.Evidence[:])
	_, _ = proof.Write(risk[:])
	_, _ = proof.Write(match.stored.RiskHash[:])
	_, _ = proof.Write([]byte(feeCap.String()))
	// The record is the draft's, so the store stages this transaction only while the draft is
	// open, unchanged and held by no wallet attempt, and once per draft.
	out, err := executor.ExecuteSingle(ctx, grants.SingleRequest{
		RecordID: d.ID, Revision: 1, Grant: vg, Payment: match.payment,
		RiskHash: [32]byte(proof.Sum(nil)), IntentEvidence: d.Evidence,
		IntentMatched: true, IntentExactTier: true, RiskConfirmed: true, ContactUnchanged: true,
		FeeCapWei: feeCap.BigInt(), CorrelationID: core.RefOf(ctx),
	})
	if out.Broadcast.TxHash == ([32]byte{}) {
		if errors.Is(err, session.ErrAlreadyDispatched) {
			return GrantPaymentView{}, errAllowanceUnavailable
		}
		return GrantPaymentView{}, mapGrantError(err)
	}
	a.noteReviewOpen(time.Time{})
	tx := "0x" + hex.EncodeToString(out.Broadcast.TxHash[:])
	gp := grantPayment{grantID: vg.ID, reviewID: review.ID, draftID: d.ID, payload: out.Payload, nonce: out.Broadcast.Nonce, tx: out.Broadcast.TxHash}
	view := GrantPaymentView{GrantID: vg.ID, TxHash: tx, Status: "submitted", SimulationMode: out.Simulation.Mode}
	if err != nil {
		// The signed transaction is stored, but no node acknowledged it. A failed answer can
		// hide a transaction that a node accepted, so it is unknown, not sent: submitted waits
		// for an acknowledgement or for the tracker to find the transaction.
		logCause("allowance", err)
		view = GrantPaymentView{GrantID: vg.ID, TxHash: tx, Status: "unacknowledged", Code: "broadcast_unacknowledged", SimulationMode: out.Simulation.Mode}
		gp.unacked, gp.stagedAt = true, a.clock()
	} else {
		a.recordGrantPaymentEvent(ctx, store.EventSubmitted, review, gp, true)
	}
	a.startGrantPaymentTracker(gp)
	return view, nil
}

// RetryAllowancePaymentRequest names the draft whose allowance payment no node acknowledged.
type RetryAllowancePaymentRequest struct {
	ID string `json:"id"`
}

// RetryAllowancePayment is "Retry sending" on an allowance payment of a draft that the session
// key signed and that no node acknowledged. It sends the same signed bytes again through the
// session signer, which never signs a new transaction or uses a new nonce for it. Only this
// API method reaches it, as PayDraftWithGrant: no tool, turn or background tick does.
func (a *API) RetryAllowancePayment(ctx context.Context, req RetryAllowancePaymentRequest) (GrantPaymentView, error) {
	if err := a.requireStore(); err != nil {
		return GrantPaymentView{}, err
	}
	if _, running := a.allowanceClicks.LoadOrStore(req.ID, struct{}{}); running {
		return GrantPaymentView{}, errAllowanceBusy
	}
	defer a.allowanceClicks.Delete(req.ID)
	gp, review, ok, err := a.unsentGrantPayment(ctx, req.ID)
	if err != nil {
		return GrantPaymentView{}, paymentError(err)
	}
	if !ok {
		return GrantPaymentView{}, errNothingToResend
	}
	ctx = paymentScope(ctx, review.Members)
	tx := "0x" + hex.EncodeToString(gp.tx[:])
	acked, err := a.resendGrantPayment(ctx, gp, review)
	if !acked {
		logCause("allowance", err)
		// A node that already holds the transaction refuses it again, so look for it.
		if kind, err := a.readGrantPayment(ctx, gp); err != nil || kind == "" || kind == store.EventDropped {
			return GrantPaymentView{TxHash: tx, Status: "unacknowledged", Code: "broadcast_unacknowledged"}, nil
		}
		a.acknowledgeGrantPayment(ctx, gp)
	}
	a.recordGrantPaymentEvent(ctx, store.EventSubmitted, review, gp, true)
	gp.unacked = false
	a.startGrantPaymentTracker(gp)
	return GrantPaymentView{TxHash: tx, Status: "submitted"}, nil
}

// unsentGrantPayment is the allowance payment of draft id that no node acknowledged and that
// no settlement event ends, with the review that its click checked. ok is false when there is
// none.
func (a *API) unsentGrantPayment(ctx context.Context, id string) (grantPayment, execution.Review, bool, error) {
	staged, err := a.executionStore.DraftGrantPayments(ctx)
	if err != nil {
		return grantPayment{}, execution.Review{}, false, err
	}
	for _, p := range staged {
		if p.RecordID != id || p.Acknowledged {
			continue
		}
		gp, review, ok, err := a.stagedDraftPayment(ctx, p)
		if err != nil || !ok || !gp.unacked {
			return grantPayment{}, execution.Review{}, false, err
		}
		settled, err := a.grantPaymentSettled(ctx, gp)
		return gp, review, err == nil && !settled, err
	}
	return grantPayment{}, execution.Review{}, false, nil
}

// stagedDraftPayment rebuilds a staged allowance payment of a draft with the review of its
// click. ok is false when its bytes do not carry the approved payload or the review is gone.
func (a *API) stagedDraftPayment(ctx context.Context, p session.PendingTx) (grantPayment, execution.Review, bool, error) {
	link, err := a.store.PaymentLinkForRecord(ctx, p.RecordID)
	if errors.Is(err, store.ErrNotFound) {
		return grantPayment{}, execution.Review{}, false, nil
	}
	if err != nil {
		return grantPayment{}, execution.Review{}, false, err
	}
	gp, ok := stagedGrantPayment(link.ReviewID, p)
	if !ok {
		return grantPayment{}, execution.Review{}, false, nil
	}
	review, err := a.executionStore.GetExecutionReview(ctx, link.ReviewID)
	if err != nil || len(review.Members) != 1 {
		return grantPayment{}, execution.Review{}, false, err
	}
	return gp, review, true, nil
}

// allowanceUnsentView is an allowance payment of a draft that the session key signed and that
// no node acknowledged yet. Only the page shows it, with "Retry sending".
type allowanceUnsentView struct {
	DraftID string `json:"draftId"`
	Ref     string `json:"ref"`
	TxHash  string `json:"txHash"`
}

// unsentAllowancePayments lists the allowance payments of drafts of conversationID, or of every
// conversation when it is empty, that no node acknowledged and no settlement event ends.
func (a *API) unsentAllowancePayments(ctx context.Context, conversationID string) ([]allowanceUnsentView, error) {
	out := []allowanceUnsentView{}
	staged, err := a.executionStore.DraftGrantPayments(ctx)
	if err != nil {
		return out, err
	}
	for _, p := range staged {
		if p.Acknowledged {
			continue
		}
		d, err := a.store.GetDraft(ctx, p.RecordID)
		if err != nil {
			return out, err
		}
		if conversationID != "" && d.ConversationID != conversationID {
			continue
		}
		gp, _, ok, err := a.stagedDraftPayment(ctx, p)
		if err != nil {
			return out, err
		}
		if !ok {
			continue
		}
		settled, err := a.grantPaymentSettled(ctx, gp)
		if err != nil {
			return out, err
		}
		if !settled {
			out = append(out, allowanceUnsentView{DraftID: d.ID, Ref: draftRef(d.Ref), TxHash: "0x" + hex.EncodeToString(gp.tx[:])})
		}
	}
	return out, nil
}

// allowanceDialog is the native confirmation of an allowance payment: the dialog that Pay with
// grant has shown, with the review's warnings as the wallet path's dialog shows them, and the
// conversion of a dollar draft, so the user sees the exact ETH amount and how it came from
// dollars.
func allowanceDialog(scope grantScope, review execution.Review, d loadedDraft, match allowanceMatch, feeCap core.Units, cfg executionstore.ExecutionConfig) ConfirmRequest {
	view := toReviewView(review)
	leg := view.Legs[0]
	lines := []string{leg.Amount + " " + leg.Asset + " to " + leg.To}
	if c := d.Calls[0].Conversion; c != nil {
		lines = append(lines, conversionLine(c, leg.Amount))
	}
	lines = append(lines, "The allowance has "+match.offer().Remaining+" "+match.stored.Grant.Asset+" left.")
	lines = append(lines, view.Warnings...)
	detail := fmt.Sprintf("Network %s\nOwner %s\nMax network fee %s ETH", scope.profile.ChainID.Name(), scope.owner.Checksum(), core.FormatETH(feeCap))
	if cfg.AllowRPCSimulationFallback {
		detail += "\nSimulation may trust the configured RPC provider if local Anvil is unavailable."
	}
	return ConfirmRequest{
		Title: "Pay with grant?", Message: strings.Join(lines, "\n"), Detail: detail,
		ConfirmLabel: "Pay with grant", CancelLabel: "Cancel",
	}
}

// conversionLine is the dialog's line for an amount of eth ETH that was converted from US
// dollars. It is the card's line without the feed address, which no handle of the record names.
func conversionLine(c *usdConversion, eth string) string {
	rate := c.Answer
	if answer, err := core.ParseUnits(c.Answer); err == nil {
		rate = answer.FormatDecimals(c.Decimals)
	}
	return fmt.Sprintf("Converted from %s when the draft was made, at %s per ETH from the Chainlink %s feed, read at block %d. "+
		"The payment sends exactly %s ETH.", price.FormatUSD(c.USD), price.FormatUSD(rate), c.Description, c.Block, eth)
}
