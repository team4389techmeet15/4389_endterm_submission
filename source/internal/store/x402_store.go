package store

import (
	"context"
	"database/sql"
	"fmt"
	"math/big"

	"accesslayer/internal/core"
)

const (
	X402KindFetch  = "fetch"
	X402KindSearch = "search"
	X402KindModel  = "model"

	X402Signed  = "signed"
	X402Settled = "settled"
)

type X402ConsentScope struct {
	Kind, Destination                         string
	ChainID                                   core.ChainID
	Asset, PayTo, Facilitator, GrantID, Owner string
}

type X402Consent struct {
	ID string
	X402ConsentScope
}

type X402Payment struct {
	ID               string
	Kind             string
	ResourceOrigin   string
	ChainID          uint64
	Asset            string
	AssetSymbol      string
	Amount           string
	PayTo            string
	Facilitator      string // the facilitators that may redeem: comma-separated, ascending
	GrantID          string
	Delegator        string
	Session          string
	RedelegationHash string
	Expiry           uint64
	Confirmed        bool
	Status           string
	SettlementTx     string
	ErrorReason      string
	CreatedAtMs      int64
	UpdatedAtMs      int64
	AuthorizedBlock  uint64
	SettlementBlock  uint64
	MerchantStatus   string
	ScanFromBlock    uint64
	// ScanComplete reports that the scan passed Expiry without finding a redemption.
	ScanComplete bool
}

const x402Columns = `id, kind, resource_origin, chain_id, asset, asset_symbol, amount, pay_to, facilitator, grant_id,
	delegator, session, redelegation_hash, expiry, confirmed, status, settlement_tx, error_reason, created_at_ms, updated_at_ms,
	authorized_block, settlement_block, merchant_status, scan_from_block, scan_complete`

// AddX402Payment commits the authorization and any new standing consent before the header can leave.
func (s *Store) AddX402Payment(ctx context.Context, p X402Payment, consent *X402Consent) error {
	amount, err := core.ParseUnits(p.Amount)
	if err != nil || amount.IsZero() || amount.String() != p.Amount {
		return fmt.Errorf("store: invalid x402 amount")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO x402_payments (`+x402Columns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.Kind, p.ResourceOrigin, p.ChainID, p.Asset, p.AssetSymbol, p.Amount, p.PayTo, p.Facilitator, p.GrantID,
		p.Delegator, p.Session, p.RedelegationHash, p.Expiry, p.Confirmed, p.Status, p.SettlementTx, p.ErrorReason,
		p.CreatedAtMs, p.UpdatedAtMs, p.AuthorizedBlock, p.SettlementBlock, p.MerchantStatus, p.ScanFromBlock, p.ScanComplete)
	if err != nil {
		return fmt.Errorf("store: add x402 payment: %w", err)
	}
	if consent != nil {
		c := *consent
		_, err := tx.ExecContext(ctx, `INSERT INTO x402_consents (id, kind, destination, chain_id, asset, pay_to, facilitator, grant_id, delegator)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(kind, destination, chain_id, asset, pay_to, facilitator, grant_id, delegator) DO NOTHING`,
			c.ID, c.Kind, c.Destination, c.ChainID, c.Asset, c.PayTo, c.Facilitator, c.GrantID, c.Owner)
		if err != nil {
			return fmt.Errorf("store: add x402 consent: %w", err)
		}
	}
	return tx.Commit()
}

func (s *Store) X402HasConsent(ctx context.Context, c X402ConsentScope) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM x402_consents
		WHERE kind = ? AND destination = ? AND chain_id = ? AND asset = ? AND pay_to = ?
		AND facilitator = ? AND grant_id = ? AND delegator = ?)`,
		c.Kind, c.Destination, c.ChainID, c.Asset, c.PayTo, c.Facilitator, c.GrantID, c.Owner).Scan(&exists)
	return exists, err
}

func (s *Store) ListX402Consents(ctx context.Context, chainID core.ChainID, owner string) ([]X402Consent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, kind, destination, chain_id, asset, pay_to, facilitator, grant_id, delegator
		FROM x402_consents WHERE chain_id = ? AND delegator = ? ORDER BY destination, kind, id`, chainID, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []X402Consent
	for rows.Next() {
		var c X402Consent
		if err := rows.Scan(&c.ID, &c.Kind, &c.Destination, &c.ChainID, &c.Asset, &c.PayTo, &c.Facilitator, &c.GrantID, &c.Owner); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) RemoveX402Consent(ctx context.Context, chainID core.ChainID, owner, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM x402_consents WHERE id = ? AND chain_id = ? AND delegator = ?`, id, chainID, owner)
	return err
}

