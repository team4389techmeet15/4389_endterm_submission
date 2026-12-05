package app

import (
	"context"
	"encoding/json"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/execution"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

func (a *API) dispatchMorphoDraft(ctx context.Context, d loadedDraft, profile store.RPCProfile, approved reviewedMorphoDraft, browser string) (walletbridge.Operation, error) {
	var empty walletbridge.Operation
	cd := d.CallDraft
	if err := a.checkVenueHold(ctx, venueMorpho); err != nil {
		return empty, err
	}
	coord, release, err := a.callChain(ctx, cd.ChainID, cd.Owner)
	if err != nil {
		return empty, err
	}
	defer release()
	fresh, err := a.prepareMorphoDraft(ctx, coord, d.ID, cd.Owner, *cd.Morpho, cd.Health)
	if err != nil {
		return empty, err
	}
	if !sameMorphoCalls(approved.Calls, fresh.Calls) || approved.Review.result().Mode != fresh.Review.result().Mode {
		return empty, execution.ErrReviewChanged
	}
	before, after := morphoCallSnapshot(approved.Review), morphoCallSnapshot(fresh.Review)
	if before.Review.Nonce != after.Review.Nonce {
		return empty, execution.ErrReviewChanged
	}
	oldFee, newFee := approved.Review.quote(), fresh.Review.quote()
	if newFee.GasLimit > oldFee.GasLimit || newFee.MaxFee.Cmp(oldFee.MaxFee) > 0 || newFee.PriorityFee.Cmp(oldFee.PriorityFee) > 0 {
		return empty, &execution.FeesRoseError{Old: oldFee, New: newFee}
	}
	before.MorphoTarget = cd.Morpho.Target
	snapshot, err := json.Marshal(before)
	if err != nil {
		return empty, err
	}
	var claimed walletbridge.Operation
	beforeOpen := func(ctx context.Context, op walletbridge.Operation) error {
		owner, active, err := a.signerScope(ctx)
		if err != nil || owner != cd.Owner || !sameRPCProfile(active, profile) {
			return NewError("wallet_changed", "The wallet or network changed. Ask for a new draft.")
		}
		now := a.clock()
		if before.Review.Expired(now) {
			return execution.ErrReviewExpired
		}
		if err := a.executionStore.BeginDraftCallAction(ctx, execution.CallAction{
			ID: d.ID, ChainID: cd.ChainID, Sender: cd.Owner, Nonce: before.Review.Nonce, Kind: execution.CallDefi,
			State: string(attempt.Dispatching), Active: true, OperationID: op.OperationID, Snapshot: snapshot,
			CreatedAtMs: now.UnixMilli(), UpdatedAtMs: now.UnixMilli(),
		}, d.Evidence); err != nil {
			return err
		}
		claimed = op
		plan := approved.Plan
		amount := plan.amount.String()
		if cd.Morpho.Request.All {
			amount = "all"
		}
		return a.store.BeginMorpho(ctx, store.MorphoAction{Operation: op.OperationID, Owner: cd.Owner.Checksum(),
			Action: plan.action, TargetKey: cd.Morpho.Request.Target, Target: plan.target.Checksum(), Asset: plan.token.Symbol,
			Amount: amount, Status: "awaiting_wallet", Calldata: hexutil.Encode(plan.data), Batch: len(approved.Specs) > 1, CreatedMs: now.UnixMilli()})
	}
	var op walletbridge.Operation
	if len(approved.Specs) > 1 {
		op, err = a.actionBridge.StartSendBatch(ctx, browser, walletbridge.SendBatchRequest{From: cd.Owner.Checksum(), ChainID: cd.ChainID,
			Calls: approved.Specs, BeforeOpen: beforeOpen})
	} else {
		c := approved.Specs[0]
		op, err = a.actionBridge.StartSignTx(ctx, browser, walletbridge.SignTxRequest{From: cd.Owner.Checksum(), ChainID: cd.ChainID,
			To: c.To, Data: c.Data, ValueWei: c.ValueWei, Summary: c.Summary, BeforeOpen: beforeOpen})
	}
	if err != nil && claimed.OperationID != "" {
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, recordErr := RecordWalletAction(writeCtx, a, walletbridge.Result{OperationID: claimed.OperationID, Kind: claimed.Kind,
			Status: walletbridge.StatusError, ErrorCode: "wallet_open_failed"})
		if recordErr != nil {
			logCause("morpho wallet open", recordErr)
		}
	}
	return op, err
}

func morphoCallSnapshot(review callPrepared) execution.CallSnapshot {
	if review.Batch == nil {
		return execution.CallSnapshot{Review: review.Call}
	}
	b := review.Batch
	return execution.CallSnapshot{Batch: b, Review: execution.CallReview{ID: b.ID, Kind: execution.CallDefi,
		Payload: b.Payload, Nonce: b.Nonce, Head: b.Head, Quote: b.Quote, GasLimit: b.Quote.GasLimit, CreatedAt: b.CreatedAt}}
}

// Morpho drafts use the existing Morpho bridge verifier and the call draft tracker.
func (a *API) isMorphoDraftWalletResult(ctx context.Context, result walletbridge.Result) bool {
	if a.executionStore == nil || (result.Kind != walletbridge.KindSignTx && result.Kind != walletbridge.KindSendBatch) {
		return false
	}
	id, err := a.executionStore.CallActionForOperation(ctx, result.OperationID)
	if err != nil {
		return false
	}
	action, err := a.executionStore.GetCallAction(ctx, id)
	var snap execution.CallSnapshot
	if err != nil || json.Unmarshal(action.Snapshot, &snap) != nil || snap.MorphoTarget.IsZero() {
		return false
	}
	return (snap.Batch != nil) == (result.Kind == walletbridge.KindSendBatch)
}
