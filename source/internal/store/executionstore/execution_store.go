package executionstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/execution"
	"accesslayer/internal/record"
	"accesslayer/internal/store"
)

var _ execution.Store = (*Store)(nil)

func (s *Store) SaveExecutionReview(ctx context.Context, review execution.Review) error {
	if review.ID == "" || len(review.Members) == 0 || review.RiskHash() == ([32]byte{}) {
		return execution.ErrReviewChanged
	}
	data, err := json.Marshal(review)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO reviews(id, snapshot) VALUES (?, ?)`, review.ID, data); err != nil {
		return err
	}
	for _, member := range review.Members {
		r := member.Record
		var previous record.Snapshot
		var stored []byte
		err := tx.QueryRowContext(ctx, `SELECT snapshot FROM records WHERE id = ?`, r.ID).Scan(&stored)
		if err == nil {
			if err := json.Unmarshal(stored, &previous); err != nil {
				return err
			}
			// A fresh review may replace an earlier one of the same payment
			// that was never sent (IsBatchEligible: ready, sign mode, no
			// dispatch). Its payload may differ: a swap's quote, minimum and
			// deadline change every block. The earlier review can no longer
			// dispatch, because BeginExecution requires its own review_id here.
			old, restoreErr := record.Restore(previous)
			if restoreErr != nil || !record.IsBatchEligible(old) || previous.Identity != r.Identity ||
				previous.Revision != r.Revision || previous.Payment != r.Payment {
				return execution.ErrReviewChanged
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		data, err := json.Marshal(r)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO records(id, review_id, snapshot) VALUES (?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET review_id = excluded.review_id, snapshot = excluded.snapshot
		`, r.ID, review.ID, data); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) GetExecutionReview(ctx context.Context, id string) (execution.Review, error) {
	var review execution.Review
	err := scanExecutionJSON(s.db.QueryRowContext(ctx, `SELECT snapshot FROM reviews WHERE id = ?`, id), &review)
	return review, err
}

