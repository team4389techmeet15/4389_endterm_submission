package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const v10ExecutionSeed = `
INSERT INTO reviews (id, snapshot) VALUES ('r1', x'7b7d');
INSERT INTO confirmations (review_id, risk_hash, confirmed_at_ms)
VALUES ('r1', x'0101010101010101010101010101010101010101010101010101010101010101', 5);
INSERT INTO dispatches (review_id, chain_id, sender, nonce, version, active, wallet_operation_id, snapshot)
VALUES ('r1', 31337, x'1212121212121212121212121212121212121212', x'0000000000000007', 1, 1, 'op1', x'7b7d');
INSERT INTO session_delegates (chain_id, owner, signer, secret_ref)
VALUES (11155111, x'1212121212121212121212121212121212121212', x'3434343434343434343434343434343434343434', '0123456789abcdef0123456789abcdef');
INSERT INTO grants (id, chain_id, owner, delegate, delegation_hash, risk_hash, snapshot)
VALUES ('g1', 11155111, x'1212121212121212121212121212121212121212', x'3434343434343434343434343434343434343434',
        x'0202020202020202020202020202020202020202020202020202020202020202',
        x'0303030303030303030303030303030303030303030303030303030303030303', x'7b7d');
UPDATE execution_config SET sim_anvil_url = 'http://127.0.0.1:8546', sim_mode = 'own', localnet_port = 30000 WHERE id = 1;
`

type v10ExecutionRows struct {
	dispatch                                string
	grant                                   string
	simURL, simMode                         string
	localnetPort                            int
	dispatchWatch                           int64
	localnetMode, forkSecretRef, forkOrigin string
}

func readV10ExecutionRows(t *testing.T, s *Store) v10ExecutionRows {
	t.Helper()
	ctx := context.Background()
	var got v10ExecutionRows
	if err := s.db.QueryRowContext(ctx, `
		SELECT review_id || '/' || chain_id || '/' || hex(sender) || '/' || hex(nonce) || '/' || version || '/' ||
		       active || '/' || wallet_operation_id || '/' || hex(snapshot), watch_until_ms
		FROM dispatches`).Scan(&got.dispatch, &got.dispatchWatch); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `
		SELECT id || '/' || chain_id || '/' || hex(owner) || '/' || hex(delegate) || '/' || hex(delegation_hash) || '/' ||
		       hex(risk_hash) || '/' || hex(snapshot)
		FROM grants`).Scan(&got.grant); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `
		SELECT sim_anvil_url, sim_mode, localnet_port, localnet_mode, localnet_fork_secret_ref, localnet_fork_origin
		FROM execution_config WHERE id = 1`).Scan(&got.simURL, &got.simMode, &got.localnetPort,
		&got.localnetMode, &got.forkSecretRef, &got.forkOrigin); err != nil {
		t.Fatal(err)
	}
	return got
}

