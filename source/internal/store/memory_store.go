package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Memory preference keys. PrefContactAsset is the payment asset of one saved contact, and
// PrefAddressAsset the payment asset of one address that need not be a saved contact.
const (
	PrefDefaultAsset = "default_asset"
	PrefReplyLength  = "reply_length"
	PrefContactAsset = "contact_asset"
	PrefAddressAsset = "address_asset"
)

// Preference sources.
const (
	PrefSourceSettings = "settings"
	PrefSourceChat     = "chat"
)

// Preferences are the preferences the user saved. An empty value is not set; a set value
// has the time it was saved.
type Preferences struct {
	DefaultAsset          string
	DefaultAssetUpdatedMs int64
	ReplyLength           string
	ReplyLengthUpdatedMs  int64
	Source                string
}

// ErrInvalidPreference is a preference key, value or source outside the closed lists.
var ErrInvalidPreference = errors.New("store: invalid preference")

// GetPreferences returns the saved preferences, all unset when none were saved.
func (s *Store) GetPreferences(ctx context.Context) (Preferences, error) {
	var p Preferences
	var asset, length sql.NullString
	var assetMs, lengthMs sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
		SELECT default_asset, default_asset_updated_ms, reply_length, reply_length_updated_ms, source
		FROM memory_preferences WHERE id = 1
	`).Scan(&asset, &assetMs, &length, &lengthMs, &p.Source)
	if errors.Is(err, sql.ErrNoRows) {
		return Preferences{}, nil
	}
	if err != nil {
		return Preferences{}, err
	}
	p.DefaultAsset, p.DefaultAssetUpdatedMs = asset.String, assetMs.Int64
	p.ReplyLength, p.ReplyLengthUpdatedMs = length.String, lengthMs.Int64
	return p, nil
}

// PreferenceChange is one preference to save. Value "" clears it. ContactID is the global
// entity of the saved contact a PrefContactAsset change is for, and Address the checksummed
// address a PrefAddressAsset change is for.
type PreferenceChange struct {
	Key       string
	Value     string
	ContactID string
	Address   string
}

// AddressAsset is the payment asset the user saved for one address.
type AddressAsset struct {
	Address   string
	Asset     string
	Source    string
	UpdatedMs int64
}

// AddressAssets returns the saved payment asset of each address, keyed by the address in
// lower case.
func (s *Store) AddressAssets(ctx context.Context) (map[string]AddressAsset, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT address, asset, source, updated_at_ms FROM memory_address_assets ORDER BY address`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]AddressAsset{}
	for rows.Next() {
		var a AddressAsset
		if err := rows.Scan(&a.Address, &a.Asset, &a.Source, &a.UpdatedMs); err != nil {
			return nil, err
		}
		out[strings.ToLower(a.Address)] = a
	}
	return out, rows.Err()
}

// ContactAsset is the payment asset the user saved for one contact.
type ContactAsset struct {
	ContactID string
	Asset     string
	Source    string
	UpdatedMs int64
}

// ContactAssets returns the saved payment asset of each contact, by global entity ID.
func (s *Store) ContactAssets(ctx context.Context) (map[string]ContactAsset, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT entity_id, asset, source, updated_at_ms FROM memory_contact_assets`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ContactAsset{}
	for rows.Next() {
		var a ContactAsset
		if err := rows.Scan(&a.ContactID, &a.Asset, &a.Source, &a.UpdatedMs); err != nil {
			return nil, err
		}
		out[a.ContactID] = a
	}
	return out, rows.Err()
}

// SetPreference saves one preference. value "" clears it.
func (s *Store) SetPreference(ctx context.Context, key, value, source string, nowMs int64) error {
	return s.SetPreferences(ctx, []PreferenceChange{{Key: key, Value: value}}, source, nowMs)
}

// SetPreferences saves changes in one transaction. Every change is checked before the first
// write, so either all of them are saved or none is. The caller checks each value against its
// closed list first; this checks the shape the table allows, and the table checks it again.
func (s *Store) SetPreferences(ctx context.Context, changes []PreferenceChange, source string, nowMs int64) error {
	if source != PrefSourceSettings && source != PrefSourceChat {
		return fmt.Errorf("%w: source %q", ErrInvalidPreference, source)
	}
	cols := make([]string, len(changes))
	for i, c := range changes {
		if c.Key == PrefContactAsset {
			if !ValidGlobalEntityID(c.ContactID) || (c.Value != "" && !symbolShape(c.Value)) {
				return fmt.Errorf("%w: contact asset %q for %q", ErrInvalidPreference, c.Value, c.ContactID)
			}
			continue
		}
		if c.Key == PrefAddressAsset {
			if !addressShape(c.Address) || (c.Value != "" && !symbolShape(c.Value)) {
				return fmt.Errorf("%w: address asset %q for %q", ErrInvalidPreference, c.Value, c.Address)
			}
			continue
		}
		col, err := preferenceColumn(c.Key, c.Value)
		if err != nil {
			return err
		}
		cols[i] = col
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, c := range changes {
		if c.Key == PrefContactAsset {
			if err := setContactAsset(ctx, tx, c, source, nowMs); err != nil {
				return err
			}
			continue
		}
		if c.Key == PrefAddressAsset {
			if err := setAddressAsset(ctx, tx, c, source, nowMs); err != nil {
				return err
			}
			continue
		}
		col := cols[i]
		var v, at any
		if c.Value != "" {
			v, at = c.Value, nowMs
		}
		// col is one of two fixed names, never input.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO memory_preferences (id, `+col+`, `+col+`_updated_ms, source, updated_at_ms) VALUES (1, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET `+col+` = excluded.`+col+`, `+col+`_updated_ms = excluded.`+col+`_updated_ms,
				source = excluded.source, updated_at_ms = excluded.updated_at_ms
		`, v, at, source, nowMs); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// setContactAsset saves or clears one contact's payment asset. The entity must be a saved
