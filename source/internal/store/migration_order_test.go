package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// openRawSeeded applies the registered migrations of versions, in that order, to a new
// database, as builds of different branches would. It runs seed right after version 10 and
// returns the database closed.
func openRawSeeded(t *testing.T, versions []int, seed string) string {
	t.Helper()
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
	for _, v := range versions {
		i := slices.IndexFunc(schemaMigrations, func(m migration) bool { return m.version == v })
		if i < 0 {
			t.Fatalf("no migration %d", v)
		}
		sqlBytes, err := migrationsFS.ReadFile(schemaMigrations[i].file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.ExecContext(ctx, string(sqlBytes)); err != nil {
			t.Fatalf("apply %s: %v", schemaMigrations[i].file, err)
		}
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (?, 1)`, v); err != nil {
			t.Fatal(err)
		}
		if v == 10 && seed != "" {
			if _, err := rawDB.ExecContext(ctx, seed); err != nil {
				t.Fatalf("seed: %v", err)
			}
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	return dataDir
}

// schemaOf lists every table, index and trigger with its SQL, so two databases can be
// compared.
func schemaOf(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(), `SELECT type || ' ' || name || ' ' || COALESCE(sql, '') FROM sqlite_master ORDER BY type, name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		out = append(out, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func appliedVersions(t *testing.T, s *Store) []int {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(), `SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestMigrations11To13ApplyInAnyOrder opens existing version 10 databases with execution
// rows, an egress row and a vault row. Versions 11, 12 and 13 come from three branches, so
// each database ran two of them, in one of the six orders, before this build. Opening it
// applies the third once, keeps the rows, and ends with the same schema for every order.
func TestMigrations11To13ApplyInAnyOrder(t *testing.T) {
	ctx := context.Background()
	seed := v10ExecutionSeed + `
INSERT INTO egress_attempts (attempt_id, purpose, destination_label, correlation_id, started_at_ms, outcome)
VALUES ('old', 'rpc', 'https://rpc.example', 'corr-old', 1, 'ok');
INSERT INTO conversations (id, name, destination_fingerprint, destination_label, created_at_ms, updated_at_ms, next_handle_seq)
VALUES ('c', 'old', 'fp', 'Local', 1, 1, 2);
INSERT INTO vault_entries VALUES ('c', 1, '[ADDR_1]', 'trusted', 'address', '0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed', 1, '', 1);`
	base := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	var schemas [][]string
	for _, order := range [][]int{{11, 12, 13}, {11, 13, 12}, {12, 11, 13}, {12, 13, 11}, {13, 11, 12}, {13, 12, 11}} {
		dataDir := openRawSeeded(t, append(slices.Clone(base), order[:2]...), seed)
		s := openUpgraded(t, dataDir)
		if got, want := appliedVersions(t, s), allVersions(); !slices.Equal(got, want) || !slices.Equal(got[:13], append(slices.Clone(base), 11, 12, 13)) {
			t.Fatalf("%v: applied versions = %v, want %v", order, got, want)
		}
		got := readV10ExecutionRows(t, s)
		want := v10ExecutionRows{
			dispatch:     "r1/31337/1212121212121212121212121212121212121212/0000000000000007/1/1/op1/7B7D",
			grant:        "g1/11155111/1212121212121212121212121212121212121212/3434343434343434343434343434343434343434/0202020202020202020202020202020202020202020202020202020202020202/0303030303030303030303030303030303030303030303030303030303030303/7B7D",
			simURL:       "http://127.0.0.1:8546",
			simMode:      "own",
			localnetPort: 30000,
			localnetMode: "plain",
		}
		if got != want {
			t.Fatalf("%v: rows =\n%+v\nwant\n%+v", order, got, want)
		}
		var scope sql.NullString
		if err := s.db.QueryRowContext(ctx, `SELECT scope FROM egress_attempts WHERE attempt_id = 'old'`).Scan(&scope); err != nil || scope.Valid {
			t.Fatalf("%v: old egress row scope = %v, %v", order, scope, err)
		}
		if err := s.RecordEgressStart(ctx, egressRow("new", "turn_new", "corr-new", 2, `{"methods":{"eth_call":1}}`)); err != nil {
			t.Fatalf("%v: egress row with a scope: %v", order, err)
		}
		if err := s.SaveVaultState(ctx, "c", 3, []VaultEntry{
			{ConversationID: "c", SeqNum: 1, Handle: "[ADDR_1]", TrustClass: VaultTrustTrusted, Kind: VaultKindAddress, CanonicalValue: "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", SourceOrigin: VaultOriginUser, TurnSeq: 1, CreatedAtMs: 1},
			{ConversationID: "c", SeqNum: 2, Handle: "[AMT_2]", TrustClass: VaultTrustTrusted, Kind: VaultKindAmount, CanonicalValue: "5", SourceOrigin: VaultOriginUser, TurnSeq: 2, CreatedAtMs: 2},
		}); err != nil {
			t.Fatalf("%v: vault state: %v", order, err)
		}
		if _, entries, err := s.LoadVaultEntries(ctx, "c"); err != nil || len(entries) != 2 || entries[0].Handle != "[ADDR_1]" || entries[1].Kind != VaultKindAmount {
			t.Fatalf("%v: vault = %+v, %v", order, entries, err)
		}
		for _, table := range []string{"mandate_entries", "call_actions", "call_mandate_entries", "approval_scans", "approval_spenders", "ens_names", "localnet_copy_state", "global_entities"} {
			if _, err := s.db.ExecContext(ctx, `SELECT * FROM `+table); err != nil {
				t.Fatalf("%v: table %s: %v", order, table, err)
			}
		}
		if _, err := s.db.ExecContext(ctx, `SELECT alias_bindings FROM turns`); err != nil {
			t.Fatalf("%v: turns.alias_bindings: %v", order, err)
		}
		schema := schemaOf(t, s)
		if !slices.ContainsFunc(schema, func(line string) bool { return strings.HasPrefix(line, "index call_actions_active_nonce ") }) {
			t.Fatalf("%v: no active nonce index on call_actions", order)
		}
		schemas = append(schemas, schema)
	}
	for i := 1; i < len(schemas); i++ {
		if !slices.Equal(schemas[0], schemas[i]) {
			t.Fatalf("the schema depends on the order of versions 11, 12 and 13:\nfirst order: %q\norder %d: %q", schemas[0], i, schemas[i])
		}
	}
}

// Migration 13 creates only tables of its own and alters only tables of versions 6 and 10,
// so it applies in any order with versions 11 and 12, which other branches own and which
// rebuild none of those. TestMigrations11To13ApplyInAnyOrder runs the orders, and this
// static check keeps a later edit of version 13 from reaching a table of 11 or 12.
func TestMigration0013TouchesOnlyItsOwnAndOlderTables(t *testing.T) {
	data, err := migrationsFS.ReadFile("migrations/0013_chain.sql")
	if err != nil {
		t.Fatal(err)
	}
	sqlText := strings.ToLower(string(data))
	created := regexp.MustCompile(`create table (\w+)`).FindAllStringSubmatch(sqlText, -1)
	altered := regexp.MustCompile(`alter table (\w+)`).FindAllStringSubmatch(sqlText, -1)
	indexed := regexp.MustCompile(`create (?:unique )?index (?:if not exists )?\w+ on (\w+)`).FindAllStringSubmatch(sqlText, -1)
	own := map[string]bool{}
	for _, m := range created {
		own[m[1]] = true
	}
	for _, name := range []string{"call_actions", "call_mandate_entries", "approval_scans", "approval_spenders", "ens_names", "localnet_copy_state"} {
		if !own[name] {
			t.Errorf("migration 13 does not create %s", name)
		}
	}
	for _, m := range altered {
		if m[1] != "dispatches" && m[1] != "execution_config" {
			t.Errorf("migration 13 alters %s", m[1])
		}
	}
	for _, m := range indexed {
		if !own[m[1]] {
			t.Errorf("migration 13 indexes %s, a table it does not create", m[1])
		}
	}
	if strings.Contains(sqlText, "drop ") {
		t.Error("migration 13 drops a table")
	}
	for _, file := range []string{"migrations/0011_disclosure.sql", "migrations/0012_privacy_display.sql"} {
		other, err := migrationsFS.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		otherText := strings.ToLower(string(other))
		for _, m := range regexp.MustCompile(`(?:create|alter) table (\w+)`).FindAllStringSubmatch(otherText, -1) {
			name := strings.TrimSuffix(m[1], "_new")
			if own[name] {
				t.Errorf("migration 13 creates %s, a table of %s", name, file)
			}
			for _, a := range altered {
				if a[1] == name {
					t.Errorf("migration 13 alters %s, a table of %s", name, file)
				}
			}
		}
	}
}
