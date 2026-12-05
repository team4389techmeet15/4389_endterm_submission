package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"accesslayer/internal/core"
)

// Trading persistence (DA-84, migration 0032).

var (
	// ErrStaleOrder reports an order update whose expected revision is no longer current.
	ErrStaleOrder = errors.New("store: trade order changed since it was read")
	// ErrFillConflict reports a second, different fill for an already recorded transaction.
	ErrFillConflict = errors.New("store: a different fill is already recorded for this transaction")
)

// TradeFill is one settled trade, recorded from its verified receipt.
type TradeFill struct {
	ID          string
	OrderID     string // empty for a fill not made by an order
	ChainID     core.ChainID
	Owner       core.Address
	TxHash      [32]byte
	BlockNumber uint64
	Seq         int64
	Pool        core.Address
	AssetIn     string
	AmountIn    string
	AssetOut    string
	AmountOut   string
	FeeWei      string
	CreatedAtMs int64
}

// RecordTradeFill stores f once. Recording the same fill again is a no-op;
// a different fill for the same transaction is ErrFillConflict.
func (s *Store) RecordTradeFill(ctx context.Context, f TradeFill) error {
	var order any
	if f.OrderID != "" {
		order = f.OrderID
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO trade_fills (id, order_id, chain_id, owner, tx_hash, block_number, seq, pool,
			asset_in, amount_in, asset_out, amount_out, fee_wei, created_at_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (chain_id, tx_hash) DO NOTHING
	`, f.ID, order, uint64(f.ChainID), f.Owner[:], f.TxHash[:], f.BlockNumber, f.Seq, f.Pool[:],
		f.AssetIn, f.AmountIn, f.AssetOut, f.AmountOut, f.FeeWei, f.CreatedAtMs)
	if err != nil {
		return err
	}
	got, err := scanTradeFill(s.db.QueryRowContext(ctx, tradeFillFields+` WHERE chain_id = ? AND tx_hash = ?`, uint64(f.ChainID), f.TxHash[:]))
	if err != nil {
		return err
	}
	got.CreatedAtMs, got.ID = f.CreatedAtMs, f.ID
	if got != f {
		return ErrFillConflict
	}
	return nil
}

// ListTradeFills returns owner's fills on a chain in ledger order.
func (s *Store) ListTradeFills(ctx context.Context, chainID core.ChainID, owner core.Address) ([]TradeFill, error) {
	rows, err := s.db.QueryContext(ctx, tradeFillFields+` WHERE chain_id = ? AND owner = ? ORDER BY seq, id`, uint64(chainID), owner[:])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TradeFill
	for rows.Next() {
		f, err := scanTradeFill(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

const tradeFillFields = `SELECT id, COALESCE(order_id, ''), chain_id, owner, tx_hash, block_number, seq, pool,
	asset_in, amount_in, asset_out, amount_out, fee_wei, created_at_ms FROM trade_fills`

func scanTradeFill(sc rowScanner) (TradeFill, error) {
	var f TradeFill
	var chain uint64
	var owner, hash, pool []byte
	err := sc.Scan(&f.ID, &f.OrderID, &chain, &owner, &hash, &f.BlockNumber, &f.Seq, &pool,
		&f.AssetIn, &f.AmountIn, &f.AssetOut, &f.AmountOut, &f.FeeWei, &f.CreatedAtMs)
	if errors.Is(err, sql.ErrNoRows) {
		return f, ErrNotFound
	}
	if err != nil {
		return f, err
	}
	if len(owner) != 20 || len(hash) != 32 || len(pool) != 20 {
		return f, errors.New("store: malformed trade fill row")
	}
	f.ChainID = core.ChainID(chain)
	copy(f.Owner[:], owner)
	copy(f.TxHash[:], hash)
	copy(f.Pool[:], pool)
	return f, nil
}

// TradeOrder is one stored order. Field meanings follow internal/trade/order.
type TradeOrder struct {
	ID         string
	ChainID    core.ChainID
	Owner      core.Address
	Kind       string
	AssetIn    string
	AssetOut   string
	AmountIn   string
	PriceBase  string
	PriceQuote string
	PriceOp    string
	Price      string
	FloorPrice string
	// SlippageBps is how far below the live quote the user lets a fill fall.
	SlippageBps int64
	PeriodS     int64
	FillsTotal  int64
	FillsDone   int64
	NextAtMs    int64
	ExpiresAtMs int64
	Mode        string
	OCOGroup    string
	State       string
	Reason      string
	// PendingOp is the wallet bridge operation of the current fill; PendingTx
	// is the transaction hash the wallet reported (zero until it does).
	PendingOp   string
	PendingTx   [32]byte
	Revision    int64
	CreatedAtMs int64
	UpdatedAtMs int64
}

// CreateTradeOrder stores a new armed order at revision 1 and its first event.
func (s *Store) CreateTradeOrder(ctx context.Context, o TradeOrder) error {
	if o.State != "armed" || o.Revision != 1 {
		return fmt.Errorf("store: a new trade order must be armed at revision 1")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO trade_orders (id, chain_id, owner, kind, asset_in, asset_out, amount_in, price_base, price_quote,
			price_op, price, floor_price, slippage_bps, period_s, fills_total, fills_done, next_at_ms, expires_at_ms, mode,
			oco_group, state, reason, revision, created_at_ms, updated_at_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, o.ID, uint64(o.ChainID), o.Owner[:], o.Kind, o.AssetIn, o.AssetOut, o.AmountIn, o.PriceBase, o.PriceQuote,
		o.PriceOp, o.Price, o.FloorPrice, o.SlippageBps, o.PeriodS, o.FillsTotal, o.FillsDone, o.NextAtMs, o.ExpiresAtMs, o.Mode,
		o.OCOGroup, o.State, o.Reason, o.Revision, o.CreatedAtMs, o.UpdatedAtMs); err != nil {
		return err
	}
	if err := insertOrderEvent(ctx, tx, o.ID, o.Revision, "", o.State, o.Reason, o.CreatedAtMs); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateTradeOrder writes next if the stored order is still at fromRevision,
// bumps the revision, and records the state change in one transaction.
// Only state, reason, fills_done, next_at_ms, pending_op, and pending_tx change.
func (s *Store) UpdateTradeOrder(ctx context.Context, next TradeOrder, fromRevision int64) (TradeOrder, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TradeOrder{}, err
	}
	defer func() { _ = tx.Rollback() }()
	prev, err := scanTradeOrder(tx.QueryRowContext(ctx, tradeOrderFields+` WHERE id = ?`, next.ID))
	if err != nil {
		return TradeOrder{}, err
	}
	if prev.Revision != fromRevision {
		return TradeOrder{}, ErrStaleOrder
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE trade_orders SET state = ?, reason = ?, fills_done = ?, next_at_ms = ?, pending_op = ?, pending_tx = ?,
			revision = revision + 1, updated_at_ms = ?
		WHERE id = ? AND revision = ?
	`, next.State, next.Reason, next.FillsDone, next.NextAtMs, next.PendingOp, pendingTxValue(next.PendingTx), next.UpdatedAtMs, next.ID, fromRevision)
	if err != nil {
		return TradeOrder{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return TradeOrder{}, ErrStaleOrder
	}
	if err := insertOrderEvent(ctx, tx, next.ID, fromRevision+1, prev.State, next.State, next.Reason, next.UpdatedAtMs); err != nil {
		return TradeOrder{}, err
	}
	out, err := scanTradeOrder(tx.QueryRowContext(ctx, tradeOrderFields+` WHERE id = ?`, next.ID))
	if err != nil {
		return TradeOrder{}, err
	}
	return out, tx.Commit()
}

// UpdateArmedReason records a market observation without appending a state transition.
func (s *Store) UpdateArmedReason(ctx context.Context, id string, revision int64, reason string, now int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE trade_orders SET reason = ?, revision = revision + 1, updated_at_ms = ?
		WHERE id = ? AND state = 'armed' AND revision = ?`, reason, now, id, revision)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrStaleOrder
	}
	return err
}

// GetTradeOrder returns one order.
func (s *Store) GetTradeOrder(ctx context.Context, id string) (TradeOrder, error) {
	return scanTradeOrder(s.db.QueryRowContext(ctx, tradeOrderFields+` WHERE id = ?`, id))
}

// ListTradeOrders returns owner's orders on a chain, newest first. With
// openOnly, only orders the engine still watches (armed, triggered, filling).
func (s *Store) ListTradeOrders(ctx context.Context, chainID core.ChainID, owner core.Address, openOnly bool) ([]TradeOrder, error) {
	q := tradeOrderFields + ` WHERE chain_id = ? AND owner = ?`
	if openOnly {
		q += ` AND state IN ('armed', 'triggered', 'filling')`
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY created_at_ms DESC, id DESC LIMIT 200`, uint64(chainID), owner[:])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TradeOrder
	for rows.Next() {
		o, err := scanTradeOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// TradeOrderEvent is one recorded state change.
type TradeOrderEvent struct {
	Revision  int64
	FromState string
	ToState   string
	Reason    string
	AtMs      int64
}

// ListTradeOrderEvents returns an order's state changes in order.
func (s *Store) ListTradeOrderEvents(ctx context.Context, id string) ([]TradeOrderEvent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT revision, from_state, to_state, reason, at_ms FROM trade_order_events WHERE order_id = ? ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TradeOrderEvent
	for rows.Next() {
		var e TradeOrderEvent
		if err := rows.Scan(&e.Revision, &e.FromState, &e.ToState, &e.Reason, &e.AtMs); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func insertOrderEvent(ctx context.Context, tx *sql.Tx, id string, rev int64, from, to, reason string, at int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO trade_order_events (order_id, revision, from_state, to_state, reason, at_ms) VALUES (?, ?, ?, ?, ?, ?)`,
		id, rev, from, to, reason, at)
	return err
}

const tradeOrderFields = `SELECT id, chain_id, owner, kind, asset_in, asset_out, amount_in, price_base, price_quote,
	price_op, price, floor_price, slippage_bps, period_s, fills_total, fills_done, next_at_ms, expires_at_ms, mode, oco_group,
	state, reason, pending_op, pending_tx, revision, created_at_ms, updated_at_ms FROM trade_orders`

func scanTradeOrder(sc rowScanner) (TradeOrder, error) {
	var o TradeOrder
	var chain uint64
	var owner, pendingTx []byte
	err := sc.Scan(&o.ID, &chain, &owner, &o.Kind, &o.AssetIn, &o.AssetOut, &o.AmountIn, &o.PriceBase, &o.PriceQuote,
		&o.PriceOp, &o.Price, &o.FloorPrice, &o.SlippageBps, &o.PeriodS, &o.FillsTotal, &o.FillsDone, &o.NextAtMs, &o.ExpiresAtMs,
		&o.Mode, &o.OCOGroup, &o.State, &o.Reason, &o.PendingOp, &pendingTx, &o.Revision, &o.CreatedAtMs, &o.UpdatedAtMs)
	if errors.Is(err, sql.ErrNoRows) {
		return o, ErrNotFound
	}
	if err != nil {
		return o, err
	}
	if len(owner) != 20 || len(pendingTx) != 0 && len(pendingTx) != 32 {
		return o, errors.New("store: malformed trade order row")
	}
	o.ChainID = core.ChainID(chain)
	copy(o.Owner[:], owner)
	copy(o.PendingTx[:], pendingTx)
	return o, nil
}

func pendingTxValue(h [32]byte) any {
	if h == ([32]byte{}) {
		return nil
	}
	return h[:]
}

// GetTradeOrderByOperation returns the order whose current fill opened the
// wallet bridge operation opID.
func (s *Store) GetTradeOrderByOperation(ctx context.Context, opID string) (TradeOrder, error) {
	if opID == "" {
		return TradeOrder{}, ErrNotFound
	}
	return scanTradeOrder(s.db.QueryRowContext(ctx, tradeOrderFields+` WHERE pending_op = ?`, opID))
}
