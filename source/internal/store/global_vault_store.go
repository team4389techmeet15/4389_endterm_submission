package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"accesslayer/internal/core"
)

var (
	// ErrInvalidGlobalEntity is returned when a GlobalEntity fails validation before persistence.
	ErrInvalidGlobalEntity = errors.New("store: invalid global entity")
	// ErrGlobalEntityExists is returned when a wallet/contact address already exists in global_entities.
	ErrGlobalEntityExists = errors.New("store: global entity address already exists")
)

// GlobalEntityKind classifies a durable entity in the Global Vault.
type GlobalEntityKind string

const (
	GlobalKindWallet  GlobalEntityKind = "wallet"
	GlobalKindContact GlobalEntityKind = "contact"
	GlobalKindAmount  GlobalEntityKind = "amount"
)

// Valid reports whether k is a supported Global Vault entity kind.
func (k GlobalEntityKind) Valid() bool {
	return k == GlobalKindWallet || k == GlobalKindContact || k == GlobalKindAmount
}

// GlobalEntitySource classifies how a Global Vault entity was created.
type GlobalEntitySource string

const (
	GlobalSourceWallet   GlobalEntitySource = "wallet"
	GlobalSourceSettings GlobalEntitySource = "settings"
	GlobalSourceChat     GlobalEntitySource = "chat"
	GlobalSourcePromoted GlobalEntitySource = "promoted"
	GlobalSourceMemory   GlobalEntitySource = "memory"
)

// Valid reports whether s is a supported Global Vault entity source.
func (s GlobalEntitySource) Valid() bool {
	switch s {
	case GlobalSourceWallet, GlobalSourceSettings, GlobalSourceChat, GlobalSourcePromoted, GlobalSourceMemory:
		return true
	default:
		return false
	}
}

// closedGenericRoles is the exact closed allowlist of safe generic kinship/social roles.
var closedGenericRoles = map[string]bool{
	"mom": true, "mother": true, "dad": true, "father": true, "parent": true,
	"brother": true, "sister": true, "sibling": true,
	"wife": true, "husband": true, "spouse": true, "partner": true,
	"friend": true, "landlord": true, "roommate": true, "coworker": true, "boss": true,
}

// GenericRoleForLabel returns the allowlisted generic role for a normalized label key, or "".
func GenericRoleForLabel(labelKey string) string {
	k := strings.ToLower(strings.TrimSpace(labelKey))
	if closedGenericRoles[k] {
		return k
	}
	return ""
}

// ValidGlobalEntityID reports whether id matches the global_entities primary key contract.
func ValidGlobalEntityID(id string) bool {
	return strings.HasPrefix(id, "ent_") && len(id) >= 8 && len(id) <= 64
}

// GlobalContactEntityID returns a stable global_entities ID for a contact row ID.
func GlobalContactEntityID(contactID string) string {
	if ValidGlobalEntityID(contactID) {
		return contactID
	}
	sum := sha256.Sum256([]byte("contact:" + contactID))
	return "ent_c_" + hex.EncodeToString(sum[:12])
}

// GlobalWalletEntityID returns a stable global_entities ID for a wallet address.
func GlobalWalletEntityID(addr core.Address) string {
	sum := sha256.Sum256([]byte("wallet:" + addr.LowerHex()))
	return "ent_w_" + hex.EncodeToString(sum[:12])
}

// GlobalEntity is one durable identity or standing amount stored in global_entities.
type GlobalEntity struct {
	ID             string
	Kind           GlobalEntityKind
	Label          string
	LabelKey       string
	CanonicalValue string
	GenericRole    string
	MetaJSON       string
	Source         GlobalEntitySource
	ConfirmedAtMs  int64
	CreatedAtMs    int64
	UpdatedAtMs    int64
}

