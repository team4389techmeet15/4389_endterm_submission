package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// The read methods of an offline reader such as cmd/inspect
// (docs/design/observability-replay.md, Section 7.2). They read and never write.

// OldestReadableMigration is the oldest migration that has every column the reader's
// queries select: turns.environment (22), turn_steps.calls_json (20) and the disclosure
// columns of egress_attempts and mandate_entries (11).
const OldestReadableMigration = 22

// LatestMigration returns the newest migration that this build applies.
func LatestMigration() int { return schemaMigrations[len(schemaMigrations)-1].version }

// OpenReadOnly opens the database file at dbPath for reading only, with mode=ro and
// query_only. It runs no migration and takes no app lock (state.lock). SQLite can still
// create the -wal and -shm files next to the database, and it takes its read locks through
// them; those locks do not block the app's writes. When the directory is not writable and
// the -shm file is missing, the open fails. It never sets immutable=1, so it reads the
// write-ahead log of an app that still has the file open. Every write through the returned
// Store fails.
func OpenReadOnly(ctx context.Context, dbPath string) (*Store, error) {
	// The DSN is a file: URI, in which a relative path would read as a host name.
	dbPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("store: open read-only: %w", err)
	}
	fi, err := os.Stat(dbPath)
	if err != nil {
		return nil, fmt.Errorf("store: open read-only: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("store: open read-only: the database path is not a regular file")
	}
	db, err := sql.Open("sqlite", buildSQLiteReadOnlyDSN(dbPath))
	if err != nil {
		return nil, fmt.Errorf("store: open read-only: %w", err)
	}
	db.SetMaxOpenConns(1)
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master`).Scan(&n); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: open read-only: %w", err)
	}
	return &Store{db: db, dbPath: dbPath}, nil
}

// SchemaVersion returns the newest migration recorded in the database, or 0 when it records
// none.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'`,
	).Scan(&n); err != nil || n == 0 {
		return 0, err
	}
	var v int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&v)
	return v, err
}

// HasDiagnosticsTables reports whether the three tables of migration 26 exist.
func (s *Store) HasDiagnosticsTables(ctx context.Context) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT count(*) FROM sqlite_master
		WHERE type = 'table' AND name IN ('turn_diagnostics', 'step_diagnostics', 'config_snapshots')
	`).Scan(&n)
	return n == 3, err
}

// TurnRef places one turn. It holds no text, so a reader can order and select turns before
// it reads any of them.
type TurnRef struct {
	ID             string
	ConversationID string
	TurnSeq        int
	CreatedAtMs    int64
}

// ListTurnRefs returns the turns of a conversation, or of every conversation when
// conversationID is empty, newest first.
func (s *Store) ListTurnRefs(ctx context.Context, conversationID string) ([]TurnRef, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, conversation_id, turn_seq, created_at_ms FROM turns
		WHERE ? = '' OR conversation_id = ?
		ORDER BY created_at_ms DESC, conversation_id ASC, turn_seq DESC, id ASC
	`, conversationID, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TurnRef
	for rows.Next() {
		var r TurnRef
		if err := rows.Scan(&r.ID, &r.ConversationID, &r.TurnSeq, &r.CreatedAtMs); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListReplayEvents returns the events of a conversation in the order Go recorded them, with
// the columns that an offline replay and a trace read: id, kind, model_text, after_turn_seq
// and follow_up_turn_id. It never selects subject_id, payload_json or display_text, which
// hold local-only data. A database from before migration 27 has no events and returns none.
func (s *Store) ListReplayEvents(ctx context.Context, conversationID string) ([]Event, error) {
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'conversation_events'`,
	).Scan(&n); err != nil || n == 0 {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, kind, model_text, after_turn_seq, COALESCE(follow_up_turn_id, '') FROM conversation_events
		WHERE conversation_id = ? ORDER BY rowid
	`, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		e := Event{ConversationID: conversationID}
		var kind string
		if err := rows.Scan(&e.ID, &kind, &e.ModelText, &e.AfterTurnSeq, &e.FollowUpTurnID); err != nil {
			return nil, err
		}
		e.Kind = EventKind(kind)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListMandateKindsForTurn returns the kind of each mandate entry filed under a turn, in
// write order. It reads no other column of an entry.
func (s *Store) ListMandateKindsForTurn(ctx context.Context, turnID string) ([]MandateKind, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT kind FROM mandate_entries WHERE turn_id = ? ORDER BY seq ASC`, turnID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MandateKind
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, MandateKind(k))
	}
	return out, rows.Err()
}
