package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/core"
)

func TestOpenPermissionsPragmasAndSymlinkRejection(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")

	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	// Verify 0700 on dataDir and 0600 on state.db & state.lock.
	dirInfo, err := os.Lstat(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("dataDir perm = %o, want 0700", perm)
	}
	for _, name := range []string{"state.db", "state.lock"} {
		fi, err := os.Lstat(filepath.Join(dataDir, name))
		if err != nil {
			t.Fatalf("lstat %s: %v", name, err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Fatalf("%s perm = %o, want 0600", name, perm)
		}
	}

	// Reopening is idempotent.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	_ = s2.Close()

	// Symlink dataDir rejected.
	realTarget := filepath.Join(base, "real")
	if err := os.MkdirAll(realTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	symDir := filepath.Join(base, "symdir")
	if err := os.Symlink(realTarget, symDir); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, symDir); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("symlink dataDir err = %v, want ErrUnsafePath", err)
	}

	// Symlink state.db rejected.
	badDBDir := filepath.Join(base, "baddb")
	if err := os.MkdirAll(badDBDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dummyFile := filepath.Join(base, "dummy.db")
	if err := os.WriteFile(dummyFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dummyFile, filepath.Join(badDBDir, "state.db")); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, badDBDir); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("symlink state.db err = %v, want ErrUnsafePath", err)
	}

	// Symlink state.lock rejected.
	badLockDir := filepath.Join(base, "badlock")
	if err := os.MkdirAll(badLockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dummyFile, filepath.Join(badLockDir, "state.lock")); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, badLockDir); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("symlink state.lock err = %v, want ErrUnsafePath", err)
	}

	// Symlink state.db-wal and state.db-shm rejected.
	for _, sidecar := range []string{"state.db-wal", "state.db-shm"} {
		badSidecarDir := filepath.Join(base, "bad-"+sidecar)
		if err := os.MkdirAll(badSidecarDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dummyFile, filepath.Join(badSidecarDir, sidecar)); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(ctx, badSidecarDir); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("symlink %s err = %v, want ErrUnsafePath", sidecar, err)
		}
	}
}

