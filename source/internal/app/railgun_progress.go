package app

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// Private operation progress (DA-81): a shield or private transfer runs for minutes in the
// background engine (the transfer's proof most of all), and outlives the page that
// started it. Go keeps every operation in railgun_operations from the first click until
// its transaction is mined and Railgun's Proof of Innocence check has passed, so the
// Private wallet panel shows where each one is after the user leaves and comes back, and
// after the app restarts.
//
// States, in order: running (building the proof), waiting_wallet (the wallet asks the
// user to sign), sent (the wallet sent it; not mined yet), mined (included; Railgun
// still checks it before the private balance can spend it), done. Terminal failures:
// failed (not built, the wallet did not send it, or the app closed first), reverted,
// unknown (never mined).

// RailgunOperationView is one tracked private operation, or a recent outcome.
type RailgunOperationView struct {
	Kind        string `json:"kind"`  // shield or transfer
	State       string `json:"state"` // see the state list above
	Asset       string `json:"asset,omitempty"`
	Amount      string `json:"amount,omitempty"`
	StartedAtMs int64  `json:"startedAtMs"`
	// UpdatedAtMs is when the state last changed.
	UpdatedAtMs int64 `json:"updatedAtMs,omitempty"`
	// EndedAtMs is set once Go stops following the operation.
	EndedAtMs int64 `json:"endedAtMs,omitempty"`
	// TxHash is the Sepolia transaction, once the wallet reports it.
	TxHash      string `json:"txHash,omitempty"`
	BlockNumber uint64 `json:"blockNumber,omitempty"`
	// Message is the current state in plain words.
	Message string `json:"message,omitempty"`
	Code    string `json:"code,omitempty"`
}

const (
	railgunStateRunning       = "running"
	railgunStateWaitingWallet = "waiting_wallet"
	railgunStateSent          = "sent"
	railgunStateMined         = "mined"
	railgunStateDone          = "done"
	railgunStateFailed        = "failed"
	railgunStateReverted      = "reverted"
	railgunStateUnknown       = "unknown"
)

// railgunOutcomeKeep is how long a finished operation's outcome stays on the panel. A
// shield waits about an hour for its Proof of Innocence check, so the outcome stays long
// enough to be seen the next time the user looks.
const railgunOutcomeKeep = 12 * time.Hour

// railgunPanelOperations bounds the operations the panel lists.
const railgunPanelOperations = 5

// Watch limits. A transaction not mined after railgunMineLimit is reported as unknown
// (the wallet may have replaced or dropped it); a Proof of Innocence check not seen
// after railgunPOILimit stops and the panel says where to look.
const (
	railgunMineLimit = 3 * time.Hour
	railgunPOILimit  = 4 * time.Hour
)

// railgunProgress serializes the changes to railgun_operations, so the check that no
// proof is being built and the start of a new one cannot interleave, and wakes the Proof
// of Innocence checks after each finished engine sync.
type railgunProgress struct {
	mu     sync.Mutex
	syncMu sync.Mutex
	synced chan struct{}
}

// syncSignal returns a channel that closes when the next engine sync finishes.
func (p *railgunProgress) syncSignal() <-chan struct{} {
	p.syncMu.Lock()
	defer p.syncMu.Unlock()
	if p.synced == nil {
		p.synced = make(chan struct{})
	}
	return p.synced
}

// syncFinished wakes everything that waits for an engine sync.
func (p *railgunProgress) syncFinished() {
	p.syncMu.Lock()
	defer p.syncMu.Unlock()
	if p.synced != nil {
		close(p.synced)
	}
	p.synced = make(chan struct{})
}

func railgunView(op store.RailgunOperation) RailgunOperationView {
	return RailgunOperationView{Kind: op.Kind, State: op.State, Asset: op.Asset, Amount: op.Amount, StartedAtMs: op.StartedAtMs,
		UpdatedAtMs: op.UpdatedAtMs, EndedAtMs: op.EndedAtMs, TxHash: op.TxHash, BlockNumber: op.BlockNumber, Message: op.Message, Code: op.Code}
}

