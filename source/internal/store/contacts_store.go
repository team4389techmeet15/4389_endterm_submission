package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrContactExists is returned when an address is already saved as a contact.
	ErrContactExists = errors.New("store: address is already a saved contact")
)

// Contact is a saved recipient that the user confirmed in the local UI.
type Contact struct {
	ID            string
	Label         string
	LabelKey      string
	Address       string
	ConfirmedAtMs int64
	CreatedAtMs   int64
	// Source is "settings" for a contact saved in Settings, or "chat" for one saved from
	// a payment the user requested with the name and the address in one message.
	Source    string
	Note      string
	Favourite bool
	ENS       string
}

// DetectorConfig is the local privacy detector configuration. LocalChats also checks
// chats with models on this Mac. Port and SecretRef, the Keychain item that holds the
// pairing key, belong to the user's own detector.
type DetectorConfig struct {
	Mode       ServiceMode
	LocalChats bool
	Port       int
	SecretRef  string
	PairedAtMs int64
}

// ListContacts returns every saved contact ordered by label.
func (s *Store) ListContacts(ctx context.Context) ([]Contact, error) {
	return s.queryContacts(ctx, `SELECT id, label, label_key, address, confirmed_at_ms, created_at_ms, source, note, favourite, ens_name FROM contacts ORDER BY label_key, id`)
}

// ContactsByLabelKey returns the saved contacts whose normalized label equals key.
func (s *Store) ContactsByLabelKey(ctx context.Context, key string) ([]Contact, error) {
	return s.queryContacts(ctx, `SELECT id, label, label_key, address, confirmed_at_ms, created_at_ms, source, note, favourite, ens_name FROM contacts WHERE label_key = ? ORDER BY id`, key)
}

