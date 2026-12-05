// Package store is the read-only database reader of cmd/inspect
// (docs/design/observability-replay.md, Section 7.2).
//
// A Reader opens a database with mode=ro and query_only, runs no migration and takes no app
// lock (store.OpenReadOnly). Its read methods are a fixed list, pinned by a golden file. They query only turns,
// turn_steps, the three diagnostics tables, egress_attempts, the kind of mandate_entries, the
// assistant row of messages, and five columns of conversation_events. No method returns the
// text of a user message, an alias binding, or a column of an event that only this Mac reads,
// and no method reads the questions that a turn asked.
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	appstore "accesslayer/internal/store"
)

// ErrNotFound is the error of a read of a row that does not exist.
var ErrNotFound = appstore.ErrNotFound

// ErrSidecar is the error of opening a database whose directory the reader cannot write:
// SQLite needs to create the shared-memory file of the write-ahead log next to it.
var ErrSidecar = errors.New("the reader cannot create SQLite's shared-memory file next to the database; copy the database and its -wal file to a writable directory and pass that copy with --db")

// ErrTooOld is the error of opening a database older than the oldest migration the reader
// reads.
var ErrTooOld = errors.New("observe: the database is older than migration 22, the oldest this reader reads")

// LatestMigration is the newest migration that this build knows.
func LatestMigration() int { return appstore.LatestMigration() }

// Reader is a read-only view of one database.
type Reader struct {
	db          *appstore.Store
	migration   int
	diagnostics bool
}

// Open opens the database file at path read-only. A database without the diagnostics
// tables of migration 26 opens, and its diagnostics reads return nothing.
func Open(ctx context.Context, path string) (*Reader, error) {
	db, err := appstore.OpenReadOnly(ctx, path)
	if err != nil {
		if strings.Contains(err.Error(), "attempt to write a readonly database") {
			return nil, ErrSidecar
		}
		return nil, err
	}
	r := &Reader{db: db}
	if r.migration, err = db.SchemaVersion(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("observe: read the schema version: %w", err)
	}
	if r.migration < appstore.OldestReadableMigration {
		_ = db.Close()
		return nil, ErrTooOld
	}
	if r.diagnostics, err = db.HasDiagnosticsTables(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("observe: inspect the diagnostics tables: %w", err)
	}
	return r, nil
}

// Close closes the database.
func (r *Reader) Close() error { return r.db.Close() }

// Migration is the newest migration recorded in the database.
func (r *Reader) Migration() int { return r.migration }

// Newer reports whether the database has a migration newer than this build knows. Its rows
// may hold columns or values that the reader does not read.
func (r *Reader) Newer() bool { return r.migration > appstore.LatestMigration() }

// Diagnostics reports whether the database has the diagnostics tables of migration 26.
func (r *Reader) Diagnostics() bool { return r.diagnostics }

// TurnRecordByID returns one turn with its assistant text. It drops the alias bindings,
// which are local-only data.
func (r *Reader) TurnRecordByID(ctx context.Context, turnID string) (appstore.TurnRecord, error) {
	t, err := r.db.TurnRecordByID(ctx, turnID)
	t.AliasBindings = nil
	return t, err
}

// TurnCompactionStart returns the compaction a turn started with, as JSON, and the context
// window it used, so a fork or replay rebuilds the same view. A database from before
// migration 56 returns no compaction and window 0.
func (r *Reader) TurnCompactionStart(ctx context.Context, turnID string) (string, int, error) {
	if r.migration < 56 {
		return "", 0, nil
	}
	return r.db.TurnCompactionStart(ctx, turnID)
}

// TurnContext returns the conversation context a turn started with: its text, which opened
// the turn's requests, and the last turn_seq it covers. A turn that started with none
// returns "" and 0 (migration 0061).
func (r *Reader) TurnContext(ctx context.Context, conversationID, turnID string) (text string, through int, err error) {
	version, err := r.db.TurnContextVersion(ctx, turnID)
	if err != nil || version == 0 {
		return "", 0, err
	}
	m, err := r.db.ConversationContextVersion(ctx, conversationID, version)
	if err != nil {
		return "", 0, err
	}
	return m.Text, m.ThroughTurnSeq, nil
}

// ListTurns returns the turns of a conversation in turn order, without alias bindings.
func (r *Reader) ListTurns(ctx context.Context, conversationID string) ([]appstore.TurnRecord, error) {
	turns, err := r.db.ListTurns(ctx, conversationID)
	for i := range turns {
		turns[i].AliasBindings = nil
	}
	return turns, err
}

// ListTurnRefs returns the turns of a conversation, or of every conversation when
// conversationID is empty, newest first.
func (r *Reader) ListTurnRefs(ctx context.Context, conversationID string) ([]appstore.TurnRef, error) {
	return r.db.ListTurnRefs(ctx, conversationID)
}

// ListTurnSteps returns the steps of a turn in order.
func (r *Reader) ListTurnSteps(ctx context.Context, turnID string) ([]appstore.TurnStep, error) {
	return r.db.ListTurnSteps(ctx, turnID)
}

// GetTurnDiagnostics returns the diagnostics row of a turn, or ErrNotFound.
func (r *Reader) GetTurnDiagnostics(ctx context.Context, turnID string) (appstore.TurnDiagnostics, error) {
	if !r.diagnostics {
		return appstore.TurnDiagnostics{}, ErrNotFound
	}
	return r.db.GetTurnDiagnostics(ctx, turnID)
}

// ListStepDiagnostics returns the diagnostics rows of a turn's steps by step number.
func (r *Reader) ListStepDiagnostics(ctx context.Context, turnID string) (map[int]appstore.StepDiagnostics, error) {
	if !r.diagnostics {
		return map[int]appstore.StepDiagnostics{}, nil
	}
	return r.db.ListStepDiagnostics(ctx, turnID)
}

// GetConfigSnapshot returns the config snapshot of a hash, or ErrNotFound.
func (r *Reader) GetConfigSnapshot(ctx context.Context, configHash string) (appstore.ConfigSnapshot, error) {
	if !r.diagnostics {
		return appstore.ConfigSnapshot{}, ErrNotFound
	}
	return r.db.GetConfigSnapshot(ctx, configHash)
}

// ListEgressByScope returns the egress rows filed under a turn, oldest first.
func (r *Reader) ListEgressByScope(ctx context.Context, scope string) ([]appstore.EgressAttempt, error) {
	return r.db.ListEgressByScope(ctx, scope)
}

// ListEvents returns the events of a conversation in the order Go recorded them, with their
// ID, kind, model text, anchor turn and follow-up turn only. A database from before migration
// 27 returns none.
func (r *Reader) ListEvents(ctx context.Context, conversationID string) ([]appstore.Event, error) {
	return r.db.ListReplayEvents(ctx, conversationID)
}

// ListMandateEntriesForTurn returns the mandate entries of a turn with their kind only.
func (r *Reader) ListMandateEntriesForTurn(ctx context.Context, turnID string) ([]appstore.MandateEntry, error) {
	kinds, err := r.db.ListMandateKindsForTurn(ctx, turnID)
	if err != nil {
		return nil, err
	}
	out := make([]appstore.MandateEntry, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, appstore.MandateEntry{Kind: k})
	}
	return out, nil
}
