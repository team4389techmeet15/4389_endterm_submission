package app

import (
	"context"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/execution"
	"accesslayer/internal/walletbridge"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

// RecordWalletAction handles signing and grant results before they can reach the
// account observer. The callback only persists the wallet's claim.
func RecordWalletAction(ctx context.Context, a *API, result walletbridge.Result) (bool, error) {
	walletKind := result.Kind
	if a.isMorphoDraftWalletResult(ctx, result) {
		if _, err := recordMorphoWalletResult(ctx, a, result); err != nil {
			logCause("morpho history", err)
		}
		if result.Kind == walletbridge.KindSignTx {
			result.Kind, result.SignCall = walletbridge.KindSignCall, result.SignTx
		} else {
			result.Kind, result.SendCalls = walletbridge.KindSendCalls, result.SendBatch
		}
		if result.Status == walletbridge.StatusAtomicUnsupported {
			// The approval and action must remain atomic.
			result.Status = walletbridge.StatusError
		}
	}
	if handled, err := recordLPWalletResult(ctx, a, result); handled || err != nil {
		return handled, err
	}
	if handled, err := recordMorphoWalletResult(ctx, a, result); handled || err != nil {
		return handled, err
	}
	if a.store != nil && result.Kind == walletbridge.KindSignTx {
		status, hash := string(result.Status), ""
		if result.Status == walletbridge.StatusOK && result.SignTx != nil {
			status = "submitted"
			hash = hexutil.Encode(result.SignTx.TxHash[:])
		}
		if ok, err := a.store.UpdateGMX(ctx, result.OperationID, "awaiting_wallet", status, hash, ""); ok || err != nil {
			if ok && result.Status != walletbridge.StatusOK {
				_ = a.store.SetGMXError(ctx, result.OperationID, result.ErrorCode, result.ErrorMessage)
			}
			return ok, err
		}
	}
	if handled, err := recordBridgeResult(ctx, a, result); handled || err != nil {
		return handled, err
	}
	if handled, err := recordFlashResult(ctx, a, result); handled || err != nil {
		return handled, err
	}
	// A trade fill's operation belongs to an order, not to a payment dispatch.
	if handled, err := recordStakingResult(ctx, a, result); handled || err != nil {
		return handled, err
	}
	if handled, err := recordLendingResult(ctx, a, result); handled || err != nil {
		return handled, err
	}
	if handled, err := recordTradeWalletResult(ctx, a, result); handled {
		return true, err
	}
	// An order's budget approval (DA-104) is not a payment.
	if recordBudgetResult(a, result) {
		return true, nil
	}
	var err error
	// A signed entry that cannot be stored never changes the wallet's result: the record
	// shows the missing entry instead (mandate_record.go).
	switch result.Kind {
	case walletbridge.KindSignTx, walletbridge.KindSendBatch:
		err = (&execution.Coordinator{Store: a.executionStore}).RememberBridgeResult(ctx, result, a.clock())
		if err == nil {
			_ = a.recordPaymentSigned(ctx, result)
			if id, lookupErr := a.executionStore.ExecutionForOperation(ctx, result.OperationID); lookupErr == nil {
				if result.Status != walletbridge.StatusOK {
					a.notifyNotSent(ctx, id)
				}
				a.recordWalletEvent(ctx, id, result)
				a.startPaymentTracker(id)
			}
		}
	case walletbridge.KindSignCall, walletbridge.KindSendCalls, walletbridge.KindDisableGrant:
		// A bridge call draft's transfer row follows its wallet answer too (Proposal DA-109).
		recordBridgeCallResult(ctx, a, result)
		recordLPCallResult(ctx, a, result)
		err = (&execution.Coordinator{Calls: a.executionStore}).RememberCallResult(ctx, result, a.clock())
		if err == nil {
			_ = a.recordCallSigned(ctx, result)
			if id, lookupErr := a.executionStore.CallActionForOperation(ctx, result.OperationID); lookupErr == nil {
				a.notifyCall(ctx, id)
				a.startCallTracker(id)
				if result.Status == walletbridge.StatusAtomicUnsupported {
					a.askCallSequence(id)
				}
			}
		}
	case walletbridge.KindRequestGrant:
		err = a.rememberGrantResult(ctx, result)
		if err == nil {
			_ = a.recordGrantSigned(ctx, result)
		}
	case walletbridge.KindRailgun:
		err = a.rememberRailgunResult(ctx, result)
		// Follows a tracked shield or transfer until mined and checked.
		a.railgunWalletResult(result)
	default:
		return false, nil
	}
	view := WalletResultNotice{OperationID: result.OperationID, Kind: string(walletKind), Status: string(result.Status), TargetChainID: uint64(result.TargetChainID), ProviderName: result.ProviderName, ErrorCode: result.ErrorCode}
	if err != nil {
		view.Status, view.ErrorCode = "error", "wallet_save_failed"
	}
	if a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "wallet.result", Payload: view})
	}
	return true, err
}

