package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
)

// chargeProbeSQL counts one probe of a conversation unless it is at the limit. The check and
// the increment are one statement, so two calls never both take the last probe.
const chargeProbeSQL = `
	INSERT INTO probe_budget (conversation_id, probes) VALUES (?, 1)
	ON CONFLICT (conversation_id) DO UPDATE SET probes = probes + 1 WHERE probes < ?`

// ChargeProbe counts one probe call of a conversation (probe_budget) and reports whether the
// conversation was under limit. At the limit it counts nothing and returns false.
func (s *Store) ChargeProbe(ctx context.Context, conversationID string, limit int) (bool, error) {
	if conversationID == "" || limit < 1 {
		return false, nil
	}
	return chargeProbe(ctx, s.db.ExecContext, conversationID, limit)
}

// ChargeProbeOnce is ChargeProbe for a named test (probe_tests): the first charge of test in
// a conversation counts one probe, and a repeat is free and reports true, since it tries the
// same amount against the same hidden balance. An empty test always counts. Only the
// SHA-256 digest of test is stored.
func (s *Store) ChargeProbeOnce(ctx context.Context, conversationID, test string, limit int) (bool, error) {
	if test == "" {
		return s.ChargeProbe(ctx, conversationID, limit)
	}
	if conversationID == "" || limit < 1 {
		return false, nil
	}
	sum := sha256.Sum256([]byte(test))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("store: charge probe: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO probe_tests (conversation_id, test) VALUES (?, ?) ON CONFLICT DO NOTHING`, conversationID, hex.EncodeToString(sum[:]))
	if err != nil {
		return false, fmt.Errorf("store: charge probe: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return false, fmt.Errorf("store: charge probe: %w", err)
	} else if n == 0 {
		return true, nil
	}
	// At the limit the rollback also drops the new test, so a refused test stays unpaid.
	if ok, err := chargeProbe(ctx, tx.ExecContext, conversationID, limit); err != nil || !ok {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("store: charge probe: %w", err)
	}
	return true, nil
}

func chargeProbe(ctx context.Context, exec func(context.Context, string, ...any) (sql.Result, error), conversationID string, limit int) (bool, error) {
	res, err := exec(ctx, chargeProbeSQL, conversationID, limit)
	if err != nil {
		return false, fmt.Errorf("store: charge probe: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: charge probe: %w", err)
	}
	return n == 1, nil
}
