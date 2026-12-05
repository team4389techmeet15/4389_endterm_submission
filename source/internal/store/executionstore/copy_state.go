package executionstore

import (
	"context"
	"database/sql"
	"errors"
	"math"

	"accesslayer/internal/store"
)

// ErrInvalidCopyState is returned for a saved copy without a fork block or without state.
var ErrInvalidCopyState = errors.New("execution store: invalid mainnet copy state")

// CopyState is the saved state of the mainnet copy, taken from a fork at ForkBlock.
type CopyState struct {
	ForkBlock uint64
	State     []byte
	SavedAtMs int64
}

// SaveCopyState replaces the one saved copy.
func (s *Store) SaveCopyState(ctx context.Context, forkBlock uint64, state []byte, nowMs int64) error {
	if forkBlock == 0 || forkBlock > math.MaxInt64 || len(state) == 0 {
		return ErrInvalidCopyState
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO localnet_copy_state (id, fork_block, state, saved_at_ms) VALUES (1, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET
		    fork_block = excluded.fork_block, state = excluded.state, saved_at_ms = excluded.saved_at_ms
	`, forkBlock, state, nowMs)
	return err
}

// LoadCopyState reads the saved copy, or returns store.ErrNotFound.
func (s *Store) LoadCopyState(ctx context.Context) (CopyState, error) {
	var c CopyState
	err := s.db.QueryRowContext(ctx, `SELECT fork_block, state, saved_at_ms FROM localnet_copy_state WHERE id = 1`).
		Scan(&c.ForkBlock, &c.State, &c.SavedAtMs)
	if errors.Is(err, sql.ErrNoRows) {
		return CopyState{}, store.ErrNotFound
	}
	if err != nil {
		return CopyState{}, err
	}
	return c, nil
}

// DeleteCopyState removes the saved copy, as after a restore that failed.
func (s *Store) DeleteCopyState(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM localnet_copy_state WHERE id = 1`)
	return err
}
