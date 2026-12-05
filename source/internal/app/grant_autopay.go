package app

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"accesslayer/internal/grants"
)

// Autopay sends grant payments without a per-payment confirmation.
// The user approves the limits once, when the wallet signs the grant.
// The executor still enforces the Exact intent tier for allowances, the
// per-payment and total caps, the grant window, the on-chain enforcer state,
// simulation, and the fee cap below.

// autopayFeeCapETH caps the network fee of one unattended grant transaction.
// The session delegate pays this fee, not the owner.
const autopayFeeCapETH = "0.005"

const (
	// autopayInterval is how often the tracker loop checks for due periods.
	autopayInterval = time.Minute
	// autopayRetry is how long a grant waits after a refused or skipped pass.
	autopayRetry = 5 * time.Minute
	// autopayPassTimeout bounds one unattended pass, chain reads and simulation included.
	autopayPassTimeout = 2 * time.Minute
)

// userChainActive reports a user action waiting for the chain, or a payment review
// that is still open (the user may click Open wallet any moment). Background reads, such
// as receipt tracking, do not count: they would hold autopay back forever.
func (a *API) userChainActive() bool {
	if a.chainWaiters.Load() > 0 {
		return true
	}
	return a.clock().UnixMilli() < a.reviewOpenUntilMs.Load()
}

// passiveChainKey marks read-only chain work (receipt tracking) that autopay does not
// yield to.
type passiveChainKey struct{}

func isPassiveChain(ctx context.Context) bool {
	v, _ := ctx.Value(passiveChainKey{}).(bool)
	return v
}

// noteReviewOpen records that a payment review is open until expiresAt; zero clears it.
func (a *API) noteReviewOpen(expiresAt time.Time) {
	if expiresAt.IsZero() {
		a.reviewOpenUntilMs.Store(0)
		return
	}
	a.reviewOpenUntilMs.Store(expiresAt.UnixMilli())
}