// expireRailgunLocked ends op when its wallet request closed without a result, and saves
// it. It reports whether op changed.
func (a *API) expireRailgunLocked(ctx context.Context, op *store.RailgunOperation, nowMs int64) bool {
	if op.State != railgunStateWaitingWallet || op.WalletExpiresAtMs == 0 || nowMs <= op.WalletExpiresAtMs {
		return false
	}
	op.State, op.UpdatedAtMs, op.EndedAtMs = railgunStateFailed, op.WalletExpiresAtMs, op.WalletExpiresAtMs
	op.Code = "operation_expired"
	op.Message = "The wallet request closed (it expired or was canceled) before the wallet sent anything. Nothing was sent; start it again."
	logf("railgun", "%s: wallet request closed without a result", op.Kind)
	if err := a.store.UpdateRailgunOperation(ctx, *op); err != nil {
		logCause("railgun progress", err)
	}
	return true
}

// railgunBusyLocked reports whether an operation is being built or waits for the wallet:
// only one proof and one wallet request run at a time. Sent and mined operations do not
// block a new one; each keeps its own watcher.
func (a *API) railgunBusyLocked(ctx context.Context, nowMs int64) (bool, error) {
	ops, err := a.store.ListUnfinishedRailgunOperations(ctx)
	if err != nil {
		return false, err
	}
	for i := range ops {
		a.expireRailgunLocked(ctx, &ops[i], nowMs)
		if ops[i].State == railgunStateRunning || ops[i].State == railgunStateWaitingWallet {
			return true, nil
		}
	}
	return false, nil
}

// startRailgunOperation saves a new running operation of owner and returns its id, or ""
// while another operation is being built or waits for the wallet.
func (a *API) startRailgunOperation(ctx context.Context, owner string, kind walletbridge.RailgunAction, asset, amount string, now time.Time) (string, error) {
	p := &a.rgProgress
	p.mu.Lock()
	defer p.mu.Unlock()
	if busy, err := a.railgunBusyLocked(ctx, now.UnixMilli()); err != nil || busy {
		return "", err
	}
	id, err := core.NewCorrelationID()
	if err != nil {
		return "", err
	}
	ms := now.UnixMilli()
	op := store.RailgunOperation{ID: string(id), Owner: owner, Kind: string(kind), State: railgunStateRunning, Asset: asset, Amount: amount,
		StartedAtMs: ms, UpdatedAtMs: ms}
	if err := a.store.InsertRailgunOperation(ctx, op); err != nil {
		return "", err
	}
	return op.ID, nil
}

// changeRailgun loads the operation that find returns, applies change under the lock and
// saves it when change reports a change.
func (a *API) changeRailgun(ctx context.Context, find func() (store.RailgunOperation, error), change func(*store.RailgunOperation) bool) (store.RailgunOperation, bool) {
	p := &a.rgProgress
	p.mu.Lock()
	defer p.mu.Unlock()
	op, err := find()
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			logCause("railgun progress", err)
		}
		return op, false
	}
	if !change(&op) {
		return op, false
	}
	if err := a.store.UpdateRailgunOperation(ctx, op); err != nil {
		logCause("railgun progress", err)
		return op, false
	}
	return op, true
}

func (a *API) railgunByID(ctx context.Context, id string) func() (store.RailgunOperation, error) {
	return func() (store.RailgunOperation, error) {
		ops, err := a.store.ListUnfinishedRailgunOperations(ctx)
		if err != nil {
			return store.RailgunOperation{}, err
		}
		for _, op := range ops {
			if op.ID == id {
				return op, nil
			}
		}
		return store.RailgunOperation{}, store.ErrNotFound
	}
}

// finishRailgunBuild records how building ended: handed to the wallet as operationID,
// whose request closes at expiresAtMs (0 when unknown), or failed with err.
func (a *API) finishRailgunBuild(ctx context.Context, id, operationID string, expiresAtMs int64, err error, now time.Time) {
	a.changeRailgun(ctx, a.railgunByID(ctx, id), func(op *store.RailgunOperation) bool {
		if op.State != railgunStateRunning {
			return false
		}
		op.UpdatedAtMs = now.UnixMilli()
		if err == nil {
			op.State, op.OperationID, op.WalletExpiresAtMs = railgunStateWaitingWallet, operationID, expiresAtMs
			op.Message = "Built and checked. Your wallet asks you to sign it."
			return true
		}
		op.State, op.EndedAtMs = railgunStateFailed, now.UnixMilli()
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			op.Code, op.Message = apiErr.Code, apiErr.Message
		} else {
			op.Code, op.Message = "railgun_failed", "The private operation did not finish."
		}
		return true
	})
}

