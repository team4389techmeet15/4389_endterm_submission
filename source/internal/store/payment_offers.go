package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ExternalSourceKind classifies where an external vault handle ([EXT_ADDR_N] or external
// [AMT_N]) originated so offer_external_payment can enforce a strict provenance whitelist.
const (
	ExternalSourceDocument     = "document"
	ExternalSourceNote         = "note"
	ExternalSourceUserWeb      = "user_web"
	ExternalSourceUntrustedWeb = "untrusted_web"
	ExternalSourceChainRead    = "chain_read"
)

// PaymentOfferStatus values for immutable payment handoff offers.
const (
	PaymentOfferPending   = "pending"
	PaymentOfferConfirmed = "confirmed"
	PaymentOfferDismissed = "dismissed"
	PaymentOfferExpired   = "expired"
)

// ExternalHandleSource records the exact origin of an external vault handle in a conversation.
type ExternalHandleSource struct {
	ConversationID string
	Handle         string
	SourceKind     string
	SourceRef      string
	SourceLabel    string
	CreatedAtMs    int64
}

// PaymentOffer is an immutable, single-use external payment handoff stored by Go after
// passing all pre-offer security gates. Only status, draft_id, message_id, and updated_at_ms
// change after creation.
type PaymentOffer struct {
	ID                string
	ConversationID    string
	TurnID            string
	MessageID         string
	ChainID           uint64
	RecipientAddress  string
	RecipientHandle   string
	RecipientLabel    string
	RecipientSource   string
	RecipientExternal bool
	AmountDecimal     string
	AmountHandle      string
	AmountSource      string
	Asset             string
	Unit              string
	Expr              string
	SourceNote        string
	Warnings          []string
	Status            string
	DraftID           string
	CreatedAtMs       int64
	UpdatedAtMs       int64
}

// SaveExternalHandleSources records provenance for one or more external handles in convID.
// Existing entries are kept (first provenance wins, so a handle minted from an untrusted web
// page can never be upgraded later).
func (s *Store) SaveExternalHandleSources(ctx context.Context, items []ExternalHandleSource) error {
	if len(items) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, `
		INSERT OR IGNORE INTO external_handle_sources (
			conversation_id, handle, source_kind, source_ref, source_label, created_at_ms
		) VALUES (?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, item := range items {
		if strings.TrimSpace(item.ConversationID) == "" || strings.TrimSpace(item.Handle) == "" {
			continue
		}
		if _, err := stmt.ExecContext(ctx,
			item.ConversationID, item.Handle, item.SourceKind, item.SourceRef, item.SourceLabel, item.CreatedAtMs,
		); err != nil {
			return fmt.Errorf("store: save external handle source %s: %w", item.Handle, err)
		}
	}
	return tx.Commit()
}

// GetExternalHandleSource returns the recorded provenance for (convID, handle).
func (s *Store) GetExternalHandleSource(ctx context.Context, convID, handle string) (ExternalHandleSource, bool, error) {
	var out ExternalHandleSource
	err := s.db.QueryRowContext(ctx, `
		SELECT conversation_id, handle, source_kind, source_ref, source_label, created_at_ms
		FROM external_handle_sources
		WHERE conversation_id = ? AND handle = ?
	`, convID, handle).Scan(
		&out.ConversationID, &out.Handle, &out.SourceKind, &out.SourceRef, &out.SourceLabel, &out.CreatedAtMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ExternalHandleSource{}, false, nil
	}
	if err != nil {
		return ExternalHandleSource{}, false, fmt.Errorf("store: get external handle source: %w", err)
	}
	return out, true, nil
}

// CreatePaymentOffer persists a new pending payment offer.
func (s *Store) CreatePaymentOffer(ctx context.Context, offer PaymentOffer) error {
	if offer.Status == "" {
		offer.Status = PaymentOfferPending
	}
	warningsJSON, err := json.Marshal(offer.Warnings)
	if err != nil {
		return err
	}
	if offer.Warnings == nil {
		warningsJSON = []byte("[]")
	}
	extInt := 0
	if offer.RecipientExternal {
		extInt = 1
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO payment_offers (
			id, conversation_id, turn_id, message_id, chain_id,
			recipient_address, recipient_handle, recipient_label, recipient_source, recipient_external,
			amount_decimal, amount_handle, amount_source, asset, unit, expr, source_note,
			warnings_json, status, draft_id, created_at_ms, updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		offer.ID, offer.ConversationID, offer.TurnID, offer.MessageID, int64(offer.ChainID),
		offer.RecipientAddress, offer.RecipientHandle, offer.RecipientLabel, offer.RecipientSource, extInt,
		offer.AmountDecimal, offer.AmountHandle, offer.AmountSource, offer.Asset, offer.Unit, offer.Expr, offer.SourceNote,
		string(warningsJSON), offer.Status, offer.DraftID, offer.CreatedAtMs, offer.UpdatedAtMs,
	)
	if err != nil {
		return fmt.Errorf("store: create payment offer: %w", err)
	}
	return nil
}

func scanPaymentOffer(scan func(dest ...any) error) (PaymentOffer, error) {
	var o PaymentOffer
	var chainID int64
	var extInt int
	var warningsJSON string
	if err := scan(
		&o.ID, &o.ConversationID, &o.TurnID, &o.MessageID, &chainID,
		&o.RecipientAddress, &o.RecipientHandle, &o.RecipientLabel, &o.RecipientSource, &extInt,
		&o.AmountDecimal, &o.AmountHandle, &o.AmountSource, &o.Asset, &o.Unit, &o.Expr, &o.SourceNote,
		&warningsJSON, &o.Status, &o.DraftID, &o.CreatedAtMs, &o.UpdatedAtMs,
	); err != nil {
		return PaymentOffer{}, err
	}
	o.ChainID = uint64(chainID)
	o.RecipientExternal = extInt == 1
	if warningsJSON != "" {
		_ = json.Unmarshal([]byte(warningsJSON), &o.Warnings)
	}
	return o, nil
}

const paymentOfferCols = `
	id, conversation_id, turn_id, message_id, chain_id,
	recipient_address, recipient_handle, recipient_label, recipient_source, recipient_external,
	amount_decimal, amount_handle, amount_source, asset, unit, expr, source_note,
	warnings_json, status, draft_id, created_at_ms, updated_at_ms
`

// GetPaymentOffer returns one payment offer by ID.
func (s *Store) GetPaymentOffer(ctx context.Context, id string) (PaymentOffer, error) {
	o, err := scanPaymentOffer(s.db.QueryRowContext(ctx, `SELECT `+paymentOfferCols+` FROM payment_offers WHERE id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return PaymentOffer{}, ErrNotFound
	}
	if err != nil {
		return PaymentOffer{}, fmt.Errorf("store: get payment offer: %w", err)
	}
	return o, nil
}

