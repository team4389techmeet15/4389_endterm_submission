package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// callActionView is one typed call the user signed or was asked to sign: a revoke,
// a grant disable or a DeFi call. Outcome and ReplacedBy name what took its nonce in
// the wallet. Watching says the wallet reported it as not sent and its nonce is
// still watched.
type callActionView struct {
	ID          string       `json:"id"`
	Kind        string       `json:"kind"`
	ChainID     core.ChainID `json:"chainId"`
	State       string       `json:"state"`
	Active      bool         `json:"active"`
	Watching    bool         `json:"watching,omitempty"`
	GrantID     string       `json:"grantId,omitempty"`
	TxHash      string       `json:"txHash,omitempty"`
	Outcome     string       `json:"outcome,omitempty"`
	ReplacedBy  string       `json:"replacedBy,omitempty"`
	CreatedAtMs int64        `json:"createdAtMs"`
	UpdatedAtMs int64        `json:"updatedAtMs"`
}

func (v callActionView) changedFrom(last callActionView) bool {
	return v.State != last.State || v.TxHash != last.TxHash || v.Watching != last.Watching || v.Outcome != last.Outcome
}

func toCallView(a execution.CallAction, nowMs int64) callActionView {
	v := callActionView{
		ID: a.ID, Kind: string(a.Kind), ChainID: a.ChainID, State: a.State, Active: a.Active,
		Watching: !a.Active && a.WatchUntilMs > nowMs, GrantID: a.GrantID,
		CreatedAtMs: a.CreatedAtMs, UpdatedAtMs: a.UpdatedAtMs,
	}
	if a.TxHash != ([32]byte{}) {
		v.TxHash = "0x" + hex.EncodeToString(a.TxHash[:])
	}
	var snap execution.CallSnapshot
	if json.Unmarshal(a.Snapshot, &snap) == nil && snap.Replacement != nil {
		v.Outcome, v.ReplacedBy = snap.Replacement.Kind, "0x"+hex.EncodeToString(snap.Replacement.Hash[:])
	}
	return v
}

type ListCallActionsRequest struct{}

type ListCallActionsResponse struct {
	Actions []callActionView `json:"actions"`
}

// ListCallActions returns every typed call, newest first.
func (a *API) ListCallActions(ctx context.Context, _ ListCallActionsRequest) (ListCallActionsResponse, error) {
	out := ListCallActionsResponse{Actions: []callActionView{}}
	if err := a.requireStore(); err != nil {
		return out, err
	}
	actions, err := a.executionStore.ListCallActions(ctx)
	if err != nil {
		return out, err
	}
	now := a.clock().UnixMilli()
	for _, action := range actions {
		out.Actions = append(out.Actions, toCallView(action, now))
	}
	return out, nil
}

// trackCall runs one tracking pass of a call action that still holds or watches
// its nonce.
func (a *API) trackCall(ctx context.Context, id string) (callActionView, error) {
	action, err := a.executionStore.GetCallAction(ctx, id)
	if err != nil {
		return callActionView{}, err
	}
	if view := toCallView(action, a.clock().UnixMilli()); !view.Active && !view.Watching {
		return view, nil
	}
	// A tracking pass is a passive read: autopay does not yield to it (grant_autopay.go).
	rt, err := a.openChain(context.WithValue(ctx, passiveChainKey{}, true), action.ChainID)
	if err != nil {
		return callActionView{}, err
	}
	trackErr := a.executionFor(rt).TrackCall(ctx, id, a.clock())
	// The chain runtime holds the desktop chain gate, so it closes before a sequence
	// opens its next step on a chain of its own.
	rt.close()
	if trackErr != nil && !errors.Is(trackErr, observe.ErrNotFound) {
		return callActionView{}, trackErr
	}
	updated, err := a.executionStore.GetCallAction(ctx, id)
	if err != nil {
		return callActionView{}, err
	}
	a.afterStep(ctx, updated)
	return toCallView(updated, a.clock().UnixMilli()), nil
}

