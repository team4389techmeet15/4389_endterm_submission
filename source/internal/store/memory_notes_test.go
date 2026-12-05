package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestMemoryNotesAddListDelete(t *testing.T) {
	ctx := t.Context()
	s, _ := openTurnStore(t)
	id, err := s.AddMemoryNote(ctx, "My landlord's name is Ravi", PrefSourceChat, 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMemoryNote(ctx, "my LANDLORD's name is ravi", PrefSourceChat, 101); !errors.Is(err, ErrMemoryNoteExists) {
		t.Fatalf("duplicate = %v", err)
	}
	for _, bad := range []struct{ text, source string }{{"", PrefSourceChat}, {strings.Repeat("x", MaxMemoryNoteRunes+1), PrefSourceChat}, {"ok", "page"}} {
		if _, err := s.AddMemoryNote(ctx, bad.text, bad.source, 102); !errors.Is(err, ErrInvalidMemoryNote) {
			t.Fatalf("%q from %q = %v", bad.text, bad.source, err)
		}
	}
	// A 280-character note of multi-byte letters fits: the limit counts characters.
	if _, err := s.AddMemoryNote(ctx, strings.Repeat("é", MaxMemoryNoteRunes), PrefSourceSettings, 103); err != nil {
		t.Fatal(err)
	}
	notes, err := s.ListMemoryNotes(ctx)
	if err != nil || len(notes) != 2 || notes[0].ID != id || notes[0].Text != "My landlord's name is Ravi" || notes[0].Source != PrefSourceChat || notes[0].CreatedAtMs != 100 {
		t.Fatalf("notes = %+v, %v", notes, err)
	}
	if n, err := s.CountMemoryNotes(ctx); n != 2 || err != nil {
		t.Fatalf("count = %d, %v", n, err)
	}
	if ok, err := s.DeleteMemoryNote(ctx, id); !ok || err != nil {
		t.Fatalf("delete = %v, %v", ok, err)
	}
	if ok, _ := s.DeleteMemoryNote(ctx, id); ok {
		t.Fatal("a deleted note was deleted again")
	}
	if notes, _ := s.ListMemoryNotes(ctx); len(notes) != 1 {
		t.Fatalf("after delete = %+v", notes)
	}
}

func TestMemoryNotesStopAtTheLimit(t *testing.T) {
	ctx := t.Context()
	s, _ := openTurnStore(t)
	for i := range MaxMemoryNotes {
		if _, err := s.AddMemoryNote(ctx, "note "+strings.Repeat("a", i+1), PrefSourceChat, int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AddMemoryNote(ctx, "one too many", PrefSourceChat, 999); !errors.Is(err, ErrMemoryNotesFull) {
		t.Fatalf("past the limit = %v", err)
	}
}

// TestMemoryNotesUpgradeFromContextDatabase opens a database that desktop migrated through
// 0061_conversation_context: the notes migration runs as version 62, and the data already
// saved stays.
func TestMemoryNotesUpgradeFromContextDatabase(t *testing.T) {
	ctx := context.Background()
	if last := schemaMigrations[60]; last.version != 61 || last.file != "migrations/0061_conversation_context.sql" {
		t.Fatalf("migration 61 = %+v", last)
	}
	dataDir := filepath.Join(t.TempDir(), "data")
	rawDB, apply := rawMigratedDB(t, dataDir)
	for _, m := range schemaMigrations[:61] {
		apply(shippedFile(t, m), m.version)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO memory_preferences (id, default_asset, default_asset_updated_ms, source, updated_at_ms) VALUES (1, 'USDC', 5, 'chat', 5)`); err != nil {
		t.Fatal(err)
	}
	closeRawDB(t, rawDB, dataDir)

	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("open a 0061 database: %v", err)
	}
	defer s.Close()
	var recorded int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE version = 62`).Scan(&recorded); err != nil || recorded != 1 {
		t.Fatalf("version 62 recorded %d times, %v", recorded, err)
	}
	if _, err := s.AddMemoryNote(ctx, "I pay rent on the 5th", PrefSourceSettings, 9); err != nil {
		t.Fatalf("add a note after the upgrade: %v", err)
	}
	if p, err := s.GetPreferences(ctx); err != nil || p.DefaultAsset != "USDC" {
		t.Fatalf("preferences after the upgrade = %+v, %v", p, err)
	}
	var contextTable int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'conversation_context'`).Scan(&contextTable); err != nil || contextTable != 1 {
		t.Fatalf("conversation_context after the upgrade = %d, %v", contextTable, err)
	}
}

// TestOpenRefusesEarlierNotesBuild refuses a database that a build of PR #55 wrote: it
// recorded the memory_notes table at version 60 or 61, which desktop uses for other tables.
func TestOpenRefusesEarlierNotesBuild(t *testing.T) {
	ctx := context.Background()
	const earlierNotes = `CREATE TABLE IF NOT EXISTS memory_notes (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    text TEXT NOT NULL CHECK (length(text) BETWEEN 1 AND 280),
    source TEXT NOT NULL CHECK (source IN ('settings', 'chat')),
    created_at_ms INTEGER NOT NULL
)`
	for name, through := range map[string]int{"as_version_60": 59, "as_version_61": 60} {
		t.Run(name, func(t *testing.T) {
			dataDir := filepath.Join(t.TempDir(), "data")
			rawDB, apply := rawMigratedDB(t, dataDir)
			for _, m := range schemaMigrations[:through] {
				apply(shippedFile(t, m), m.version)
			}
			apply(earlierNotes, through+1)
			closeRawDB(t, rawDB, dataDir)
			if s, err := Open(ctx, dataDir); !errors.Is(err, ErrEarlierNotesBuild) {
				if s != nil {
					s.Close()
				}
				t.Fatalf("Open = %v, want ErrEarlierNotesBuild", err)
			}
		})
	}
}
