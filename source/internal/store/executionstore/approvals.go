package executionstore

import (
	"context"
	"database/sql"
	"errors"
	"math"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

// ErrInvalidApprovalScan is returned for a scan cursor or spender that breaks a rule of
// the table.
var ErrInvalidApprovalScan = errors.New("execution store: invalid approval scan")

// ApprovalScan is the Approval-log cursor of one owner and token: the scan has covered
// every block from FromBlock to ToBlock.
type ApprovalScan struct {
	ChainID   core.ChainID
	Owner     core.Address
	Token     core.Address
	FromBlock uint64
	ToBlock   uint64
}

// GetApprovalScan reads the cursor of one owner and token, or returns store.ErrNotFound.
func (s *Store) GetApprovalScan(ctx context.Context, chainID core.ChainID, owner, token core.Address) (ApprovalScan, error) {
	scan := ApprovalScan{ChainID: chainID, Owner: owner, Token: token}
	err := s.db.QueryRowContext(ctx, `
		SELECT from_block, to_block FROM approval_scans WHERE chain_id = ? AND owner = ? AND token = ?
	`, uint64(chainID), owner[:], token[:]).Scan(&scan.FromBlock, &scan.ToBlock)
	if errors.Is(err, sql.ErrNoRows) {
		return ApprovalScan{}, store.ErrNotFound
	}
	if err != nil {
		return ApprovalScan{}, err
	}
	return scan, nil
}

// SaveApprovalScan replaces the cursor and adds the spenders found, in one transaction.
// A spender already saved keeps its row. A new spender's first_block is the scan's
// FromBlock, the low end of the range in which the scan found it.
func (s *Store) SaveApprovalScan(ctx context.Context, scan ApprovalScan, spenders []core.Address, nowMs int64) error {
	if !scan.ChainID.IsAllowed() || scan.Owner.IsZero() || scan.Token.IsZero() ||
		scan.FromBlock > scan.ToBlock || scan.ToBlock > math.MaxInt64 {
		return ErrInvalidApprovalScan
	}
	for _, spender := range spenders {
		if spender.IsZero() {
			return ErrInvalidApprovalScan
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	chainID := uint64(scan.ChainID)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO approval_scans (chain_id, owner, token, from_block, to_block, updated_at_ms)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (chain_id, owner, token) DO UPDATE SET
		    from_block = excluded.from_block, to_block = excluded.to_block, updated_at_ms = excluded.updated_at_ms
	`, chainID, scan.Owner[:], scan.Token[:], scan.FromBlock, scan.ToBlock, nowMs); err != nil {
		return err
	}
	for _, spender := range spenders {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO approval_spenders (chain_id, owner, token, spender, first_block) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT DO NOTHING
		`, chainID, scan.Owner[:], scan.Token[:], spender[:], scan.FromBlock); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListApprovalSpenders returns every spender saved for one owner and token, in byte order.
func (s *Store) ListApprovalSpenders(ctx context.Context, chainID core.ChainID, owner, token core.Address) ([]core.Address, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT spender FROM approval_spenders WHERE chain_id = ? AND owner = ? AND token = ? ORDER BY spender
	`, uint64(chainID), owner[:], token[:])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Address
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if len(raw) != 20 {
			return nil, ErrInvalidApprovalScan
		}
		out = append(out, core.Address(raw))
	}
	return out, rows.Err()
}

// OwnerApproval is one token and spender pair that the any-token Approval scan of an owner
// found (DA-146). The token is not verified: it is whatever contract emitted the log.
type OwnerApproval struct {
	Token   core.Address
	Spender core.Address
}

// GetOwnerApprovalScan reads the any-token Approval cursor of one owner, or returns
// store.ErrNotFound. The cursor's Token is zero.
func (s *Store) GetOwnerApprovalScan(ctx context.Context, chainID core.ChainID, owner core.Address) (ApprovalScan, error) {
	scan := ApprovalScan{ChainID: chainID, Owner: owner}
	err := s.db.QueryRowContext(ctx, `
		SELECT from_block, to_block FROM owner_approval_scans WHERE chain_id = ? AND owner = ?
	`, uint64(chainID), owner[:]).Scan(&scan.FromBlock, &scan.ToBlock)
	if errors.Is(err, sql.ErrNoRows) {
		return ApprovalScan{}, store.ErrNotFound
	}
	if err != nil {
		return ApprovalScan{}, err
	}
	return scan, nil
}

// SaveOwnerApprovalScan replaces the any-token cursor of scan.Owner and adds the pairs
// found, in one transaction. scan.Token must be zero. A pair already saved keeps its row.
func (s *Store) SaveOwnerApprovalScan(ctx context.Context, scan ApprovalScan, found []OwnerApproval, nowMs int64) error {
	if !scan.ChainID.IsAllowed() || scan.Owner.IsZero() || !scan.Token.IsZero() ||
		scan.FromBlock > scan.ToBlock || scan.ToBlock > math.MaxInt64 {
		return ErrInvalidApprovalScan
	}
	for _, f := range found {
		if f.Token.IsZero() || f.Spender.IsZero() {
			return ErrInvalidApprovalScan
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	chainID := uint64(scan.ChainID)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO owner_approval_scans (chain_id, owner, from_block, to_block, updated_at_ms)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (chain_id, owner) DO UPDATE SET
		    from_block = excluded.from_block, to_block = excluded.to_block, updated_at_ms = excluded.updated_at_ms
	`, chainID, scan.Owner[:], scan.FromBlock, scan.ToBlock, nowMs); err != nil {
		return err
	}
	for _, f := range found {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO owner_approvals (chain_id, owner, token, spender, first_block) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT DO NOTHING
		`, chainID, scan.Owner[:], f.Token[:], f.Spender[:], scan.FromBlock); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListOwnerApprovals returns every pair the any-token scan saved for one owner, in byte
// order of token, then spender.
func (s *Store) ListOwnerApprovals(ctx context.Context, chainID core.ChainID, owner core.Address) ([]OwnerApproval, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT token, spender FROM owner_approvals WHERE chain_id = ? AND owner = ? ORDER BY token, spender
	`, uint64(chainID), owner[:])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OwnerApproval
	for rows.Next() {
		var token, spender []byte
		if err := rows.Scan(&token, &spender); err != nil {
			return nil, err
		}
		if len(token) != 20 || len(spender) != 20 {
			return nil, ErrInvalidApprovalScan
		}
		out = append(out, OwnerApproval{Token: core.Address(token), Spender: core.Address(spender)})
	}
	return out, rows.Err()
}

// NonceWalk is the progress of the walk over the transactions an owner sent (DA-148):
// nonces Low to Top-1 are walked, and LowBlock and TopBlock are the blocks of nonces Low
// and Top-1. An owner with no transaction has Low == Top == 0.
type NonceWalk struct {
	ChainID  core.ChainID
	Owner    core.Address
	Low      uint64
	LowBlock uint64
	Top      uint64
	TopBlock uint64
}

// WalkApproval is one Approval for the owner found in a walked block.
type WalkApproval struct {
	Token   core.Address
	Spender core.Address
	Block   uint64
}

// GetNonceWalk reads the walk of one owner, or returns store.ErrNotFound.
func (s *Store) GetNonceWalk(ctx context.Context, chainID core.ChainID, owner core.Address) (NonceWalk, error) {
	w := NonceWalk{ChainID: chainID, Owner: owner}
	err := s.db.QueryRowContext(ctx, `
		SELECT low, low_block, top, top_block FROM owner_nonce_walks WHERE chain_id = ? AND owner = ?
	`, uint64(chainID), owner[:]).Scan(&w.Low, &w.LowBlock, &w.Top, &w.TopBlock)
	if errors.Is(err, sql.ErrNoRows) {
		return NonceWalk{}, store.ErrNotFound
	}
	if err != nil {
		return NonceWalk{}, err
	}
	return w, nil
}

// SaveNonceWalk replaces the walk of w.Owner and adds the approvals found, in one
// transaction. An approval already saved keeps its row.
func (s *Store) SaveNonceWalk(ctx context.Context, w NonceWalk, found []WalkApproval, nowMs int64) error {
	if !w.ChainID.IsAllowed() || w.Owner.IsZero() || w.Low > w.Top || w.LowBlock > w.TopBlock || w.TopBlock > math.MaxInt64 || w.Top > math.MaxInt64 {
		return ErrInvalidApprovalScan
	}
	for _, f := range found {
		if f.Token.IsZero() || f.Spender.IsZero() || f.Block > math.MaxInt64 {
			return ErrInvalidApprovalScan
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	chainID := uint64(w.ChainID)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO owner_nonce_walks (chain_id, owner, low, low_block, top, top_block, updated_at_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (chain_id, owner) DO UPDATE SET low = excluded.low, low_block = excluded.low_block,
		    top = excluded.top, top_block = excluded.top_block, updated_at_ms = excluded.updated_at_ms
	`, chainID, w.Owner[:], w.Low, w.LowBlock, w.Top, w.TopBlock, nowMs); err != nil {
		return err
	}
	for _, f := range found {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO owner_walk_approvals (chain_id, owner, token, spender, block) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT DO NOTHING
		`, chainID, w.Owner[:], f.Token[:], f.Spender[:], f.Block); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListWalkApprovals returns the token and spender of every approval the walk of one owner
// found, in byte order of token, then spender.
func (s *Store) ListWalkApprovals(ctx context.Context, chainID core.ChainID, owner core.Address) ([]OwnerApproval, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT token, spender FROM owner_walk_approvals WHERE chain_id = ? AND owner = ? ORDER BY token, spender
	`, uint64(chainID), owner[:])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OwnerApproval
	for rows.Next() {
		var token, spender []byte
		if err := rows.Scan(&token, &spender); err != nil {
			return nil, err
		}
		if len(token) != 20 || len(spender) != 20 {
			return nil, ErrInvalidApprovalScan
		}
		out = append(out, OwnerApproval{Token: core.Address(token), Spender: core.Address(spender)})
	}
	return out, rows.Err()
}