// contact.
func setContactAsset(ctx context.Context, tx *sql.Tx, c PreferenceChange, source string, nowMs int64) error {
	var kind string
	err := tx.QueryRowContext(ctx, `SELECT kind FROM global_entities WHERE id = ?`, c.ContactID).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && kind != string(GlobalKindContact)) {
		return fmt.Errorf("%w: %q is not a saved contact", ErrInvalidPreference, c.ContactID)
	}
	if err != nil {
		return err
	}
	if c.Value == "" {
		_, err = tx.ExecContext(ctx, `DELETE FROM memory_contact_assets WHERE entity_id = ?`, c.ContactID)
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO memory_contact_assets (entity_id, asset, source, updated_at_ms) VALUES (?, ?, ?, ?)
		ON CONFLICT (entity_id) DO UPDATE SET asset = excluded.asset, source = excluded.source, updated_at_ms = excluded.updated_at_ms
	`, c.ContactID, c.Value, source, nowMs)
	return err
}

// setAddressAsset saves or clears one address's payment asset.
func setAddressAsset(ctx context.Context, tx *sql.Tx, c PreferenceChange, source string, nowMs int64) error {
	if c.Value == "" {
		_, err := tx.ExecContext(ctx, `DELETE FROM memory_address_assets WHERE lower(address) = lower(?)`, c.Address)
		return err
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO memory_address_assets (address, asset, source, updated_at_ms) VALUES (?, ?, ?, ?)
		ON CONFLICT (address) DO UPDATE SET asset = excluded.asset, source = excluded.source, updated_at_ms = excluded.updated_at_ms
	`, c.Address, c.Value, source, nowMs)
	return err
}