// GrantPaymentNotice tells the UI that a scheduled grant payment ran without a prompt.
type GrantPaymentNotice struct {
	Source  string `json:"source"` // "schedule"
	GrantID string `json:"grantId"`
	Status  string `json:"status"`
	TxHash  string `json:"txHash,omitempty"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// AutopayNotice tells the UI that an autopay pass started or finished
// paying due grant periods. Count is how many grants the pass checks.
type AutopayNotice struct {
	Running bool `json:"running"`
	Count   int  `json:"count,omitempty"`
}

func (a *API) notifyAutopay(n AutopayNotice) {
	if a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "grant.autopay", Payload: n})
	}
}

type autopayState struct {
	paid     map[string]uint64    // grant ID -> highest period submitted
	retryAt  map[string]time.Time // grant ID -> earliest next attempt
	lastCode map[string]string    // grant ID -> last refusal code notified
	nextPass time.Time
}

func (a *API) notifyGrantPayment(n GrantPaymentNotice) {
	if a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "grant.payment", Payload: n})
	}
}

// autopayTick runs one periodic-grant pass when autopayInterval has elapsed.
// StartExecutionTracking calls it from its loop, so passes never overlap.
func (a *API) autopayTick(ctx context.Context) {
	now := a.clock()
	a.autopayMu.Lock()
	if now.Before(a.autopay.nextPass) {
		a.autopayMu.Unlock()
		return
	}
	a.autopay.nextPass = now.Add(autopayInterval)
	a.autopayMu.Unlock()
	if a.userChainActive() {
		logf("autopay", "a user chain action is active; trying again next minute")
		return
	}

	pass, stop := context.WithTimeout(ctx, autopayPassTimeout)
	defer stop()
	a.autopaySchedules(context.WithValue(pass, backgroundChainKey{}, true))
}

// backgroundChainKey marks autopay's chain work. openChain never queues it
// behind a user action: it starts only when the chain gate is free. Once it
// holds the gate it runs to the end, and user actions wait for it.
type backgroundChainKey struct{}

func isBackgroundChain(ctx context.Context) bool {
	v, _ := ctx.Value(backgroundChainKey{}).(bool)
	return v
}

func errChainBusy() *APIError {
	return NewError("chain_busy", "another chain operation is running")
}

// autopaySchedules pays every periodic grant whose current period has not
// been submitted yet. Dispatch keys in the session store make a repeated
// pass for the same period a no-op, across restarts too.
func (a *API) autopaySchedules(ctx context.Context) {
	if a.executionStore == nil || a.store == nil {
		return
	}
	scope, err := a.grantScope(ctx)
	if err != nil {
		logCause("autopay: no grant scope (wallet or RPC)", err)
		return
	}
	schedules, approvals, _, err := a.dueSchedules(ctx, scope)
	if err != nil {
		logCause("autopay: list schedules", err)
		return
	}
	if len(schedules) == 0 {
		logf("autopay", "no periodic grant inside its start and expiry window for the active wallet")
		return
	}
	now := a.clock()
	nowUnix := uint64(now.Unix())

	a.autopayMu.Lock()
	a.ensureAutopayState()
	var due []grants.VerifiedGrant
	for _, g := range schedules {
		period := (nowUnix - g.Grant.Start) / g.Grant.PeriodSeconds
		if paid, ok := a.autopay.paid[g.ID]; ok && period <= paid {
			continue
		}
		if retry, ok := a.autopay.retryAt[g.ID]; ok && now.Before(retry) {
			continue
		}
		due = append(due, g)
	}
	a.autopayMu.Unlock()
	if len(due) == 0 {
		logf("autopay", "%d schedule(s), none due: period already paid here or waiting to retry", len(schedules))
		return
	}
	logf("autopay", "%d schedule(s) to check", len(due))

	feeCap, err := parseGrantAmount(autopayFeeCapETH, 18)
	if err != nil {
		return
	}
	cfg, err := a.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		return
	}
	// Tell the UI while the pass holds the simulator, so a review that waits
	// behind it can say why.
	running := false
	response, result, err := a.runPayDue(ctx, scope, cfg, feeCap, due, approvals, func() {
		running = true
		a.notifyAutopay(AutopayNotice{Running: true, Count: len(due)})
	})
	if running {
		a.notifyAutopay(AutopayNotice{Running: false})
	}
	var busy *APIError
	// The pass found the chain gate taken by a user action, or the app is
	// quitting. PayDue still returns one result per due grant, each failed
	// with the cancellation; those are not refusals.
	yielded := errors.Is(ctx.Err(), context.Canceled) || (errors.As(err, &busy) && busy.Code == "chain_busy") ||
		errors.Is(err, grants.ErrYielded)

	a.autopayMu.Lock()
	defer a.autopayMu.Unlock()
	a.ensureAutopayState()
	retry := a.clock().Add(autopayRetry)
	submitted := map[string]bool{}
	for _, paid := range result.Paid {
		if paid.TxHash != ([32]byte{}) {
			submitted[paid.GrantID] = true
			if prev, ok := a.autopay.paid[paid.GrantID]; !ok || paid.Period > prev {
				a.autopay.paid[paid.GrantID] = paid.Period
			}
			if yielded {
				// Sent before the app began quitting: report it like any payment.
				view := GrantPaymentNotice{Source: "schedule", GrantID: paid.GrantID, Status: "submitted",
					TxHash: "0x" + hex.EncodeToString(paid.TxHash[:])}
				if paid.Err != nil {
					view.Status = "pending"
				}
				a.notifyGrantPayment(view)
			}
		}
	}
	if yielded {
		logf("autopay", "simulator busy or app quitting; trying again next minute")
		return
	}
	logf("autopay", "pass done: %d result(s), %d skipped, err=%v", len(result.Paid), len(result.SkippedGrantIDs), err)
	for id, why := range result.SkipReasons {
		logf("autopay", "grant %s skipped: %s", id, why)
		if strings.HasPrefix(why, "period ") {
			continue // this period was already sent: nothing to report
		}
		a.notifyRefusalLocked(GrantPaymentNotice{Source: "schedule", GrantID: id, Status: "skipped",
			Code: "grant_skipped", Message: "Not paid: " + why + "."})
	}
	for _, paid := range result.Paid {
		if paid.Err != nil {
			logCause("autopay: grant "+paid.GrantID, paid.Err)
		}
	}
	for _, g := range due {
		if submitted[g.ID] {
			delete(a.autopay.retryAt, g.ID)
			delete(a.autopay.lastCode, g.ID)
		} else {
			// Skipped (not due on-chain, already dispatched, owner not
			// delegated) or refused: look again later, not every minute.
			a.autopay.retryAt[g.ID] = retry
		}
	}
	if err != nil {
		code, message := "autopay_failed", ""
		var api *APIError
		if errors.As(err, &api) {
			code, message = api.Code, api.Message
		}
		for _, g := range due {
			a.notifyRefusalLocked(GrantPaymentNotice{Source: "schedule", GrantID: g.ID, Status: "refused", Code: code, Message: message})
		}
		return
	}
	a.notifyAutopayPaymentsLocked(response.Payments)
}

func (a *API) notifyAutopayPaymentsLocked(payments []GrantPaymentView) {
	for _, view := range payments {
		n := GrantPaymentNotice{
			Source: "schedule", GrantID: view.GrantID, Status: view.Status,
			TxHash: view.TxHash, Code: view.Code, Message: view.message,
		}
		if view.TxHash != "" {
			a.notifyGrantPayment(n)
			continue
		}
		a.notifyRefusalLocked(n)
	}
}

// notifyRefusalLocked reports a refusal once per grant and code, so a
// retry every few minutes does not repeat the same message.
func (a *API) notifyRefusalLocked(n GrantPaymentNotice) {
	if a.autopay.lastCode[n.GrantID] == n.Code {
		return
	}
	a.autopay.lastCode[n.GrantID] = n.Code
	a.notifyGrantPayment(n)
}

func (a *API) ensureAutopayState() {
	if a.autopay.paid == nil {
		a.autopay.paid = map[string]uint64{}
		a.autopay.retryAt = map[string]time.Time{}
		a.autopay.lastCode = map[string]string{}
	}
}
