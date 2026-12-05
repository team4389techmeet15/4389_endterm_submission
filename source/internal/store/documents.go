package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// DocumentRecord is one attached document stored in SQLite for a conversation.
type DocumentRecord struct {
	ID                string
	ConversationID    string
	TurnID            string
	Name              string
	SHA256            string
	SizeBytes         int
	Kind              string
	State             string
	ReadError         string
	Engine            string
	PagesJSON         string
	BlankOCRPagesJSON string
	RereadsJSON       string
	ReadMs            int64
	CreatedAtMs       int64
}

// SaveDocument inserts or updates one attached document row.
func (s *Store) SaveDocument(ctx context.Context, d DocumentRecord) error {
	if d.PagesJSON == "" {
		d.PagesJSON = "[]"
	}
	if d.BlankOCRPagesJSON == "" {
		d.BlankOCRPagesJSON = "[]"
	}
	if d.RereadsJSON == "" {
		d.RereadsJSON = "[]"
	}
	if !json.Valid([]byte(d.PagesJSON)) || !json.Valid([]byte(d.BlankOCRPagesJSON)) || !json.Valid([]byte(d.RereadsJSON)) {
		return errors.New("store: invalid document JSON payload")
	}
	if d.SizeBytes < 0 || d.ReadMs < 0 {
		return errors.New("store: negative document size or duration")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO documents (
			id, conversation_id, turn_id, name, sha256, size_bytes, kind, state,
			read_error, engine, pages_json, blank_ocr_pages_json, rereads_json, read_ms, created_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			turn_id = excluded.turn_id,
			name = excluded.name,
			sha256 = excluded.sha256,
			size_bytes = excluded.size_bytes,
			kind = excluded.kind,
			state = excluded.state,
			read_error = excluded.read_error,
			engine = excluded.engine,
			pages_json = excluded.pages_json,
			blank_ocr_pages_json = excluded.blank_ocr_pages_json,
			rereads_json = excluded.rereads_json,
			read_ms = excluded.read_ms
	`, d.ID, d.ConversationID, d.TurnID, d.Name, d.SHA256, d.SizeBytes, d.Kind, d.State,
		d.ReadError, d.Engine, d.PagesJSON, d.BlankOCRPagesJSON, d.RereadsJSON, d.ReadMs, d.CreatedAtMs)
	if err != nil {
		return fmt.Errorf("store: save document: %w", err)
	}
	return nil
}

// GetDocument loads one document by ID, or returns ErrNotFound.
func (s *Store) GetDocument(ctx context.Context, id string) (DocumentRecord, error) {
	var d DocumentRecord
	err := s.db.QueryRowContext(ctx, `
		SELECT id, conversation_id, turn_id, name, sha256, size_bytes, kind, state,
			read_error, engine, pages_json, blank_ocr_pages_json, rereads_json, read_ms, created_at_ms
		FROM documents WHERE id = ?
	`, id).Scan(
		&d.ID, &d.ConversationID, &d.TurnID, &d.Name, &d.SHA256, &d.SizeBytes, &d.Kind, &d.State,
		&d.ReadError, &d.Engine, &d.PagesJSON, &d.BlankOCRPagesJSON, &d.RereadsJSON, &d.ReadMs, &d.CreatedAtMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return DocumentRecord{}, ErrNotFound
	}
	if err != nil {
		return DocumentRecord{}, err
	}
	return d, nil
}

// ListDocuments returns every document of a conversation, oldest first.
func (s *Store) ListDocuments(ctx context.Context, conversationID string) ([]DocumentRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, conversation_id, turn_id, name, sha256, size_bytes, kind, state,
			read_error, engine, pages_json, blank_ocr_pages_json, rereads_json, read_ms, created_at_ms
		FROM documents WHERE conversation_id = ?
		ORDER BY created_at_ms ASC, id ASC
	`, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DocumentRecord
	for rows.Next() {
		var d DocumentRecord
		if err := rows.Scan(
			&d.ID, &d.ConversationID, &d.TurnID, &d.Name, &d.SHA256, &d.SizeBytes, &d.Kind, &d.State,
			&d.ReadError, &d.Engine, &d.PagesJSON, &d.BlankOCRPagesJSON, &d.RereadsJSON, &d.ReadMs, &d.CreatedAtMs,
		); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// FindReadDocumentBySHA256 returns the newest completed reading matching sha256 in
// conversationID, so re-attaching the same file reuses its local reading without re-OCR.
func (s *Store) FindReadDocumentBySHA256(ctx context.Context, conversationID, sha string) (DocumentRecord, bool, error) {
	if conversationID == "" || sha == "" {
		return DocumentRecord{}, false, nil
	}
	var d DocumentRecord
	err := s.db.QueryRowContext(ctx, `
		SELECT id, conversation_id, turn_id, name, sha256, size_bytes, kind, state,
			read_error, engine, pages_json, blank_ocr_pages_json, rereads_json, read_ms, created_at_ms
		FROM documents
		WHERE conversation_id = ? AND sha256 = ? AND state = 'read'
		ORDER BY created_at_ms DESC, id DESC
		LIMIT 1
	`, conversationID, sha).Scan(
		&d.ID, &d.ConversationID, &d.TurnID, &d.Name, &d.SHA256, &d.SizeBytes, &d.Kind, &d.State,
		&d.ReadError, &d.Engine, &d.PagesJSON, &d.BlankOCRPagesJSON, &d.RereadsJSON, &d.ReadMs, &d.CreatedAtMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return DocumentRecord{}, false, nil
	}
	if err != nil {
		return DocumentRecord{}, false, err
	}
	return d, true, nil
}

// DeleteDocument removes one document row by ID.
func (s *Store) DeleteDocument(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM documents WHERE id = ?`, id)
	return err
}

// ListDocumentIDs returns the document IDs belonging to conversationID, for cleaning up
// any transient disk artifacts before deleting the conversation.
func (s *Store) ListDocumentIDs(ctx context.Context, conversationID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM documents WHERE conversation_id = ?`, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// UpdateTurnEnvironment updates the stored [Environment] block of a running turn after
// attached documents finish reading, so replay matches what the model saw on step 1.
func (s *Store) UpdateTurnEnvironment(ctx context.Context, turnID, environment string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE turns SET environment = ? WHERE id = ?`, environment, turnID)
	return err
}
