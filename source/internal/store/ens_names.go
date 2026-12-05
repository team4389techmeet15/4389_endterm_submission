package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"accesslayer/internal/core"
)

// ErrInvalidENSName is returned for a handle that is not [NAME_N] or a name that is not a
// normalized .eth name.
var ErrInvalidENSName = errors.New("store: invalid ENS name or handle")

var ensHandleRe = regexp.MustCompile(`^\[NAME_[1-9][0-9]*\]$`)

// ENSName is a user-typed ENS name that ingress replaced with Handle in one conversation.
type ENSName struct {
	ConversationID string
	Handle         string
	Name           string
}

// ValidENSName reports whether name has the shape of a .eth name that ens.Normalize
// returns: valid UTF-8 of at most 255 bytes, with at least two labels of 1 to 63 bytes
// ending in "eth". ASCII characters are lower-case letters, digits, hyphens and leading
// underscores, no label has "--" in positions 3 and 4, and no character is a space or a
// control character. The rest of ENSIP-15 is checked by ens.Normalize before a name
// reaches the store.
func ValidENSName(name string) bool {
	if len(name) > 255 || !utf8.ValidString(name) {
		return false
	}
	labels := strings.Split(name, ".")
	if len(labels) < 2 || labels[len(labels)-1] != "eth" {
		return false
	}
	for _, label := range labels {
		if len(label) < 1 || len(label) > 63 || (len(label) >= 4 && label[2:4] == "--") {
			return false
		}
		leading := true
		for _, r := range label {
			if r == '_' {
				if !leading {
					return false
				}
				continue
			}
			leading = false
			if unicode.IsSpace(r) || unicode.IsControl(r) {
				return false
			}
			if r < utf8.RuneSelf && !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '-' {
				return false
			}
		}
	}
	return true
}

// SaveENSName stores n and returns its handle. A name that the conversation already holds
// keeps its first handle, and the handle in n is then ignored.
func (s *Store) SaveENSName(ctx context.Context, n ENSName, nowMs int64) (string, error) {
	if n.ConversationID == "" || !ensHandleRe.MatchString(n.Handle) || !ValidENSName(n.Name) {
		return "", ErrInvalidENSName
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("store: begin ens name: %w", err)
	}
	defer tx.Rollback()
	var existing string
	err = tx.QueryRowContext(ctx, `SELECT handle FROM ens_names WHERE conversation_id = ? AND name = ?`,
		n.ConversationID, n.Name).Scan(&existing)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("store: read ens name: %w", err)
	}
	if err := insertENSNameTx(ctx, tx, n, nowMs); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("store: commit ens name: %w", err)
	}
	return n.Handle, nil
}

func insertENSNameTx(ctx context.Context, tx *sql.Tx, n ENSName, nowMs int64) error {
	if n.ConversationID == "" || !ensHandleRe.MatchString(n.Handle) || !ValidENSName(n.Name) {
		return ErrInvalidENSName
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO ens_names (conversation_id, handle, name, created_at_ms) VALUES (?, ?, ?, ?)
	`, n.ConversationID, n.Handle, n.Name, nowMs); err != nil {
		return fmt.Errorf("store: save ens name: %w", err)
	}
	return nil
}

// LookupENSName returns the name behind handle in one conversation, or ErrNotFound.
func (s *Store) LookupENSName(ctx context.Context, conversationID, handle string) (ENSName, error) {
	n := ENSName{ConversationID: conversationID, Handle: handle}
	err := s.db.QueryRowContext(ctx, `SELECT name FROM ens_names WHERE conversation_id = ? AND handle = ?`,
		conversationID, handle).Scan(&n.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return ENSName{}, ErrNotFound
	}
	if err != nil {
		return ENSName{}, fmt.Errorf("store: lookup ens name: %w", err)
	}
	return n, nil
}

// ListENSNames returns the names of one conversation in the order they were saved.
func (s *Store) ListENSNames(ctx context.Context, conversationID string) ([]ENSName, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT handle, name FROM ens_names WHERE conversation_id = ? ORDER BY created_at_ms, rowid
	`, conversationID)
	if err != nil {
		return nil, fmt.Errorf("store: list ens names: %w", err)
	}
	defer rows.Close()
	var out []ENSName
	for rows.Next() {
		n := ENSName{ConversationID: conversationID}
		if err := rows.Scan(&n.Handle, &n.Name); err != nil {
			return nil, fmt.Errorf("store: scan ens name: %w", err)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ENSLookup is one resolution of a typed ENS name that a chat turn made before the model
// saw the turn (ens_lookups).
type ENSLookup struct {
	ConversationID string
	TurnSeq        int
	Name           string
	Address        core.Address
	ChainID        uint64
	BlockNumber    uint64
	PointsBack     bool
	ResolvedAtMs   int64
}

// SaveENSLookup records one resolution of a conversation's ENS name.
func (s *Store) SaveENSLookup(ctx context.Context, l ENSLookup) error {
	if l.ConversationID == "" || l.TurnSeq < 0 || !ValidENSName(l.Name) || l.Address == (core.Address{}) ||
		l.ChainID == 0 || l.ResolvedAtMs <= 0 {
		return ErrInvalidENSName
	}
	pointsBack := 0
	if l.PointsBack {
		pointsBack = 1
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO ens_lookups (conversation_id, turn_seq, name, address, chain_id, block_number, points_back, resolved_at_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, l.ConversationID, l.TurnSeq, l.Name, l.Address[:], l.ChainID, l.BlockNumber, pointsBack, l.ResolvedAtMs); err != nil {
		return fmt.Errorf("store: save ens lookup: %w", err)
	}
	return nil
}

// ListENSLookups returns the resolutions of one conversation, oldest first.
func (s *Store) ListENSLookups(ctx context.Context, conversationID string) ([]ENSLookup, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT turn_seq, name, address, chain_id, block_number, points_back, resolved_at_ms
		FROM ens_lookups WHERE conversation_id = ? ORDER BY id
	`, conversationID)
	if err != nil {
		return nil, fmt.Errorf("store: list ens lookups: %w", err)
	}
	defer rows.Close()
	var out []ENSLookup
	for rows.Next() {
		l := ENSLookup{ConversationID: conversationID}
		var addr []byte
		var pointsBack int
		if err := rows.Scan(&l.TurnSeq, &l.Name, &addr, &l.ChainID, &l.BlockNumber, &pointsBack, &l.ResolvedAtMs); err != nil {
			return nil, fmt.Errorf("store: read ens lookup: %w", err)
		}
		if len(addr) != len(l.Address) {
			return nil, fmt.Errorf("store: ens lookup address has %d bytes", len(addr))
		}
		copy(l.Address[:], addr)
		l.PointsBack = pointsBack == 1
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list ens lookups: %w", err)
	}
	return out, nil
}