// notifyCall posts the stored state of a call action at once, before its
// tracker's next pass.
func (a *API) notifyCall(ctx context.Context, id string) {
	action, err := a.executionStore.GetCallAction(ctx, id)
	if err != nil || a.notifier == nil {
		return
	}
	a.notifier.Notify(Notice{Kind: "call.status_updated", Payload: toCallView(action, a.clock().UnixMilli())})
}

// sequenceFallbackText is the agreed copy for a wallet that cannot send a batch of
// typed calls atomically.
const sequenceFallbackText = "Your wallet cannot send these together. They will go one at a time. If one fails, the ones before it stay done."

// leftoverView names the allowance that a stopped sequence left open, on the chain and
// account of that sequence.
type leftoverView struct {
	ChainID     core.ChainID `json:"chainId"`
	Token       string       `json:"token"`
	TokenSymbol string       `json:"tokenSymbol"`
	Spender     string       `json:"spender"`
	SpenderName string       `json:"spenderName,omitempty"`
}

// sequenceStoppedView tells the chat that a sequence stopped, and which allowance, if
// any, it left for the user to revoke.
type sequenceStoppedView struct {
	SequenceID string        `json:"sequenceId"`
	Reason     string        `json:"reason"`
	Leftover   *leftoverView `json:"leftover,omitempty"`
}

// sequencePausedView tells the chat that the next call of a sequence did not open and
// waits for the user, who can review it again or cancel. It names the step and the
// allowance that the sequence holds open, if any, so the user can revoke it instead.
// Reason is fees_rose, review_changed, bridge_unavailable, nonce_busy,
// chain_unavailable or not_now.
type sequencePausedView struct {
	SequenceID string        `json:"sequenceId"`
	Step       int           `json:"step"`
	Steps      int           `json:"steps"`
	StepKind   string        `json:"stepKind"`
	Reason     string        `json:"reason"`
	Leftover   *leftoverView `json:"leftover,omitempty"`
}

// stepOutcome is what one try to open the next step of a sequence did.
type stepOutcome int

const (
	// stepDone: a step opened, nothing is due yet, or the sequence ended.
	stepDone stepOutcome = iota
	// stepRetry: a failure that can pass, such as a busy nonce or a network error.
	stepRetry
	// stepPaused: the user has to look again before the step can open.
	stepPaused
	// stepStopped: the sequence stopped, and the chat was told.
	stepStopped
)

// askCallSequence asks the user, in a worker, whether to go on with a sequence: the offer
// of a batch that the wallet could not send atomically, or the next step of a sequence
// that the user has not agreed to in this app process. The bridge callback that stored
// the offer must not open the wallet, so the question waits until it has returned.
func (a *API) askCallSequence(id string) {
	a.runSequenceWorker("ask:"+id, func(ctx context.Context) { a.askSequence(ctx, id) })
}

func (a *API) askSequence(ctx context.Context, id string) {
	ctx = workerContext(ctx, id)
	calls := &execution.Coordinator{Calls: a.executionStore}
	st, err := calls.SequenceStatus(ctx, id)
	// A paused sequence waits for the user's Review again or Cancel on its notice.
	if err != nil || st == nil || !st.Offered || st.Stopped || a.consentOf(id) != "" || a.requirePrompter() != nil {
		return
	}
	ask := ConfirmRequest{
		Title:        "Send these calls one at a time?",
		Message:      sequenceFallbackText,
		Detail:       "Each call opens your wallet after the one before it is on chain.",
		ConfirmLabel: "Send one at a time", CancelLabel: "Cancel",
	}
	if st.Started {
		due, err := calls.SequenceDue(ctx, id)
		if err != nil || !due {
			return
		}
		if ask, err = a.continueRequest(ctx, id, "Not now"); err != nil {
			return
		}
	}
	// The wallet's refusal, the question and the answer are recorded under the batch.
	mandate, risk, err := a.sequenceMandate(ctx, id)
	if err != nil {
		return
	}
	recorded, err := recordDialog(ask, fixedResolver(nil))
	if err != nil {
		return
	}
	yes, err := a.prompter.Confirm(ctx, ask)
	if err != nil {
		// No answer, for example because the app quit: the next start asks again.
		return
	}
	if err := a.recordCallDecision(ctx, mandate, recorded, risk, yes); err != nil && yes {
		return
	}
	switch {
	case !yes && st.Started:
		a.notifySequencePaused(ctx, id, "not_now")
		return
	case !yes:
		_ = calls.CancelSequence(ctx, id, "declined", a.clock())
		return
	}
	if !st.Started {
		batch, err := a.executionStore.GetCallAction(ctx, id)
		if err != nil {
			return
		}
		var snap execution.CallSnapshot
		if err := json.Unmarshal(batch.Snapshot, &snap); err != nil || snap.Batch == nil {
			return
		}
		if _, err := calls.StartSequence(ctx, *snap.Batch); err != nil {
			if errors.Is(err, execution.ErrAtomicRequired) {
				// Two approvals before one spend send only together (Proposal DA-113).
				_ = calls.CancelSequence(ctx, id, "atomic_required", a.clock())
			}
			if errors.Is(err, execution.ErrSequenceStopped) || errors.Is(err, execution.ErrAtomicRequired) {
				a.notifySequenceStopped(ctx, id)
			}
			return
		}
	}
	a.agreeSequence(id, true)
	a.continueCallSequence(id)
}

