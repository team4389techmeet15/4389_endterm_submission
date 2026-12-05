package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMigration0003PreservesV2DataAddsRolesWebTaintedAndVault(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dataDir, dbFileName)

	// Seed a real Layer 1 (migration v1 + v2 only) SQLite database before opening with Store.
	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"migrations/0001_init.sql", "migrations/0002_layer1_egress_tor.sql"} {
		sqlBytes, err := migrationsFS.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.ExecContext(ctx, string(sqlBytes)); err != nil {
			t.Fatalf("apply %s: %v", f, err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `
		CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at_ms INTEGER NOT NULL);
		INSERT INTO schema_migrations (version, applied_at_ms) VALUES (1, 1760000000000), (2, 1760000000001);
		UPDATE settings SET tor_socks_addr = '127.0.0.1:9050', updated_at_ms = 1760000000002 WHERE id = 1;
		INSERT INTO conversations (id, name, destination_fingerprint, destination_label, created_at_ms, updated_at_ms)
		VALUES ('conv-v2', 'Legacy Chat', 'fp-1', 'Local', 1760000000010, 1760000000020);
		INSERT INTO messages (conversation_id, seq, role, turn_id, request_id, text, status, created_at_ms, updated_at_ms)
		VALUES
			('conv-v2', 1, 'user', 'turn-1', 'req-v2-1', 'hello from v2', 'complete', 1760000000011, 1760000000011),
			('conv-v2', 2, 'assistant', 'turn-1', NULL, 'hi back', 'complete', 1760000000012, 1760000000012);
	`); err != nil {
		t.Fatalf("seed v2 state: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dbPath, 0o600); err != nil {
		t.Fatal(err)
	}

	// Opening the v2 DB applies migration 3 cleanly.
	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open v2 db: %v", err)
	}
	defer s.Close()

	// 1. Settings stay at settings_version = 2 and preserve tor_socks_addr.
	st, err := s.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if st.SettingsVersion != 2 || st.TorSOCKSAddr != "127.0.0.1:9050" {
		t.Fatalf("unexpected settings after migration 3: %+v", st)
	}

	// 2. Existing conversation gets next_handle_seq = 1.
	conv, err := s.GetConversation(ctx, "conv-v2")
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if conv.NextHandleSeq != 1 {
		t.Fatalf("NextHandleSeq = %d, want 1", conv.NextHandleSeq)
	}

	// 3. Existing messages survive intact with web_tainted = false.
	msgs, err := s.ListMessages(ctx, "conv-v2")
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(msgs) != 2 || msgs[0].Text != "hello from v2" || msgs[0].WebTainted || msgs[1].Text != "hi back" || msgs[1].WebTainted {
		t.Fatalf("migrated messages altered: %+v", msgs)
	}

	// 4. Unique request_id index survived table rebuild.
	if _, err := s.AppendMessage(ctx, Message{
		ConversationID: "conv-v2",
		Role:           RoleUser,
		TurnID:         "turn-2",
		RequestID:      "req-v2-1",
		Text:           "duplicate",
		Status:         StatusComplete,
		CreatedAtMs:    1760000000100,
		UpdatedAtMs:    1760000000100,
	}); !errors.Is(err, ErrDuplicateRequest) {
		t.Fatalf("duplicate request_id after migration 3 err = %v, want ErrDuplicateRequest", err)
	}

	// 5. All four Go-validated roles (user, assistant, system, tool) and web_tainted work.
	mSys, err := s.AppendMessage(ctx, Message{
		ConversationID: "conv-v2",
		Role:           RoleSystem,
		TurnID:         "turn-2",
		Text:           "system note",
		Status:         StatusComplete,
		WebTainted:     false,
		CreatedAtMs:    1760000000101,
		UpdatedAtMs:    1760000000101,
	})
	if err != nil || mSys.Seq != 3 || mSys.Role != RoleSystem || mSys.WebTainted {
		t.Fatalf("AppendMessage system = %+v, %v", mSys, err)
	}
	mTool, err := s.AppendMessage(ctx, Message{
		ConversationID: "conv-v2",
		Role:           RoleTool,
		TurnID:         "turn-2",
		Text:           "fetched summary",
		Status:         StatusComplete,
		WebTainted:     true,
		CreatedAtMs:    1760000000102,
		UpdatedAtMs:    1760000000102,
	})
	if err != nil || mTool.Seq != 4 || mTool.Role != RoleTool || !mTool.WebTainted {
		t.Fatalf("AppendMessage tool = %+v, %v", mTool, err)
	}
	if err := s.SetMessageWebTainted(ctx, mSys.ID, true, 1760000000103); err != nil {
		t.Fatalf("SetMessageWebTainted: %v", err)
	}
	reloaded, err := s.ListMessages(ctx, "conv-v2")
	if err != nil || len(reloaded) != 4 || !reloaded[2].WebTainted || !reloaded[3].WebTainted {
		t.Fatalf("reloaded web_tainted messages = %+v, %v", reloaded, err)
	}

	// 6. Invalid roles rejected in Go before SQLite write.
	for _, badRole := range []MessageRole{"", "admin", "USER", "model"} {
		if _, err := s.AppendMessage(ctx, Message{
			ConversationID: "conv-v2",
			Role:           badRole,
			TurnID:         "turn-3",
			Text:           "nope",
			Status:         StatusComplete,
			CreatedAtMs:    1760000000200,
			UpdatedAtMs:    1760000000200,
		}); !errors.Is(err, ErrInvalidMessageRole) {
			t.Fatalf("AppendMessage(%q) err = %v, want ErrInvalidMessageRole", badRole, err)
		}
	}

	// 7. SQLite CHECK constraints reject empty role and invalid web_tainted directly.
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO messages (conversation_id, seq, role, turn_id, text, status, web_tainted, created_at_ms, updated_at_ms)
		VALUES ('conv-v2', 99, '', 'turn-x', 'x', 'complete', 0, 1, 1)
	`); err == nil {
		t.Fatal("expected SQLite CHECK failure for empty role")
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO messages (conversation_id, seq, role, turn_id, text, status, web_tainted, created_at_ms, updated_at_ms)
		VALUES ('conv-v2', 99, 'user', 'turn-x', 'x', 'complete', 2, 1, 1)
	`); err == nil {
		t.Fatal("expected SQLite CHECK failure for web_tainted=2")
	}

	// 8. Indexes on messages and vault_entries exist.
	for _, tc := range []struct{ tbl, idx string }{
		{"messages", "idx_messages_conv_request_id"},
		{"vault_entries", "idx_vault_entries_conv_trust_kind_val"},
	} {
		var name string
		if err := s.db.QueryRowContext(ctx,
			`SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = ? AND name = ?`,
			tc.tbl, tc.idx,
		).Scan(&name); err != nil {
			t.Fatalf("missing index %s on %s: %v", tc.idx, tc.tbl, err)
		}
	}
}

