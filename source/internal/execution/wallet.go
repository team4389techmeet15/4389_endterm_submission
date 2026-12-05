package execution

import (
	"context"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/record"
	"accesslayer/internal/walletbridge"
)

type WalletBridge interface {
	StartSignTx(context.Context, string, walletbridge.SignTxRequest) (walletbridge.Operation, error)
	StartSendBatch(context.Context, string, walletbridge.SendBatchRequest) (walletbridge.Operation, error)
}

// OpenWallet publishes a committed dispatch only after its operation ID is
// durable. The result callback may race with the function's return.
func (c *Coordinator) OpenWallet(ctx context.Context, bridge WalletBridge, browser, id string, clock func() time.Time) (walletbridge.Operation, error) {
	return c.OpenWalletWithGasSpeed(ctx, bridge, browser, id, clock, "")
}

// OpenWalletWithGasSpeed adds a per-transaction fee suggestion to a reviewed payment.
func (c *Coordinator) OpenWalletWithGasSpeed(ctx context.Context, bridge WalletBridge, browser, id string, clock func() time.Time, speed GasSpeed) (walletbridge.Operation, error) {
	if err := speed.Validate(); err != nil {
		return walletbridge.Operation{}, err
	}
	d, err := c.Store.GetExecution(ctx, id)
	if err != nil {
		return walletbridge.Operation{}, err
	}
	if d.Review.Expired(clock()) || d.Attempts[0].State != attempt.Dispatching {
		return walletbridge.Operation{}, ErrReviewExpired
	}
	sign, batch, err := d.WalletCalls()
	if err != nil {
		return walletbridge.Operation{}, err
	}
	bind := func(ctx context.Context, op walletbridge.Operation) error {
		if d.Review.Expired(clock()) {
			return ErrReviewExpired
		}
		return c.Store.BindExecutionOperation(ctx, id, op.OperationID)
	}
	if sign != nil {
		if speed != "" {
			sign.MaxFeePerGas, sign.MaxPriorityFeePerGas = gasSpeedFees(d.Review.Quote, speed)
		}
		sign.BeforeOpen = bind
		return bridge.StartSignTx(ctx, browser, *sign)
	}
	if speed != "" {
		return walletbridge.Operation{}, ErrGasSpeedBatch
	}
	batch.BeforeOpen = bind
	return bridge.StartSendBatch(ctx, browser, *batch)
}

// RememberBridgeResult handles untrusted wallet results without making any
// network calls from the wallet bridge callback. A result that says the
// wallet sent nothing closes the payment at once. Its nonce stays watched,
// because the page's claim is untrusted.
func (c *Coordinator) RememberBridgeResult(ctx context.Context, result walletbridge.Result, now time.Time) error {
	var hash [32]byte
	switch result.Kind {
	case walletbridge.KindSignTx:
		if result.SignTx != nil {
			hash = result.SignTx.TxHash
		}
	case walletbridge.KindSendBatch:
		if result.SendBatch != nil {
			hash = result.SendBatch.TxHash
		}
	default:
		return ErrReviewChanged
	}
	switch result.Status {
	case walletbridge.StatusOK:
	case walletbridge.StatusRejected, walletbridge.StatusError, walletbridge.StatusNoProvider, walletbridge.StatusAtomicUnsupported, walletbridge.StatusUnrecognizedChain:
		id, err := c.Store.ExecutionForOperation(ctx, result.OperationID)
		if err != nil {
			return err
		}
		return c.closeNotSent(ctx, id, now)
	default:
		return nil
	}
	if hash == ([32]byte{}) {
		return ErrReviewChanged
	}
	id, err := c.Store.ExecutionForOperation(ctx, result.OperationID)
	if err != nil {
		return err
	}
	return c.RememberWalletHash(ctx, id, hash)
}

// CloseFailedOpen closes a freshly-committed dispatch as not sent when opening the wallet
// fails after BeginDispatch, preventing a 30-minute ErrDispatchBusy lock (H-PART-01).
func (c *Coordinator) CloseFailedOpen(ctx context.Context, id string, now time.Time) error {
	return c.closeNotSent(ctx, id, now)
}

// closeNotSent ends a dispatch whose wallet reported that it sent nothing,
// and watches its nonce for one replay window, in one write. Chain evidence
// wins: a dispatch that already holds a wallet hash or an observation stays open.
func (c *Coordinator) closeNotSent(ctx context.Context, id string, now time.Time) error {
	before, err := c.Store.GetExecution(ctx, id)
	if err != nil {
		return err
	}
	if before.Attempts[0].State != attempt.Dispatching {
		return nil
	}
	after := before
	after.Version++
	after.Attempts = make([]attempt.Snapshot, len(before.Attempts))
	after.Records = make([]record.Snapshot, len(before.Records))
	for i := range before.Attempts {
		a, err := attempt.Restore(before.Attempts[i])
		if err != nil {
			return err
		}
		if a, err = a.MarkNotSent(); err != nil {
			return err
		}
		r, err := record.Restore(before.Records[i])
		if err != nil {
			return err
		}
		if r, err = r.CancelDispatch(); err != nil {
			return err
		}
		next := a.Snapshot()
		next.UpdatedAt = now
		after.Attempts[i], after.Records[i] = next, r.Snapshot()
	}
	return c.Store.CloseExecution(ctx, before, after, now.Add(observe.DefaultReplayWindow).UnixMilli())
}