// railgunWalletResult records what the wallet did with a tracked operation and starts
// following its transaction.
func (a *API) railgunWalletResult(res walletbridge.Result) {
	ctx := a.lifetime
	if ctx == nil {
		ctx = context.Background()
	}
	now := a.clock()
	var hash string
	a.changeRailgun(ctx, func() (store.RailgunOperation, error) {
		return a.store.RailgunOperationByWalletRequest(ctx, res.OperationID)
	}, func(op *store.RailgunOperation) bool {
		if a.expireRailgunLocked(ctx, op, now.UnixMilli()) || op.State != railgunStateWaitingWallet {
			return false
		}
		ms := now.UnixMilli()
		op.UpdatedAtMs = ms
		if res.Status != walletbridge.StatusOK {
			logf("railgun", "%s: wallet answered %s %s", op.Kind, res.Status, res.ErrorCode)
			op.State, op.EndedAtMs, op.Code = railgunStateFailed, ms, res.ErrorCode
			if res.Status == walletbridge.StatusRejected {
				op.Code, op.Message = "approval_declined", "You declined it in the wallet. Nothing was sent."
			} else {
				if op.Code == "" {
					op.Code = string(res.Status)
				}
				op.Message = railgunFailureMessage(op.Code)
			}
			return true
		}
		op.State, op.SentAtMs = railgunStateSent, ms
		if res.Railgun == nil || res.Railgun.TxHash == "" {
			// A batch the wallet accepted but did not report a transaction for in time.
			op.EndedAtMs = ms
			op.Message = "Your wallet accepted the batch but has not reported its transaction yet. The private balance updates after it is mined and the next sync runs."
			return true
		}
		op.TxHash = res.Railgun.TxHash
		op.Message = "Sent. Waiting for it to be mined on Sepolia."
		logf("railgun", "%s %s: sent", op.Kind, op.ID)
		hash = op.TxHash
		return true
	})
	if hash != "" {
		a.followRailgunInBackground(hash)
	}
}

// followRailgunInBackground starts the watcher of hash on the payment worker group.
func (a *API) followRailgunInBackground(hash string) {
	p := a.paymentWork
	if p == nil {
		return
	}
	key := "railgun:" + hash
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
		a.followRailgun(p.ctx, hash, a.railgunWatch())
	}()
}

func (a *API) railgunByTx(ctx context.Context, hash string) func() (store.RailgunOperation, error) {
	return func() (store.RailgunOperation, error) { return a.store.RailgunOperationByTx(ctx, hash) }
}

// railgunFollowing reports whether the app still follows hash, and its sent and mined
// times.
func (a *API) railgunFollowing(ctx context.Context, hash string) (store.RailgunOperation, bool) {
	op, err := a.store.RailgunOperationByTx(ctx, hash)
	return op, err == nil && op.EndedAtMs == 0
}

// railgunMined records the receipt of hash.
func (a *API) railgunMined(ctx context.Context, hash string, success bool, block uint64, now time.Time) {
	op, changed := a.changeRailgun(ctx, a.railgunByTx(ctx, hash), func(op *store.RailgunOperation) bool {
		if op.State != railgunStateSent || op.EndedAtMs != 0 {
			return false
		}
		ms := now.UnixMilli()
		op.UpdatedAtMs, op.BlockNumber = ms, block
		logf("railgun", "%s %s: mined in block %d, success=%t", op.Kind, op.ID, block, success)
		if !success {
			op.State, op.EndedAtMs = railgunStateReverted, ms
			op.Code, op.Message = "railgun_reverted", "Mined but reverted, so nothing moved. Only the network fee was spent."
			return true
		}
		op.State, op.MinedAtMs = railgunStateMined, ms
		if op.Kind == string(walletbridge.RailgunShield) {
			op.Message = "Mined. Railgun checks every new shield (Proof of Innocence) before it can be spent."
		} else {
			op.Message = "Mined. Waiting for the private wallet to sync it and for Railgun's Proof of Innocence check."
		}
		return true
	})
	if changed && op.State == railgunStateReverted {
		a.railgunOutcome(ctx, op)
	}
}

