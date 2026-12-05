package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func readOnlyTurn(t *testing.T, s *Store, conv, id string, at int64) {
	t.Helper()
	if _, _, err := s.StartTurn(context.Background(), TurnStart{
		ConversationID: conv,
		User:           Message{Role: RoleUser, TurnID: id, Text: "typed", Status: StatusComplete, CreatedAtMs: at, UpdatedAtMs: at},
		Assistant:      Message{Role: RoleAssistant, TurnID: id, Status: StatusStreaming, CreatedAtMs: at, UpdatedAtMs: at},
		Turn:           &NewTurn{ConfigHash: "hash", ScreenedUserText: "screened " + id},
	}); err != nil {
		t.Fatalf("StartTurn(%s): %v", id, err)
	}
}

// A read-only Store reads what an app that still has the database open in WAL mode
// committed, sees rows committed after it opened, and cannot write.
func TestOpenReadOnlyReadsALiveDatabaseAndCannotWrite(t *testing.T) {
	ctx := context.Background()
	app, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	for _, c := range []string{"conv_a", "conv_b"} {
		if err := app.CreateConversation(ctx, Conversation{ID: c, Name: c, DestinationFingerprint: "fp", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
			t.Fatal(err)
		}
	}
	readOnlyTurn(t, app, "conv_a", "turn_1", 100)
	if _, err := os.Stat(app.DBPath() + "-wal"); err != nil {
		t.Fatalf("the app's database is not in WAL mode with a live log: %v", err)
	}

	ro, err := OpenReadOnly(ctx, app.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ro.Close() })
	if r, err := ro.TurnRecordByID(ctx, "turn_1"); err != nil || r.ScreenedUserText != "screened turn_1" {
		t.Fatalf("read of a committed turn = %+v, %v", r, err)
	}
	if v, err := ro.SchemaVersion(ctx); err != nil || v != LatestMigration() {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, LatestMigration())
	}
	if ok, err := ro.HasDiagnosticsTables(ctx); err != nil || !ok {
		t.Fatalf("HasDiagnosticsTables = %v, %v", ok, err)
	}

	// Rows the app commits after the reader opened are visible to the next read.
	readOnlyTurn(t, app, "conv_b", "turn_2", 200)
	readOnlyTurn(t, app, "conv_a", "turn_3", 200)
	if err := app.AppendMandateEntries(ctx, []MandateEntry{
		{TurnID: "turn_3", Kind: MandateAsked, ActionID: "turn_3", Body: `{"kind":"asked"}`, CreatedAtMs: 201},
		{TurnID: "turn_3", Kind: MandateApproved, ActionID: "review_1", Body: `{"kind":"approved"}`, CreatedAtMs: 202},
	}); err != nil {
		t.Fatal(err)
	}
	refs, err := ro.ListTurnRefs(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []TurnRef{{"turn_3", "conv_a", 3, 200}, {"turn_2", "conv_b", 1, 200}, {"turn_1", "conv_a", 1, 100}}
	if !reflect.DeepEqual(refs, want) {
		t.Fatalf("ListTurnRefs = %+v, want newest first %+v", refs, want)
	}
	if refs, err := ro.ListTurnRefs(ctx, "conv_a"); err != nil || len(refs) != 2 || refs[0].ID != "turn_3" {
		t.Fatalf("ListTurnRefs(conv_a) = %+v, %v", refs, err)
	}
	if kinds, err := ro.ListMandateKindsForTurn(ctx, "turn_3"); err != nil || !reflect.DeepEqual(kinds, []MandateKind{MandateAsked, MandateApproved}) {
		t.Fatalf("ListMandateKindsForTurn = %v, %v", kinds, err)
	}

	// Every write fails, and the app's rows stay as they were.
	writes := map[string]func() error{
		"insert": func() error {
			return ro.CreateConversation(ctx, Conversation{ID: "conv_x", Name: "x", CreatedAtMs: 1, UpdatedAtMs: 1})
		},
		"update": func() error { return ro.RenameConversation(ctx, "conv_a", "renamed", 5) },
		"delete": func() error { return ro.DeleteConversation(ctx, "conv_b") },
		"finish": func() error {
			return ro.FinishTurn(ctx, TurnFinish{TurnID: "turn_1", Text: "x", Status: StatusComplete, State: TurnAnswered, NowMs: 5})
		},
		"raw": func() error {
			_, err := ro.db.ExecContext(ctx, `UPDATE turns SET state = 'failed'`)
			return err
		},
		"pragma": func() error {
			_, err := ro.db.ExecContext(ctx, `PRAGMA query_only = 0`)
			if err != nil {
				return err
			}
			_, err = ro.db.ExecContext(ctx, `UPDATE turns SET state = 'failed'`)
			return err
		},
	}
	for name, write := range writes {
		if err := write(); err == nil {
			t.Errorf("%s through the read-only store succeeded", name)
		}
	}
	if c, err := app.GetConversation(ctx, "conv_a"); err != nil || c.Name != "conv_a" {
		t.Fatalf("conversation after the writes = %+v, %v", c, err)
	}
	if turns, err := app.ListTurns(ctx, "conv_b"); err != nil || len(turns) != 1 || turns[0].State != TurnRunning {
		t.Fatalf("turns after the writes = %+v, %v", turns, err)
	}
}

