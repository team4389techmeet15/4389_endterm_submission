package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ReceiptTxLookup is an optional zero-network callback checked by KnownReceiptTxHash
// before falling back to persisted trusted vault tx entries.
type ReceiptTxLookup func(ctx context.Context, canonicalTxHash string) (bool, error)

// SetReceiptTxLookup installs or clears (when nil) an optional zero-network local
// receipt lookup hook used by KnownReceiptTxHash.
func (s *Store) SetReceiptTxLookup(fn ReceiptTxLookup) {
	if s == nil {
		return
	}
	s.receiptLookupMu.Lock()
	s.receiptLookup = fn
	s.receiptLookupMu.Unlock()
}

// LoadVaultEntries reads the conversation's next_handle_seq counter and all
// persisted vault_entries rows in seq_num order from one consistent snapshot.
func (s *Store) LoadVaultEntries(ctx context.Context, conversationID string) (int, []VaultEntry, error) {
	if conversationID == "" {
		return 0, nil, ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, nil, fmt.Errorf("store: begin load vault tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var nextHandleSeq int
	err = tx.QueryRowContext(ctx,
		`SELECT next_handle_seq FROM conversations WHERE id = ?`,
		conversationID,
	).Scan(&nextHandleSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, ErrNotFound
	}
	if err != nil {
		return 0, nil, fmt.Errorf("store: read next_handle_seq: %w", err)
	}
	if nextHandleSeq < 1 {
		return 0, nil, fmt.Errorf("%w: invalid next_handle_seq %d", ErrInvalidVaultEntry, nextHandleSeq)
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT conversation_id, seq_num, handle, trust_class, kind, canonical_value,
		       display_label, entity_id, source_origin, amount_meta, turn_seq, contact_id, created_at_ms
		FROM vault_entries
		WHERE conversation_id = ?
		ORDER BY seq_num ASC
	`, conversationID)
	if err != nil {
		return 0, nil, fmt.Errorf("store: query vault_entries: %w", err)
	}
	defer rows.Close()

	var entries []VaultEntry
	for rows.Next() {
		var e VaultEntry
		var trustClass, kind, sourceOrigin string
		if err := rows.Scan(
			&e.ConversationID,
			&e.SeqNum,
			&e.Handle,
			&trustClass,
			&kind,
			&e.CanonicalValue,
			&e.DisplayLabel,
			&e.EntityID,
			&sourceOrigin,
			&e.AmountMeta,
			&e.TurnSeq,
			&e.ContactID,
			&e.CreatedAtMs,
		); err != nil {
			return 0, nil, err
		}
		e.TrustClass = VaultTrustClass(trustClass)
		e.Kind = VaultEntryKind(kind)
		e.SourceOrigin = VaultSourceOrigin(sourceOrigin)
		if !e.TrustClass.Valid() || !e.Kind.Valid() || !e.SourceOrigin.Valid() || e.SeqNum < 1 || e.SeqNum >= nextHandleSeq {
			return 0, nil, fmt.Errorf("%w: corrupt persisted vault entry seq=%d", ErrInvalidVaultEntry, e.SeqNum)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	return nextHandleSeq, entries, nil
}

// SaveVaultState atomically updates conversations.next_handle_seq and upserts
// vault_entries for conversationID. Persisted immutable fields (handle, trust_class,
// kind, and non-wallet canonical_value) cannot be overwritten.
func (s *Store) SaveVaultState(ctx context.Context, conversationID string, nextHandleSeq int, entries []VaultEntry) error {
	if conversationID == "" {
		return ErrNotFound
	}
	if nextHandleSeq < 1 {
		return fmt.Errorf("%w: next_handle_seq must be >= 1", ErrInvalidVaultEntry)
	}

	normalized := make([]VaultEntry, len(entries))
	seenSeq := make(map[int]struct{}, len(entries))
	seenHandle := make(map[string]struct{}, len(entries))
	for i, e := range entries {
		if e.SourceOrigin == "" {
			e.SourceOrigin = VaultOriginUser
		}
		if e.ConversationID != "" && e.ConversationID != conversationID {
			return fmt.Errorf("%w: mismatched conversation_id %q", ErrInvalidVaultEntry, e.ConversationID)
		}
		if e.SeqNum < 1 || e.SeqNum >= nextHandleSeq {
			return fmt.Errorf("%w: seq_num %d out of bounds for next_handle_seq %d", ErrInvalidVaultEntry, e.SeqNum, nextHandleSeq)
		}
		if e.Handle == "" {
			return fmt.Errorf("%w: empty handle at seq %d", ErrInvalidVaultEntry, e.SeqNum)
		}
		if !e.TrustClass.Valid() {
			return fmt.Errorf("%w: invalid trust_class %q", ErrInvalidVaultEntry, e.TrustClass)
		}
		if !e.Kind.Valid() {
			return fmt.Errorf("%w: invalid kind %q", ErrInvalidVaultEntry, e.Kind)
		}
		if !e.SourceOrigin.Valid() {
			return fmt.Errorf("%w: invalid source_origin %q", ErrInvalidVaultEntry, e.SourceOrigin)
		}
		if e.TrustClass == VaultTrustDerived && e.Kind != VaultKindAmount {
			return fmt.Errorf("%w: derived trust_class requires kind=amount at seq %d", ErrInvalidVaultEntry, e.SeqNum)
		}
		if e.AmountMeta != "" && !json.Valid([]byte(e.AmountMeta)) {
			return fmt.Errorf("%w: invalid amount_meta JSON at seq %d", ErrInvalidVaultEntry, e.SeqNum)
		}
		if (e.CanonicalValue == "") != e.Kind.RedactionOnly() {
			return fmt.Errorf("%w: canonical_value presence does not match kind at seq %d", ErrInvalidVaultEntry, e.SeqNum)
		}
		if e.TurnSeq < 0 {
			return fmt.Errorf("%w: negative turn_seq at seq %d", ErrInvalidVaultEntry, e.SeqNum)
		}
		if _, dup := seenSeq[e.SeqNum]; dup {
			return fmt.Errorf("%w: duplicate seq_num %d", ErrInvalidVaultEntry, e.SeqNum)
		}
		seenSeq[e.SeqNum] = struct{}{}
		if _, dup := seenHandle[e.Handle]; dup {
			return fmt.Errorf("%w: duplicate handle %q", ErrInvalidVaultEntry, e.Handle)
		}
		seenHandle[e.Handle] = struct{}{}
		normalized[i] = e
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin save vault tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var currentNext int
	err = tx.QueryRowContext(ctx,
		`SELECT next_handle_seq FROM conversations WHERE id = ?`,
		conversationID,
	).Scan(&currentNext)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: check conversation next_handle_seq: %w", err)
	}
	if nextHandleSeq < currentNext {
		return fmt.Errorf("%w: persisted %d, attempted %d", ErrVaultSequenceRegression, currentNext, nextHandleSeq)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE conversations SET next_handle_seq = ? WHERE id = ?`,
		nextHandleSeq, conversationID,
	); err != nil {
		return fmt.Errorf("store: update next_handle_seq: %w", err)
	}

	for _, e := range normalized {
		var existingHandle, existingTrust, existingKind, existingVal string
		err := tx.QueryRowContext(ctx, `
			SELECT handle, trust_class, kind, canonical_value
			FROM vault_entries
			WHERE conversation_id = ? AND seq_num = ?
		`, conversationID, e.SeqNum).Scan(&existingHandle, &existingTrust, &existingKind, &existingVal)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO vault_entries (
					conversation_id, seq_num, handle, trust_class, kind, canonical_value,
					display_label, entity_id, source_origin, amount_meta, turn_seq, contact_id, created_at_ms
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`, conversationID, e.SeqNum, e.Handle, string(e.TrustClass), string(e.Kind), e.CanonicalValue,
				e.DisplayLabel, e.EntityID, string(e.SourceOrigin), e.AmountMeta, e.TurnSeq, e.ContactID, e.CreatedAtMs); err != nil {
				return fmt.Errorf("store: insert vault entry %s: %w", e.Handle, err)
			}
		case err != nil:
			return fmt.Errorf("store: inspect vault entry seq=%d: %w", e.SeqNum, err)
		default:
			if existingHandle != e.Handle || existingTrust != string(e.TrustClass) || existingKind != string(e.Kind) {
				return fmt.Errorf("%w: seq %d immutable metadata mismatch", ErrVaultConflict, e.SeqNum)
			}
			if existingKind != string(VaultKindWallet) && existingVal != e.CanonicalValue {
				return fmt.Errorf("%w: seq %d canonical value cannot change for kind %s", ErrVaultConflict, e.SeqNum, existingKind)
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE vault_entries
				SET canonical_value = ?, display_label = ?, entity_id = ?, amount_meta = ?, turn_seq = ?, contact_id = ?
				WHERE conversation_id = ? AND seq_num = ?
			`, e.CanonicalValue, e.DisplayLabel, e.EntityID, e.AmountMeta, e.TurnSeq, e.ContactID, conversationID, e.SeqNum); err != nil {
				return fmt.Errorf("store: update vault entry %s: %w", e.Handle, err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit vault state: %w", err)
	}
	return nil
}

// KnownReceiptTxHash reports with zero network calls whether txHash matches a locally
// known transaction receipt (via the optional receipt hook or persisted trusted vault tx entries).
func (s *Store) KnownReceiptTxHash(ctx context.Context, txHash string) (bool, error) {
	canonical, ok := canonicalizeTxHash(txHash)
	if !ok {
		return false, nil
	}
	s.receiptLookupMu.RLock()
	hook := s.receiptLookup
	s.receiptLookupMu.RUnlock()
	if hook != nil {
		found, err := hook(ctx, canonical)
		if err != nil || found {
			return found, err
		}
	}

	var exists int
	err := s.db.QueryRowContext(ctx, `
		SELECT 1 FROM receipts WHERE lower(hex(tx_hash)) = substr(?, 3)
		UNION ALL
		SELECT 1 FROM vault_entries
		WHERE trust_class = 'trusted' AND kind = 'tx' AND canonical_value = ?
		LIMIT 1
	`, canonical, canonical).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: lookup known receipt tx hash: %w", err)
	}
	return true, nil
}

func canonicalizeTxHash(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "0x") || strings.HasPrefix(trimmed, "0X") {
		trimmed = trimmed[2:]
	}
	if len(trimmed) != 64 {
		return "", false
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return "", false
		}
	}
	return "0x" + strings.ToLower(trimmed), true
}
