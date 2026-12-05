package app

import (
	"context"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/store"
	"accesslayer/internal/trade/order"
)

// tradeEngineInterval is how often the order engine checks prices.
const tradeEngineInterval = 15 * time.Second

// walletAnswerTimeout ends a filling order whose wallet never answered.
// Wallet bridge operations expire after 5 minutes (walletbridge.DefaultOperationTTL).
// An order with a transaction hash is never ended by time: the hash may still mine.
const walletAnswerTimeout = 10 * time.Minute

// OrderTriggeredNotice tells the UI an order's condition holds and its fill
// is ready to prepare and approve (Mode A).
type OrderTriggeredNotice struct {
	OrderID string `json:"orderId"`
	Block   uint64 `json:"block"`
}

// StartTradeEngine runs the local order engine while the app is open.
// ShutdownAPI stops it before SQLite closes.
// Kept as a package function so *API exports only golden IPC methods.
func StartTradeEngine(a *API) {
	if a == nil || a.store == nil || a.tradeCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(a.lifetime)
	a.tradeCancel = cancel
	a.tradeDone = make(chan struct{})
	go func() {
		defer close(a.tradeDone)
		ticker := time.NewTicker(tradeEngineInterval)
		defer ticker.Stop()
		for {
			pass, stop := context.WithTimeout(ctx, 30*time.Second)
			_ = a.runTradeEngineOnce(pass)
			stop()
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// runTradeEngineOnce evaluates every open order of the current wallet on the
// active chain once. It changes only order state; it never signs or sends.
func (a *API) runTradeEngineOnce(ctx context.Context) error {
	wallet, walletErr := a.store.GetWalletState(ctx)
	if walletErr == nil && wallet != nil {
		// Destination reads are independent of the active Ethereum Sepolia profile.
		_ = a.reconcileGMX(ctx, wallet.Address)
		_ = a.reconcilePendingFlashBridge(ctx, wallet.Address)
		_ = a.watchBridgeDestinations(ctx, wallet.Address)
	}
	// Saved orders save their drafts in trigger turns (Proposal DA-111).
	_ = a.runSavedOrders(ctx)
	owner, profile, err := a.tradeScope(ctx)
	if err != nil {
		return err
	}
	// Settle submitted lending actions from their receipts (DA-85); a failure is retried next tick.
	_ = a.reconcilePendingLending(ctx, owner)
	_ = a.reconcilePendingStaking(ctx, owner)
	_ = a.reconcileLP(ctx, owner)
	_ = a.reconcileMorpho(ctx, owner)
	open, err := a.store.ListTradeOrders(ctx, profile.ChainID, owner, true)
	if err != nil || len(open) == 0 {
		return err
	}
	now := a.clock().UnixMilli()
	var watch, filling []store.TradeOrder
	for _, o := range open {
		if o.State == string(order.Filling) && o.PendingTx != ([32]byte{}) {
			filling = append(filling, o)
			continue
		}
		if o.State == string(order.Filling) && now-o.UpdatedAtMs >= walletAnswerTimeout.Milliseconds() {
			// The wallet page may have sent the transaction and failed to report it, so the order
			// ends instead of watching again, which could offer the same fill twice.
			next := o
			next.PendingOp = ""
			a.moveOrder(ctx, next, order.Failed, "wallet_no_answer")
			continue
		}
		// A triggered order waits for the user; it only expires here.
		if o.State == string(order.Triggered) && now >= o.ExpiresAtMs {
			a.moveOrder(ctx, o, order.Expired, "expired")
			continue
		}
		if o.State == string(order.Armed) {
			watch = append(watch, o)
		}
	}
	if len(watch) == 0 && len(filling) == 0 {
		return nil
	}
	rt, err := a.openChain(ctx, profile.ChainID)
	if err != nil {
		return err
	}
	defer rt.close()
	for _, o := range filling {
		_ = a.trackFill(ctx, rt, o) // a failed check is retried on the next tick
	}
	for _, o := range watch {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		spec, err := specFromStored(rt.registry, o)
		if err != nil {
			a.moveOrder(ctx, o, order.Cancelled, "malformed_order")
			continue
		}
		if now >= o.ExpiresAtMs {
			a.moveOrder(ctx, o, order.Expired, "expired")
			continue
		}
		var m orderMarket
		_, err = rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
			var err error
			m, err = readOrderMarket(ctx, p, rt.registry, spec)
			return err
		})
		if err != nil {
			continue // a failed read leaves the order armed; the next tick tries again
		}
		d := decideArmed(spec, o, m, now)
		if d.Next == order.Triggered {
			if moved, ok := a.moveOrder(ctx, o, order.Triggered, d.Reason); ok && a.notifier != nil {
				a.notifier.Notify(Notice{Kind: "trade.triggered", Payload: OrderTriggeredNotice{OrderID: moved.ID, Block: m.Head.Number}})
			}
		} else if d.Next == order.Armed && o.Reason != d.Reason {
			if err := a.store.UpdateArmedReason(ctx, o.ID, o.Revision, d.Reason, now); err == nil {
				a.notifyOrders()
			}
		} else if d.Next != order.Armed {
			a.moveOrder(ctx, o, d.Next, d.Reason)
		}
	}
	return nil
}

// moveOrder applies one checked state change. A concurrent change wins.
func (a *API) moveOrder(ctx context.Context, o store.TradeOrder, to order.State, reason string) (store.TradeOrder, bool) {
	if !order.CanMove(order.State(o.State), to) {
		return o, false
	}
	next := o
	next.State, next.Reason, next.UpdatedAtMs = string(to), reason, a.clock().UnixMilli()
	updated, err := a.store.UpdateTradeOrder(ctx, next, o.Revision)
	if err != nil {
		// store.ErrStaleOrder means another writer moved the order first; it wins.
		return o, false
	}
	a.notifyOrders()
	return updated, true
}