// sequenceMandate is the request entry of calls sent one at a time: the wallet's answer that
// it cannot send the batch together. Every question about the sequence approves it again, so
// the entry is the same each time, and the batch review's risk hash goes with each approval.
func (a *API) sequenceMandate(ctx context.Context, id string) (callMandate, [32]byte, error) {
	batch, err := a.executionStore.GetCallAction(ctx, id)
	if err != nil {
		return callMandate{}, [32]byte{}, err
	}
	var snap execution.CallSnapshot
	if err := json.Unmarshal(batch.Snapshot, &snap); err != nil || snap.Batch == nil {
		return callMandate{}, [32]byte{}, execution.ErrInvalidCall
	}
	m, err := newCallMandate(id, id, mandateAsked{
		Subject: mandateCallSequence, Text: fmt.Sprintf("Your wallet could not send these %d calls together.", len(snap.Batch.Calls)),
		Constraints: mandateConstraints{Recipients: []string{}, Chain: batch.ChainID}, AtMs: batch.CreatedAtMs,
	})
	return m, snap.Batch.RiskHash(), err
}

// continueRequest is the question before the next step of a started sequence. Its detail
// says whether a step is on chain yet.
func (a *API) continueRequest(ctx context.Context, id, cancelLabel string) (ConfirmRequest, error) {
	next, err := (&execution.Coordinator{Calls: a.executionStore}).NextSequenceStep(ctx, id)
	if err != nil {
		return ConfirmRequest{}, err
	}
	if next == nil {
		return ConfirmRequest{}, execution.ErrSequenceNotReady
	}
	detail := fmt.Sprintf("No call is on chain yet. Call %d of %d opens your wallet.", next.Index+1, next.Count)
	if next.AfterOnChain {
		detail = fmt.Sprintf("The call before it is on chain. Call %d of %d opens your wallet.", next.Index+1, next.Count)
	}
	return ConfirmRequest{
		Title:        "Continue sending these calls one at a time?",
		Message:      sequenceFallbackText,
		Detail:       detail,
		ConfirmLabel: "Continue", CancelLabel: cancelLabel,
	}, nil
}

const (
	consentAgreed = "agreed"
	consentPaused = "paused"
)

// setConsent records what the user said, in this app process, about sending the calls of
// a sequence one at a time: agreed, paused until the user looks again, or nothing.
// Only an agreed sequence opens its next step when a step lands.
func (a *API) setConsent(id, consent string) {
	p := a.paymentWork
	p.mu.Lock()
	defer p.mu.Unlock()
	if consent == "" {
		delete(p.consent, id)
	} else {
		p.consent[id] = consent
	}
}

func (a *API) consentOf(id string) string {
	p := a.paymentWork
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.consent[id]
}

func (a *API) agreeSequence(id string, yes bool) {
	if yes {
		a.setConsent(id, consentAgreed)
	} else {
		a.setConsent(id, "")
	}
}