func openUpgraded(t *testing.T, dataDir string) *Store {
	t.Helper()
	if err := os.Chmod(filepath.Join(dataDir, dbFileName), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(context.Background(), dataDir)
	if err != nil {
		t.Fatalf("Open upgraded db: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// TestMigration0013KeepsExecutionRows opens a database that a build migrated to version
// 10, with an active dispatch, a grant and a saved execution_config row.
func TestMigration0013KeepsExecutionRows(t *testing.T) {
	ctx := context.Background()
	rawDB, dataDir := openRawAtVersion(t, 10)
	if _, err := rawDB.ExecContext(ctx, v10ExecutionSeed); err != nil {
		t.Fatalf("seed v10: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	s := openUpgraded(t, dataDir)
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
		t.Fatalf("rows after migration 13 =\n%+v\nwant\n%+v", got, want)
	}
	// The upgraded index still holds the active dispatch's nonce.
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO reviews (id, snapshot) VALUES ('r2', x'7b7d');
		INSERT INTO confirmations (review_id, risk_hash, confirmed_at_ms)
		VALUES ('r2', x'0101010101010101010101010101010101010101010101010101010101010101', 5);
		INSERT INTO dispatches (review_id, chain_id, sender, nonce, version, active, snapshot)
		VALUES ('r2', 31337, x'1212121212121212121212121212121212121212', x'0000000000000007', 1, 1, x'7b7d');`); err == nil {
		t.Fatal("a second active dispatch took the same nonce after the upgrade")
	}
}

// TestMigration0013AppliesFromVersion10 opens a version 10 database that never ran version
// 11 or Layer 2's version 12. Versions 11, 12 and 13 apply.
func TestMigration0013AppliesFromVersion10(t *testing.T) {
	ctx := context.Background()
	rawDB, dataDir := openRawAtVersion(t, 10)
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	s := openUpgraded(t, dataDir)
	rows, err := s.db.QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var versions []int
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		versions = append(versions, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	// Every later migration applies too.
	want := allVersions()
	if len(versions) != len(want) {
		t.Fatalf("applied versions = %v, want %v", versions, want)
	}
	for i := range want {
		if versions[i] != want[i] {
			t.Fatalf("applied versions = %v, want %v", versions, want)
		}
	}
	for _, table := range []string{"call_actions", "approval_scans", "approval_spenders", "ens_names", "localnet_copy_state"} {
		var name string
		if err := s.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&name); err != nil {
			t.Fatalf("table %s after migration 13: %v", table, err)
		}
	}
}

// TestMigration0013RefusesBadRows checks the constraints that no Go accessor can bypass.
func TestMigration0013RefusesBadRows(t *testing.T) {
	ctx := context.Background()
	s := openFresh(t)
	good := `INSERT INTO call_actions (id, chain_id, sender, nonce, kind, state, active, snapshot, created_at_ms, updated_at_ms)
		VALUES ('a', 11155111, x'1212121212121212121212121212121212121212', x'0000000000000001', 'defi_call', 'wallet', 1, x'7b7d', 1, 1)`
	if _, err := s.db.ExecContext(ctx, good); err != nil {
		t.Fatalf("good call action: %v", err)
	}
	hashed := `INSERT INTO call_actions (id, chain_id, sender, nonce, kind, state, active, tx_hash, snapshot, created_at_ms, updated_at_ms)
		VALUES ('h', 31337, x'1212121212121212121212121212121212121212', x'0000000000000003', 'defi_call', 'final', 0, x'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', x'7b7d', 1, 1)`
	if _, err := s.db.ExecContext(ctx, hashed); err != nil {
		t.Fatalf("call action with a hash: %v", err)
	}
	for name, stmt := range map[string]string{
		"call mandate kind":  `INSERT INTO call_mandate_entries (call_action_id, kind, action_id, hash, body, created_at_ms) VALUES ('c', 'other', 'c', x'` + strings.Repeat("ab", 32) + `', '{}', 1)`,
		"call mandate hash":  `INSERT INTO call_mandate_entries (call_action_id, kind, action_id, hash, body, created_at_ms) VALUES ('c', 'asked', 'c', x'01', '{}', 1)`,
		"call mandate body":  `INSERT INTO call_mandate_entries (call_action_id, kind, action_id, hash, body, created_at_ms) VALUES ('c', 'asked', 'c', x'` + strings.Repeat("ab", 32) + `', 'not json', 1)`,
		"call mandate owner": `INSERT INTO call_mandate_entries (call_action_id, kind, action_id, hash, body, created_at_ms) VALUES ('', 'asked', 'c', x'` + strings.Repeat("ab", 32) + `', '{}', 1)`,
		"same hash":          `INSERT INTO call_actions (id, chain_id, sender, nonce, kind, state, active, tx_hash, snapshot, created_at_ms, updated_at_ms) VALUES ('b', 31337, x'1212121212121212121212121212121212121212', x'0000000000000004', 'defi_call', 'final', 0, x'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', x'7b7d', 1, 1)`,
		"mainnet":            `INSERT INTO call_actions (id, chain_id, sender, nonce, kind, state, active, snapshot, created_at_ms, updated_at_ms) VALUES ('b', 1, x'1212121212121212121212121212121212121212', x'0000000000000002', 'defi_call', 'wallet', 1, x'7b7d', 1, 1)`,
		"unknown kind":       `INSERT INTO call_actions (id, chain_id, sender, nonce, kind, state, active, snapshot, created_at_ms, updated_at_ms) VALUES ('b', 31337, x'1212121212121212121212121212121212121212', x'0000000000000002', 'raw_sign', 'wallet', 1, x'7b7d', 1, 1)`,
		"same nonce":         `INSERT INTO call_actions (id, chain_id, sender, nonce, kind, state, active, snapshot, created_at_ms, updated_at_ms) VALUES ('b', 11155111, x'1212121212121212121212121212121212121212', x'0000000000000001', 'defi_call', 'wallet', 1, x'7b7d', 1, 1)`,
		"step no index":      `INSERT INTO call_actions (id, chain_id, sender, nonce, kind, sequence_id, state, active, snapshot, created_at_ms, updated_at_ms) VALUES ('b', 31337, x'1212121212121212121212121212121212121212', x'0000000000000002', 'sequence_step', 's', 'wallet', 1, x'7b7d', 1, 1)`,
		"short hash":         `INSERT INTO call_actions (id, chain_id, sender, nonce, kind, state, active, tx_hash, snapshot, created_at_ms, updated_at_ms) VALUES ('b', 31337, x'1212121212121212121212121212121212121212', x'0000000000000002', 'defi_call', 'wallet', 1, x'01', x'7b7d', 1, 1)`,
		"unknown grant":      `INSERT INTO call_actions (id, chain_id, sender, nonce, kind, grant_id, state, active, snapshot, created_at_ms, updated_at_ms) VALUES ('b', 11155111, x'1212121212121212121212121212121212121212', x'0000000000000002', 'disable_grant', 'nope', 'wallet', 1, x'7b7d', 1, 1)`,
		"copy mode":          `UPDATE execution_config SET localnet_mode = 'fork' WHERE id = 1`,
		"short ref":          `UPDATE execution_config SET localnet_fork_secret_ref = 'abc' WHERE id = 1`,
		"second copy":        `INSERT INTO localnet_copy_state (id, fork_block, state, saved_at_ms) VALUES (2, 1, x'01', 1)`,
		"empty copy":         `INSERT INTO localnet_copy_state (id, fork_block, state, saved_at_ms) VALUES (1, 1, x'', 1)`,
		"scan reversed":      `INSERT INTO approval_scans VALUES (31337, x'1212121212121212121212121212121212121212', x'3434343434343434343434343434343434343434', 9, 8, 1)`,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func openFresh(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// TestReferencedSecretRefsKeepsForkSource keeps the Keychain item of the mainnet copy's
// archive endpoint out of the orphan cleanup.
func TestReferencedSecretRefsKeepsForkSource(t *testing.T) {
	ctx := context.Background()
	s := openFresh(t)
	const ref = "fedcba9876543210fedcba9876543210"
	if _, err := s.db.ExecContext(ctx, `UPDATE execution_config SET localnet_fork_secret_ref = ? WHERE id = 1`, ref); err != nil {
		t.Fatal(err)
	}
	refs, err := s.ReferencedSecretRefs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := refs[ref]; !ok || len(refs) != 1 {
		t.Fatalf("referenced refs = %v, want only the fork source %s", refs, ref)
	}
}
