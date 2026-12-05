package executionstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"accesslayer/internal/core"
	"accesslayer/internal/grants"
)

type StoredGrant struct {
	Grant    grants.VerifiedGrant
	RiskHash [32]byte
}

// SaveVerifiedGrant stores the verified wallet result and the local approval
// that authorized it. The owner and delegate must match a registered key.
func (s *Store) SaveVerifiedGrant(ctx context.Context, saved StoredGrant) error {
	return saveVerifiedGrant(ctx, s.db, saved)
}

type grantWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func saveVerifiedGrant(ctx context.Context, db grantWriter, saved StoredGrant) error {
	g := saved.Grant
	if g.ID == "" || saved.RiskHash == ([32]byte{}) || g.DelegationHash == ([32]byte{}) ||
		g.DelegationHash != g.Delegation.Hash() {
		return grants.ErrInvalidGrant
	}
	if err := g.ChainID.Validate(); err != nil {
		return err
	}
	if err := g.Grant.Check(); err != nil {
		return err
	}
	data, err := json.Marshal(g)
	if err != nil {
		return err
	}
	res, err := db.ExecContext(ctx, `
		INSERT INTO grants(id, chain_id, owner, delegate, delegation_hash, risk_hash, snapshot)
		SELECT ?, chain_id, owner, signer, ?, ?, ? FROM session_delegates
		WHERE chain_id = ? AND owner = ? AND signer = ?
	`, g.ID, g.DelegationHash[:], saved.RiskHash[:], data, uint64(g.ChainID), g.Grant.Owner[:], g.Grant.Session[:])
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return grants.ErrInvalidGrant
	}
	return nil
}

func (s *Store) ListVerifiedGrants(ctx context.Context, chainID core.ChainID, owner core.Address) ([]StoredGrant, error) {
	if err := chainID.Validate(); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT snapshot, risk_hash FROM grants WHERE chain_id = ? AND owner = ? ORDER BY id
	`, uint64(chainID), owner[:])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredGrant
	for rows.Next() {
		var saved StoredGrant
		var data, hash []byte
		if err := rows.Scan(&data, &hash); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &saved.Grant); err != nil {
			return nil, err
		}
		if len(hash) != len(saved.RiskHash) || saved.Grant.ChainID != chainID || saved.Grant.Grant.Owner != owner {
			return nil, grants.ErrInvalidGrant
		}
		saved.RiskHash = [32]byte(hash)
		out = append(out, saved)
	}
	return out, rows.Err()
}

func (s *Store) PrivateExecutionNote(ctx context.Context, recordID string) (string, error) {
	var note string
	err := s.db.QueryRowContext(ctx, `SELECT text FROM private_notes WHERE record_id = ?`, recordID).Scan(&note)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return note, err
}

func (s *Store) SetPrivateExecutionNote(ctx context.Context, recordID, note string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO private_notes(record_id, text) VALUES (?, ?)
		ON CONFLICT (record_id) DO UPDATE SET text = excluded.text
	`, recordID, note)
	return err
}