func (s *Store) RecordX402MerchantResponse(ctx context.Context, id, status, tx, reason string, nowMs int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE x402_payments SET merchant_status = ?, settlement_tx = ?, error_reason = ?, updated_at_ms = ?
		WHERE id = ? AND status = 'signed'`, status, tx, reason, nowMs, id)
	return err
}

func (s *Store) ConfirmX402Settlement(ctx context.Context, id, tx string, block uint64, nowMs int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE x402_payments SET status = 'settled', settlement_tx = ?, settlement_block = ?, updated_at_ms = ?
		WHERE id = ? AND status = 'signed'`, tx, block, nowMs, id)
	return err
}

// X402AuthorizedSince counts authorizations conservatively for the rolling unattended limit.
func (s *Store) X402AuthorizedSince(ctx context.Context, chainID core.ChainID, asset, owner string, sinceMs int64) (*big.Int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT amount FROM x402_payments
		WHERE chain_id = ? AND asset = ? AND delegator = ? AND created_at_ms >= ?`, chainID, asset, owner, sinceMs)
	if err != nil {
		return nil, err
	}
	return sumX402Amounts(rows)
}

// X402Reserved counts active authorizations whose redemptions are not reflected at head.
func (s *Store) X402Reserved(ctx context.Context, grantID string, block, blockTime uint64) (*big.Int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT amount FROM x402_payments
		WHERE grant_id = ? AND expiry > ? AND (status <> 'settled' OR settlement_block > ?)`, grantID, blockTime, block)
	if err != nil {
		return nil, err
	}
	return sumX402Amounts(rows)
}

func sumX402Amounts(rows *sql.Rows) (*big.Int, error) {
	defer rows.Close()
	total := new(big.Int)
	for rows.Next() {
		var amount string
		if err := rows.Scan(&amount); err != nil {
			return nil, err
		}
		value, err := core.ParseUnits(amount)
		if err != nil {
			return nil, err
		}
		total.Add(total, value.BigInt())
	}
	return total, rows.Err()
}

func (s *Store) ListX402Payments(ctx context.Context, limit int) ([]X402Payment, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+x402Columns+` FROM x402_payments ORDER BY created_at_ms DESC, id LIMIT ?`, limit)
	return scanX402Payments(rows, err)
}

func (s *Store) PendingX402Payments(ctx context.Context, chainID core.ChainID, owner string) ([]X402Payment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+x402Columns+` FROM x402_payments
		WHERE chain_id = ? AND delegator = ? AND status = 'signed' AND scan_complete = 0 AND authorized_block > 0
		ORDER BY reconcile_at_ms, created_at_ms, id LIMIT 25`, chainID, owner)
	return scanX402Payments(rows, err)
}

func (s *Store) MarkX402ReconcileAttempt(ctx context.Context, id string, nowMs int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE x402_payments SET reconcile_at_ms = ? WHERE id = ?`, nowMs, id)
	return err
}

func (s *Store) AdvanceX402SettlementScan(ctx context.Context, id string, nextBlock uint64, complete bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE x402_payments SET scan_from_block = ?, scan_complete = ?
		WHERE id = ? AND status = 'signed' AND scan_from_block < ?`, nextBlock, complete, id, nextBlock)
	return err
}

func scanX402Payments(rows *sql.Rows, err error) ([]X402Payment, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []X402Payment
	for rows.Next() {
		var p X402Payment
		if err := rows.Scan(&p.ID, &p.Kind, &p.ResourceOrigin, &p.ChainID, &p.Asset, &p.AssetSymbol, &p.Amount, &p.PayTo,
			&p.Facilitator, &p.GrantID, &p.Delegator, &p.Session, &p.RedelegationHash, &p.Expiry, &p.Confirmed, &p.Status,
			&p.SettlementTx, &p.ErrorReason, &p.CreatedAtMs, &p.UpdatedAtMs, &p.AuthorizedBlock, &p.SettlementBlock, &p.MerchantStatus, &p.ScanFromBlock, &p.ScanComplete); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
