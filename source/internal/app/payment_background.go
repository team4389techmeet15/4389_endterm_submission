package app

import (
	"context"
	"slices"
	"sync"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/store"
)

const paymentPassTimeout = 12 * time.Second

// paymentTrackingNotice is the payload of payment.status_updated and payment.receipt.
type paymentTrackingNotice struct {
	ReviewID        string              `json:"reviewId"`
	ConversationIDs []string            `json:"conversationIds"`
	State           attempt.State       `json:"state"`
	Pending         *pendingPaymentView `json:"pending,omitempty"`
	Receipt         *receiptView        `json:"receipt,omitempty"`
	// RevivedAfterRejection marks the pass in which the reviewed payload of a
	// payment the wallet reported as not sent landed at its nonce.
	RevivedAfterRejection bool `json:"revivedAfterRejection,omitempty"`
}

// paymentBackground owns every goroutine that tracks a payment or a call action.
// close cancels them and waits, so none of them touches SQLite after
// ShutdownAPI returns.
type paymentBackground struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	wg     sync.WaitGroup
	track  map[string]bool
	// again marks a keyed worker to run once more after it ends. consent holds, for this
	// app process, the sequences the user agreed to send one at a time (consentAgreed)
	// and those that wait for the user after a pause (consentPaused).
	again   map[string]bool
	consent map[string]string
	// sequenceDelay is the first wait before a sequence step is tried again.
	sequenceDelay time.Duration

	// pass, callPass and grantPass do the chain work of one tracking pass of a payment, a
	// call action and a grant payment of a draft.
	pass      func(context.Context, string) (TrackPaymentResponse, error)
	callPass  func(context.Context, string) (callActionView, error)
	grantPass func(context.Context, grantPayment) (store.EventKind, error)
}

// workerContext files every request of a background worker under its scope: the turn
// that saved a payment's first draft (or the review ID without one), or a call action
// (callScope). The egress journal records
// the scope as the correlation ID and as the disclosure record's scope. An invalid scope
// changes nothing.
func workerContext(ctx context.Context, scope string) context.Context {
	if id := core.CorrelationID(scope); id.Validate() == nil {
		return core.WithScope(core.WithRef(ctx, id), scope)
	}
	return ctx
}

// callScope is the unit of work of a call action in the record. A step of a sequence
// belongs to the sequence, whose ID is the batch call action's; the step's own ID is not
// a scope ID.
func callScope(a execution.CallAction) string {
	if a.SequenceID != "" {
		return a.SequenceID
	}
	return a.ID
}

// panelScope files the requests of one panel read under a scope of its own, which the
// panel's Record button opens.
func panelScope(ctx context.Context) (context.Context, string, error) {
	id, err := core.NewCorrelationID()
	if err != nil {
		return ctx, "", err
	}
	return workerContext(ctx, string(id)), string(id), nil
}

func reviewScope(r execution.Review) string {
	if len(r.Members) > 0 && r.Members[0].Record.TurnID != "" {
		return r.Members[0].Record.TurnID
	}
	return r.ID
}

func newPaymentBackground(lifetime context.Context) *paymentBackground {
	ctx, cancel := context.WithCancel(lifetime)
	return &paymentBackground{ctx: ctx, cancel: cancel, track: make(map[string]bool),
		again: make(map[string]bool), consent: make(map[string]string), sequenceDelay: time.Second}
}

func (p *paymentBackground) close() {
	p.mu.Lock()
	p.cancel()
	p.mu.Unlock()
	p.wg.Wait()
}

// startPaymentTracker follows one dispatched payment until it settles, fails
// or leaves the active list, and posts a notice for each change. The approval and the
// wallet's answer start it, so it sees settlement live.
func (a *API) startPaymentTracker(id string) { a.trackInBackground(id, true) }

// resumePaymentTracker follows a payment found at startup. Its settlement was discovered
// after a restart, so it starts no follow-up turn (spec 11.5). A tracker already running for
// the payment keeps how it started.
func (a *API) resumePaymentTracker(id string) { a.trackInBackground(id, false) }

func (a *API) trackInBackground(id string, live bool) {
	p := a.paymentWork
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() != nil || p.track[id] {
		return
	}
	p.track[id] = true
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer func() {
			p.mu.Lock()
			delete(p.track, id)
			p.mu.Unlock()
		}()
		a.followPayment(p.ctx, id, live)
	}()
}