func (s *Store) queryContacts(ctx context.Context, q string, args ...any) ([]Contact, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list contacts: %w", err)
	}
	defer rows.Close()
	var out []Contact
	for rows.Next() {
		var c Contact
		if err := rows.Scan(&c.ID, &c.Label, &c.LabelKey, &c.Address, &c.ConfirmedAtMs, &c.CreatedAtMs, &c.Source, &c.Note, &c.Favourite, &c.ENS); err != nil {
			return nil, fmt.Errorf("store: scan contact: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// AddContact saves a confirmed contact and synchronizes it atomically into global_entities.
func (s *Store) AddContact(ctx context.Context, c Contact) error {
	return s.writeContact(ctx, c, false)
}

// UpdateContact changes a saved recipient without changing its identity.
func (s *Store) UpdateContact(ctx context.Context, c Contact) error {
	return s.writeContact(ctx, c, true)
}

// writeContact saves contact details and keeps the private alias inventory in sync.
func (s *Store) writeContact(ctx context.Context, c Contact, update bool) error {
	if c.Source == "" {
		c.Source = "settings"
	}
	if c.ID == "" || strings.TrimSpace(c.Label) == "" || c.LabelKey == "" || len(c.Address) != 42 || c.ConfirmedAtMs <= 0 {
		return fmt.Errorf("store: invalid contact")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin add contact tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if update {
		var previous string
		if err := tx.QueryRowContext(ctx, `SELECT address FROM contacts WHERE id = ?`, c.ID).Scan(&previous); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE contacts SET label=?, label_key=?, address=?, confirmed_at_ms=?, note=?, favourite=?, ens_name=? WHERE id=?`, c.Label, c.LabelKey, c.Address, c.ConfirmedAtMs, c.Note, c.Favourite, c.ENS, c.ID)
		if err == nil && previous != c.Address {
			_, err = tx.ExecContext(ctx, `DELETE FROM global_entities WHERE kind='contact' AND canonical_value=?`, previous)
		}
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO contacts (id, label, label_key, address, confirmed_at_ms, created_at_ms, source, note, favourite, ens_name) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, c.ID, c.Label, c.LabelKey, c.Address, c.ConfirmedAtMs, c.CreatedAtMs, c.Source, c.Note, c.Favourite, c.ENS)
	}
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: contacts.address") {
		return ErrContactExists
	}
	if err != nil {
		return fmt.Errorf("store: add contact: %w", err)
	}

	// Synchronize into global_entities unless a wallet entity already owns this exact address.
	var existingID, existingKind string
	err = tx.QueryRowContext(ctx, `SELECT id, kind FROM global_entities WHERE canonical_value = ? AND kind IN ('wallet', 'contact')`, c.Address).Scan(&existingID, &existingKind)
	role := GenericRoleForLabel(c.LabelKey)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		entityID := GlobalContactEntityID(c.ID)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO global_entities (
				id, kind, label, label_key, canonical_value, generic_role, meta_json,
				source, confirmed_at_ms, created_at_ms, updated_at_ms
			) VALUES (?, 'contact', ?, ?, ?, ?, '', ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				label = excluded.label,
				label_key = excluded.label_key,
				canonical_value = excluded.canonical_value,
				generic_role = excluded.generic_role,
				source = excluded.source,
				confirmed_at_ms = excluded.confirmed_at_ms,
				updated_at_ms = excluded.updated_at_ms
		`, entityID, c.Label, c.LabelKey, c.Address, role, c.Source, c.ConfirmedAtMs, c.CreatedAtMs, c.CreatedAtMs); err != nil {
			return fmt.Errorf("store: sync contact global entity: %w", err)
		}
	case err != nil:
		return fmt.Errorf("store: inspect global entity for contact: %w", err)
	case existingKind == string(GlobalKindContact):
		if _, err := tx.ExecContext(ctx, `
			UPDATE global_entities
			SET label = ?, label_key = ?, generic_role = ?, source = ?, confirmed_at_ms = ?, updated_at_ms = ?
			WHERE id = ?
		`, c.Label, c.LabelKey, role, c.Source, c.ConfirmedAtMs, c.CreatedAtMs, existingID); err != nil {
			return fmt.Errorf("store: update contact global entity: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit add contact: %w", err)
	}
	return nil
}

// DeleteContact removes a saved contact and deletes its synchronized contact entity in global_entities.
func (s *Store) DeleteContact(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin delete contact tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var contactAddr string
	if err := tx.QueryRowContext(ctx, `SELECT address FROM contacts WHERE id = ?`, id).Scan(&contactAddr); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("store: lookup contact for delete: %w", err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM contacts WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete contact: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	entityID := GlobalContactEntityID(id)
	if _, err := tx.ExecContext(ctx, `DELETE FROM global_entities WHERE kind = 'contact' AND (id = ? OR id = ? OR canonical_value = ?)`, id, entityID, contactAddr); err != nil {
		return fmt.Errorf("store: delete contact global entity: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit delete contact: %w", err)
	}
	return nil
}

// GetDetectorConfig returns the local privacy detector configuration.
func (s *Store) GetDetectorConfig(ctx context.Context) (DetectorConfig, error) {
	var c DetectorConfig
	var localChats int
	err := s.db.QueryRowContext(ctx, `SELECT mode, local_chats, port, secret_ref, paired_at_ms FROM privacy_detector WHERE id = 1`).
		Scan(&c.Mode, &localChats, &c.Port, &c.SecretRef, &c.PairedAtMs)
	if errors.Is(err, sql.ErrNoRows) {
		return DetectorConfig{Mode: ModeOff, Port: 42873}, nil
	}
	if err != nil {
		return c, fmt.Errorf("store: read detector config: %w", err)
	}
	c.LocalChats = localChats == 1
	return c, nil
}

// SetDetectorConfig replaces the local privacy detector configuration.
func (s *Store) SetDetectorConfig(ctx context.Context, c DetectorConfig) error {
	if !c.Mode.Valid() {
		return fmt.Errorf("%w: %q", ErrInvalidServiceMode, c.Mode)
	}
	localChats := 0
	if c.LocalChats {
		localChats = 1
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO privacy_detector (id, mode, local_chats, port, secret_ref, paired_at_ms) VALUES (1, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET mode = excluded.mode, local_chats = excluded.local_chats, port = excluded.port, secret_ref = excluded.secret_ref, paired_at_ms = excluded.paired_at_ms`,
		string(c.Mode), localChats, c.Port, c.SecretRef, c.PairedAtMs)
	if err != nil {
		return fmt.Errorf("store: write detector config: %w", err)
	}
	return nil
}