func TestVaultStatePersistenceAtomicityAndKnownReceiptTxHash(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}

	now := int64(1760000001000)
	if err := s.CreateConversation(ctx, Conversation{
		ID:          "conv-vault",
		Name:        "Vault Chat",
		CreatedAtMs: now,
		UpdatedAtMs: now,
	}); err != nil {
		t.Fatal(err)
	}

	// Missing conversation fails with ErrNotFound.
	if _, _, err := s.LoadVaultEntries(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LoadVaultEntries(missing) = %v, want ErrNotFound", err)
	}

	// Fresh conversation starts at next_handle_seq = 1 with zero entries.
	nextSeq, entries, err := s.LoadVaultEntries(ctx, "conv-vault")
	if err != nil || nextSeq != 1 || len(entries) != 0 {
		t.Fatalf("initial LoadVaultEntries = (%d, %+v, %v)", nextSeq, entries, err)
	}

	trustedTx := "0x" + strings.Repeat("a1", 32)
	externalTx := "0x" + strings.Repeat("b2", 32)
	walletAddr := "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	recipientAddr := "0x71C7656EC7ab88b098defB751B7401B5f6d8976F"

	initialEntries := []VaultEntry{
		{
			SeqNum:         1,
			Handle:         "[MY_WALLET]",
			TrustClass:     VaultTrustTrusted,
			Kind:           VaultKindWallet,
			CanonicalValue: walletAddr,
			TurnSeq:        0,
			CreatedAtMs:    now,
		},
		{
			SeqNum:         2,
			Handle:         "[ADDR_2]",
			TrustClass:     VaultTrustTrusted,
			Kind:           VaultKindAddress,
			CanonicalValue: recipientAddr,
			TurnSeq:        1,
			CreatedAtMs:    now + 1,
		},
		{
			SeqNum:         3,
			Handle:         "[EXT_TX_3]",
			TrustClass:     VaultTrustExternal,
			Kind:           VaultKindTx,
			CanonicalValue: externalTx,
			TurnSeq:        1,
			CreatedAtMs:    now + 2,
		},
		{
			SeqNum:         4,
			Handle:         "[TX_4]",
			TrustClass:     VaultTrustTrusted,
			Kind:           VaultKindTx,
			CanonicalValue: trustedTx,
			TurnSeq:        2,
			CreatedAtMs:    now + 3,
		},
	}

	if err := s.SaveVaultState(ctx, "conv-vault", 5, initialEntries); err != nil {
		t.Fatalf("SaveVaultState: %v", err)
	}

	// Updating turn_seq on existing entry and adding a new entry succeeds.
	updated := append([]VaultEntry(nil), initialEntries...)
	updated[1].TurnSeq = 3
	updated = append(updated, VaultEntry{
		SeqNum:         5,
		Handle:         "[EXT_URL_5]",
		TrustClass:     VaultTrustExternal,
		Kind:           VaultKindURL,
		CanonicalValue: "https://example.org/docs",
		TurnSeq:        3,
		CreatedAtMs:    now + 4,
	})
	if err := s.SaveVaultState(ctx, "conv-vault", 6, updated); err != nil {
		t.Fatalf("SaveVaultState update: %v", err)
	}

	// Attempting to decrease next_handle_seq fails closed.
	if err := s.SaveVaultState(ctx, "conv-vault", 5, initialEntries); !errors.Is(err, ErrVaultSequenceRegression) {
		t.Fatalf("regressing next_handle_seq err = %v, want ErrVaultSequenceRegression", err)
	}

	// Attempting to mutate immutable metadata rolls back the entire transaction.
	tampered := append([]VaultEntry(nil), updated...)
	tampered[2].TrustClass = VaultTrustTrusted
	tampered[2].Handle = "[TX_3]"
	tampered = append(tampered, VaultEntry{
		SeqNum:         6,
		Handle:         "[ADDR_6]",
		TrustClass:     VaultTrustTrusted,
		Kind:           VaultKindAddress,
		CanonicalValue: "0x000000000000000000000000000000000000dEaD",
		TurnSeq:        4,
		CreatedAtMs:    now + 5,
	})
	if err := s.SaveVaultState(ctx, "conv-vault", 7, tampered); !errors.Is(err, ErrVaultConflict) {
		t.Fatalf("tampered SaveVaultState err = %v, want ErrVaultConflict", err)
	}

	// Verify rollback left next_handle_seq=6 and 5 entries intact across close/reopen.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	nextSeq, entries, err = s2.LoadVaultEntries(ctx, "conv-vault")
	if err != nil {
		t.Fatalf("reopened LoadVaultEntries: %v", err)
	}
	if nextSeq != 6 || len(entries) != 5 || entries[1].TurnSeq != 3 || entries[4].Handle != "[EXT_URL_5]" {
		t.Fatalf("unexpected reopened vault state: nextSeq=%d entries=%+v", nextSeq, entries)
	}

	// KnownReceiptTxHash: trusted tx matches (with or without 0x, any case), external tx does NOT.
	if ok, err := s2.KnownReceiptTxHash(ctx, trustedTx); err != nil || !ok {
		t.Fatalf("KnownReceiptTxHash(trustedTx) = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := s2.KnownReceiptTxHash(ctx, strings.ToUpper(strings.TrimPrefix(trustedTx, "0x"))); err != nil || !ok {
		t.Fatalf("KnownReceiptTxHash(bare upper trustedTx) = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := s2.KnownReceiptTxHash(ctx, externalTx); err != nil || ok {
		t.Fatalf("KnownReceiptTxHash(externalTx) = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := s2.KnownReceiptTxHash(ctx, "not-a-hash"); err != nil || ok {
		t.Fatalf("KnownReceiptTxHash(invalid) = (%v, %v), want (false, nil)", ok, err)
	}

	// Optional zero-network receipt lookup hook.
	hookTx := "0x" + strings.Repeat("c3", 32)
	if ok, err := s2.KnownReceiptTxHash(ctx, hookTx); err != nil || ok {
		t.Fatalf("KnownReceiptTxHash(before hook) = (%v, %v), want (false, nil)", ok, err)
	}
	s2.SetReceiptTxLookup(func(_ context.Context, canonical string) (bool, error) {
		return canonical == hookTx, nil
	})
	if ok, err := s2.KnownReceiptTxHash(ctx, hookTx); err != nil || !ok {
		t.Fatalf("KnownReceiptTxHash(with hook) = (%v, %v), want (true, nil)", ok, err)
	}
	s2.SetReceiptTxLookup(nil)

	// Deleting the conversation cascades and deletes all vault_entries.
	if err := s2.DeleteConversation(ctx, "conv-vault"); err != nil {
		t.Fatalf("DeleteConversation: %v", err)
	}
	var count int
	if err := s2.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM vault_entries WHERE conversation_id = 'conv-vault'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("expected 0 vault_entries after cascade delete, got %d", count)
	}
}
