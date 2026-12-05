package store

import (
	"context"
	"database/sql"
	"errors"
)

// SetModelContextWindow keeps the context window a provider stated for a connection's model.
func (s *Store) SetModelContextWindow(ctx context.Context, connectionID, modelID string, window int, nowMs int64) error {
	if window <= 0 || modelID == "" {
		return errors.New("store: bad context window")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO model_context_windows (connection_id, model_id, context_window, updated_at_ms) VALUES (?, ?, ?, ?)
		ON CONFLICT (connection_id, model_id) DO UPDATE SET context_window = excluded.context_window, updated_at_ms = excluded.updated_at_ms
	`, connectionID, modelID, window, nowMs)
	return err
}

// ModelContextWindow returns the context window kept for a connection's model, or 0.
func (s *Store) ModelContextWindow(ctx context.Context, connectionID, modelID string) (int, error) {
	var window int
	err := s.db.QueryRowContext(ctx, `SELECT context_window FROM model_context_windows WHERE connection_id = ? AND model_id = ?`, connectionID, modelID).Scan(&window)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return window, err
}

// SetTurnCompactionStart keeps the compaction a turn started with and the context window it
// used. compaction is the JSON of turn.CompactionState, or empty for none; window 0 is unknown.
func (s *Store) SetTurnCompactionStart(ctx context.Context, turnID, compaction string, window int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE turns SET compaction_start = NULLIF(?, ''), context_window = NULLIF(?, 0) WHERE id = ?`, compaction, window, turnID)
	return err
}

// SetTurnCompactionEnd keeps the compaction a turn ended with, for the conversation's next turn.
func (s *Store) SetTurnCompactionEnd(ctx context.Context, turnID, compaction string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE turns SET compaction_end = NULLIF(?, '') WHERE id = ?`, compaction, turnID)
	return err
}

// TurnCompactionStart returns the compaction a turn started with and its context window.
func (s *Store) TurnCompactionStart(ctx context.Context, turnID string) (compaction string, window int, err error) {
	var c sql.NullString
	var w sql.NullInt64
	err = s.db.QueryRowContext(ctx, `SELECT compaction_start, context_window FROM turns WHERE id = ?`, turnID).Scan(&c, &w)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	return c.String, int(w.Int64), err
}

// LastTurnCompactionEnd returns the compaction the conversation's latest turn that recorded
// one ended with, or empty.
func (s *Store) LastTurnCompactionEnd(ctx context.Context, conversationID string) (string, error) {
	var c string
	err := s.db.QueryRowContext(ctx, `
		SELECT compaction_end FROM turns WHERE conversation_id = ? AND compaction_end IS NOT NULL
		ORDER BY turn_seq DESC LIMIT 1`, conversationID).Scan(&c)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return c, err
}

// LastTurnCompaction returns the compaction the conversation's latest turn that recorded one
// ended with, and the conversation context version that turn started with (0 for none).
func (s *Store) LastTurnCompaction(ctx context.Context, conversationID string) (compaction string, contextVersion int, err error) {
	var v sql.NullInt64
	err = s.db.QueryRowContext(ctx, `
		SELECT compaction_end, context_version FROM turns WHERE conversation_id = ? AND compaction_end IS NOT NULL
		ORDER BY turn_seq DESC LIMIT 1`, conversationID).Scan(&compaction, &v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	return compaction, int(v.Int64), err
}