func (a *API) sequenceAgreed(id string) bool { return a.consentOf(id) == consentAgreed }

// runSequenceWorker runs work once per key in the payment worker group, which
// ShutdownAPI joins before SQLite closes. A call while the work runs makes it run once
// more after it ends, so a step that lands during a try is never missed.
func (a *API) runSequenceWorker(key string, work func(context.Context)) {
	p := a.paymentWork
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() != nil {
		return
	}
	if p.track[key] {
		p.again[key] = true
		return
	}
	p.track[key] = true
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			work(p.ctx)
			p.mu.Lock()
			if !p.again[key] || p.ctx.Err() != nil {
				delete(p.track, key)
				delete(p.again, key)
				p.mu.Unlock()
				return
			}
			delete(p.again, key)
			p.mu.Unlock()
		}
	}()
}

// continueCallSequence opens the next step of an agreed sequence in its own worker.
func (a *API) continueCallSequence(id string) {
	a.runSequenceWorker("sequence:"+id, func(ctx context.Context) { a.continueSequence(ctx, id) })
}

// continueSequence tries to open the next step, and tries again with backoff after a
// failure that can pass. A failure that needs the user pauses the sequence with a notice.
// Every request of the sequence, its fresh reviews and its steps, is filed under it.
func (a *API) continueSequence(ctx context.Context, id string) {
	ctx = workerContext(ctx, id)
	delay := a.paymentWork.sequenceDelay
	for try := 1; a.sequenceAgreed(id); try++ {
		outcome, reason := a.openNextStep(ctx, id)
		switch {
		case outcome == stepPaused, outcome == stepRetry && try >= sequenceTries:
			a.notifySequencePaused(ctx, id, reason)
			return
		case outcome != stepRetry:
			return
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			delay = min(2*delay, sequenceDelayCeiling)
		}
	}
}

const (
	sequenceTries        = 8
	sequenceDelayCeiling = 30 * time.Second
)

// openNextStep makes one try to open the next step of a sequence through sign_call, and
// starts its tracker.
func (a *API) openNextStep(ctx context.Context, id string) (stepOutcome, string) {
	batch, err := a.executionStore.GetCallAction(ctx, id)
	if err != nil {
		return stepRetry, "chain_unavailable"
	}
	if a.actionBridge == nil {
		return stepPaused, "bridge_unavailable"
	}
	browser, err := a.resolveWalletBrowser(ctx)
	if err != nil {
		return stepPaused, "bridge_unavailable"
	}
	coord, done, err := a.callChain(ctx, batch.ChainID, batch.Sender)
	if err != nil {
		return stepRetry, "chain_unavailable"
	}
	defer done()
	review, err := coord.AdvanceSequence(ctx, id, a.clock())
	switch {
	case errors.Is(err, execution.ErrSequenceStopped):
		a.notifySequenceStopped(ctx, id)
		return stepStopped, ""
	case err != nil:
		return stepRetry, "chain_unavailable"
	case review == nil:
		return stepDone, ""
	}
	_, err = coord.DispatchCall(ctx, *review, a.actionBridge, browser, a.clock)
	switch {
	case err == nil:
		a.notifyCall(ctx, review.ID)
		a.startCallTracker(review.ID)
		return stepDone, ""
	case errors.Is(err, execution.ErrFeesRose):
		return stepPaused, "fees_rose"
	case errors.Is(err, execution.ErrReviewChanged):
		return stepPaused, "review_changed"
	case errors.Is(err, execution.ErrDispatchBusy):
		return stepRetry, "nonce_busy"
	case errors.Is(err, execution.ErrSequenceNotReady):
		return stepDone, ""
	}
	if _, getErr := a.executionStore.GetCallAction(ctx, review.ID); getErr == nil {
		// The bridge failed after the step's claim, so the step closed as not sent and its
		// nonce stays watched. The sequence stops on it.
		if _, err := coord.AdvanceSequence(ctx, id, a.clock()); errors.Is(err, execution.ErrSequenceStopped) {
			a.notifySequenceStopped(ctx, id)
		}
		return stepStopped, ""
	}
	if errors.Is(err, walletbridge.ErrBridgeUnavailable) || errors.Is(err, walletbridge.ErrInvalidBrowser) {
		return stepPaused, "bridge_unavailable"
	}
	return stepRetry, "chain_unavailable"
}