func validateGlobalEntity(e GlobalEntity) error {
	if !ValidGlobalEntityID(e.ID) {
		return fmt.Errorf("%w: id must start with ent_ and be 8..64 bytes", ErrInvalidGlobalEntity)
	}
	if !e.Kind.Valid() {
		return fmt.Errorf("%w: invalid kind %q", ErrInvalidGlobalEntity, e.Kind)
	}
	if len(strings.TrimSpace(e.Label)) == 0 || len(e.Label) > 128 {
		return fmt.Errorf("%w: label must be 1..128 bytes", ErrInvalidGlobalEntity)
	}
	if len(strings.TrimSpace(e.LabelKey)) == 0 || len(e.LabelKey) > 128 {
		return fmt.Errorf("%w: label_key must be 1..128 bytes", ErrInvalidGlobalEntity)
	}
	if len(strings.TrimSpace(e.CanonicalValue)) == 0 || len(e.CanonicalValue) > 128 {
		return fmt.Errorf("%w: canonical_value must be 1..128 bytes", ErrInvalidGlobalEntity)
	}
	if e.Kind == GlobalKindWallet || e.Kind == GlobalKindContact {
		addr, err := core.ParseAddress(e.CanonicalValue)
		if err != nil || addr.Checksum() != e.CanonicalValue {
			return fmt.Errorf("%w: canonical_value must be a checksummed 0x address", ErrInvalidGlobalEntity)
		}
		if e.Kind == GlobalKindWallet && addr.IsZero() {
			return fmt.Errorf("%w: wallet address cannot be zero", ErrInvalidGlobalEntity)
		}
	}
	if e.GenericRole != "" && !closedGenericRoles[e.GenericRole] {
		return fmt.Errorf("%w: generic_role %q is not in allowlist", ErrInvalidGlobalEntity, e.GenericRole)
	}
	if e.MetaJSON != "" && !json.Valid([]byte(e.MetaJSON)) {
		return fmt.Errorf("%w: meta_json must be valid JSON", ErrInvalidGlobalEntity)
	}
	if !e.Source.Valid() {
		return fmt.Errorf("%w: invalid source %q", ErrInvalidGlobalEntity, e.Source)
	}
	if e.ConfirmedAtMs <= 0 {
		return fmt.Errorf("%w: confirmed_at_ms must be > 0", ErrInvalidGlobalEntity)
	}
	return nil
}

// UpsertGlobalEntity inserts or updates a durable entity in global_entities.
func (s *Store) UpsertGlobalEntity(ctx context.Context, e GlobalEntity) error {
	if e.UpdatedAtMs == 0 {
		e.UpdatedAtMs = e.CreatedAtMs
	}
	if err := validateGlobalEntity(e); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO global_entities (
			id, kind, label, label_key, canonical_value, generic_role, meta_json,
			source, confirmed_at_ms, created_at_ms, updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			kind = excluded.kind,
			label = excluded.label,
			label_key = excluded.label_key,
			canonical_value = excluded.canonical_value,
			generic_role = excluded.generic_role,
			meta_json = excluded.meta_json,
			source = excluded.source,
			confirmed_at_ms = excluded.confirmed_at_ms,
			updated_at_ms = excluded.updated_at_ms
	`, e.ID, string(e.Kind), e.Label, e.LabelKey, e.CanonicalValue, e.GenericRole, e.MetaJSON,
		string(e.Source), e.ConfirmedAtMs, e.CreatedAtMs, e.UpdatedAtMs)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return ErrGlobalEntityExists
		}
		return fmt.Errorf("store: upsert global entity %s: %w", e.ID, err)
	}
	return nil
}

// GetGlobalEntity loads one GlobalEntity by ID.
func (s *Store) GetGlobalEntity(ctx context.Context, id string) (GlobalEntity, error) {
	if id == "" {
		return GlobalEntity{}, ErrNotFound
	}
	var e GlobalEntity
	var kind, source string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, kind, label, label_key, canonical_value, generic_role, meta_json,
		       source, confirmed_at_ms, created_at_ms, updated_at_ms
		FROM global_entities
		WHERE id = ?
	`, id).Scan(
		&e.ID, &kind, &e.Label, &e.LabelKey, &e.CanonicalValue, &e.GenericRole, &e.MetaJSON,
		&source, &e.ConfirmedAtMs, &e.CreatedAtMs, &e.UpdatedAtMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return GlobalEntity{}, ErrNotFound
	}
	if err != nil {
		return GlobalEntity{}, fmt.Errorf("store: get global entity %s: %w", id, err)
	}
	e.Kind = GlobalEntityKind(kind)
	e.Source = GlobalEntitySource(source)
	return e, nil
}

