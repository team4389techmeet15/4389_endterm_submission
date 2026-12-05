package store

import (
	"accesslayer/internal/core"
	"context"
)

type FlashRun struct {
	ChainID                                                                                                           core.ChainID
	Operation, Kind, Source, Token, Amount, MinProfit, QuotedProfit, RealizedProfit, Status, Hash, Receiver, Calldata string
	LoanFeeTier, BuyFee, SellFee                                                                                      uint32
	LoanFee                                                                                                           string
}
type BridgeTransfer struct {
	Operation, Amount, BalanceBefore, Status, Hash, Calldata, Value, Asset, MinReceive string
	// DestHash is the L2 deposit transaction of a deposit to Base or OP Sepolia, once known.
	DestHash  string
	DestChain uint64
	SentAtMS  int64
}

func (s *Store) BeginFlash(ctx context.Context, owner string, r FlashRun) error {
	if r.ChainID == 0 {
		r.ChainID = core.Sepolia
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO flash_runs(chain_id,operation,owner,kind,source,loan_fee_tier,loan_fee,token,amount,buy_fee,sell_fee,min_profit,quoted_profit,status,receiver,calldata) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, r.ChainID, r.Operation, owner, r.Kind, r.Source, r.LoanFeeTier, r.LoanFee, r.Token, r.Amount, r.BuyFee, r.SellFee, r.MinProfit, r.QuotedProfit, r.Status, r.Receiver, r.Calldata)
	return err
}

func (s *Store) UpdateFlash(ctx context.Context, operation, oldStatus, status, hash, realized string) (bool, error) {
	r, err := s.db.ExecContext(ctx, `UPDATE flash_runs SET status=?,tx_hash=?,realized_profit=? WHERE operation=? AND status=?`, status, hash, realized, operation, oldStatus)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n != 0, err
}

func (s *Store) FlashHistory(ctx context.Context, owner string, chain core.ChainID) ([]FlashRun, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT operation,kind,source,loan_fee_tier,loan_fee,token,amount,buy_fee,sell_fee,min_profit,quoted_profit,realized_profit,status,tx_hash,receiver,calldata FROM flash_runs WHERE owner=? AND chain_id=? ORDER BY rowid DESC LIMIT 50`, owner, chain)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FlashRun{}
	for rows.Next() {
		var v FlashRun
		v.ChainID = chain
		if err := rows.Scan(&v.Operation, &v.Kind, &v.Source, &v.LoanFeeTier, &v.LoanFee, &v.Token, &v.Amount, &v.BuyFee, &v.SellFee, &v.MinProfit, &v.QuotedProfit, &v.RealizedProfit, &v.Status, &v.Hash, &v.Receiver, &v.Calldata); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) BeginBridge(ctx context.Context, owner string, v BridgeTransfer) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO bridge_transfers(operation,owner,dest_chain,amount,dest_balance_before,status,tx_hash,sent_at_ms,calldata,tx_value,asset,min_receive) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, v.Operation, owner, v.DestChain, v.Amount, v.BalanceBefore, v.Status, v.Hash, v.SentAtMS, v.Calldata, v.Value, v.Asset, v.MinReceive)
	return err
}

func (s *Store) UpdateBridge(ctx context.Context, operation, oldStatus, status, hash string, sentAtMS int64) (bool, error) {
	r, err := s.db.ExecContext(ctx, `UPDATE bridge_transfers SET status=?,tx_hash=?,sent_at_ms=? WHERE operation=? AND status=?`, status, hash, sentAtMS, operation, oldStatus)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n != 0, err
}

// SetBridgeDestHash records the L2 deposit transaction hash of a confirmed bridge deposit.
func (s *Store) SetBridgeDestHash(ctx context.Context, operation, hash string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE bridge_transfers SET dest_tx_hash=? WHERE operation=?`, hash, operation)
	return err
}

func (s *Store) BridgeHistory(ctx context.Context, owner string) ([]BridgeTransfer, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT operation,dest_chain,amount,dest_balance_before,status,tx_hash,sent_at_ms,calldata,tx_value,asset,min_receive,dest_tx_hash FROM bridge_transfers WHERE owner=? ORDER BY rowid DESC LIMIT 50`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BridgeTransfer{}
	for rows.Next() {
		var v BridgeTransfer
		if err := rows.Scan(&v.Operation, &v.DestChain, &v.Amount, &v.BalanceBefore, &v.Status, &v.Hash, &v.SentAtMS, &v.Calldata, &v.Value, &v.Asset, &v.MinReceive, &v.DestHash); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