// StartExecutionTracking resumes a tracker for each persisted dispatch and call
// action that still needs observation when the desktop shell starts, and starts
// the background loop that pays due periodic grants (autopay) and keeps the
// Railgun engine running. ShutdownAPI joins them before SQLite closes.
func StartExecutionTracking(a *API) {
	if a == nil || a.executionStore == nil {
		return
	}
	p := a.paymentWork
	p.mu.Lock()
	if p.ctx.Err() != nil {
		p.mu.Unlock()
		return
	}
	p.wg.Add(1)
	p.mu.Unlock()
	go func() {
		defer p.wg.Done()
		active, err := a.executionStore.ActiveExecutionIDs(p.ctx)
		if err != nil {
			return
		}
		watched, err := a.executionStore.WatchedExecutionIDs(p.ctx, a.clock().UnixMilli())
		if err != nil {
			return
		}
		calls, err := a.executionStore.ActiveCallActionIDs(p.ctx, a.clock().UnixMilli())
		if err != nil {
			return
		}
		for _, id := range append(active, watched...) {
			a.resumePaymentTracker(id)
		}
		for _, id := range calls {
			a.resumeCallTracker(id)
		}
		a.resumeGrantPaymentTrackers(p.ctx)
		a.resumeCallSequences(p.ctx)
		a.resumeRailgunOperations(p.ctx)
	}()
	p.mu.Lock()
	if p.ctx.Err() != nil {
		p.mu.Unlock()
		return
	}
	p.wg.Add(1)
	p.mu.Unlock()
	go func() {
		defer p.wg.Done()
		a.runBackgroundTicks(p.ctx)
	}()
}

// backgroundTickEvery is how often the background loop checks autopay and the Railgun
// engine. Each has its own interval inside its tick.
const backgroundTickEvery = 8 * time.Second

// runBackgroundTicks pays due periodic grants (autopay), keeps the background Railgun
// engine running, and extends the allowance scans (DA-147) until ctx ends.
func (a *API) runBackgroundTicks(ctx context.Context) {
	ticker := time.NewTicker(backgroundTickEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() == nil {
				a.autopayTick(ctx)
			}
			if ctx.Err() == nil {
				a.railgunEngineTick(ctx)
			}
			if ctx.Err() == nil {
				a.allowanceTick(ctx)
			}
			if ctx.Err() == nil {
				a.reconcileX402Payments(ctx)
			}
		}
	}
}

// notifyNotSent tells the chat at once that the wallet sent nothing, before
// the tracker's next pass.
func (a *API) notifyNotSent(ctx context.Context, id string) {
	d, err := a.executionStore.GetExecution(ctx, id)
	if err != nil || d.Attempts[0].State != attempt.NotSent || a.notifier == nil {
		return
	}
	pending := toPendingView(d)
	a.notifier.Notify(Notice{Kind: "payment.status_updated", Payload: paymentTrackingNotice{
		ReviewID: id, ConversationIDs: reviewConversations(d.Review), State: attempt.NotSent, Pending: &pending,
	}})
}
