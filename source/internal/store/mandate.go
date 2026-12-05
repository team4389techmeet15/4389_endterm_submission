package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"accesslayer/internal/core"
)

// MandateKind names the three linked entries of one action: what the user asked, what the
// user approved and what was signed.
type MandateKind string

const (
	MandateAsked    MandateKind = "asked"
	MandateApproved MandateKind = "approved"
	MandateSigned   MandateKind = "signed"
)

func (k MandateKind) valid() bool {
	return k == MandateAsked || k == MandateApproved || k == MandateSigned
}

// maxMandateBodyBytes matches the CHECK of migration 0011.
const maxMandateBodyBytes = 32768

// mandateDomain separates mandate hashes from every other SHA-256 in the app.
const mandateDomain = "accesslayer mandate entry v1\n"

var errInvalidMandateEntry = errors.New("store: invalid mandate entry")

// MandateEntry is one stored mandate entry. It is filed under exactly one owner: the turn
// that proposed a payment, a grant request, or a call action (its own table,
// call_mandate_entries). Body is the exact JSON the hash covers; a
// later entry binds an earlier one by naming its hash in its own body.
type MandateEntry struct {
	Seq              int64
	TurnID           string
	GrantOperationID string
	CallActionID     string
	Kind             MandateKind
	// ActionID groups the entries of one action: the turn id for a request entry, the
	// review id of a payment, or the wallet operation id of a grant request.
	ActionID    string
	Hash        [32]byte
	Body        string
	CreatedAtMs int64
}

// MandateHash is the hash an entry body is stored and linked under.
func MandateHash(body string) [32]byte {
	return sha256.Sum256([]byte(mandateDomain + body))
}

func checkMandateEntry(e MandateEntry) error {
	owners := 0
	for _, o := range []string{e.TurnID, e.GrantOperationID, e.CallActionID} {
		if o != "" {
			owners++
		}
	}
	if owners != 1 || (e.CallActionID != "" && !core.ValidScope(e.CallActionID)) || !e.Kind.valid() || !core.ValidScope(e.ActionID) ||
		len(e.Body) == 0 || len(e.Body) > maxMandateBodyBytes || e.Body[0] != '{' {
		return errInvalidMandateEntry
	}
	var tag struct {
		Kind MandateKind `json:"kind"`
	}
	if err := json.Unmarshal([]byte(e.Body), &tag); err != nil || tag.Kind != e.Kind {
		return errInvalidMandateEntry
	}
	return nil
}

// AppendMandateEntries stores entries in one transaction, in order. The store computes
// each hash from its body. An entry whose owner already holds the same body is skipped, so
// writing the same request entry for a second approval adds nothing.
func (s *Store) AppendMandateEntries(ctx context.Context, entries []MandateEntry) error {
	for _, e := range entries {
		if err := checkMandateEntry(e); err != nil {
			return err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, e := range entries {
		hash := MandateHash(e.Body)
		var err error
		if e.CallActionID != "" {
			_, err = tx.ExecContext(ctx, `
				INSERT INTO call_mandate_entries (call_action_id, kind, action_id, hash, body, created_at_ms)
				VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT DO NOTHING
			`, e.CallActionID, string(e.Kind), e.ActionID, hash[:], e.Body, e.CreatedAtMs)
		} else {
			_, err = tx.ExecContext(ctx, `
				INSERT INTO mandate_entries (turn_id, grant_operation_id, kind, action_id, hash, body, created_at_ms)
				VALUES (?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT DO NOTHING
			`, nullableText(e.TurnID), nullableText(e.GrantOperationID), string(e.Kind), e.ActionID, hash[:], e.Body, e.CreatedAtMs)
		}
		if err != nil {
			return fmt.Errorf("store: insert mandate entry: %w", err)
		}
	}
	return tx.Commit()
}

const mandateColumns = `SELECT seq, COALESCE(turn_id, ''), COALESCE(grant_operation_id, ''), '', kind, action_id, hash, body, created_at_ms
	FROM mandate_entries`

const callMandateColumns = `SELECT seq, '', '', call_action_id, kind, action_id, hash, body, created_at_ms
	FROM call_mandate_entries`

// ListMandateEntriesForTurn returns the entries filed under a turn, in write order.
func (s *Store) ListMandateEntriesForTurn(ctx context.Context, turnID string) ([]MandateEntry, error) {
	return s.listMandateEntries(ctx, mandateColumns+` WHERE turn_id = ? ORDER BY seq`, turnID)
}

// ListMandateEntriesForGrant returns the entries filed under a grant request, in write order.
func (s *Store) ListMandateEntriesForGrant(ctx context.Context, operationID string) ([]MandateEntry, error) {
	return s.listMandateEntries(ctx, mandateColumns+` WHERE grant_operation_id = ? ORDER BY seq`, operationID)
}

// ListMandateEntriesForCall returns the entries filed under a call action, in write order.
func (s *Store) ListMandateEntriesForCall(ctx context.Context, callActionID string) ([]MandateEntry, error) {
	return s.listMandateEntries(ctx, callMandateColumns+` WHERE call_action_id = ? ORDER BY seq`, callActionID)
}

// MandateEntriesForAction returns the entries of one kind with an action id, in write order.
// The entries of one action live in one table.
func (s *Store) MandateEntriesForAction(ctx context.Context, actionID string, kind MandateKind) ([]MandateEntry, error) {
	out, err := s.listMandateEntries(ctx, mandateColumns+` WHERE action_id = ? AND kind = ? ORDER BY seq`, actionID, string(kind))
	if err != nil {
		return nil, err
	}
	calls, err := s.listMandateEntries(ctx, callMandateColumns+` WHERE action_id = ? AND kind = ? ORDER BY seq`, actionID, string(kind))
	return append(out, calls...), err
}

// MandateEntriesByHash returns the stored entries with any of the hashes, under any owner,
// in write order.
func (s *Store) MandateEntriesByHash(ctx context.Context, hashes [][32]byte) ([]MandateEntry, error) {
	if len(hashes) == 0 {
		return nil, nil
	}
	args := make([]any, len(hashes))
	for i, h := range hashes {
		args[i] = h[:]
	}
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(hashes)), ", ")
	out, err := s.listMandateEntries(ctx, mandateColumns+` WHERE hash IN (`+marks+`) ORDER BY seq`, args...)
	if err != nil {
		return nil, err
	}
	calls, err := s.listMandateEntries(ctx, callMandateColumns+` WHERE hash IN (`+marks+`) ORDER BY seq`, args...)
	return append(out, calls...), err
}

func (s *Store) listMandateEntries(ctx context.Context, query string, args ...any) ([]MandateEntry, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list mandate entries: %w", err)
	}
	defer rows.Close()
	var out []MandateEntry
	for rows.Next() {
		var e MandateEntry
		var kind string
		var hash []byte
		if err := rows.Scan(&e.Seq, &e.TurnID, &e.GrantOperationID, &e.CallActionID, &kind, &e.ActionID, &hash, &e.Body, &e.CreatedAtMs); err != nil {
			return nil, err
		}
		if len(hash) != 32 {
			return nil, errInvalidMandateEntry
		}
		e.Kind, e.Hash = MandateKind(kind), [32]byte(hash)
		out = append(out, e)
	}
	return out, rows.Err()
}
