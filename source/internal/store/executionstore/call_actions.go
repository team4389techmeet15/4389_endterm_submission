package executionstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"

	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/store"
)

// CallAction and its kinds live in package execution, which tracks call actions.
// The kind values equal the SQL CHECK of migration 13. A zero TxHash and an empty
// OperationID are stored as NULL.
type (
	CallAction     = execution.CallAction
	CallActionKind = execution.CallActionKind
)

const (
	CallRevokeAllowance = execution.CallRevokeAllowance
	CallDisableGrant    = execution.CallDisableGrant
	CallDefi            = execution.CallDefi
	CallSequenceStep    = execution.CallSequenceStep
)

var _ execution.CallStore = (*Store)(nil)

// ErrInvalidCallAction is returned for a call action that breaks a rule of the table.
var ErrInvalidCallAction = errors.New("execution store: invalid call action")

func validCallAction(a CallAction) bool {
	if a.ID == "" || !a.ChainID.IsAllowed() || a.Sender.IsZero() || a.State == "" || len(a.Snapshot) == 0 ||
		a.WatchUntilMs < 0 || a.UpdatedAtMs < a.CreatedAtMs {
		return false
	}
	switch a.Kind {
	case CallRevokeAllowance, CallDefi:
		return a.GrantID == "" && a.SequenceID == "" && a.StepIndex == 0
	case CallDisableGrant:
		return a.GrantID != "" && a.SequenceID == "" && a.StepIndex == 0
	case CallSequenceStep:
		return a.GrantID == "" && a.SequenceID != "" && a.StepIndex >= 0
	}
	return false
}

// BeginCallAction inserts an active call action. It refuses with execution.ErrDispatchBusy
// while an active dispatch or another active call action holds the same chain, sender and
// nonce, in the same transaction as the insert.
func (s *Store) BeginCallAction(ctx context.Context, a CallAction) error {
	return s.beginCallAction(ctx, a, nil)
}

// BeginDraftCallAction claims the exact open draft and the sender's nonce together.
func (s *Store) BeginDraftCallAction(ctx context.Context, a CallAction, evidence [32]byte) error {
	return s.beginCallAction(ctx, a, &evidence)
}

func (s *Store) beginCallAction(ctx context.Context, a CallAction, evidence *[32]byte) error {
	if !validCallAction(a) || !a.Active || a.WatchUntilMs != 0 {
		return ErrInvalidCallAction
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if evidence != nil {
		var open bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM drafts d JOIN turns t ON t.id = d.turn_id
			WHERE d.id = ? AND d.evidence = ? AND d.discarded = 0 AND t.state = 'proposed' AND t.tainted = 0
			AND NOT EXISTS (SELECT 1 FROM call_actions c WHERE c.id = d.id)
			AND NOT EXISTS (SELECT 1 FROM attempts a WHERE a.record_id = d.id)
			AND NOT EXISTS (SELECT 1 FROM grant_dispatch_keys g WHERE g.dispatch_key = 'record:' || d.id)
		)`, a.ID, evidence[:]).Scan(&open); err != nil {
			return err
		}
		if !open {
			return execution.ErrReviewChanged
		}
	}
	busy, err := nonceBusy(ctx, tx, a.ChainID, a.Sender, a.Nonce)
	if err != nil {
		return err
	}
	if busy {
		return execution.ErrDispatchBusy
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO call_actions (id, chain_id, sender, nonce, kind, grant_id, sequence_id, step_index, state,
		                          active, watch_until_ms, operation_id, tx_hash, snapshot, created_at_ms, updated_at_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 0, ?, ?, ?, ?, ?)
	`, a.ID, uint64(a.ChainID), a.Sender[:], nonceBytes(a.Nonce), string(a.Kind), nullString(a.GrantID),
		nullString(a.SequenceID), stepIndexValue(a), a.State, nullString(a.OperationID), txHashValue(a.TxHash),
		a.Snapshot, a.CreatedAtMs, a.UpdatedAtMs); err != nil {
		return err
	}
	return tx.Commit()
}

// DiscardCallAction deletes a call action that is still dispatching and has no wallet
// operation: the bridge refused it before it published anything, so nothing can sign it
// and its nonce needs no watch. Any other row returns execution.ErrReviewChanged.
func (s *Store) DiscardCallAction(ctx context.Context, id string) error {
	return requireExecutionRow(s.db.ExecContext(ctx, `
		DELETE FROM call_actions WHERE id = ? AND state = 'dispatching' AND operation_id IS NULL AND tx_hash IS NULL
	`, id))
}