// railgunChecked records that the private history shows hash with a passed Proof of
// Innocence check.
func (a *API) railgunChecked(ctx context.Context, hash string, now time.Time) {
	op, changed := a.changeRailgun(ctx, a.railgunByTx(ctx, hash), func(op *store.RailgunOperation) bool {
		if op.State != railgunStateMined || op.EndedAtMs != 0 {
			return false
		}
		ms := now.UnixMilli()
		op.State, op.UpdatedAtMs, op.EndedAtMs = railgunStateDone, ms, ms
		if op.Kind == string(walletbridge.RailgunShield) {
			op.Message = "Shielded. The amount is in your private balance and can be spent."
		} else {
			op.Message = "Private transfer complete and checked."
		}
		return true
	})
	if changed {
		a.railgunOutcome(ctx, op)
	}
}

// railgunGiveUp stops following hash in its current state and says why.
func (a *API) railgunGiveUp(ctx context.Context, hash string, now time.Time) {
	op, changed := a.changeRailgun(ctx, a.railgunByTx(ctx, hash), func(op *store.RailgunOperation) bool {
		if op.EndedAtMs != 0 {
			return false
		}
		ms := now.UnixMilli()
		op.UpdatedAtMs, op.EndedAtMs = ms, ms
		switch op.State {
		case railgunStateSent:
			op.State, op.Code = railgunStateUnknown, "railgun_not_mined"
			op.Message = "Not mined after 3 hours. Open it on Etherscan: the wallet may have replaced it with a faster copy or dropped it."
		case railgunStateMined:
			op.Message = "Mined, but the Proof of Innocence check has not shown as passed yet. Check the private history later."
		}
		return true
	})
	if changed {
		a.railgunOutcome(ctx, op)
	}
}

// railgunOutcome tells the user that a sent shield or private transfer finished: a popup in
// the app and, for one started in chat, an event in that chat, which the model follows up.
func (a *API) railgunOutcome(ctx context.Context, op store.RailgunOperation) {
	kind := store.EventPrivateDone
	if op.State != railgunStateDone {
		kind = store.EventPrivateFailed
	}
	what := "Private transfer"
	if op.Kind == string(walletbridge.RailgunShield) {
		what = "Shield"
	}
	if a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "railgun.finished", Payload: map[string]any{
			"ok": kind == store.EventPrivateDone, "text": what + " of " + op.Amount + " " + op.Asset + ": " + op.Message,
		}})
	}
	// The event names no amount: its text can reach a hosted model.
	a.recordEvent(ctx, appEvent{conversationID: op.ConversationID, subject: op.ID, live: true,
		facts: eventFacts{kind: kind, detail: what, outcome: op.Message}})
}

// railgunOperations returns owner's operations for the panel, newest first: those the app
// still follows and the recent outcomes.
func (a *API) railgunOperations(ctx context.Context, owner string, now time.Time) []RailgunOperationView {
	p := &a.rgProgress
	p.mu.Lock()
	defer p.mu.Unlock()
	ops, err := a.store.ListRailgunOperations(ctx, owner, now.Add(-railgunOutcomeKeep).UnixMilli(), railgunPanelOperations)
	if err != nil {
		logCause("railgun progress", err)
		return nil
	}
	// Without an aggregator the proxy refuses every POI request, so the check never passes.
	noPOI := false
	if s, err := a.store.GetRailgunSettings(ctx); err == nil && s.POIURL == "" {
		noPOI = true
	}
	out := make([]RailgunOperationView, 0, len(ops))
	for i := range ops {
		a.expireRailgunLocked(ctx, &ops[i], now.UnixMilli())
		v := railgunView(ops[i])
		if noPOI && ops[i].State == railgunStateMined && ops[i].EndedAtMs == 0 {
			v.Message = railgunNoPOIMessage
		}
		out = append(out, v)
	}
	return out
}

const railgunNoPOIMessage = "Mined, but Railgun's Proof of Innocence check cannot finish: no aggregator is set. " +
	"Add a Proof of Innocence aggregator URL in Settings, under Private wallet; the check then runs on the next sync."