// GetGlobalEntityByAddress looks up a wallet or contact entity by checksummed address.
func (s *Store) GetGlobalEntityByAddress(ctx context.Context, canonicalAddr string) (GlobalEntity, error) {
	if canonicalAddr == "" {
		return GlobalEntity{}, ErrNotFound
	}
	var e GlobalEntity
	var kind, source string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, kind, label, label_key, canonical_value, generic_role, meta_json,
		       source, confirmed_at_ms, created_at_ms, updated_at_ms
		FROM global_entities
		WHERE canonical_value = ? AND kind IN ('wallet', 'contact')
	`, canonicalAddr).Scan(
		&e.ID, &kind, &e.Label, &e.LabelKey, &e.CanonicalValue, &e.GenericRole, &e.MetaJSON,
		&source, &e.ConfirmedAtMs, &e.CreatedAtMs, &e.UpdatedAtMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return GlobalEntity{}, ErrNotFound
	}
	if err != nil {
		return GlobalEntity{}, fmt.Errorf("store: get global entity by address: %w", err)
	}
	e.Kind = GlobalEntityKind(kind)
	e.Source = GlobalEntitySource(source)
	return e, nil
}

// ListGlobalEntities returns global_entities rows, optionally filtered by kind when kind != "".
func (s *Store) ListGlobalEntities(ctx context.Context, kind GlobalEntityKind) ([]GlobalEntity, error) {
	if kind == "" {
		return s.queryGlobalEntities(ctx, `
			SELECT id, kind, label, label_key, canonical_value, generic_role, meta_json,
			       source, confirmed_at_ms, created_at_ms, updated_at_ms
			FROM global_entities
			ORDER BY kind, label_key, id
		`)
	}
	if !kind.Valid() {
		return nil, fmt.Errorf("%w: invalid kind %q", ErrInvalidGlobalEntity, kind)
	}
	return s.queryGlobalEntities(ctx, `
		SELECT id, kind, label, label_key, canonical_value, generic_role, meta_json,
		       source, confirmed_at_ms, created_at_ms, updated_at_ms
		FROM global_entities
		WHERE kind = ?
		ORDER BY label_key, id
	`, string(kind))
}

// ListGlobalEntitiesByLabelKey returns global_entities of kind matching labelKey.
func (s *Store) ListGlobalEntitiesByLabelKey(ctx context.Context, kind GlobalEntityKind, labelKey string) ([]GlobalEntity, error) {
	if !kind.Valid() {
		return nil, fmt.Errorf("%w: invalid kind %q", ErrInvalidGlobalEntity, kind)
	}
	return s.queryGlobalEntities(ctx, `
		SELECT id, kind, label, label_key, canonical_value, generic_role, meta_json,
		       source, confirmed_at_ms, created_at_ms, updated_at_ms
		FROM global_entities
		WHERE kind = ? AND label_key = ?
		ORDER BY id
	`, string(kind), labelKey)
}

func (s *Store) queryGlobalEntities(ctx context.Context, q string, args ...any) ([]GlobalEntity, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query global_entities: %w", err)
	}
	defer rows.Close()
	var out []GlobalEntity
	for rows.Next() {
		var e GlobalEntity
		var kind, source string
		if err := rows.Scan(
			&e.ID, &kind, &e.Label, &e.LabelKey, &e.CanonicalValue, &e.GenericRole, &e.MetaJSON,
			&source, &e.ConfirmedAtMs, &e.CreatedAtMs, &e.UpdatedAtMs,
		); err != nil {
			return nil, fmt.Errorf("store: scan global_entity: %w", err)
		}
		e.Kind = GlobalEntityKind(kind)
		e.Source = GlobalEntitySource(source)
		out = append(out, e)
	}
	return out, rows.Err()
}

// DeleteGlobalEntity removes one GlobalEntity by ID.
func (s *Store) DeleteGlobalEntity(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM global_entities WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete global entity %s: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SyncWalletEntity ensures global_entities has a durable wallet entry for addr.
// If addr is already stored as a contact entity, it leaves the existing row intact
// and returns it so idx_global_entities_unique_addr is respected.
func (s *Store) SyncWalletEntity(ctx context.Context, addr core.Address, nowMs int64) (GlobalEntity, error) {
	if addr.IsZero() {
		return GlobalEntity{}, fmt.Errorf("%w: wallet address cannot be zero", ErrInvalidGlobalEntity)
	}
	if nowMs <= 0 {
		nowMs = 1
	}
	canonical := addr.Checksum()
	if existing, err := s.GetGlobalEntityByAddress(ctx, canonical); err == nil {
		return existing, nil
	} else if !errors.Is(err, ErrNotFound) {
		return GlobalEntity{}, err
	}
	e := GlobalEntity{
		ID:             GlobalWalletEntityID(addr),
		Kind:           GlobalKindWallet,
		Label:          "My Wallet",
		LabelKey:       "my wallet",
		CanonicalValue: canonical,
		Source:         GlobalSourceWallet,
		ConfirmedAtMs:  nowMs,
		CreatedAtMs:    nowMs,
		UpdatedAtMs:    nowMs,
	}
	if err := s.UpsertGlobalEntity(ctx, e); err != nil {
		return GlobalEntity{}, err
	}
	return e, nil
}
