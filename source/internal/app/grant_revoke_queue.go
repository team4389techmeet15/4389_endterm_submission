package app

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

// Grant revokes one after another (Proposal DA-152). Each revoke is one wallet transaction
// at the wallet's next nonce, and the app refuses a second request at a nonce that a payment
// or call action still holds. A revoke asked for while the nonce is held waits in this queue.
// A worker opens it, with the usual dialog and wallet page, once that request is on chain or
// has ended. The queue lives in memory, so a restart forgets it.

// errRevokeWaits says the wallet's next nonce is held by a request that has not ended.
var errRevokeWaits = errors.New("app: the wallet's next nonce is held")

// revokeQueueTTL bounds how long a revoke waits. shortcut: a fixed bound, so a revoke asked
// for long ago never opens a dialog by surprise; tie it to the wallet operation's expiry
// if users wait longer.
const revokeQueueTTL = 30 * time.Minute

// revokeRetryCeiling bounds the wait between two tries while the nonce is held.
const revokeRetryCeiling = 15 * time.Second

type queuedRevoke struct {
	grantID  string
	fromChat bool
	at       time.Time
}

type revokeQueue struct {
	mu    sync.Mutex
	items []queuedRevoke
}

// revokeOrQueue revokes the grant now, or queues it while the wallet's next nonce is held.
// A queued revoke returns Queued and no operation.
func (a *API) revokeOrQueue(ctx context.Context, req RevokeGrantRequest, fromChat bool) (RevokeGrantResponse, error) {
	resp, err := a.revokeGrant(ctx, req, fromChat)
	if !errors.Is(err, errRevokeWaits) {
		return resp, err
	}
	a.revokes.mu.Lock()
	if !slices.ContainsFunc(a.revokes.items, func(q queuedRevoke) bool { return q.grantID == req.GrantID }) {
		a.revokes.items = append(a.revokes.items, queuedRevoke{grantID: req.GrantID, fromChat: fromChat, at: a.clock()})
	}
	a.revokes.mu.Unlock()
	a.runSequenceWorker("revokes", a.drainRevokes)
	return RevokeGrantResponse{Queued: true}, nil
}

// drainRevokes opens the queued revokes in order. A revoke that still waits for the nonce
// is tried again with backoff; any other outcome, opened or failed, takes it off the queue.
func (a *API) drainRevokes(ctx context.Context) {
	delay := a.paymentWork.sequenceDelay
	for {
		a.revokes.mu.Lock()
		now := a.clock()
		a.revokes.items = slices.DeleteFunc(a.revokes.items, func(q queuedRevoke) bool { return now.Sub(q.at) > revokeQueueTTL })
		if len(a.revokes.items) == 0 {
			a.revokes.mu.Unlock()
			return
		}
		next := a.revokes.items[0]
		a.revokes.mu.Unlock()

		resp, err := a.revokeGrant(ctx, RevokeGrantRequest{GrantID: next.grantID}, next.fromChat)
		if !errors.Is(err, errRevokeWaits) {
			a.revokes.mu.Lock()
			a.revokes.items = slices.DeleteFunc(a.revokes.items, func(q queuedRevoke) bool { return q.grantID == next.grantID })
			a.revokes.mu.Unlock()
			if err != nil {
				logCause("grant revoke queue", err)
			} else {
				a.notifyCall(ctx, resp.ActionID)
			}
			delay = a.paymentWork.sequenceDelay
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			delay = min(2*delay, revokeRetryCeiling)
		}
	}
}