// afterStep moves a sequence on after a tracking pass of one of its steps: a step that
// failed stops the sequence and tells the chat once which allowance is left, and a step
// on chain opens the next one in the sequence's worker. A sequence that the user has not
// agreed to in this app process, as after a restart, asks first, and a paused one waits
// for the user.
func (a *API) afterStep(ctx context.Context, step execution.CallAction) {
	if step.Kind != execution.CallSequenceStep || step.SequenceID == "" {
		return
	}
	calls := &execution.Coordinator{Calls: a.executionStore}
	st, err := calls.SequenceStatus(ctx, step.SequenceID)
	if err != nil || st == nil || !st.Started || st.Stopped {
		return
	}
	switch attempt.State(step.State) {
	case attempt.NotSent, attempt.Reverted, attempt.Replaced, attempt.Dropped, attempt.Cancelled:
		// The stop needs no chain: the step before decides it.
		if _, err := calls.AdvanceSequence(ctx, step.SequenceID, a.clock()); errors.Is(err, execution.ErrSequenceStopped) {
			a.notifySequenceStopped(ctx, step.SequenceID)
		}
		return
	}
	if due, err := calls.SequenceDue(ctx, step.SequenceID); err != nil || !due {
		return
	}
	switch a.consentOf(step.SequenceID) {
	case consentAgreed:
		a.continueCallSequence(step.SequenceID)
	case "":
		a.askCallSequence(step.SequenceID)
	}
}

// resumeCallSequences asks again, at start-up, about each offer that got no answer and
// each started sequence whose next step is due. The user agreed in an earlier session,
// if at all, so nothing opens before the question.
func (a *API) resumeCallSequences(ctx context.Context) {
	actions, err := a.executionStore.ListCallActions(ctx)
	if err != nil {
		return
	}
	for _, action := range actions {
		if action.Kind == execution.CallDefi {
			a.askCallSequence(action.ID)
		}
	}
}

type CallSequenceRequest struct {
	ID string `json:"id"`
}

type CallSequenceResponse struct{}

// ContinueCallSequence asks once more about a paused sequence whose next step is due, and
// on yes opens that step after a fresh review at a new head.
func (a *API) ContinueCallSequence(ctx context.Context, req CallSequenceRequest) (CallSequenceResponse, error) {
	if err := a.requireStore(); err != nil {
		return CallSequenceResponse{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return CallSequenceResponse{}, err
	}
	due, err := (&execution.Coordinator{Calls: a.executionStore}).SequenceDue(ctx, req.ID)
	if err != nil {
		return CallSequenceResponse{}, sequenceError(err)
	}
	if !due {
		return CallSequenceResponse{}, NewError("sequence_not_due", "No call of these is waiting for you now.")
	}
	ask, err := a.continueRequest(ctx, req.ID, "Cancel")
	if err != nil {
		return CallSequenceResponse{}, sequenceError(err)
	}
	mandate, risk, err := a.sequenceMandate(ctx, req.ID)
	if err != nil {
		return CallSequenceResponse{}, sequenceError(err)
	}
	recorded, err := recordDialog(ask, fixedResolver(nil))
	if err != nil {
		return CallSequenceResponse{}, errMandateRecord()
	}
	yes, err := a.prompter.Confirm(ctx, ask)
	if err != nil {
		return CallSequenceResponse{}, NewError("approval_declined", "Wallet approval was not opened.")
	}
	if err := a.recordCallDecision(ctx, mandate, recorded, risk, yes); err != nil && yes {
		return CallSequenceResponse{}, errMandateRecord()
	}
	if !yes {
		return CallSequenceResponse{}, NewError("approval_declined", "Wallet approval was not opened.")
	}
	a.agreeSequence(req.ID, true)
	a.continueCallSequence(req.ID)
	return CallSequenceResponse{}, nil
}

// CancelCallSequence stops a paused sequence, or an offer, so no later call opens. The
// stop notice names the allowance it left open.
func (a *API) CancelCallSequence(ctx context.Context, req CallSequenceRequest) (CallSequenceResponse, error) {
	if err := a.requireStore(); err != nil {
		return CallSequenceResponse{}, err
	}
	if err := (&execution.Coordinator{Calls: a.executionStore}).CancelSequence(ctx, req.ID, "cancelled", a.clock()); err != nil {
		return CallSequenceResponse{}, sequenceError(err)
	}
	a.agreeSequence(req.ID, false)
	a.notifySequenceStopped(ctx, req.ID)
	return CallSequenceResponse{}, nil
}

func sequenceError(err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, execution.ErrInvalidCall):
		return NewError("sequence_not_found", "These calls are not known to the app.")
	case errors.Is(err, execution.ErrSequenceNotReady):
		return NewError("sequence_busy", "A call of these is in your wallet or on its way. Wait until it is done.")
	}
	return err
}

