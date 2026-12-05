package executionstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"accesslayer/internal/attempt"
	"accesslayer/internal/core"
	"accesslayer/internal/session"
)

// revokePendingStates lists the attempt states in which a disable_grant call action
// counts as in-flight or already landed on chain, blocking any further spend under
// that grant. Shared by StageTransaction and app.grantRevokes via IsRevokePendingState.
var revokePendingStates = []attempt.State{
	attempt.Dispatching,
	attempt.Unknown,
	attempt.Submitted,
	attempt.Included,
	attempt.Confirmed,
	attempt.Final,
}

// IsRevokePendingState reports whether state counts as an in-flight or landed grant revoke.
func IsRevokePendingState(state attempt.State) bool {
	return slices.Contains(revokePendingStates, state)
}

var (
	revokePendingQuery = `
		SELECT 1 FROM call_actions
		WHERE kind = 'disable_grant' AND grant_id = ?
		  AND state IN (` + strings.TrimSuffix(strings.Repeat("?,", len(revokePendingStates)), ",") + `)
		LIMIT 1
	`
)

var _ session.NonceStore = (*Store)(nil)

type nonceQueries interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (s *Store) LoadNonceState(ctx context.Context, chainID core.ChainID, signer core.Address) (session.NonceState, error) {
	return loadNonceState(ctx, s.db, chainID, signer)
}

func loadNonceState(ctx context.Context, db nonceQueries, chainID core.ChainID, signer core.Address) (session.NonceState, error) {
	state := session.NonceState{ChainID: chainID, Signer: signer}
	if err := chainID.Validate(); err != nil {
		return state, err
	}
	if signer.IsZero() {
		return state, session.ErrInvalidRequest
	}

	rows, err := db.QueryContext(ctx, `
		SELECT n.next_nonce, p.nonce, p.tx_hash, p.signed_transaction, p.acknowledged
		FROM grant_nonces n LEFT JOIN grant_pending_transactions p USING (chain_id, signer)
		WHERE n.chain_id = ? AND n.signer = ? ORDER BY p.nonce
	`, uint64(chainID), signer[:])
	if err != nil {
		return state, err
	}
	defer rows.Close()
	for rows.Next() {
		var watermark, nonce, hash, data []byte
		var ack sql.NullBool
		if err := rows.Scan(&watermark, &nonce, &hash, &data, &ack); err != nil {
			return state, err
		}
		if len(watermark) != 8 {
			return state, session.ErrInvalidRequest
		}
		state.NextNonce = binary.BigEndian.Uint64(watermark)
		if !ack.Valid {
			continue
		}
		var pending session.PendingTx
		if err := json.Unmarshal(data, &pending); err != nil {
			return state, err
		}
		if len(nonce) != 8 || len(hash) != 32 || pending.Nonce != binary.BigEndian.Uint64(nonce) ||
			pending.TxHash != [32]byte(hash) || pending.ChainID != chainID || pending.Signer != signer ||
			pending.Nonce >= state.NextNonce {
			return state, session.ErrInvalidRequest
		}
		pending.Acknowledged = ack.Bool
		state.Pending = append(state.Pending, pending)
	}
	return state, rows.Err()
}

func (s *Store) StageTransaction(ctx context.Context, pending session.PendingTx, latestOnchain uint64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	state, err := loadNonceState(ctx, tx, pending.ChainID, pending.Signer)
	if err != nil {
		return err
	}
	if err := state.CheckStage(pending, latestOnchain); err != nil {
		return err
	}
	for _, grantID := range pending.GrantIDs {
		if grantID == "" {
			continue
		}
		args := make([]any, 0, 1+len(revokePendingStates))
		args = append(args, grantID)
		for _, st := range revokePendingStates {
			args = append(args, string(st))
		}
		var revoking int
		err := tx.QueryRowContext(ctx, revokePendingQuery, args...).Scan(&revoking)
		if err == nil {
			return session.ErrGrantRevoking
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if pending.IntentEvidence != ([32]byte{}) {
		var proof []byte
		err := tx.QueryRowContext(ctx, `
			SELECT d.evidence FROM drafts d JOIN turns t ON t.id = d.turn_id
			WHERE d.id = ? AND d.discarded = 0 AND t.tainted = 0 AND t.state = 'proposed'
			AND NOT EXISTS (SELECT 1 FROM attempts WHERE record_id = d.id)
			AND NOT EXISTS (SELECT 1 FROM grant_dispatch_keys WHERE dispatch_key = 'record:' || d.id)
		`, pending.RecordID).Scan(&proof)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !bytes.Equal(proof, pending.IntentEvidence[:])) {
			return session.ErrAlreadyDispatched
		}
		if err != nil {
			return err
		}
	}
	data, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, insertNonceWatermark, uint64(pending.ChainID), pending.Signer[:], nonceBytes(pending.Nonce+1)); err != nil {
		return err
	}
	for _, key := range pending.DispatchKeys {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO grant_dispatch_keys (chain_id, signer, dispatch_key)
			VALUES (?, ?, ?) ON CONFLICT DO NOTHING
		`, uint64(pending.ChainID), pending.Signer[:], key)
		if err != nil {
			return err
		}
		if count, err := res.RowsAffected(); err != nil {
			return err
		} else if count != 1 {
			return session.ErrAlreadyDispatched
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO grant_pending_transactions (chain_id, signer, nonce, tx_hash, signed_transaction)
		VALUES (?, ?, ?, ?, ?)
	`, uint64(pending.ChainID), pending.Signer[:], nonceBytes(pending.Nonce), pending.TxHash[:], data); err != nil {
		return err
	}
	return tx.Commit()
}