func (s *Store) ConfirmExecutionReview(ctx context.Context, id string, riskHash [32]byte, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var review execution.Review
	if err := scanExecutionJSON(tx.QueryRowContext(ctx, `SELECT snapshot FROM reviews WHERE id = ?`, id), &review); err != nil {
		return err
	}
	if riskHash == ([32]byte{}) || riskHash != review.RiskHash() {
		return execution.ErrReviewChanged
	}
	if review.Expired(now) {
		return execution.ErrReviewExpired
	}
	if err := checkActiveReview(ctx, tx, review); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO confirmations(review_id, risk_hash, confirmed_at_ms)
		VALUES (?, ?, ?) ON CONFLICT DO NOTHING
	`, id, riskHash[:], now.UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) BeginExecution(ctx context.Context, dispatch execution.Dispatch, now time.Time) error {
	review := dispatch.Review
	if review.Expired(now) || dispatch.Version != 1 || !dispatch.StartedAt.Equal(now) ||
		len(dispatch.Records) == 0 || len(dispatch.Records) != len(review.Members) ||
		len(dispatch.Records) != len(dispatch.Attempts) {
		return execution.ErrReviewExpired
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var confirmed []byte
	err = tx.QueryRowContext(ctx, `
		SELECT risk_hash FROM confirmations WHERE review_id = ? AND confirmed_at_ms <= ?
	`, review.ID, now.UnixMilli()).Scan(&confirmed)
	if errors.Is(err, sql.ErrNoRows) {
		return execution.ErrReviewChanged
	}
	if err != nil {
		return err
	}
	if len(confirmed) != 32 || [32]byte(confirmed) != review.RiskHash() {
		return execution.ErrReviewChanged
	}
	if err := checkActiveReview(ctx, tx, review); err != nil {
		return err
	}
	p := review.Payload
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM dispatches WHERE review_id = ?)`, review.ID).Scan(&exists); err != nil {
		return err
	}
	busy, err := nonceBusy(ctx, tx, p.ChainID, p.From, review.Nonce)
	if err != nil {
		return err
	}
	if exists || busy {
		return execution.ErrDispatchBusy
	}

	data, err := json.Marshal(dispatch)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO dispatches(review_id, chain_id, sender, nonce, version, active, snapshot)
		VALUES (?, ?, ?, ?, 1, 1, ?)
	`, review.ID, uint64(p.ChainID), p.From[:], nonceBytes(review.Nonce), data); err != nil {
		return err
	}
	if err := writeExecutionMembers(ctx, tx, dispatch, true); err != nil {
		return err
	}
	return tx.Commit()
}

// IsReviewConfirmed reports whether the stored review has an explicit confirmation matching
// riskHash at or before now.
func (s *Store) IsReviewConfirmed(ctx context.Context, id string, riskHash [32]byte, now time.Time) (bool, error) {
	var confirmed []byte
	err := s.db.QueryRowContext(ctx, `
		SELECT risk_hash FROM confirmations WHERE review_id = ? AND confirmed_at_ms <= ?
	`, id, now.UnixMilli()).Scan(&confirmed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return len(confirmed) == 32 && [32]byte(confirmed) == riskHash, nil
}

func checkActiveReview(ctx context.Context, tx *sql.Tx, review execution.Review) error {
	for _, member := range review.Members {
		if member.IntentID == "" {
			return execution.ErrReviewChanged
		}
		var current []byte
		err := tx.QueryRowContext(ctx, `
			SELECT d.evidence FROM drafts d JOIN turns t ON t.id = d.turn_id
			WHERE d.id = ? AND d.discarded = 0 AND t.tainted = 0 AND t.state = 'proposed'
			AND NOT EXISTS (SELECT 1 FROM grant_dispatch_keys WHERE dispatch_key = 'record:' || d.id)
		`, member.IntentID).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !bytes.Equal(current, member.Evidence[:])) {
			return execution.ErrReviewChanged
		}
		if err != nil {
			return err
		}
		var currentRec record.Snapshot
		err = scanExecutionJSON(tx.QueryRowContext(ctx, `
			SELECT snapshot FROM records WHERE id = ? AND review_id = ?
		`, member.Record.ID, review.ID), &currentRec)
		if errors.Is(err, store.ErrNotFound) || (err == nil && currentRec != member.Record) {
			return execution.ErrReviewChanged
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) GetExecution(ctx context.Context, id string) (execution.Dispatch, error) {
	var dispatch execution.Dispatch
	err := scanExecutionJSON(s.db.QueryRowContext(ctx, `SELECT snapshot FROM dispatches WHERE review_id = ?`, id), &dispatch)
	if err == nil && (len(dispatch.Records) == 0 || len(dispatch.Attempts) != len(dispatch.Records)) {
		err = execution.ErrReviewChanged
	}
	return dispatch, err
}

func (s *Store) ApplyExecution(ctx context.Context, before, after execution.Dispatch, receipt *execution.Receipt) error {
	return s.applyExecution(ctx, before, after, receipt, nil)
}

// CloseExecution writes after, a dispatch that no longer tracks, and its nonce watch in
// one transaction, so no crash leaves a closed payment without its watch.
func (s *Store) CloseExecution(ctx context.Context, before, after execution.Dispatch, untilMs int64) error {
	if untilMs < 0 {
		return execution.ErrReviewChanged
	}
	return s.applyExecution(ctx, before, after, nil, &untilMs)
}

// applyExecution writes after over before. A nil watch keeps the stored watch of a
// dispatch that does not track, and any dispatch that tracks has none.
func (s *Store) applyExecution(ctx context.Context, before, after execution.Dispatch, receipt *execution.Receipt, watch *int64) error {
	if before.Review.ID != after.Review.ID || before.Review.RiskHash() != after.Review.RiskHash() ||
		before.Version+1 != after.Version || len(after.Records) == 0 || len(after.Records) != len(after.Attempts) {
		return execution.ErrReviewChanged
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var (
		persisted  []byte
		wasActive  bool
		watchUntil int64
	)
	if err := tx.QueryRowContext(ctx, `SELECT snapshot, active, watch_until_ms FROM dispatches WHERE review_id = ? AND version = ?`,
		before.Review.ID, before.Version).Scan(&persisted, &wasActive, &watchUntil); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return execution.ErrReviewChanged
		}
		return err
	}
	proposedBefore, err := json.Marshal(before)
	if err != nil || !bytes.Equal(persisted, proposedBefore) || len(before.Records) != len(after.Records) ||
		len(before.Attempts) != len(after.Attempts) {
		return execution.ErrReviewChanged
	}
	for i, r := range after.Records {
		old, oldAttempt, nextAttempt := before.Records[i], before.Attempts[i], after.Attempts[i]
		if old.Identity != r.Identity || old.Revision != r.Revision || old.Payment != r.Payment ||
			old.BatchID != r.BatchID || old.PayloadHash != r.PayloadHash || old.Mode != r.Mode ||
			oldAttempt.ID != nextAttempt.ID || oldAttempt.Mode != nextAttempt.Mode ||
			oldAttempt.PayloadHash != nextAttempt.PayloadHash || oldAttempt.RiskHash != nextAttempt.RiskHash {
			return execution.ErrReviewChanged
		}
	}
	data, err := json.Marshal(after)
	if err != nil {
		return err
	}
	first, err := attempt.Restore(after.Attempts[0])
	if err != nil {
		return err
	}
	active := first.Tracking() && after.Attempts[0].State != attempt.Dropped
	switch {
	case active && watch != nil:
		return execution.ErrReviewChanged
	case active:
		watchUntil = 0
	case watch != nil:
		watchUntil = *watch
	}
	if active && !wasActive {
		p := after.Review.Payload
		if err := reviveBlocked(ctx, tx, p.ChainID, p.From, after.Review.Nonce, after.Attempts[0].TxHash, after.Review.ID, ""); err != nil {
			return err
		}
	}
	if after.Observation != nil {
		chainID, hash := uint64(after.Review.Payload.ChainID), after.Observation.TxHash
		claim, err := tx.ExecContext(ctx, `
			INSERT INTO dispatch_transaction_claims (chain_id, tx_hash, review_id)
			VALUES (?, ?, ?)
			ON CONFLICT (chain_id, tx_hash) DO UPDATE SET review_id = excluded.review_id
			WHERE dispatch_transaction_claims.review_id = excluded.review_id
		`, chainID, hash[:], after.Review.ID)
		if err := requireExecutionRow(claim, err); err != nil {
			return err
		}
	}
	// A dispatch that becomes active again (its payload landed after a rejection) ends
	// its nonce watch, so the old deadline cannot list it again once it settles.
	res, err := tx.ExecContext(ctx, `
		UPDATE dispatches SET snapshot = ?, version = ?, active = ?, watch_until_ms = ?
		WHERE review_id = ? AND version = ?
	`, data, after.Version, active, watchUntil, after.Review.ID, before.Version)
	if err != nil {
		return err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return execution.ErrReviewChanged
	}
	if err := writeExecutionMembers(ctx, tx, after, false); err != nil {
		return err
	}
	if before.Observation != nil && before.Observation.BlockNumber != 0 &&
		(after.Observation == nil || after.Observation.BlockHash != before.Observation.BlockHash) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM receipts WHERE review_id = ?`, after.Review.ID); err != nil {
			return err
		}
	}
	if receipt != nil {
		if err := writeExecutionReceipt(ctx, tx, after, *receipt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func writeExecutionMembers(ctx context.Context, tx *sql.Tx, d execution.Dispatch, begin bool) error {
	for i, r := range d.Records {
		a := d.Attempts[i]
		if _, err := record.Restore(r); err != nil {
			return err
		}
		if _, err := attempt.Restore(a); err != nil || a.RecordID != r.ID || a.Revision != r.Revision {
			return execution.ErrReviewChanged
		}
		rd, err := json.Marshal(r)
		if err != nil {
			return err
		}
		ad, err := json.Marshal(a)
		if err != nil {
			return err
		}
		if begin {
			_, err = tx.ExecContext(ctx, `INSERT INTO attempts(id, review_id, record_id, snapshot) VALUES (?, ?, ?, ?)`,
				a.ID, d.Review.ID, r.ID, ad)
		} else {
			res, updateErr := tx.ExecContext(ctx, `UPDATE attempts SET snapshot = ? WHERE id = ? AND review_id = ?`,
				ad, a.ID, d.Review.ID)
			err = requireExecutionRow(res, updateErr)
		}
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE records SET snapshot = ? WHERE id = ? AND review_id = ?`, rd, r.ID, d.Review.ID)
		if err := requireExecutionRow(res, err); err != nil {
			return err
		}
	}
	return nil
}

func requireExecutionRow(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return execution.ErrReviewChanged
	}
	return nil
}

func writeExecutionReceipt(ctx context.Context, tx *sql.Tx, dispatch execution.Dispatch, receipt execution.Receipt) error {
	data, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	chainID, hash := uint64(receipt.ChainID), receipt.Observation.TxHash
	for _, r := range dispatch.Records {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO receipts(chain_id, tx_hash, record_id, review_id, snapshot) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (chain_id, tx_hash, record_id) DO UPDATE SET snapshot = excluded.snapshot
		`, chainID, hash[:], r.ID, dispatch.Review.ID, data); err != nil {
			return err
		}
		if receipt.Observation.Status != observe.Succeeded || len(receipt.LogFindings) > 0 {
			continue
		}
		payment, err := json.Marshal(r.Payment)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO ledger(chain_id, tx_hash, record_id, payment) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING
		`, chainID, hash[:], r.ID, payment); err != nil {
			return err
		}
	}
	return nil
}

func scanExecutionJSON(sc rowScanner, value any) error {
	var data []byte
	if err := sc.Scan(&data); errors.Is(err, sql.ErrNoRows) {
		return store.ErrNotFound
	} else if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

// ActiveExecutionIDs returns persisted dispatches that still require observation.
func (s *Store) ActiveExecutionIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT review_id FROM dispatches WHERE active = 1 ORDER BY review_id`)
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

// WatchedExecutionIDs returns closed dispatches whose nonce watch lasts past nowMs.
// ActiveExecutionIDs never lists them.
func (s *Store) WatchedExecutionIDs(ctx context.Context, nowMs int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT review_id FROM dispatches WHERE active = 0 AND watch_until_ms > ? ORDER BY review_id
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

func (s *Store) BindExecutionOperation(ctx context.Context, reviewID, operationID string) error {
	if operationID == "" {
		return execution.ErrReviewChanged
	}
	return requireExecutionRow(s.db.ExecContext(ctx, `
		UPDATE dispatches SET wallet_operation_id = ?
		WHERE review_id = ? AND wallet_operation_id IS NULL AND active = 1
	`, operationID, reviewID))
}

func (s *Store) ExecutionForOperation(ctx context.Context, operationID string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT review_id FROM dispatches WHERE wallet_operation_id = ?`, operationID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", store.ErrNotFound
	}
	return id, err
}