// notifySequencePaused tells the chat that the next step of a sequence waits for the user.
// It names the step and the allowance the sequence holds open, which joins the
// allowances that RevokeAllowance may set to zero.
func (a *API) notifySequencePaused(ctx context.Context, id, reason string) {
	a.setConsent(id, consentPaused)
	if a.notifier == nil {
		return
	}
	calls := &execution.Coordinator{Calls: a.executionStore}
	view := sequencePausedView{SequenceID: id, Reason: reason}
	if next, err := calls.NextSequenceStep(ctx, id); err == nil && next != nil {
		view.Step, view.Steps, view.StepKind = next.Index+1, next.Count, string(next.Call.Kind)
	}
	if open, err := calls.OpenAllowance(ctx, id); err == nil && open != nil {
		view.Leftover = a.showLeftover(ctx, id, open.Token, open.Spender)
	}
	a.notifier.Notify(Notice{Kind: "call.sequence_paused", Payload: view})
}

// notifySequenceStopped tells the chat that a sequence stopped, with the allowance it
// left open. The app shows that allowance to the user, so it joins the allowances that
// RevokeAllowance may set to zero, for the chain and account of the sequence only.
func (a *API) notifySequenceStopped(ctx context.Context, id string) {
	if a.notifier == nil {
		return
	}
	calls := &execution.Coordinator{Calls: a.executionStore}
	view := sequenceStoppedView{SequenceID: id}
	if st, err := calls.SequenceStatus(ctx, id); err == nil && st != nil {
		view.Reason = st.StopReason
	}
	if leftover, err := calls.LeftoverAllowance(ctx, id); err == nil && leftover != nil {
		view.Leftover = a.showLeftover(ctx, id, leftover.Token, leftover.Spender)
	}
	if view.Reason == "" {
		view.Reason = fmt.Sprintf("sequence %s stopped", id)
	}
	a.notifier.Notify(Notice{Kind: "call.sequence_stopped", Payload: view})
}

// showLeftover names the allowance that sequence id left open and remembers it as shown,
// so the Revoke button of the notice can use RevokeAllowance. It returns nil when the
// sequence's chain has no token list entry for the token.
func (a *API) showLeftover(ctx context.Context, id string, token, spender core.Address) *leftoverView {
	batch, err := a.executionStore.GetCallAction(ctx, id)
	if err != nil {
		return nil
	}
	reg, err := registry.Load(batch.ChainID)
	if err != nil {
		return nil
	}
	tok, ok := reg.ByAddress(token)
	if !ok || tok.IsNative() {
		return nil
	}
	protocols, _ := registry.LoadProtocols(batch.ChainID)
	a.allowances.remember(allowanceKey{chain: batch.ChainID, owner: batch.Sender, token: token, spender: spender})
	return &leftoverView{
		ChainID: batch.ChainID, Token: token.Checksum(), TokenSymbol: tok.Symbol,
		Spender: spender.Checksum(), SpenderName: spenderName(protocols, reg, spender),
	}
}