// nonceBusy reports whether an active dispatch or an active call action holds the nonce.
// NonceBusy reports whether a payment or call action is active at the chain, sender and
// nonce, so a new dispatch there would be refused with execution.ErrDispatchBusy.
func (s *Store) NonceBusy(ctx context.Context, chainID core.ChainID, sender core.Address, nonce uint64) (bool, error) {
	return nonceBusy(ctx, s.db, chainID, sender, nonce)
}

func nonceBusy(ctx context.Context, tx interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, chainID core.ChainID, sender core.Address, nonce uint64) (bool, error) {
	var busy bool
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM dispatches WHERE chain_id = ? AND sender = ? AND nonce = ? AND active = 1)
		    OR EXISTS (SELECT 1 FROM call_actions WHERE chain_id = ? AND sender = ? AND nonce = ? AND active = 1)
	`, uint64(chainID), sender[:], nonceBytes(nonce), uint64(chainID), sender[:], nonceBytes(nonce)).Scan(&busy)
	return busy, err
}

// reviveBlocked keeps a closed payment or call action from tracking again on a
// transaction or a nonce that belongs to another row. It returns execution.ErrTxClaimed
// while another payment or call action holds hash, and execution.ErrDispatchBusy while
// another one is active at the chain, sender and nonce. reviewID or callID names the row
// itself.
func reviveBlocked(ctx context.Context, tx *sql.Tx, chainID core.ChainID, sender core.Address, nonce uint64, hash [32]byte, reviewID, callID string) error {
	var claimed, busy bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM dispatch_transaction_claims WHERE chain_id = ? AND tx_hash = ? AND review_id <> ?)
		    OR EXISTS (SELECT 1 FROM call_actions WHERE chain_id = ? AND tx_hash = ? AND id <> ?),
		       EXISTS (SELECT 1 FROM dispatches WHERE chain_id = ? AND sender = ? AND nonce = ? AND active = 1 AND review_id <> ?)
		    OR EXISTS (SELECT 1 FROM call_actions WHERE chain_id = ? AND sender = ? AND nonce = ? AND active = 1 AND id <> ?)
	`, uint64(chainID), hash[:], reviewID, uint64(chainID), hash[:], callID,
		uint64(chainID), sender[:], nonceBytes(nonce), reviewID, uint64(chainID), sender[:], nonceBytes(nonce), callID).Scan(&claimed, &busy); err != nil {
		return err
	}
	switch {
	case claimed:
		return execution.ErrTxClaimed
	case busy:
		return execution.ErrDispatchBusy
	}
	return nil
}