// DraftGrantPayments lists the staged grant transactions that pay a draft: those that carry
// the draft's evidence. A scheduled payment carries none. Acknowledged says whether a node
// acknowledged the broadcast.
func (s *Store) DraftGrantPayments(ctx context.Context) ([]session.PendingTx, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT signed_transaction, acknowledged FROM grant_pending_transactions ORDER BY chain_id, signer, nonce
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []session.PendingTx
	for rows.Next() {
		var data []byte
		var ack bool
		if err := rows.Scan(&data, &ack); err != nil {
			return nil, err
		}
		var pending session.PendingTx
		if err := json.Unmarshal(data, &pending); err != nil {
			return nil, err
		}
		pending.Acknowledged = ack
		if pending.IntentEvidence != ([32]byte{}) && pending.RecordID != "" {
			out = append(out, pending)
		}
	}
	return out, rows.Err()
}

func (s *Store) HasDispatchKey(ctx context.Context, chainID core.ChainID, signer core.Address, key string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM grant_dispatch_keys WHERE chain_id = ? AND signer = ? AND dispatch_key = ?)
	`, uint64(chainID), signer[:], key).Scan(&exists)
	return exists, err
}

func (s *Store) AcknowledgeTransaction(ctx context.Context, chainID core.ChainID, signer core.Address, nonce uint64, hash [32]byte) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var storedHash []byte
	err = tx.QueryRowContext(ctx, `
		SELECT tx_hash FROM grant_pending_transactions
		WHERE chain_id = ? AND signer = ? AND nonce = ?
	`, uint64(chainID), signer[:], nonceBytes(nonce)).Scan(&storedHash)
	if errors.Is(err, sql.ErrNoRows) {
		var next []byte
		err = tx.QueryRowContext(ctx, `
			SELECT next_nonce FROM grant_nonces WHERE chain_id = ? AND signer = ?
		`, uint64(chainID), signer[:]).Scan(&next)
		if err == nil && len(next) == 8 && nonce < binary.BigEndian.Uint64(next) {
			return nil
		}
		return session.ErrInvalidRequest
	}
	if err != nil {
		return err
	}
	if len(storedHash) != 32 || [32]byte(storedHash) != hash {
		return session.ErrInvalidRequest
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE grant_pending_transactions SET acknowledged = 1
		WHERE chain_id = ? AND signer = ? AND nonce = ?
	`, uint64(chainID), signer[:], nonceBytes(nonce)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) MarkConfirmed(ctx context.Context, chainID core.ChainID, signer core.Address, latestOnchain uint64) error {
	if err := chainID.Validate(); err != nil {
		return err
	}
	if signer.IsZero() {
		return session.ErrInvalidRequest
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, insertNonceWatermark, uint64(chainID), signer[:], nonceBytes(latestOnchain)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM grant_pending_transactions WHERE chain_id = ? AND signer = ? AND nonce < ?
	`, uint64(chainID), signer[:], nonceBytes(latestOnchain)); err != nil {
		return err
	}
	return tx.Commit()
}

const insertNonceWatermark = `
	INSERT INTO grant_nonces (chain_id, signer, next_nonce) VALUES (?, ?, ?)
	ON CONFLICT (chain_id, signer) DO UPDATE SET next_nonce = max(next_nonce, excluded.next_nonce)
`

func nonceBytes(nonce uint64) []byte {
	return binary.BigEndian.AppendUint64(nil, nonce)
}

// EnsureSessionDelegate creates or loads a key and registers its reference
// under the same flock used by startup orphan cleanup.
func (s *Store) EnsureSessionDelegate(ctx context.Context, keys *session.KeyManager, chainID core.ChainID, owner core.Address) (core.Address, error) {
	ref := session.SessionSecretRef(chainID, owner)
	var signer core.Address
	err := s.Locker().WithLock(ctx, func() error {
		var storedSigner []byte
		err := s.db.QueryRowContext(ctx, `
			SELECT signer FROM session_delegates WHERE chain_id = ? AND owner = ? AND secret_ref = ?
		`, uint64(chainID), owner[:], ref).Scan(&storedSigner)
		if err == nil {
			signer, err = keys.AddressWithRef(ctx, chainID, owner, ref)
			if err != nil {
				return err
			}
			if len(storedSigner) != 20 || signer != core.Address(storedSigner) {
				return session.ErrCorruptKey
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		addr, created, err := keys.CreateOrLoad(ctx, chainID, owner)
		if err != nil {
			return err
		}
		_, err = s.db.ExecContext(ctx, `
			INSERT INTO session_delegates (chain_id, owner, signer, secret_ref) VALUES (?, ?, ?, ?)
		`, uint64(chainID), owner[:], addr[:], ref)
		if err != nil && created {
			_ = keys.DeleteWithRef(context.WithoutCancel(ctx), chainID, owner, ref)
		}
		signer = addr
		return err
	})
	if err != nil {
		return core.Address{}, err
	}
	return signer, nil
}