// resumeRailgunOperations runs at start-up. The watchers of sent and mined operations
// start again. An operation that was being built, or that waited for the wallet, cannot
// go on: the proof and the wallet request ended with the last run.
func (a *API) resumeRailgunOperations(ctx context.Context) {
	p := &a.rgProgress
	p.mu.Lock()
	ops, err := a.store.ListUnfinishedRailgunOperations(ctx)
	var follow []string
	now := a.clock().UnixMilli()
	for i := range ops {
		op := &ops[i]
		switch op.State {
		case railgunStateSent, railgunStateMined:
			follow = append(follow, op.TxHash)
			continue
		case railgunStateRunning:
			op.Message = "Access Layer closed while the private transaction was being built. Nothing was sent; start it again."
		case railgunStateWaitingWallet:
			op.Message = "Access Layer closed before your wallet answered. If you signed it anyway, the private balance shows it after the next sync."
		default:
			continue
		}
		op.State, op.Code, op.UpdatedAtMs, op.EndedAtMs = railgunStateFailed, "app_restarted", now, now
		if err := a.store.UpdateRailgunOperation(ctx, *op); err != nil {
			logCause("railgun progress", err)
		}
	}
	p.mu.Unlock()
	if err != nil {
		logCause("railgun progress", err)
		return
	}
	for _, hash := range follow {
		a.followRailgunInBackground(hash)
	}
}

// railgunWatch reads what the watcher needs. receipt reports whether hash is mined and
// whether it succeeded. checked reports whether the private history lists hash with a
// passed Proof of Innocence check; an error means "try again later".
type railgunWatch struct {
	receipt func(ctx context.Context, hash string) (mined, success bool, block uint64, err error)
	checked func(ctx context.Context, hash string) (bool, error)
	now     func() time.Time
	// wait sleeps for d, or returns false when ctx ends.
	wait func(ctx context.Context, d time.Duration) bool
	// waitSync waits until the next engine sync finishes or until, and returns false
	// when ctx ends.
	waitSync func(ctx context.Context, until time.Time) bool
	// busy reports whether a user's operation is being built or waits for the wallet:
	// the history read then waits, so it never takes the engine from the user.
	busy func(ctx context.Context) bool
}

// followRailgun polls hash until it is mined, then checks the private history after each
// engine sync until its Proof of Innocence check passes, within the watch limits.
func (a *API) followRailgun(ctx context.Context, hash string, w railgunWatch) {
	op, ok := a.railgunFollowing(ctx, hash)
	if !ok {
		return
	}
	if op.State == railgunStateSent {
		sentAt := time.UnixMilli(op.SentAtMs)
		delay, ceiling := 4*time.Second, 30*time.Second
		for {
			if _, ok := a.railgunFollowing(ctx, hash); !ok {
				return
			}
			mined, success, block, err := w.receipt(ctx, hash)
			if err == nil && mined {
				a.railgunMined(ctx, hash, success, block, w.now())
				if !success {
					return
				}
				// The background engine picks the new commitment up on its next sync.
				a.syncRailgunEngineSoon()
				break
			}
			if err != nil && ctx.Err() == nil {
				logCause("railgun receipt", err)
			}
			if w.now().Sub(sentAt) > railgunMineLimit {
				a.railgunGiveUp(ctx, hash, w.now())
				return
			}
			if !w.wait(ctx, delay) {
				return
			}
			delay = min(delay*2, ceiling)
		}
		if op, ok = a.railgunFollowing(ctx, hash); !ok {
			return
		}
	}
	deadline := time.UnixMilli(op.MinedAtMs).Add(railgunPOILimit)
	for {
		if !w.waitSync(ctx, deadline) {
			return
		}
		if _, ok := a.railgunFollowing(ctx, hash); !ok {
			return
		}
		if w.now().After(deadline) {
			a.railgunGiveUp(ctx, hash, w.now())
			return
		}
		if w.busy(ctx) {
			continue
		}
		ok, err := w.checked(ctx, hash)
		logf("railgun check", "%s: listed=%v err=%v", op.ID, ok, err)
		if err == nil && ok {
			a.railgunChecked(ctx, hash, w.now())
			return
		}
	}
}