// GetCallAction reads one call action, or returns an error that matches both
// store.ErrNotFound and execution.ErrNoCallAction.
func (s *Store) GetCallAction(ctx context.Context, id string) (CallAction, error) {
	a, err := scanCallAction(s.db.QueryRowContext(ctx, `SELECT `+callActionColumns+` FROM call_actions WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return CallAction{}, fmt.Errorf("%w: %w", store.ErrNotFound, execution.ErrNoCallAction)
	}
	return a, err
}

// ListCallActions returns every call action, newest first.
func (s *Store) ListCallActions(ctx context.Context) ([]CallAction, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+callActionColumns+` FROM call_actions ORDER BY created_at_ms DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CallAction
	for rows.Next() {
		a, err := scanCallAction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ApplyCallAction replaces before with after. The stored row must equal before, and the
// update matches on before.UpdatedAtMs. The identity fields never change, an operation ID
// is set at most once, and UpdatedAtMs never moves back. A stale before or a changed
// identity returns execution.ErrReviewChanged. A closed call action that becomes active
// again follows reviveBlocked.
func (s *Store) ApplyCallAction(ctx context.Context, before, after CallAction) error {
	if !validCallAction(after) {
		return ErrInvalidCallAction
	}
	if before.ID != after.ID || before.ChainID != after.ChainID || before.Sender != after.Sender ||
		before.Nonce != after.Nonce || before.Kind != after.Kind || before.GrantID != after.GrantID ||
		before.SequenceID != after.SequenceID || before.StepIndex != after.StepIndex ||
		before.CreatedAtMs != after.CreatedAtMs || after.UpdatedAtMs < before.UpdatedAtMs ||
		(before.OperationID != "" && before.OperationID != after.OperationID) {
		return execution.ErrReviewChanged
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stored, err := scanCallAction(tx.QueryRowContext(ctx, `SELECT `+callActionColumns+` FROM call_actions WHERE id = ?`, before.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return execution.ErrReviewChanged
	}
	if err != nil {
		return err
	}
	if !sameCallAction(stored, before) {
		return execution.ErrReviewChanged
	}
	if after.Active && !stored.Active {
		if err := reviveBlocked(ctx, tx, after.ChainID, after.Sender, after.Nonce, after.TxHash, "", after.ID); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE call_actions SET state = ?, active = ?, watch_until_ms = ?, operation_id = ?, tx_hash = ?,
		                        snapshot = ?, updated_at_ms = ?
		WHERE id = ? AND updated_at_ms = ?
	`, after.State, after.Active, after.WatchUntilMs, nullString(after.OperationID), txHashValue(after.TxHash),
		after.Snapshot, after.UpdatedAtMs, before.ID, before.UpdatedAtMs)
	if err := requireExecutionRow(res, err); err != nil {
		return err
	}
	return tx.Commit()
}

// ActiveCallActionIDs returns the call actions that still need tracking: the active ones,
// and the closed ones whose nonce watch lasts past nowMs.
func (s *Store) ActiveCallActionIDs(ctx context.Context, nowMs int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id FROM call_actions WHERE active = 1 OR watch_until_ms > ? ORDER BY created_at_ms, id
	`, nowMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// CallActionForOperation returns the call action bound to a wallet operation, or
// store.ErrNotFound.
func (s *Store) CallActionForOperation(ctx context.Context, operationID string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM call_actions WHERE operation_id = ?`, operationID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", store.ErrNotFound
	}
	return id, err
}

const callActionColumns = `id, chain_id, sender, nonce, kind, grant_id, sequence_id, step_index, state, active,
	watch_until_ms, operation_id, tx_hash, snapshot, created_at_ms, updated_at_ms`

func scanCallAction(sc rowScanner) (CallAction, error) {
	var (
		a                                CallAction
		chainID                          uint64
		sender, nonce, txHash            []byte
		kind                             string
		grantID, sequenceID, operationID sql.NullString
		stepIndex                        sql.NullInt64
	)
	if err := sc.Scan(&a.ID, &chainID, &sender, &nonce, &kind, &grantID, &sequenceID, &stepIndex, &a.State,
		&a.Active, &a.WatchUntilMs, &operationID, &txHash, &a.Snapshot, &a.CreatedAtMs, &a.UpdatedAtMs); err != nil {
		return CallAction{}, err
	}
	if len(sender) != 20 || len(nonce) != 8 || (txHash != nil && len(txHash) != 32) {
		return CallAction{}, ErrInvalidCallAction
	}
	a.ChainID, a.Kind = core.ChainID(chainID), CallActionKind(kind)
	a.Sender = core.Address(sender)
	a.Nonce = binary.BigEndian.Uint64(nonce)
	a.GrantID, a.SequenceID, a.OperationID = grantID.String, sequenceID.String, operationID.String
	a.StepIndex = int(stepIndex.Int64)
	if txHash != nil {
		a.TxHash = [32]byte(txHash)
	}
	return a, nil
}

func sameCallAction(a, b CallAction) bool {
	return a.ID == b.ID && a.ChainID == b.ChainID && a.Sender == b.Sender && a.Nonce == b.Nonce && a.Kind == b.Kind &&
		a.GrantID == b.GrantID && a.SequenceID == b.SequenceID && a.StepIndex == b.StepIndex && a.State == b.State &&
		a.Active == b.Active && a.WatchUntilMs == b.WatchUntilMs && a.OperationID == b.OperationID &&
		a.TxHash == b.TxHash && a.CreatedAtMs == b.CreatedAtMs && a.UpdatedAtMs == b.UpdatedAtMs &&
		bytes.Equal(a.Snapshot, b.Snapshot)
}

func nullString(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func stepIndexValue(a CallAction) any {
	if a.SequenceID == "" {
		return nil
	}
	return a.StepIndex
}

func txHashValue(h [32]byte) any {
	if h == ([32]byte{}) {
		return nil
	}
	return h[:]
}
