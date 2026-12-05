package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// ConversationContext is one version of a chat's conversation context (migration 0061): what a compaction
// kept of the turns up to and including ThroughTurnSeq. It holds handles only, never the
// values behind them.
type ConversationContext struct {
	ConversationID string
	Version        int
	ThroughTurnSeq int
	// Facts are the facts the user stated, oldest first; a later line overrides an earlier one.
	Facts []string
	// OpenItems are requests, drafts and questions not settled when the conversation context was written.
	OpenItems  []string
	Discussion string
	// Text is the conversation context block exactly as a request carries it.
	Text         string
	TurnsCovered int
	ModelID      string
	InputTokens  int
	OutputTokens int
	CreatedAtMs  int64
}

// ErrContextBehind is returned when a new context version would cover no turn past the latest.
var ErrContextBehind = errors.New("store: conversation context would not move forward")

// LatestConversationContext returns the chat's highest context version, or ErrNotFound.
func (s *Store) LatestConversationContext(ctx context.Context, conversationID string) (ConversationContext, error) {
	return s.scanContext(s.db.QueryRowContext(ctx, contextSelect+`
		WHERE conversation_id = ? ORDER BY version DESC LIMIT 1`, conversationID))
}

// ConversationContextVersion returns one context version of a chat, or ErrNotFound.
func (s *Store) ConversationContextVersion(ctx context.Context, conversationID string, version int) (ConversationContext, error) {
	return s.scanContext(s.db.QueryRowContext(ctx, contextSelect+`
		WHERE conversation_id = ? AND version = ?`, conversationID, version))
}

// SaveConversationContext writes m as the chat's next version and returns it with Version set.
// It refuses a conversation context that covers no turn past the latest version (ErrContextBehind), so two
// compactions that race cannot move the conversation context backwards.
func (s *Store) SaveConversationContext(ctx context.Context, m ConversationContext) (ConversationContext, error) {
	if m.ConversationID == "" || m.ThroughTurnSeq <= 0 || m.TurnsCovered <= 0 || m.Text == "" || m.ModelID == "" {
		return m, errors.New("store: invalid conversation context")
	}
	facts, err := json.Marshal(nonNilStrings(m.Facts))
	if err != nil {
		return m, err
	}
	open, err := json.Marshal(nonNilStrings(m.OpenItems))
	if err != nil {
		return m, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return m, err
	}
	defer func() { _ = tx.Rollback() }()
	var version, through int
	err = tx.QueryRowContext(ctx, `
		SELECT version, through_turn_seq FROM conversation_context
		WHERE conversation_id = ? ORDER BY version DESC LIMIT 1`, m.ConversationID).Scan(&version, &through)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return m, err
	}
	if m.ThroughTurnSeq <= through {
		return m, ErrContextBehind
	}
	m.Version = version + 1
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO conversation_context (conversation_id, version, through_turn_seq, facts_json, open_items_json,
			discussion, context_text, turns_covered, model_id, input_tokens, output_tokens, created_at_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ConversationID, m.Version, m.ThroughTurnSeq, string(facts), string(open), m.Discussion, m.Text,
		m.TurnsCovered, m.ModelID, m.InputTokens, m.OutputTokens, m.CreatedAtMs); err != nil {
		return m, fmt.Errorf("store: save conversation context: %w", err)
	}
	return m, tx.Commit()
}

// SetTurnContextVersion records the context version a turn started with; 0 records none.
func (s *Store) SetTurnContextVersion(ctx context.Context, turnID string, version int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE turns SET context_version = NULLIF(?, 0) WHERE id = ?`, version, turnID)
	return err
}

// TurnContextVersion returns the context version a turn started with, or 0 for none.
func (s *Store) TurnContextVersion(ctx context.Context, turnID string) (int, error) {
	var v sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT context_version FROM turns WHERE id = ?`, turnID).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return int(v.Int64), err
}

// LastPromptSize returns the latest model step of the chat that reported both its prompt
// tokens and its request size: what the provider counted for a request of that many bytes.
// It returns zeros when no step reported both.
func (s *Store) LastPromptSize(ctx context.Context, conversationID string) (promptTokens, requestBytes int, err error) {
	err = s.db.QueryRowContext(ctx, `
		SELECT s.prompt_tokens, d.request_bytes
		FROM turns t
		JOIN turn_steps s ON s.turn_id = t.id
		JOIN step_diagnostics d ON d.turn_id = s.turn_id AND d.n = s.n
		WHERE t.conversation_id = ? AND s.prompt_tokens > 0 AND d.request_bytes > 0
		ORDER BY t.turn_seq DESC, s.n DESC LIMIT 1`, conversationID).Scan(&promptTokens, &requestBytes)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	return promptTokens, requestBytes, err
}

const contextSelect = `
	SELECT conversation_id, version, through_turn_seq, facts_json, open_items_json, discussion, context_text,
		turns_covered, model_id, input_tokens, output_tokens, created_at_ms
	FROM conversation_context`

func (s *Store) scanContext(row *sql.Row) (ConversationContext, error) {
	var m ConversationContext
	var facts, open string
	err := row.Scan(&m.ConversationID, &m.Version, &m.ThroughTurnSeq, &facts, &open, &m.Discussion, &m.Text,
		&m.TurnsCovered, &m.ModelID, &m.InputTokens, &m.OutputTokens, &m.CreatedAtMs)
	if errors.Is(err, sql.ErrNoRows) {
		return ConversationContext{}, ErrNotFound
	}
	if err != nil {
		return ConversationContext{}, err
	}
	if err := json.Unmarshal([]byte(facts), &m.Facts); err != nil {
		return ConversationContext{}, fmt.Errorf("store: context facts: %w", err)
	}
	if err := json.Unmarshal([]byte(open), &m.OpenItems); err != nil {
		return ConversationContext{}, fmt.Errorf("store: context open items: %w", err)
	}
	return m, nil
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
