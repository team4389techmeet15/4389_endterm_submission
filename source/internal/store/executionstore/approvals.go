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
