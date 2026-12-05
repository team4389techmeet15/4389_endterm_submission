package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"accesslayer/internal/core"
)

const testSecretRef = "0123456789abcdef0123456789abcdef"

func chainTestProfile(id string, chain core.ChainID, at int64) RPCProfile {
	return RPCProfile{ID: id, Label: id, ChainID: chain, SafeOrigin: "https://rpc.example.invalid", SecretRef: testSecretRef, CreatedAtMs: at, UpdatedAtMs: at}
}

// TestChainProfileSelection proves each chain has at most one selected profile: the first
// saved profile, or the one the user activates, and none after it is removed.
func TestChainProfileSelection(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	selected := func(chain core.ChainID) string {
		t.Helper()
		p, err := s.ChainProfile(ctx, chain)
		if errors.Is(err, ErrNotFound) {
			return ""
		}
		if err != nil {
			t.Fatal(err)
		}
		return p.ID
	}

	for _, p := range []RPCProfile{chainTestProfile("b1", core.BaseSepolia, 1), chainTestProfile("b2", core.BaseSepolia, 2), chainTestProfile("s1", core.Sepolia, 3)} {
		if err := s.UpsertRPCProfile(ctx, p, false); err != nil {
			t.Fatal(err)
		}
	}
	if got := selected(core.BaseSepolia); got != "b1" {
		t.Fatalf("Base Sepolia selects %q, want the first profile b1", got)
	}
	if got := selected(core.OPSepolia); got != "" {
		t.Fatalf("OP Sepolia selects %q without a profile", got)
	}
	if err := s.SetActiveRPC(ctx, "b2", 4); err != nil {
		t.Fatal(err)
	}
	if got := selected(core.BaseSepolia); got != "b2" {
		t.Fatalf("Base Sepolia selects %q after activation, want b2", got)
	}
	// The active profile moves to OP Sepolia: it leaves Base Sepolia and becomes OP's.
	if err := s.UpsertRPCProfile(ctx, chainTestProfile("b2", core.OPSepolia, 5), false); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM chain_profiles WHERE profile_id = ?`, "b2").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("b2 is selected on %d chains: %v", rows, err)
	}
	if got, op := selected(core.BaseSepolia), selected(core.OPSepolia); got != "" || op != "b2" {
		t.Fatalf("after the chain edit Base selects %q and OP %q", got, op)
	}
	if err := s.DeleteRPCProfile(ctx, "b2"); err != nil {
		t.Fatal(err)
	}
	if got := selected(core.OPSepolia); got != "" {
		t.Fatalf("OP Sepolia selects removed profile %q", got)
	}
	if err := s.UpsertRPCProfile(ctx, chainTestProfile("m", core.ChainID(42161), 6), false); !errors.Is(err, core.ErrMainnetRefused) {
		t.Fatalf("Arbitrum One profile: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO chain_profiles VALUES (10, 's1', 1)`); err == nil {
		t.Fatal("chain_profiles accepted OP Mainnet")
	}
}

// TestMigration0052 proves the upgrade selects the active profile and the oldest profile
// of every other chain, keeps the rows of the rebuilt tables and of their cascading
// children, and lets those tables take the L2 test networks.
func TestMigration0052(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	rawDB, apply := rawMigratedDB(t, dataDir)
	for _, m := range schemaMigrations[:51] {
		apply(shippedFile(t, m), m.version)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO rpc_profiles VALUES ('b2', 'b', 84532, 'https://b.invalid', 'r', 2, 2);
		INSERT INTO rpc_profiles VALUES ('b1', 'b', 84532, 'https://b.invalid', 'r', 1, 1);
		INSERT INTO rpc_profiles VALUES ('s1', 's', 11155111, 'https://s.invalid', 'r', 1, 1);
		INSERT INTO rpc_profiles VALUES ('s2', 's', 11155111, 'https://s.invalid', 'r', 2, 2);
		UPDATE settings SET active_rpc_id = 's2';
		INSERT INTO approval_scans VALUES (11155111, zeroblob(20), zeroblob(20), 1, 2, 1);
		INSERT INTO approval_spenders VALUES (11155111, zeroblob(20), zeroblob(20), zeroblob(20), 1);
		INSERT INTO reviews VALUES ('r', x'00');
		INSERT INTO records VALUES ('rec', 'r', x'00');
		INSERT INTO confirmations VALUES ('r', zeroblob(32), 1);
		INSERT INTO dispatches (review_id, chain_id, sender, nonce, version, active, snapshot) VALUES ('r', 11155111, zeroblob(20), zeroblob(8), 1, 1, x'00');
		INSERT INTO dispatch_transaction_claims VALUES (11155111, zeroblob(32), 'r');
		INSERT INTO attempts VALUES ('a', 'r', 'rec', x'00');
		INSERT INTO receipts VALUES (11155111, zeroblob(32), 'rec', 'r', x'00');
		INSERT INTO ledger VALUES (11155111, zeroblob(32), 'rec', x'00');
	`); err != nil {
		t.Fatalf("seed v51 db: %v", err)
	}
	closeRawDB(t, rawDB, dataDir)

	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open v51 db: %v", err)
	}
	defer s.Close()
	for chain, want := range map[core.ChainID]string{core.Sepolia: "s2", core.BaseSepolia: "b1"} {
		if p, err := s.ChainProfile(ctx, chain); err != nil || p.ID != want {
			t.Fatalf("chain %d selects %+v %v, want %s", chain, p, err, want)
		}
	}
	for _, table := range []string{"approval_scans", "approval_spenders", "dispatches", "dispatch_transaction_claims", "attempts", "receipts", "ledger"} {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s after the rebuild = %d rows %v", table, n, err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO approval_scans VALUES (421614, zeroblob(20), zeroblob(20), 1, 2, 1)`); err != nil {
		t.Fatalf("approval_scans refused Arbitrum Sepolia: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO approval_scans VALUES (10, zeroblob(20), zeroblob(20), 1, 2, 1)`); err == nil {
		t.Fatal("approval_scans accepted OP Mainnet")
	}
	// The children still reference the rebuilt tables by their own names.
	for child, parent := range map[string]string{"approval_spenders": "approval_scans", "ledger": "receipts", "attempts": "dispatches", "dispatch_transaction_claims": "dispatches"} {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_foreign_key_list(?) WHERE "table" = ?`, child, parent).Scan(&n); err != nil || n == 0 {
			t.Fatalf("%s no longer references %s: %d %v", child, parent, n, err)
		}
	}
	rows, err := s.db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("foreign_key_check reports a violation after the upgrade")
	}
}