// Reading a closed database leaves its file byte for byte as it was.
func TestOpenReadOnlyLeavesAClosedDatabaseUnchanged(t *testing.T) {
	ctx := context.Background()
	app, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.CreateConversation(ctx, Conversation{ID: "conv_a", Name: "a", DestinationFingerprint: "fp", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	readOnlyTurn(t, app, "conv_a", "turn_1", 100)
	path := app.DBPath()
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A relative path, and a path with a space as in Application Support, open as well.
	spaced := filepath.Join(t.TempDir(), "Application Support", "state.db")
	if err := os.MkdirAll(filepath.Dir(spaced), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(spaced, before, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Dir(spaced))
	for _, p := range []string{spaced, "state.db", "./state.db"} {
		ro, err := OpenReadOnly(ctx, p)
		if err != nil {
			t.Fatalf("OpenReadOnly(%q): %v", p, err)
		}
		if r, err := ro.TurnRecordByID(ctx, "turn_1"); err != nil || r.TurnSeq != 1 {
			t.Fatalf("%q: TurnRecordByID = %+v, %v", p, r, err)
		}
		_ = ro.Close()
	}
	ro, err := OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := ro.TurnRecordByID(ctx, "turn_1"); err != nil || r.TurnSeq != 1 {
		t.Fatalf("TurnRecordByID = %+v, %v", r, err)
	}
	if err := ro.RenameConversation(ctx, "conv_a", "renamed", 5); err == nil {
		t.Fatal("a write through the read-only store succeeded")
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("the database changed: %x -> %x", sha256.Sum256(before), sha256.Sum256(after))
	}
}

func TestOpenReadOnlyRejectsWhatIsNotADatabaseFile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if _, err := OpenReadOnly(ctx, filepath.Join(dir, "missing.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "missing.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("opening a missing file created it")
	}
	if _, err := OpenReadOnly(ctx, dir); err == nil {
		t.Fatal("a directory opened as a database")
	}
	junk := filepath.Join(dir, "junk.db")
	if err := os.WriteFile(junk, bytes.Repeat([]byte("not sqlite "), 100), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenReadOnly(ctx, junk); err == nil {
		t.Fatal("a file that is not SQLite opened as a database")
	}
	empty := filepath.Join(dir, "empty.db")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(ctx, empty)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if v, err := ro.SchemaVersion(ctx); err != nil || v != 0 {
		t.Fatalf("SchemaVersion of an empty database = %d, %v", v, err)
	}
	if ok, err := ro.HasDiagnosticsTables(ctx); err != nil || ok {
		t.Fatalf("HasDiagnosticsTables of an empty database = %v, %v", ok, err)
	}
}
