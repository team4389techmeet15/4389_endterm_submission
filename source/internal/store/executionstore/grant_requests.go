package executionstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/core"
	"accesslayer/internal/grants"
	"accesslayer/internal/store"
)

const (
	GrantWaiting  = "waiting"
	GrantReturned = "returned"
	GrantRejected = "rejected"
	GrantError    = "error"
	GrantVerified = "verified"
)

type GrantRequest struct {
	OperationID string
	ExpiresAtMs int64
	Status      string
	Approval    GrantApproval
	Returned    json.RawMessage
}

type GrantApproval struct {
	Grant    build.Grant
	RiskHash [32]byte
}

type GrantResult struct {
	OperationID string
	Status      string
	ChainID     core.ChainID
	Owner       core.Address
	Returned    json.RawMessage
}

func (s *Store) BindGrantRequest(ctx context.Context, rpc store.RPCProfile, request GrantRequest) error {
	approval := request.Approval
	if request.OperationID == "" || request.ExpiresAtMs <= 0 || approval.RiskHash == ([32]byte{}) {
		return grants.ErrInvalidGrant
	}
	if err := approval.Grant.Check(); err != nil {
		return err
	}
	data, err := json.Marshal(approval)
	if err != nil {
		return err
	}
	owner := approval.Grant.Owner
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO grant_requests(operation_id, chain_id, owner, rpc_profile_id,
		    rpc_profile_updated_at_ms, expires_at_ms, snapshot, status)
		SELECT ?, p.chain_id, ?, p.id, p.updated_at_ms, ?, ?, 'waiting'
		FROM settings AS s JOIN rpc_profiles AS p ON s.active_rpc_id = p.id
		JOIN wallet_state AS w ON w.reported_chain_id = p.chain_id
		WHERE s.id = 1 AND w.id = 1 AND w.source = 'bridge' AND w.address = ?
		    AND p.id = ? AND p.updated_at_ms = ? AND p.chain_id = ?
	`, request.OperationID, owner[:], request.ExpiresAtMs, data, owner.Checksum(), rpc.ID, rpc.UpdatedAtMs, uint64(rpc.ChainID))
	return changedGrantRequest(res, err)
}

func (s *Store) RememberGrantResult(ctx context.Context, result GrantResult, nowMs int64) error {
	switch result.Status {
	case GrantReturned:
		if len(result.Returned) == 0 || len(result.Returned) > 24576 || !json.Valid(result.Returned) {
			return grants.ErrInvalidGrant
		}
		res, err := s.db.ExecContext(ctx, `
			UPDATE grant_requests SET status = 'returned', result = ?
			WHERE operation_id = ? AND status = 'waiting' AND expires_at_ms >= ?
			    AND chain_id = ? AND owner = ?
		`, []byte(result.Returned), result.OperationID, nowMs, uint64(result.ChainID), result.Owner[:])
		return changedGrantRequest(res, err)
	case GrantRejected, GrantError:
		res, err := s.db.ExecContext(ctx, `
			UPDATE grant_requests SET status = ?
			WHERE operation_id = ? AND status = 'waiting' AND expires_at_ms >= ?
		`, result.Status, result.OperationID, nowMs)
		return changedGrantRequest(res, err)
	default:
		return grants.ErrInvalidGrant
	}
}

func (s *Store) GetGrantRequest(ctx context.Context, rpc store.RPCProfile, owner core.Address, id string) (GrantRequest, error) {
	return scanGrantRequest(s.db.QueryRowContext(ctx, `
		SELECT operation_id, expires_at_ms, status, snapshot, result
		FROM grant_requests WHERE operation_id = ? AND chain_id = ? AND owner = ?
		    AND rpc_profile_id = ? AND rpc_profile_updated_at_ms = ?
	`, id, uint64(rpc.ChainID), owner[:], rpc.ID, rpc.UpdatedAtMs))
}

// GrantRequestByID returns the grant request of a wallet operation, under whatever wallet
// and RPC profile it was made. The disclosure record reads it to show the addresses that
// the request's mandate entries name as handles.
func (s *Store) GrantRequestByID(ctx context.Context, id string) (GrantRequest, error) {
	return scanGrantRequest(s.db.QueryRowContext(ctx, `
		SELECT operation_id, expires_at_ms, status, snapshot, result FROM grant_requests WHERE operation_id = ?
	`, id))
}

func scanGrantRequest(row *sql.Row) (GrantRequest, error) {
	var request GrantRequest
	var snapshot, raw []byte
	err := row.Scan(&request.OperationID, &request.ExpiresAtMs, &request.Status, &snapshot, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return GrantRequest{}, store.ErrNotFound
	}
	if err != nil {
		return GrantRequest{}, err
	}
	if err := json.Unmarshal(snapshot, &request.Approval); err != nil {
		return GrantRequest{}, err
	}
	request.Returned = raw
	return request, nil
}

func (s *Store) ListPendingGrantRequests(ctx context.Context, rpc store.RPCProfile, owner core.Address, nowMs int64) ([]GrantRequest, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT operation_id, expires_at_ms, status FROM grant_requests
		WHERE chain_id = ? AND owner = ? AND rpc_profile_id = ? AND rpc_profile_updated_at_ms = ?
		    AND (status = 'returned' OR (status = 'waiting' AND expires_at_ms >= ?))
		ORDER BY expires_at_ms, operation_id
	`, uint64(rpc.ChainID), owner[:], rpc.ID, rpc.UpdatedAtMs, nowMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var requests []GrantRequest
	for rows.Next() {
		var request GrantRequest
		if err := rows.Scan(&request.OperationID, &request.ExpiresAtMs, &request.Status); err != nil {
			return nil, err
		}
		requests = append(requests, request)
	}
	return requests, rows.Err()
}