func (a *API) followPayment(ctx context.Context, id string, live bool) {
	d, err := a.executionStore.GetExecution(ctx, id)
	if err != nil || a.paymentSettled(ctx, id, d.Attempts[0].State) {
		return
	}
	ctx = workerContext(ctx, reviewScope(d.Review))
	conversations := reviewConversations(d.Review)
	delay, ceiling := 3*time.Second, 15*time.Second
	if d.Review.Payload.ChainID == core.Anvil {
		delay, ceiling = time.Second, 5*time.Second
	}
	var last paymentTrackingNotice
	lastErr := ""
	for {
		pass, stop := context.WithTimeout(ctx, paymentPassTimeout)
		out, err := a.paymentWork.pass(pass, id)
		stop()
		// A pass that keeps failing leaves the payment on its last step: log each new cause once.
		if err != nil && err.Error() != lastErr && ctx.Err() == nil {
			logCause("payment tracker", err)
		}
		if err != nil {
			lastErr = err.Error()
		} else {
			lastErr = ""
		}
		if err == nil {
			notice := paymentTrackingNotice{ReviewID: id, ConversationIDs: conversations, State: out.State, Pending: out.Pending,
				Receipt: out.Receipt, RevivedAfterRejection: out.RevivedAfterRejection}
			if changedTracking(last, notice) {
				kind := "payment.status_updated"
				if notice.Receipt != nil {
					kind = "payment.receipt"
				}
				if a.notifier != nil {
					a.notifier.Notify(Notice{Kind: kind, Payload: notice})
				}
				a.recordTrackedEvent(ctx, d.Review, out, live)
				last = notice
			}
			if a.paymentSettled(ctx, id, out.State) {
				return
			}
			// A rejected payment's nonce only needs a look now and then.
			if out.State == attempt.NotSent && d.Review.Payload.ChainID != core.Anvil {
				ceiling = time.Minute
			}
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

func (a *API) startCallTracker(id string) { a.trackCallInBackground(id, true) }

func (a *API) resumeCallTracker(id string) { a.trackCallInBackground(id, false) }

// trackCallInBackground follows a call action while it holds or watches its nonce.
func (a *API) trackCallInBackground(id string, live bool) {
	p := a.paymentWork
	key := "call:" + id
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
		a.followCall(p.ctx, id, live)
	}()
}

func (a *API) followCall(ctx context.Context, id string, live bool) {
	action, err := a.executionStore.GetCallAction(ctx, id)
	if err != nil {
		return
	}
	ctx = workerContext(ctx, callScope(action))
	delay, ceiling := 3*time.Second, 15*time.Second
	if action.ChainID == core.Anvil {
		delay, ceiling = time.Second, 5*time.Second
	}
	var last callActionView
	for {
		pass, stop := context.WithTimeout(ctx, paymentPassTimeout)
		view, err := a.paymentWork.callPass(pass, id)
		stop()
		if err == nil {
			if view.changedFrom(last) {
				a.recordCallEvent(ctx, id, view, live)
				if a.notifier != nil {
					a.notifier.Notify(Notice{Kind: "call.status_updated", Payload: view})
				}
			}
			last = view
			if !view.Active && !view.Watching {
				if view.State == string(attempt.Final) {
					a.recordOrderFilled(ctx, id)
				}
				if view.ChainID == core.Anvil && (view.State == string(attempt.Final) || view.State == string(attempt.Reverted)) {
					a.saveLocalnetCopy(ctx)
				}
				return
			}
			if view.Watching && action.ChainID != core.Anvil {
				ceiling = time.Minute
			}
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

func changedTracking(last, next paymentTrackingNotice) bool {
	hash := func(n paymentTrackingNotice) string {
		switch {
		case n.Receipt != nil:
			return n.Receipt.TxHash + n.Receipt.Status
		case n.Pending != nil:
			return n.Pending.TxHash
		}
		return ""
	}
	return last.State != next.State || hash(last) != hash(next)
}

// paymentSettled reports whether a payment needs no more tracking. A payment
// the wallet reported as not sent stays followed while its nonce is watched.
func (a *API) paymentSettled(ctx context.Context, id string, state attempt.State) bool {
	if state != attempt.NotSent {
		return terminalPaymentState(state)
	}
	watched, err := a.executionStore.WatchedExecutionIDs(ctx, a.clock().UnixMilli())
	return err == nil && !slices.Contains(watched, id)
}

func terminalPaymentState(state attempt.State) bool {
	switch state {
	case attempt.Final, attempt.Reverted, attempt.Replaced, attempt.Dropped, attempt.NotSent, attempt.Cancelled:
		return true
	default:
		return false
	}
}

func reviewConversations(review execution.Review) []string {
	seen := make(map[string]bool)
	out := []string{}
	for _, m := range review.Members {
		if id := m.Record.ThreadID; !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
