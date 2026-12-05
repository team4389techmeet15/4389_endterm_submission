package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// RailgunOperation is one Railgun shield or private transfer that the app follows (DA-81).
type RailgunOperation struct {
	ID, Owner, Kind, State string
	Asset, Amount          string
	StartedAtMs            int64
	UpdatedAtMs            int64
	EndedAtMs              int64 // 0 while the app still follows it
	OperationID            string
	WalletExpiresAtMs      int64
	SentAtMs, MinedAtMs    int64
	TxHash                 string
	BlockNumber            uint64
	Code, Message          string
	// ConversationID is the chat that started it, or empty for the Private wallet panel.
	ConversationID string
}

const railgunOperationFields = `id, owner, kind, state, asset, amount, started_at_ms, updated_at_ms, ended_at_ms,
	operation_id, wallet_expires_at_ms, sent_at_ms, mined_at_ms, tx_hash, block_number, code, message, conversation_id`

func scanRailgunOperation(row interface{ Scan(...any) error }) (RailgunOperation, error) {
	var op RailgunOperation
	var block int64
	err := row.Scan(&op.ID, &op.Owner, &op.Kind, &op.State, &op.Asset, &op.Amount, &op.StartedAtMs, &op.UpdatedAtMs,
		&op.EndedAtMs, &op.OperationID, &op.WalletExpiresAtMs, &op.SentAtMs, &op.MinedAtMs, &op.TxHash, &block, &op.Code, &op.Message, &op.ConversationID)
	if errors.Is(err, sql.ErrNoRows) {
		return RailgunOperation{}, ErrNotFound
	}
	if err != nil {
		return RailgunOperation{}, fmt.Errorf("store: read railgun operation: %w", err)
	}
	op.BlockNumber = uint64(block)
	return op, nil
}

// InsertRailgunOperation saves a new operation.
func (s *Store) InsertRailgunOperation(ctx context.Context, op RailgunOperation) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO railgun_operations (`+railgunOperationFields+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		op.ID, op.Owner, op.Kind, op.State, op.Asset, op.Amount, op.StartedAtMs, op.UpdatedAtMs, op.EndedAtMs,
		op.OperationID, op.WalletExpiresAtMs, op.SentAtMs, op.MinedAtMs, op.TxHash, int64(op.BlockNumber), op.Code, op.Message, op.ConversationID); err != nil {
		return fmt.Errorf("store: insert railgun operation: %w", err)
	}
	return nil
}

// UpdateRailgunOperation saves every field of op but its id, owner, kind and start.
func (s *Store) UpdateRailgunOperation(ctx context.Context, op RailgunOperation) error {
	res, err := s.db.ExecContext(ctx, `UPDATE railgun_operations SET state = ?, asset = ?, amount = ?, updated_at_ms = ?,
		ended_at_ms = ?, operation_id = ?, wallet_expires_at_ms = ?, sent_at_ms = ?, mined_at_ms = ?, tx_hash = ?,
		block_number = ?, code = ?, message = ?, conversation_id = ? WHERE id = ?`,
		op.State, op.Asset, op.Amount, op.UpdatedAtMs, op.EndedAtMs, op.OperationID, op.WalletExpiresAtMs, op.SentAtMs,
		op.MinedAtMs, op.TxHash, int64(op.BlockNumber), op.Code, op.Message, op.ConversationID, op.ID)
	if err != nil {
		return fmt.Errorf("store: update railgun operation: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

// RailgunOperationByWalletRequest returns the operation whose wallet request is opID.
func (s *Store) RailgunOperationByWalletRequest(ctx context.Context, opID string) (RailgunOperation, error) {
	return scanRailgunOperation(s.db.QueryRowContext(ctx, `SELECT `+railgunOperationFields+`
		FROM railgun_operations WHERE operation_id = ? AND operation_id != '' ORDER BY started_at_ms DESC, rowid DESC LIMIT 1`, opID))
}

// RailgunOperationByTx returns the operation that sent hash.
func (s *Store) RailgunOperationByTx(ctx context.Context, hash string) (RailgunOperation, error) {
	return scanRailgunOperation(s.db.QueryRowContext(ctx, `SELECT `+railgunOperationFields+`
		FROM railgun_operations WHERE tx_hash = ? AND tx_hash != '' ORDER BY started_at_ms DESC, rowid DESC LIMIT 1`, hash))
}

// ListRailgunOperations returns owner's operations that the app still follows or that
// ended at or after sinceMs, newest first, at most limit.
func (s *Store) ListRailgunOperations(ctx context.Context, owner string, sinceMs int64, limit int) ([]RailgunOperation, error) {
	return s.listRailgunOperations(ctx, `SELECT `+railgunOperationFields+` FROM railgun_operations
		WHERE owner = ? AND (ended_at_ms = 0 OR ended_at_ms >= ?) ORDER BY started_at_ms DESC, rowid DESC LIMIT ?`, owner, sinceMs, limit)
}

// ListUnfinishedRailgunOperations returns every operation the app still follows, oldest first.
func (s *Store) ListUnfinishedRailgunOperations(ctx context.Context) ([]RailgunOperation, error) {
	return s.listRailgunOperations(ctx, `SELECT `+railgunOperationFields+` FROM railgun_operations
		WHERE ended_at_ms = 0 ORDER BY started_at_ms, rowid`)
}

func (s *Store) listRailgunOperations(ctx context.Context, query string, args ...any) ([]RailgunOperation, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list railgun operations: %w", err)
	}
	defer rows.Close()
	var out []RailgunOperation
	for rows.Next() {
		op, err := scanRailgunOperation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list railgun operations: %w", err)
	}
	return out, nil
}
