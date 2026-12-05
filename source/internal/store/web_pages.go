package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// Web page kinds.
const (
	WebPageFetched = "page"
	WebPageSearch  = "search"
)

// KeepWebPages is how many of a conversation's newest pages the store keeps (DA-118). Saving
// a page deletes the older ones; page numbers are never reused.
const KeepWebPages = 10

// WebPage is one stored page or search result list of a conversation. N is the page's
// number in its conversation, the N of its [PAGE_N] handle. BlocksJSON is the JSON array of
// its screened blocks.
type WebPage struct {
	ConversationID string
	N              int
	TurnID         string
	Kind           string
	SourceRef      string
	Title          string
	BlocksJSON     string
	TextBytes      int
	Truncated      bool
	CreatedMs      int64
}

// WebPageInfo is a stored page without its text.
type WebPageInfo struct {
	N         int
	TurnID    string
	Kind      string
	CreatedMs int64
}

// SaveWebPage stores p as the next page of its conversation and returns its number, and
// deletes the conversation's pages older than its KeepWebPages newest, except pages of p's
// own turn, which stay readable while it runs. The turn must belong to the conversation.
func (s *Store) SaveWebPage(ctx context.Context, p WebPage) (int, error) {
	switch {
	case p.Kind != WebPageFetched && p.Kind != WebPageSearch:
		return 0, fmt.Errorf("store: web page kind %q", p.Kind)
	case !json.Valid([]byte(p.BlocksJSON)):
		return 0, errors.New("store: web page blocks are not JSON")
	case p.TextBytes < 0:
		return 0, errors.New("store: negative web page size")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var owner string
	if err := tx.QueryRowContext(ctx, `SELECT conversation_id FROM turns WHERE id = ?`, p.TurnID).Scan(&owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	if owner != p.ConversationID {
		return 0, ErrNotFound
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(n), 0) + 1 FROM web_pages WHERE conversation_id = ?`, p.ConversationID).Scan(&n); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO web_pages (conversation_id, n, turn_id, kind, source_ref, title, blocks_json, text_bytes, truncated, created_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, p.ConversationID, n, p.TurnID, p.Kind, p.SourceRef, p.Title, p.BlocksJSON, p.TextBytes, boolInt(p.Truncated), p.CreatedMs); err != nil {
		return 0, fmt.Errorf("store: insert web page: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM web_pages WHERE conversation_id = ? AND n <= ? AND turn_id <> ?`, p.ConversationID, n-KeepWebPages, p.TurnID); err != nil {
		return 0, fmt.Errorf("store: drop old web pages: %w", err)
	}
	return n, tx.Commit()
}

// GetWebPage returns page n of a conversation, or ErrNotFound. A page of another
// conversation is not found.
func (s *Store) GetWebPage(ctx context.Context, conversationID string, n int) (WebPage, error) {
	p := WebPage{ConversationID: conversationID, N: n}
	var truncated int
	err := s.db.QueryRowContext(ctx, `
		SELECT turn_id, kind, source_ref, title, blocks_json, text_bytes, truncated, created_ms
		FROM web_pages WHERE conversation_id = ? AND n = ?
	`, conversationID, n).Scan(&p.TurnID, &p.Kind, &p.SourceRef, &p.Title, &p.BlocksJSON, &p.TextBytes, &truncated, &p.CreatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return WebPage{}, ErrNotFound
	}
	if err != nil {
		return WebPage{}, err
	}
	p.Truncated = truncated == 1
	return p, nil
}

// ListWebPages returns the pages of a conversation in order, without their text.
func (s *Store) ListWebPages(ctx context.Context, conversationID string) ([]WebPageInfo, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT n, turn_id, kind, created_ms FROM web_pages WHERE conversation_id = ? ORDER BY n ASC`, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WebPageInfo
	for rows.Next() {
		var p WebPageInfo
		if err := rows.Scan(&p.N, &p.TurnID, &p.Kind, &p.CreatedMs); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