// railgunWatch is the production watcher: receipts through the active Sepolia RPC as
// passive chain work (autopay does not yield to it), and the Proof of Innocence state
// from the private history the background engine decrypts locally, read after each
// finished engine sync.
func (a *API) railgunWatch() railgunWatch {
	return railgunWatch{
		receipt: func(ctx context.Context, hash string) (bool, bool, uint64, error) {
			pass, cancel := context.WithTimeout(ctx, paymentPassTimeout)
			defer cancel()
			rt, err := a.openChain(context.WithValue(pass, passiveChainKey{}, true), core.Sepolia)
			if err != nil {
				return false, false, 0, err
			}
			defer rt.close()
			m, err := read.Mined(pass, rt.rpc, common.HexToHash(hash))
			if err != nil || m.Receipt == nil {
				return false, false, 0, err
			}
			return true, m.Receipt.Status == types.ReceiptStatusSuccessful, m.Receipt.BlockNumber.Uint64(), nil
		},
		checked: func(ctx context.Context, hash string) (bool, error) {
			h, err := a.RailgunHistory(ctx, RailgunWalletRequest{})
			if err != nil {
				return false, err
			}
			return railgunHistoryChecked(h, hash), nil
		},
		now: a.clock,
		wait: func(ctx context.Context, d time.Duration) bool {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return false
			case <-t.C:
				return true
			}
		},
		waitSync: func(ctx context.Context, until time.Time) bool {
			t := time.NewTimer(max(until.Sub(a.clock()), 0))
			defer t.Stop()
			select {
			case <-ctx.Done():
				return false
			case <-a.rgProgress.syncSignal():
				return true
			case <-t.C:
				return true
			}
		},
		busy: func(ctx context.Context) bool {
			p := &a.rgProgress
			p.mu.Lock()
			defer p.mu.Unlock()
			busy, err := a.railgunBusyLocked(ctx, a.clock().UnixMilli())
			return err != nil || busy
		},
	}
}

// railgunHistoryChecked reports whether the history lists hash and every amount that
// lands in this wallet (a receive or change) has a valid Proof of Innocence. A
// transaction with no such amount counts once it is listed.
func railgunHistoryChecked(h RailgunHistoryView, hash string) bool {
	for _, it := range h.Items {
		if !strings.EqualFold(it.TxID, hash) {
			continue
		}
		for _, am := range it.Amounts {
			if (am.Kind == "receive" || am.Kind == "change") && !am.POIValid {
				return false
			}
		}
		return true
	}
	return false
}

// railgunFailureMessage says in plain words what a wallet failure means for the funds. The
// page reports railgun_tx_reverted only when the transaction reached the chain and reverted
// (EIP-5792 status 500 or 600, or a receipt with status 0), and railgun_batch_not_sent when
// the wallet failed the batch before it reached the chain (status 400).
func railgunFailureMessage(code string) string {
	switch code {
	case "railgun_tx_reverted":
		return "The transaction reached the network and reverted: nothing moved into the private balance, and the network fee was spent. The wallet's activity shows the reason."
	case "railgun_batch_not_sent":
		return "The wallet failed the batch before it reached the network. Nothing was sent. The wallet's activity shows the reason; a common one is too little of the token or of ETH for the fee."
	case "railgun_failed", "railgun_load_failed":
		return "The Railgun engine could not build the transaction, so your wallet was never asked. Nothing was sent. Often the network (RPC) did not answer; try again in a minute."
	case "railgun_proof_failed":
		return "The private proof could not be generated, so your wallet was never asked. Nothing was sent. Try again."
	case "railgun_sync_incomplete":
		return "The private wallet has not finished syncing, so the transaction could not be built. Nothing was sent. Try again after the sync finishes."
	case "signer_mismatch":
		return "Your browser wallet has a different account selected than the one connected to the app. Nothing was sent. Switch the wallet to the connected account, then try again."
	case "no_accounts":
		return "Your browser wallet is locked or not connected. Nothing was sent. Unlock it, then try again."
	case "chain_mismatch":
		return "Your browser wallet did not switch to Sepolia. Nothing was sent. Switch it to Sepolia, then try again."
	case "no_provider":
		return "No wallet extension was found in the browser. Nothing was sent. Open the browser that has your wallet, then try again."
	}
	return "The wallet did not send it. Nothing was sent."
}
