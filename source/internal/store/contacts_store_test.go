package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestMigration0007UpgradesV6VaultAndAddsContacts(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dataDir, dbFileName)
	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at_ms INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range schemaMigrations[:6] {
		sqlBytes, err := migrationsFS.ReadFile(m.file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.ExecContext(ctx, string(sqlBytes)); err != nil {
			t.Fatalf("apply %s: %v", m.file, err)
		}
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (?, 1760000000000)`, m.version); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO conversations (id, name, destination_fingerprint, destination_label, created_at_ms, updated_at_ms, next_handle_seq)
		VALUES ('conv-v6', 'Before aliases', '', '', 1760000000010, 1760000000020, 3);
		INSERT INTO vault_entries (conversation_id, seq_num, handle, trust_class, kind, canonical_value, turn_seq, contact_id, created_at_ms)
		VALUES ('conv-v6', 1, '[ADDR_1]', 'trusted', 'address', '0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed', 1, '', 1760000000011),
		       ('conv-v6', 2, '[EXT_URL_2]', 'external', 'url', 'https://example.test/a', 1, '', 1760000000012);
	`); err != nil {
		t.Fatalf("seed v6 state: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO vault_entries VALUES ('conv-v6', 3, '[PERSON_3]', 'alias', 'person', 'alice', 1, '', 1)`); err == nil {
		t.Fatal("v6 schema accepted an alias row; the upgrade test would prove nothing")
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dbPath, 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open v6 db: %v", err)
	}
	defer s.Close()

	next, rows, err := s.LoadVaultEntries(ctx, "conv-v6")
	if err != nil || next != 3 || len(rows) != 2 || rows[0].Handle != "[ADDR_1]" || rows[1].Handle != "[EXT_URL_2]" {
		t.Fatalf("migrated vault = %d %+v %v", next, rows, err)
	}
	rows = []VaultEntry{
		{ConversationID: "conv-v6", SeqNum: 3, Handle: "[PERSON_3]", TrustClass: VaultTrustAlias, Kind: VaultKindPerson, CanonicalValue: "alice", DisplayLabel: "Alice", SourceOrigin: VaultOriginUser, TurnSeq: 2, CreatedAtMs: 2},
		{ConversationID: "conv-v6", SeqNum: 4, Handle: "[EMAIL_4]", TrustClass: VaultTrustAlias, Kind: VaultKindEmail, CanonicalValue: "", SourceOrigin: VaultOriginUser, TurnSeq: 2, CreatedAtMs: 2},
	}
	if err := s.SaveVaultState(ctx, "conv-v6", 5, rows); err != nil {
		t.Fatalf("save alias rows: %v", err)
	}
	if _, got, err := s.LoadVaultEntries(ctx, "conv-v6"); err != nil || len(got) != 4 || got[2].CanonicalValue != "alice" || got[3].CanonicalValue != "" {
		t.Fatalf("reload = %+v %v", got, err)
	}
	for _, bad := range []string{
		`INSERT INTO vault_entries VALUES ('conv-v6', 9, '[EMAIL_9]', 'alias', 'email', 'a@b.test', '', '', 'user', '', 2, '', 2)`,
		`INSERT INTO vault_entries VALUES ('conv-v6', 9, '[PERSON_9]', 'trusted', 'person', 'bob', '', '', 'user', '', 2, '', 2)`,
		`INSERT INTO vault_entries VALUES ('conv-v6', 9, '[ADDR_9]', 'alias', 'address', '0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed', '', '', 'user', '', 2, '', 2)`,
	} {
		if _, err := s.db.ExecContext(ctx, bad); err == nil {
			t.Errorf("schema accepted %s", bad)
		}
	}

	c := Contact{ID: "c1", Label: "Alice", LabelKey: "alice", Address: "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", ConfirmedAtMs: 5, CreatedAtMs: 5, Source: "chat"}
	if err := s.AddContact(ctx, c); err != nil {
		t.Fatal(err)
	}
	dup := c
	dup.ID = "c2"
	if err := s.AddContact(ctx, dup); !errors.Is(err, ErrContactExists) {
		t.Fatalf("duplicate address = %v", err)
	}
	if got, err := s.ContactsByLabelKey(ctx, "alice"); err != nil || len(got) != 1 || got[0] != c {
		t.Fatalf("lookup = %+v %v", got, err)
	}
	cfg, err := s.GetDetectorConfig(ctx)
	if err != nil || cfg != (DetectorConfig{Mode: ModeOff, Port: 42873}) {
		t.Fatalf("default detector config = %+v %v", cfg, err)
	}
	want := DetectorConfig{Mode: ModeOwn, LocalChats: true, Port: 42873, SecretRef: fmt.Sprintf("%032x", 7), PairedAtMs: 9}
	if err := s.SetDetectorConfig(ctx, want); err != nil {
		t.Fatal(err)
	}
	if cfg, err := s.GetDetectorConfig(ctx); err != nil || cfg != want {
		t.Fatalf("detector config = %+v %v, want %+v", cfg, err, want)
	}
}