// ListPaymentOffers returns all payment offers for convID, oldest first.
func (s *Store) ListPaymentOffers(ctx context.Context, convID string) ([]PaymentOffer, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+paymentOfferCols+`
		FROM payment_offers
		WHERE conversation_id = ?
		ORDER BY created_at_ms ASC, id ASC
	`, convID)
	if err != nil {
		return nil, fmt.Errorf("store: list payment offers: %w", err)
	}
	defer rows.Close()
	var out []PaymentOffer
	for rows.Next() {
		o, err := scanPaymentOffer(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// BindPaymentOffersToMessage attaches any offers created in turnID to assistantMessageID.
func (s *Store) BindPaymentOffersToMessage(ctx context.Context, turnID, messageID string) error {
	if turnID == "" || messageID == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE payment_offers SET message_id = ? WHERE turn_id = ? AND message_id = ''
	`, messageID, turnID)
	if err != nil {
		return fmt.Errorf("store: bind payment offers to message: %w", err)
	}
	return nil
}

// MarkPaymentOfferConfirmed atomically transitions a pending offer to confirmed with draftID.
// Returns ErrNotFound if the offer does not exist or is no longer pending (single-use guard).
func (s *Store) MarkPaymentOfferConfirmed(ctx context.Context, id, draftID string, nowMs int64) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE payment_offers
		SET status = ?, draft_id = ?, updated_at_ms = ?
		WHERE id = ? AND status = ?
	`, PaymentOfferConfirmed, draftID, nowMs, id, PaymentOfferPending)
	if err != nil {
		return fmt.Errorf("store: confirm payment offer: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkPaymentOfferDismissed atomically transitions a pending offer to dismissed.
func (s *Store) MarkPaymentOfferDismissed(ctx context.Context, id string, nowMs int64) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE payment_offers
		SET status = ?, updated_at_ms = ?
		WHERE id = ? AND status = ?
	`, PaymentOfferDismissed, nowMs, id, PaymentOfferPending)
	if err != nil {
		return fmt.Errorf("store: dismiss payment offer: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
