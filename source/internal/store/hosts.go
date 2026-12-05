package store

import (
	"context"
	"fmt"
	"strings"
)

// ConversationHost is one normalized host recorded for a conversation: source is "user"
// (typed by the user) or "outside" (named in outside text or pasted text without a user
// mention), and Disguised is true when an outside mention used a disguised form.
type ConversationHost struct {
	Host      string
	Source    string
	Disguised bool
}

// LoadConversationHosts returns the persisted user-typed hosts and outside-text hosts
// (mapping host -> disguised) for convID.
func (s *Store) LoadConversationHosts(ctx context.Context, convID string) (userHosts map[string]bool, outsideHosts map[string]bool, err error) {
	if s == nil || s.db == nil {
		return nil, nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT host, source, disguised FROM conversation_hosts WHERE conversation_id = ?`,
		strings.TrimSpace(convID),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("store: load conversation hosts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var host, source string
		var disguised int
		if err := rows.Scan(&host, &source, &disguised); err != nil {
			return nil, nil, fmt.Errorf("store: scan conversation host: %w", err)
		}
		switch source {
		case "user":
			if userHosts == nil {
				userHosts = map[string]bool{}
			}
			userHosts[host] = true
		case "outside":
			if outsideHosts == nil {
				outsideHosts = map[string]bool{}
			}
			outsideHosts[host] = outsideHosts[host] || disguised != 0
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("store: iterate conversation hosts: %w", err)
	}
	return userHosts, outsideHosts, nil
}

// RecordConversationHosts persists host provenance entries for convID. Disguised is monotonic:
// an outside host already marked disguised keeps disguised = 1.
func (s *Store) RecordConversationHosts(ctx context.Context, convID string, hosts []ConversationHost, nowMs int64) error {
	if s == nil || s.db == nil || len(hosts) == 0 {
		return nil
	}
	convID = strings.TrimSpace(convID)
	if convID == "" {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin conversation hosts tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO conversation_hosts (conversation_id, host, source, disguised, updated_at_ms)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(conversation_id, host, source) DO UPDATE SET
			disguised = MAX(conversation_hosts.disguised, excluded.disguised),
			updated_at_ms = excluded.updated_at_ms
	`)
	if err != nil {
		return fmt.Errorf("store: prepare conversation hosts insert: %w", err)
	}
	defer stmt.Close()
	for _, h := range hosts {
		host := strings.TrimSpace(strings.ToLower(h.Host))
		if host == "" || len(host) > 255 {
			continue
		}
		if h.Source != "user" && h.Source != "outside" {
			continue
		}
		disg := 0
		if h.Source == "outside" && h.Disguised {
			disg = 1
		}
		if _, err := stmt.ExecContext(ctx, convID, host, h.Source, disg, nowMs); err != nil {
			return fmt.Errorf("store: upsert conversation host %q: %w", host, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit conversation hosts: %w", err)
	}
	return nil
}
