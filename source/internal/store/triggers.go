package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"accesslayer/internal/core"
)

// Background drafts (migration 51, Proposal DA-111): owner refs, saved orders and trigger
// turns.

// TriggerTurn is the config hash of a trigger turn: a turn that a background worker opens
// with no model call, to save the draft of an approved record. Its system message holds the
// Go fact that started it; model replay leaves such turns out, and the model learns of the
// draft from the conversation's events.
const TriggerTurn = "trigger-v1"

// Owner ref kinds.
const (
	RefPosition = "position"
	RefOrder    = "order"
)

// OwnerRef is one owner_refs row: the conversation's ref of an ID that names the owner on
// chain or in the app.
type OwnerRef struct {
	ConversationID string
	Ref            string
	Kind           string
	Domain         string
	Value          string
}

// ErrInvalidOwnerRef is returned for a ref, kind, domain or value outside the rules of
// owner_refs.
var ErrInvalidOwnerRef = errors.New("store: invalid owner ref")

// GiveOwnerRef returns the conversation's ref of value, creating the next one of its kind
// (P1, P2, ... for positions; O1, O2, ... for orders) on first use.
func (s *Store) GiveOwnerRef(ctx context.Context, conversationID, kind, domain, value string, nowMs int64) (string, error) {
	prefix := map[string]string{RefPosition: "P", RefOrder: "O"}[kind]
	if prefix == "" || domain == "" || len(domain) > 32 || value == "" || len(value) > 128 {
		return "", ErrInvalidOwnerRef
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	var ref string
	err = tx.QueryRowContext(ctx, `SELECT ref FROM owner_refs WHERE conversation_id = ? AND kind = ? AND domain = ? AND value = ?`,
		conversationID, kind, domain, value).Scan(&ref)
	if err == nil {
		return ref, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM owner_refs WHERE conversation_id = ? AND kind = ?`, conversationID, kind).Scan(&n); err != nil {
		return "", err
	}
	ref = prefix + strconv.Itoa(n+1)
	if _, err := tx.ExecContext(ctx, `INSERT INTO owner_refs (conversation_id, ref, kind, domain, value, created_at_ms) VALUES (?, ?, ?, ?, ?, ?)`,
		conversationID, ref, kind, domain, value, nowMs); err != nil {
		return "", fmt.Errorf("store: insert owner ref: %w", err)
	}
	return ref, tx.Commit()
}

// ResolveOwnerRef returns the row of a conversation's ref, or ErrNotFound.
func (s *Store) ResolveOwnerRef(ctx context.Context, conversationID, ref string) (OwnerRef, error) {
	r := OwnerRef{ConversationID: conversationID, Ref: ref}
	err := s.db.QueryRowContext(ctx, `SELECT kind, domain, value FROM owner_refs WHERE conversation_id = ? AND ref = ?`,
		conversationID, ref).Scan(&r.Kind, &r.Domain, &r.Value)
	if errors.Is(err, sql.ErrNoRows) {
		return OwnerRef{}, ErrNotFound
	}
	return r, err
}

// Saved order states.
const (
	SavedOrderOpen      = "open"
	SavedOrderDrafted   = "drafted"
	SavedOrderCancelled = "cancelled"
	SavedOrderExpired   = "expired"
	SavedOrderFailed    = "failed"
)

// SavedOrder is one saved_orders row: a typed trigger and the draft_action arguments that
// its draft takes.
type SavedOrder struct {
	ID             string
	ConversationID string
	Owner          core.Address
	ChainID        core.ChainID
	Source         string
	Direction      string
	Threshold      string
	ActionJSON     string
	State          string
	DraftID        string
	Reason         string
	ExpiresAtMs    int64
	CreatedAtMs    int64
	UpdatedAtMs    int64
}

// InsertSavedOrder stores an open saved order.
func (s *Store) InsertSavedOrder(ctx context.Context, o SavedOrder) error {
	if o.ID == "" || o.State != SavedOrderOpen || o.Owner.IsZero() {
		return fmt.Errorf("store: invalid saved order")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO saved_orders (id, conversation_id, owner, chain_id, source, direction, threshold, action_json, state,
			expires_at_ms, created_at_ms, updated_at_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'open', ?, ?, ?)
	`, o.ID, o.ConversationID, o.Owner[:], uint64(o.ChainID), o.Source, o.Direction, o.Threshold, o.ActionJSON,
		o.ExpiresAtMs, o.CreatedAtMs, o.CreatedAtMs)
	return err
}

const savedOrderColumns = `id, conversation_id, owner, chain_id, source, direction, threshold, action_json, state,
	COALESCE(draft_id, ''), reason, expires_at_ms, created_at_ms, updated_at_ms`

func scanSavedOrder(sc rowScanner) (SavedOrder, error) {
	var o SavedOrder
	var owner []byte
	var chain uint64
	err := sc.Scan(&o.ID, &o.ConversationID, &owner, &chain, &o.Source, &o.Direction, &o.Threshold, &o.ActionJSON, &o.State,
		&o.DraftID, &o.Reason, &o.ExpiresAtMs, &o.CreatedAtMs, &o.UpdatedAtMs)
	if errors.Is(err, sql.ErrNoRows) {
		return o, ErrNotFound
	}
	if err != nil {
		return o, err
	}
	if len(owner) != 20 {
		return o, errors.New("store: malformed saved order row")
	}
	copy(o.Owner[:], owner)
	o.ChainID = core.ChainID(chain)
	return o, nil
}

// GetSavedOrder returns one saved order of a conversation.
func (s *Store) GetSavedOrder(ctx context.Context, conversationID, id string) (SavedOrder, error) {
	return scanSavedOrder(s.db.QueryRowContext(ctx, `SELECT `+savedOrderColumns+` FROM saved_orders WHERE conversation_id = ? AND id = ?`, conversationID, id))
}

// ListSavedOrders returns a conversation's saved orders, newest first; with open set, only
// the open ones of every conversation.
func (s *Store) ListSavedOrders(ctx context.Context, conversationID string, open bool) ([]SavedOrder, error) {
	q, args := `SELECT `+savedOrderColumns+` FROM saved_orders WHERE conversation_id = ? ORDER BY created_at_ms DESC, id`, []any{conversationID}
	if open {
		q, args = `SELECT `+savedOrderColumns+` FROM saved_orders WHERE state = 'open' ORDER BY created_at_ms, id`, nil
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SavedOrder
	for rows.Next() {
		o, err := scanSavedOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// CloseSavedOrder moves an open saved order to state, with the draft that it saved or the
// reason it ended. It returns ErrNotFound when the order is no longer open, so a worker and
// a cancel never both close it.
func (s *Store) CloseSavedOrder(ctx context.Context, id, state, draftID, reason string, nowMs int64) error {
	switch state {
	case SavedOrderDrafted, SavedOrderCancelled, SavedOrderExpired, SavedOrderFailed:
	default:
		return fmt.Errorf("store: %q does not close a saved order", state)
	}
	var draft any
	if draftID != "" {
		draft = draftID
	}
	res, err := s.db.ExecContext(ctx, `UPDATE saved_orders SET state = ?, draft_id = ?, reason = ?, updated_at_ms = ? WHERE id = ? AND state = 'open'`,
		state, draft, reason, nowMs, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// StartTriggerTurn opens a running trigger turn in a conversation: a system message with the
// fact that started it, an empty assistant message, and the turns row with TriggerTurn as its
// config hash. The caller saves the draft with SaveDraft and ends the turn with FinishTurn.
func (s *Store) StartTriggerTurn(ctx context.Context, conversationID, turnID, fact string, nowMs int64) error {
	if turnID == "" || fact == "" {
		return fmt.Errorf("store: a trigger turn needs an id and a fact")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM conversations WHERE id = ?`, conversationID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	user, err := appendMessageTx(ctx, tx, Message{ConversationID: conversationID, Role: RoleSystem, TurnID: turnID, Text: fact,
		Status: StatusComplete, CreatedAtMs: nowMs, UpdatedAtMs: nowMs})
	if err != nil {
		return err
	}
	assistant, err := appendMessageTx(ctx, tx, Message{ConversationID: conversationID, Role: RoleAssistant, TurnID: turnID,
		Status: StatusStreaming, CreatedAtMs: nowMs, UpdatedAtMs: nowMs})
	if err != nil {
		return err
	}
	if err := insertTurnTx(ctx, tx, user, assistant, NewTurn{ConfigHash: TriggerTurn}, "[]"); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkSavedOrderFilled records, once, that the draft of a drafted saved order confirmed on
// chain: the order keeps its state and takes the reason filled. It returns the order and
// true only for the call that marked it, so its order_filled event is recorded once.
func (s *Store) MarkSavedOrderFilled(ctx context.Context, draftID string, nowMs int64) (SavedOrder, bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE saved_orders SET reason = 'filled', updated_at_ms = ? WHERE draft_id = ? AND state = 'drafted' AND reason <> 'filled'`,
		nowMs, draftID)
	if err != nil {
		return SavedOrder{}, false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return SavedOrder{}, false, nil
	}
	o, err := scanSavedOrder(s.db.QueryRowContext(ctx, `SELECT `+savedOrderColumns+` FROM saved_orders WHERE draft_id = ?`, draftID))
	return o, err == nil, err
}