// addressShape reports whether v is a 0x address of 40 hex digits.
func addressShape(v string) bool {
	if len(v) != 42 || v[:2] != "0x" {
		return false
	}
	for _, r := range v[2:] {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

// preferenceColumn returns the column of key after checking the shape of value: a token
// symbol of 1 to 16 letters and digits, or short or normal. "" clears either.
func preferenceColumn(key, value string) (string, error) {
	switch key {
	case PrefDefaultAsset:
		if value != "" && !symbolShape(value) {
			return "", fmt.Errorf("%w: default asset %q", ErrInvalidPreference, value)
		}
		return "default_asset", nil
	case PrefReplyLength:
		if value != "" && value != "short" && value != "normal" {
			return "", fmt.Errorf("%w: reply length %q", ErrInvalidPreference, value)
		}
		return "reply_length", nil
	}
	return "", fmt.Errorf("%w: key %q", ErrInvalidPreference, key)
}

func symbolShape(v string) bool {
	if len(v) < 1 || len(v) > 16 {
		return false
	}
	for _, r := range v {
		if (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// ClearPreferences forgets every saved preference, the contacts' and addresses' payment
// assets included.
func (s *Store) ClearPreferences(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{`DELETE FROM memory_preferences`, `DELETE FROM memory_contact_assets`, `DELETE FROM memory_address_assets`} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Memory note limits (DA-126, Proposed): at most MaxMemoryNotes notes, each at most
// MaxMemoryNoteRunes characters, so a recall of every note stays small enough for a local
// model's context window.
const (
	MaxMemoryNotes     = 20
	MaxMemoryNoteRunes = 280
)

var (
	// ErrMemoryNotesFull is returned when MaxMemoryNotes notes are saved.
	ErrMemoryNotesFull = errors.New("store: memory notes are full")
	// ErrMemoryNoteExists is returned for a note whose text a saved note already has,
	// ignoring case.
	ErrMemoryNoteExists = errors.New("store: memory note exists")
	// ErrInvalidMemoryNote is an empty or too long note, or an unknown source.
	ErrInvalidMemoryNote = errors.New("store: invalid memory note")
)

// MemoryNote is a note the user saved, as the user typed it.
type MemoryNote struct {
	ID          int64
	Text        string
	Source      string
	CreatedAtMs int64
}

// AddMemoryNote saves a note and returns its ID. It refuses an empty or too long note, an
// unknown source, a duplicate and a note past MaxMemoryNotes, in one transaction.
func (s *Store) AddMemoryNote(ctx context.Context, text, source string, nowMs int64) (int64, error) {
	if n := len([]rune(text)); n == 0 || n > MaxMemoryNoteRunes || (source != PrefSourceSettings && source != PrefSourceChat) {
		return 0, ErrInvalidMemoryNote
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	// The duplicate check folds case in Go: SQLite's lower() folds ASCII letters only.
	rows, err := tx.QueryContext(ctx, `SELECT text FROM memory_notes`)
	if err != nil {
		return 0, err
	}
	count, same := 0, false
	for rows.Next() {
		var saved string
		if err := rows.Scan(&saved); err != nil {
			rows.Close()
			return 0, err
		}
		count++
		same = same || strings.EqualFold(saved, text)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	switch {
	case same:
		return 0, ErrMemoryNoteExists
	case count >= MaxMemoryNotes:
		return 0, ErrMemoryNotesFull
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO memory_notes (text, source, created_at_ms) VALUES (?, ?, ?)`, text, source, nowMs)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// ListMemoryNotes returns the saved notes, oldest first.
func (s *Store) ListMemoryNotes(ctx context.Context) ([]MemoryNote, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, text, source, created_at_ms FROM memory_notes ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MemoryNote
	for rows.Next() {
		var n MemoryNote
		if err := rows.Scan(&n.ID, &n.Text, &n.Source, &n.CreatedAtMs); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// CountMemoryNotes returns how many notes are saved.
func (s *Store) CountMemoryNotes(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM memory_notes`).Scan(&n)
	return n, err
}

// DeleteMemoryNote deletes one note and reports whether it existed.
func (s *Store) DeleteMemoryNote(ctx context.Context, id int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM memory_notes WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// UIPreferences are the theme and last view the desktop UI restores on launch.
type UIPreferences struct {
	Theme    string
	LastView string
}

// DefaultUIPreferences apply until the user saves a choice.
var DefaultUIPreferences = UIPreferences{Theme: "dark", LastView: "agent"}

var (
	uiThemes = []string{"dark", "light"}
	uiViews  = []string{"agent", "overview", "approvals", "contacts", "wallet", "settings"}
)

// ErrInvalidUIPreference is a theme or last view outside the closed lists.
var ErrInvalidUIPreference = errors.New("store: invalid UI preference")

// GetUIPreferences returns the saved UI preferences, or DefaultUIPreferences when none were saved.
func (s *Store) GetUIPreferences(ctx context.Context) (UIPreferences, error) {
	var p UIPreferences
	err := s.db.QueryRowContext(ctx, `SELECT theme, last_view FROM ui_preferences WHERE id = 1`).Scan(&p.Theme, &p.LastView)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultUIPreferences, nil
	}
	return p, err
}

// SetUIPreferences saves p after checking both values against their closed lists.
func (s *Store) SetUIPreferences(ctx context.Context, p UIPreferences, nowMs int64) error {
	if !slices.Contains(uiThemes, p.Theme) || !slices.Contains(uiViews, p.LastView) {
		return fmt.Errorf("%w: theme %q, last view %q", ErrInvalidUIPreference, p.Theme, p.LastView)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO ui_preferences (id, theme, last_view, updated_at_ms) VALUES (1, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET theme = excluded.theme, last_view = excluded.last_view, updated_at_ms = excluded.updated_at_ms
	`, p.Theme, p.LastView, nowMs)
	return err
}