func TestUnknownNewerSettingsVersionFailsClosedWithoutMutation(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")

	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	now := int64(1760000000000)
	if err := s.CreateConversation(ctx, Conversation{
		ID:          "conv-1",
		Name:        "Test",
		CreatedAtMs: now,
		UpdatedAtMs: now,
	}); err != nil {
		t.Fatal(err)
	}
	// Plant a 'streaming' message and bump settings_version to 999.
	if _, err := s.AppendMessage(ctx, Message{
		ConversationID: "conv-1",
		Role:           RoleAssistant,
		TurnID:         "turn-1",
		Text:           "partial",
		Status:         StatusStreaming,
		CreatedAtMs:    now,
		UpdatedAtMs:    now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE settings SET settings_version = 999 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	// Switch to non-WAL rollback journal mode to prove Open does not mutate the DB header to WAL before rejecting.
	if _, err := s.db.ExecContext(ctx, `PRAGMA journal_mode = DELETE`); err != nil {
		t.Fatal(err)
	}
	dbPath := s.DBPath()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	beforeBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeHash := sha256.Sum256(beforeBytes)

	// Reopening must fail closed with ErrUnsupportedSettingsVersion.
	if _, err := Open(ctx, dataDir); !errors.Is(err, ErrUnsupportedSettingsVersion) {
		t.Fatalf("Open newer settings_version err = %v, want ErrUnsupportedSettingsVersion", err)
	}

	// Verify byte-level SHA-256 non-mutation and absence of -wal/-shm sidecars.
	afterBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	afterHash := sha256.Sum256(afterBytes)
	if beforeHash != afterHash {
		t.Fatal("newer settings_version database bytes were modified on disk")
	}
	for _, sidecar := range []string{dbPath + "-wal", dbPath + "-shm"} {
		if _, statErr := os.Lstat(sidecar); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("unexpected sidecar created on newer settings_version: %s", sidecar)
		}
	}

	// Verify the streaming message was NOT modified by startup recovery.
	rawDB, err := sql.Open("sqlite", buildSQLiteReadOnlyDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	var status string
	if err := rawDB.QueryRow(`SELECT status FROM messages WHERE conversation_id = 'conv-1'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "streaming" {
		t.Fatalf("newer settings_version database was mutated: message status = %q, want streaming", status)
	}
}

func TestStreamingRecoveryGapCheckAndIdempotency(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")

	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	now := int64(1760000000000)
	if err := s.CreateConversation(ctx, Conversation{
		ID:          "conv-1",
		Name:        "Chat",
		CreatedAtMs: now,
		UpdatedAtMs: now,
	}); err != nil {
		t.Fatal(err)
	}

	// Idempotent user send via request_id.
	m1, err := s.AppendMessage(ctx, Message{
		ConversationID: "conv-1",
		Role:           RoleUser,
		TurnID:         "turn-1",
		RequestID:      "req-abc",
		Text:           "hello",
		Status:         StatusComplete,
		CreatedAtMs:    now,
		UpdatedAtMs:    now,
	})
	if err != nil || m1.Seq != 1 {
		t.Fatalf("AppendMessage 1 = %+v, %v", m1, err)
	}
	if _, err := s.AppendMessage(ctx, Message{
		ConversationID: "conv-1",
		Role:           RoleUser,
		TurnID:         "turn-1",
		RequestID:      "req-abc",
		Text:           "hello duplicate",
		Status:         StatusComplete,
		CreatedAtMs:    now,
		UpdatedAtMs:    now,
	}); !errors.Is(err, ErrDuplicateRequest) {
		t.Fatalf("duplicate request_id err = %v, want ErrDuplicateRequest", err)
	}

	// Streaming assistant message transitions to interrupted on restart.
	m2, err := s.AppendMessage(ctx, Message{
		ConversationID: "conv-1",
		Role:           RoleAssistant,
		TurnID:         "turn-1",
		Text:           "in flight...",
		Status:         StatusStreaming,
		CreatedAtMs:    now,
		UpdatedAtMs:    now,
	})
	if err != nil || m2.Seq != 2 {
		t.Fatalf("AppendMessage 2 = %+v, %v", m2, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	msgs, err := s2.ListMessages(ctx, "conv-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[1].Status != StatusInterrupted {
		t.Fatalf("expected msg[1] interrupted after restart, got %+v", msgs)
	}

	// Plant a sequence gap (seq 1 -> seq 3) and verify ListMessages fails closed.
	if _, err := s2.db.ExecContext(ctx, `UPDATE messages SET seq = 3 WHERE id = ?`, m2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.ListMessages(ctx, "conv-1"); !errors.Is(err, ErrSequenceGap) {
		t.Fatalf("ListMessages with gap err = %v, want ErrSequenceGap", err)
	}
}

func TestModelsRPCsWalletAndEgressAttempts(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	now := int64(1760000000000)

	// Anonymous loopback model stores base_url with url_in_keychain=false, secret_ref="".
	localModel := ModelConnection{
		ID:            "m-local",
		Label:         "Local llama",
		Adapter:       "openai",
		Preset:        "llama-server",
		SafeOrigin:    "http://127.0.0.1:8080",
		BaseURL:       "http://127.0.0.1:8080/v1",
		URLInKeychain: false,
		ModelID:       "qwen2.5",
		AuthKind:      AuthNone,
		StreamEnabled: true,
		CreatedAtMs:   now,
		UpdatedAtMs:   now,
	}
	if err := s.UpsertModelConnection(ctx, localModel, true); err != nil {
		t.Fatalf("UpsertModelConnection local: %v", err)
	}

	// API-key hosted model must store URL + key in Keychain (base_url NULL, url_in_keychain=true).
	hostedModel := ModelConnection{
		ID:            "m-hosted",
		Label:         "OpenRouter",
		Adapter:       "openai",
		Preset:        "openrouter",
		SafeOrigin:    "https://openrouter.ai",
		URLInKeychain: true,
		ModelID:       "openai/gpt-4o-mini",
		AuthKind:      AuthAPIKey,
		SecretRef:     "0123456789abcdef0123456789abcdef",
		StreamEnabled: false,
		CreatedAtMs:   now + 1,
		UpdatedAtMs:   now + 1,
	}
	if err := s.UpsertModelConnection(ctx, hostedModel, false); err != nil {
		t.Fatalf("UpsertModelConnection hosted: %v", err)
	}

	// Violating SQL check constraint (api_key with url_in_keychain=false) fails closed.
	badModel := hostedModel
	badModel.ID = "m-bad"
	badModel.URLInKeychain = false
	badModel.BaseURL = "https://openrouter.ai/api/v1"
	if err := s.UpsertModelConnection(ctx, badModel, false); err == nil {
		t.Fatal("expected SQL constraint failure for api_key with url_in_keychain=false")
	}

	// RPC profile enforces Sepolia/Anvil allow-list and rejects Mainnet.
	if err := s.UpsertRPCProfile(ctx, RPCProfile{
		ID:          "rpc-mainnet",
		Label:       "Mainnet",
		ChainID:     core.Mainnet,
		SafeOrigin:  "https://mainnet.example",
		SecretRef:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		CreatedAtMs: now,
		UpdatedAtMs: now,
	}, true); !errors.Is(err, core.ErrMainnetRefused) {
		t.Fatalf("mainnet rpc err = %v, want ErrMainnetRefused", err)
	}

	if err := s.UpsertRPCProfile(ctx, RPCProfile{
		ID:          "rpc-sepolia",
		Label:       "Sepolia",
		ChainID:     core.Sepolia,
		SafeOrigin:  "https://sepolia.example",
		SecretRef:   "fedcba9876543210fedcba9876543210",
		CreatedAtMs: now,
		UpdatedAtMs: now,
	}, true); err != nil {
		t.Fatalf("UpsertRPCProfile sepolia: %v", err)
	}

	// ReferencedSecretRefs tracks both model and RPC secret_refs.
	refs, err := s.ReferencedSecretRefs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 2 {
		t.Fatalf("ReferencedSecretRefs = %v, want 2 entries", refs)
	}

	// Deleting a model connection preserves conversations (ON DELETE SET NULL).
	if err := s.CreateConversation(ctx, Conversation{
		ID:                     "conv-pin",
		Name:                   "Pinned",
		OriginalConnectionID:   "m-local",
		DestinationFingerprint: "deadbeef",
		DestinationLabel:       "http://127.0.0.1:8080 · qwen2.5",
		CreatedAtMs:            now,
		UpdatedAtMs:            now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteModelConnection(ctx, "m-local"); err != nil {
		t.Fatal(err)
	}
	conv, err := s.GetConversation(ctx, "conv-pin")
	if err != nil {
		t.Fatalf("conversation should be preserved after model deletion: %v", err)
	}
	if conv.OriginalConnectionID != "" {
		t.Fatalf("expected original_connection_id NULL after deletion, got %q", conv.OriginalConnectionID)
	}
	st, err := s.GetSettings(ctx)
	if err != nil || st.DefaultModelID != "" {
		t.Fatalf("expected default_model_id cleared after deletion, got %+v err=%v", st, err)
	}

	// Wallet state roundtrip.
	addr, err := core.ParseAddress("0x5aaeb6053f3e94c9b9a09f33669435e7ef1beaed")
	if err != nil {
		t.Fatal(err)
	}
	sepoliaChain := uint64(core.Sepolia)
	if err := s.SetWalletState(ctx, WalletState{
		Source:          WalletSourceBridge,
		Address:         addr,
		ReportedChainID: &sepoliaChain,
		UpdatedAtMs:     now,
	}); err != nil {
		t.Fatal(err)
	}
	ws, err := s.GetWalletState(ctx)
	if err != nil || ws == nil || ws.Address.Checksum() != "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed" || *ws.ReportedChainID != sepoliaChain {
		t.Fatalf("GetWalletState = %+v, %v", ws, err)
	}
	if err := s.ClearWalletState(ctx); err != nil {
		t.Fatal(err)
	}
	if ws, err := s.GetWalletState(ctx); err != nil || ws != nil {
		t.Fatalf("expected nil wallet state after clear, got %+v, %v", ws, err)
	}

	// Egress attempts journal lifecycle.
	corr, err := core.NewCorrelationID()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordEgressStart(ctx, EgressAttempt{
		AttemptID:        "att-1",
		Purpose:          EgressPurposeModel,
		DestinationLabel: "https://openrouter.ai",
		CorrelationID:    corr,
		StartedAtMs:      now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishEgressAttempt(ctx, "att-1", EgressOutcomeOK, now+120); err != nil {
		t.Fatal(err)
	}
	attempts, err := s.ListEgressAttempts(ctx, 10)
	if err != nil || len(attempts) != 1 || attempts[0].Outcome != EgressOutcomeOK || *attempts[0].CompletedAtMs != now+120 {
		t.Fatalf("ListEgressAttempts = %+v, %v", attempts, err)
	}
}

func TestFlockConcurrentWritersInProcessAndCrossProcess(t *testing.T) {
	if targetDir := os.Getenv("AL_TEST_FLOCK_HELPER_DIR"); targetDir != "" {
		locker, err := NewFileLocker(targetDir)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := locker.WithLock(ctx, func() error {
			time.Sleep(150 * time.Millisecond)
			return os.WriteFile(filepath.Join(targetDir, "child.done"), []byte("ok"), 0o600)
		}); err != nil {
			t.Fatal(err)
		}
		return
	}

	dir := filepath.Join(t.TempDir(), "locked")
	locker, err := NewFileLocker(dir)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Concurrent goroutines are strictly mutually excluded.
	var active atomic.Int32
	var overlap atomic.Bool
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := locker.WithLock(context.Background(), func() error {
				if active.Add(1) != 1 {
					overlap.Store(true)
				}
				time.Sleep(15 * time.Millisecond)
				active.Add(-1)
				return nil
			})
			if err != nil {
				t.Errorf("WithLock error: %v", err)
			}
		}()
	}
	wg.Wait()
	if overlap.Load() {
		t.Fatal("detected concurrent entry into flock critical section")
	}

	// 2. Cross-process exclusion: hold lock in parent, spawn child process, verify child blocks until release.
	childStarted := make(chan struct{})
	childDone := make(chan error, 1)
	var childFinishedAt time.Time
	var parentReleasedAt time.Time

	if err := locker.WithLock(context.Background(), func() error {
		cmd := exec.Command(os.Args[0], "-test.run=^TestFlockConcurrentWritersInProcessAndCrossProcess$")
		cmd.Env = append(os.Environ(), "AL_TEST_FLOCK_HELPER_DIR="+dir)
		go func() {
			close(childStarted)
			err := cmd.Run()
			childFinishedAt = time.Now()
			childDone <- err
		}()
		<-childStarted
		time.Sleep(250 * time.Millisecond)
		// Child must NOT have written child.done while parent holds flock.
		if _, statErr := os.Stat(filepath.Join(dir, "child.done")); statErr == nil {
			return errors.New("child bypassed parent flock")
		}
		parentReleasedAt = time.Now()
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := <-childDone; err != nil {
		t.Fatalf("child helper failed: %v", err)
	}
	if childFinishedAt.Before(parentReleasedAt) {
		t.Fatal("child finished before parent released flock")
	}

	// 3. Context cancellation while waiting for an already-held lock returns context.DeadlineExceeded promptly.
	entered := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = locker.WithLock(context.Background(), func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	cancelCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if err := locker.WithLock(cancelCtx, func() error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled WithLock err = %v, want context.DeadlineExceeded", err)
	}
	close(release)
}

func TestMigration0002PreservesRowsIndexesAndAddsTorSetting(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dataDir, dbFileName)

	// Seed a genuine Slice 1 (migration v1 only) SQLite database before opening with Store.
	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	sql0001, err := migrationsFS.ReadFile("migrations/0001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, string(sql0001)); err != nil {
		t.Fatalf("apply 0001_init.sql: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at_ms INTEGER NOT NULL);
		INSERT INTO schema_migrations (version, applied_at_ms) VALUES (1, 1760000000000);
		UPDATE settings SET wallet_browser_bundle_id = 'com.apple.Safari', updated_at_ms = 1760000000001 WHERE id = 1;
		INSERT INTO egress_attempts (attempt_id, purpose, destination_label, correlation_id, started_at_ms, completed_at_ms, outcome)
		VALUES
			('legacy-1', 'model', 'https://openrouter.ai', 'corr-legacy-1', 1760000000100, 1760000000200, 'ok'),
			('legacy-2', 'rpc', 'https://sepolia.example', 'corr-legacy-2', 1760000000300, 1760000000400, 'failed');
	`); err != nil {
		t.Fatalf("seed v1 state: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dbPath, 0o600); err != nil {
		t.Fatal(err)
	}

	// Opening the v1 DB must apply migration 2 cleanly in a transaction.
	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open v1 db: %v", err)
	}
	defer s.Close()

	// 1. Existing rows survived migration intact.
	attempts, err := s.ListEgressAttempts(ctx, 20)
	if err != nil {
		t.Fatalf("ListEgressAttempts: %v", err)
	}
	if len(attempts) != 2 {
		t.Fatalf("expected 2 migrated egress_attempts rows, got %d: %+v", len(attempts), attempts)
	}
	if attempts[0].AttemptID != "legacy-2" || attempts[0].Purpose != EgressPurposeRPC || attempts[0].Outcome != EgressOutcomeFailed ||
		attempts[1].AttemptID != "legacy-1" || attempts[1].Purpose != EgressPurposeModel || attempts[1].Outcome != EgressOutcomeOK {
		t.Fatalf("migrated rows altered: %+v", attempts)
	}

	// 2. Both indexes on egress_attempts still exist after table rebuild.
	for _, idxName := range []string{"idx_egress_attempts_started_at", "idx_egress_attempts_correlation"} {
		var found string
		if err := s.db.QueryRowContext(ctx,
			`SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'egress_attempts' AND name = ?`,
			idxName,
		).Scan(&found); err != nil {
			t.Fatalf("missing index %s after migration 2: %v", idxName, err)
		}
	}

	// 3. Settings preserved prior values, initialized tor_socks_addr='', and updated settings_version.
	st, err := s.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if st.SettingsVersion != CurrentSettingsVersion {
		t.Fatalf("SettingsVersion = %d, want %d", st.SettingsVersion, CurrentSettingsVersion)
	}
	if st.WalletBrowserBundleID != "com.apple.Safari" {
		t.Fatalf("WalletBrowserBundleID = %q, want com.apple.Safari", st.WalletBrowserBundleID)
	}
	if st.TorSOCKSAddr != "" {
		t.Fatalf("TorSOCKSAddr = %q, want empty", st.TorSOCKSAddr)
	}

	// 4. Every Go-validated purpose succeeds.
	corr, err := core.NewCorrelationID()
	if err != nil {
		t.Fatal(err)
	}
	allPurposes := []EgressPurpose{
		PurposeModel,
		PurposeRPC,
		PurposeSim,
		PurposeBroadcast,
		PurposeFetch,
		PurposeSearch,
		PurposeDetect,
		PurposeBeacon,
	}
	for i, p := range allPurposes {
		attID := "att-p-" + string(p)
		if err := s.RecordEgressStart(ctx, EgressAttempt{
			AttemptID:        attID,
			Purpose:          p,
			DestinationLabel: "https://example.com",
			CorrelationID:    corr,
			StartedAtMs:      1760000001000 + int64(i),
		}); err != nil {
			t.Fatalf("RecordEgressStart(%s): %v", p, err)
		}
		if err := s.FinishEgressAttempt(ctx, attID, EgressOutcomeOK, 1760000002000+int64(i)); err != nil {
			t.Fatalf("FinishEgressAttempt(%s): %v", p, err)
		}
	}

	// 5. Unknown purposes are rejected in Go before SQLite write.
	for _, bad := range []EgressPurpose{"", "unknown", "MODEL", "tx", "admin"} {
		if err := s.RecordEgressStart(ctx, EgressAttempt{
			AttemptID:        "bad-" + string(bad),
			Purpose:          bad,
			DestinationLabel: "https://example.com",
			CorrelationID:    corr,
			StartedAtMs:      1760000003000,
		}); !errors.Is(err, ErrInvalidEgressPurpose) {
			t.Fatalf("RecordEgressStart(%q) err = %v, want ErrInvalidEgressPurpose", bad, err)
		}
	}

	// 6. SQLite CHECK (length(purpose) > 0) still rejects empty purpose directly.
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO egress_attempts (attempt_id, purpose, destination_label, correlation_id, started_at_ms, outcome)
		VALUES ('sql-empty', '', 'https://example.com', 'corr-1', 1, 'started')
	`); err == nil {
		t.Fatal("expected SQLite CHECK constraint failure for empty purpose")
	}
}

func TestTorSOCKSAddrValidationAndPersistence(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")

	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}

	now := int64(1760000010000)
	validAddrs := []string{
		"127.0.0.1:9050",
		"[::1]:9150",
		"127.0.0.1:1",
		"[::1]:65535",
		"",
		"127.0.0.1:9050",
	}
	for _, addr := range validAddrs {
		mode := ModeOwn
		if addr == "" {
			mode = ModeOff
		}
		if err := s.SetTorMode(ctx, mode, addr, now); err != nil {
			t.Fatalf("SetTorMode(%q, %q): %v", mode, addr, err)
		}
		st, err := s.GetSettings(ctx)
		if err != nil || st.TorMode != mode || st.TorSOCKSAddr != addr {
			t.Fatalf("after SetTorMode(%q, %q), GetSettings = %+v, err=%v", mode, addr, st, err)
		}
	}

	// Invalid Tor SOCKS5 addresses must fail closed without mutating the stored value.
	invalidAddrs := []string{
		"localhost:9050",
		"127.0.0.1:0",
		"[::1]:0",
		"127.0.0.2:9050",
		"10.0.0.1:9050",
		"192.168.1.1:9050",
		"example.com:9050",
		"127.0.0.1",
		"9050",
		"http://127.0.0.1:9050",
		"socks5://127.0.0.1:9050",
		"127.0.0.1:65536",
		"127.0.0.1:09050",
		"[127.0.0.1]:9050",
		"[0::1]:9050",
		"[::ffff:127.0.0.1]:9050",
		"[::1%lo0]:9050",
		" 127.0.0.1:9050",
		"127.0.0.1:9050 ",
		"127.0.0.1:9050\n",
	}
	for _, bad := range invalidAddrs {
		if err := s.SetTorMode(ctx, ModeOwn, bad, now+1); !errors.Is(err, ErrInvalidTorSOCKSAddr) {
			t.Fatalf("SetTorMode(own, %q) err = %v, want ErrInvalidTorSOCKSAddr", bad, err)
		}
	}

	// Stored value remains intact across reopen.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	st, err := s2.GetSettings(ctx)
	if err != nil || st.TorSOCKSAddr != "127.0.0.1:9050" {
		t.Fatalf("after reopen GetSettings = %+v, err=%v", st, err)
	}

	// Tampered DB value fails closed on read.
	if _, err := s2.db.ExecContext(ctx, `UPDATE settings SET tor_socks_addr = 'localhost:9050' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.GetSettings(ctx); !errors.Is(err, ErrInvalidTorSOCKSAddr) {
		t.Fatalf("tampered GetSettings err = %v, want ErrInvalidTorSOCKSAddr", err)
	}
}

// The pairing key of the user's own detector is a Keychain item that the
// store references, so orphan pruning at start and at Retry Keychain Unlock
// keeps it.
func TestReferencedSecretRefsKeepsTheDetectorPairing(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	const ref = "0000000000000000000000000000000c"
	if err := s.SetDetectorConfig(ctx, DetectorConfig{Mode: ModeOwn, Port: 42873, SecretRef: ref}); err != nil {
		t.Fatal(err)
	}
	refs, err := s.ReferencedSecretRefs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := refs[ref]; !ok {
		t.Fatalf("ReferencedSecretRefs = %v, want it to hold the detector pairing %s", refs, ref)
	}
	if err := s.SetDetectorConfig(ctx, DetectorConfig{Mode: ModeOwn, Port: 42873}); err != nil {
		t.Fatal(err)
	}
	if refs, err = s.ReferencedSecretRefs(ctx); err != nil || len(refs) != 0 {
		t.Fatalf("with no pairing: ReferencedSecretRefs = %v (%v), want none", refs, err)
	}
}