func (s *Store) FinalizeGrantRequest(ctx context.Context, rpc store.RPCProfile, request GrantRequest, verified grants.VerifiedGrant) error {
	if verified.ID != request.OperationID || verified.Grant.Owner != request.Approval.Grant.Owner ||
		verified.ChainID != rpc.ChainID {
		return grants.ErrInvalidGrant
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	owner := verified.Grant.Owner
	res, err := tx.ExecContext(ctx, `
		UPDATE grant_requests SET status = 'verified', result = NULL
		WHERE operation_id = ? AND status = 'returned' AND chain_id = ? AND owner = ?
		    AND rpc_profile_id = ? AND rpc_profile_updated_at_ms = ? AND result = ?
		    AND EXISTS (
		        SELECT 1 FROM settings AS s JOIN rpc_profiles AS p ON p.id = s.active_rpc_id
		        JOIN wallet_state AS w ON w.reported_chain_id = p.chain_id
		        WHERE s.id = 1 AND w.id = 1 AND w.source = 'bridge' AND w.address = ?
		            AND p.id = ? AND p.updated_at_ms = ? AND p.chain_id = ?
		    )
	`, request.OperationID, uint64(rpc.ChainID), owner[:], rpc.ID, rpc.UpdatedAtMs, []byte(request.Returned),
		owner.Checksum(), rpc.ID, rpc.UpdatedAtMs, uint64(rpc.ChainID))
	if err := changedGrantRequest(res, err); err != nil {
		return err
	}
	if err := saveVerifiedGrant(ctx, tx, StoredGrant{Grant: verified, RiskHash: request.Approval.RiskHash}); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) FailReturnedGrantRequest(ctx context.Context, request GrantRequest) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE grant_requests SET status = 'error', result = NULL
		WHERE operation_id = ? AND status = 'returned' AND result = ?
	`, request.OperationID, []byte(request.Returned))
	return err
}

func changedGrantRequest(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return store.ErrNotFound
	}
	return nil
}
