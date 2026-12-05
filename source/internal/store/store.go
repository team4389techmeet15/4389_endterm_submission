package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"accesslayer/internal/core"
	"modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

const dbFileName = "state.db"

var (
	ipv4Loopback = netip.MustParseAddr("127.0.0.1")
	ipv6Loopback = netip.MustParseAddr("::1")
)

type migration struct {
	version int
	file    string
}

var schemaMigrations = []migration{
	{version: 1, file: "migrations/0001_init.sql"},
	{version: 2, file: "migrations/0002_layer1_egress_tor.sql"},
	{version: 3, file: "migrations/0003_layer2_privacy_vault.sql"},
	{version: 4, file: "migrations/0004_turns.sql"},
	{version: 5, file: "migrations/0005_intent_requests.sql"},
	{version: 6, file: "migrations/0006_execution.sql"},
	{version: 7, file: "migrations/0007_aliases_contacts.sql"},
	{version: 8, file: "migrations/0008_contact_source.sql"},
	{version: 9, file: "migrations/0009_label_alias_kinds.sql"},
	{version: 10, file: "migrations/0010_configuration.sql"},
	// Versions 11, 12 and 13 come from three branches, so a database can hold any of them
	// without the others. The runner applies each missing version on its own, in this order.
	{version: 11, file: "migrations/0011_disclosure.sql"},
	{version: 12, file: "migrations/0012_privacy_display.sql"},
	{version: 13, file: "migrations/0013_chain.sql"},
	// Versions 14 to 17 come from desktop-ens-x402-railgun. A database that branch wrote
	// before the merge numbers them 15 to 18; repairRailgunBranchMigrations moves them.
	{version: 14, file: "migrations/0014_x402_payments.sql"},
	{version: 15, file: "migrations/0015_railgun.sql"},
	{version: 16, file: "migrations/0016_railgun_engine.sql"},
	{version: 17, file: "migrations/0017_railgun_enabled.sql"},
	{version: 18, file: "migrations/0018_ens_lookups.sql"},
	{version: 19, file: "migrations/0019_global_vault.sql"},
	{version: 20, file: "migrations/0020_turn_step_calls.sql"},
	{version: 21, file: "migrations/0021_model_json_fallback.sql"},
	{version: 22, file: "migrations/0022_turn_environment.sql"},
	{version: 23, file: "migrations/0023_probe_budget.sql"},
	{version: 24, file: "migrations/0024_drafts.sql"},
	{version: 25, file: "migrations/0025_explain_only.sql"},
	{version: 26, file: "migrations/0026_observability.sql"},
	{version: 27, file: "migrations/0027_questions_and_events.sql"},
	{version: 28, file: "migrations/0028_snapshot_specs.sql"},
	{version: 29, file: "migrations/0029_wallet_rpc.sql"},
	{version: 30, file: "migrations/0030_railgun_operations.sql"},
	{version: 31, file: "migrations/0031_wallet_browser_tor.sql"},
	// Versions 32 to 45 are the DeFi domains of PR #22. An earlier build of that branch numbered
	// them from 29; refuseEarlierDefiBuild refuses such a database.
	{version: 32, file: "migrations/0032_trading.sql"},
	{version: 33, file: "migrations/0033_lending.sql"},
	{version: 34, file: "migrations/0034_staking.sql"},
	{version: 35, file: "migrations/0035_flash.sql"},
	{version: 36, file: "migrations/0036_bridge.sql"},
	{version: 37, file: "migrations/0037_destination_profiles.sql"},
	{version: 38, file: "migrations/0038_arbitrum_bridge.sql"},
	{version: 39, file: "migrations/0039_gmx.sql"},
	{version: 40, file: "migrations/0040_gmx_error.sql"},
	{version: 41, file: "migrations/0041_gmx_keeper_cursor.sql"},
	{version: 42, file: "migrations/0042_uniswap_liquidity.sql"},
	{version: 43, file: "migrations/0043_cards.sql"},
	{version: 44, file: "migrations/0044_flash_chain.sql"},
	{version: 45, file: "migrations/0045_bridge_dest_hash.sql"},
	// Versions 46 to 50 are the watchers, Morpho and trade slippage of PR #22.
	{version: 46, file: "migrations/0046_contract_watcher.sql"},
	{version: 47, file: "migrations/0047_morpho.sql"},
	{version: 48, file: "migrations/0048_watch_activity.sql"},
	{version: 49, file: "migrations/0049_trade_slippage.sql"},
	{version: 50, file: "migrations/0050_watch_expectations.sql"},
	{version: 51, file: "migrations/0051_triggers_refs_events.sql"},
	{version: 52, file: "migrations/0052_chain_profiles.sql"},
	// Versions 53 to 60 are web pages, memory, model context windows, turn compaction,
	// x402 consent/facilitator/L2 grants, and conversation-level sticky policy flags.
	{version: 53, file: "migrations/0053_web_pages.sql"},
	{version: 54, file: "migrations/0054_memory_preferences.sql"},
	{version: 55, file: "migrations/0055_model_context_windows.sql"},
	{version: 56, file: "migrations/0056_turn_compaction.sql"},
	{version: 57, file: "migrations/0057_x402_consent.sql"},
	{version: 58, file: "migrations/0058_x402_facilitator_set.sql"},
	{version: 59, file: "migrations/0059_x402_l2_grants.sql"},
	{version: 60, file: "migrations/0060_conversation_taint.sql"},
	{version: 61, file: "migrations/0061_conversation_context.sql"},
	{version: 62, file: "migrations/0062_memory_notes.sql"},
	{version: 63, file: "migrations/0063_x402_fetch_path_consent.sql"},
	{version: 64, file: "migrations/0064_probe_tests.sql"},
	{version: 65, file: "migrations/0065_helios_custom_consensus.sql"},
	{version: 66, file: "migrations/0066_memory_address_assets.sql"},
	{version: 67, file: "migrations/0067_ui_preferences.sql"},
	{version: 68, file: "migrations/0068_contact_details.sql"},
	{version: 69, file: "migrations/0069_documents.sql"},
	{version: 70, file: "migrations/0070_conversation_hosts.sql"},
	{version: 71, file: "migrations/0071_payment_offers.sql"},
	{version: 72, file: "migrations/0072_watch_activity_fee.sql"},
	{version: 73, file: "migrations/0073_railgun_chat_events.sql"},
	{version: 74, file: "migrations/0074_owner_approvals.sql"},
	{version: 75, file: "migrations/0075_owner_nonce_walks.sql"},
}

// Store owns the local SQLite database and exclusive flock for a data directory.
type Store struct {
	db              *sql.DB
	locker          *FileLocker
	dbPath          string
	receiptLookupMu sync.RWMutex
	receiptLookup   ReceiptTxLookup
}

// Open validates permissions/symlinks, opens the SQLite database under flock,
// checks settings_version fail-closed before mutating state, applies migrations,
// and transitions stale streaming messages and running turns to interrupted.
func Open(ctx context.Context, dataDir string) (*Store, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	locker, err := NewFileLocker(dataDir)
	if err != nil {
		return nil, err
	}

	canonicalDir := locker.CanonicalDir()
	dbPath := filepath.Join(canonicalDir, dbFileName)
	walPath := dbPath + "-wal"
	shmPath := dbPath + "-shm"

	var s *Store
	err = locker.WithLock(ctx, func() error {
		if err := checkRegularOrAbsent(dbPath); err != nil {
			return err
		}
		if err := checkRegularOrAbsent(walPath); err != nil {
			return err
		}
		if err := checkRegularOrAbsent(shmPath); err != nil {
			return err
		}

		// If an existing non-empty database is present, inspect settings_version in strict
		// read-only mode BEFORE opening read-write or switching journal_mode=WAL so an
		// unknown newer settings_version leaves every byte on disk untouched (DA-07).
		if fi, statErr := os.Lstat(dbPath); statErr == nil && fi.Size() > 0 {
			roDB, roErr := sql.Open("sqlite", buildSQLiteReadOnlyDSN(dbPath))
			if roErr != nil {
				return fmt.Errorf("store: open sqlite read-only: %w", roErr)
			}
			roDB.SetMaxOpenConns(1)
			verErr := checkSettingsVersionReadOnly(ctx, roDB)
			_ = roDB.Close()
			if verErr != nil {
				return verErr
			}
		}

		if err := ensureRegularFile0600(dbPath); err != nil {
			return err
		}

		dsn := buildSQLiteDSN(dbPath)
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			return fmt.Errorf("store: open sqlite: %w", err)
		}
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)

		closeDB := func() { _ = db.Close() }

		if err := verifyPragmas(ctx, db); err != nil {
			closeDB()
			return err
		}

		if err := runMigrations(ctx, db); err != nil {
			closeDB()
			return err
		}

		// Re-check settings_version after migrations.
		if err := checkSettingsVersionReadOnly(ctx, db); err != nil {
			closeDB()
			return err
		}

		if err := recoverInterrupted(ctx, db, time.Now().UnixMilli()); err != nil {
			closeDB()
			return err
		}

		for _, sidecar := range []string{dbPath, walPath, shmPath} {
			if err := tightenFileModeIfPresent(sidecar); err != nil {
				closeDB()
				return err
			}
		}

		s = &Store{
			db:     db,
			locker: locker,
			dbPath: dbPath,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// recoverInterrupted marks what a previous process left mid-flight as interrupted:
// streaming messages and running turns, and skips its pending or running follow-ups. A turn
// awaiting the user stays as it is. Running turns are not resumed: their model calls and
// reads are not idempotent.
func recoverInterrupted(ctx context.Context, db *sql.DB, nowMs int64) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin startup recovery: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`UPDATE messages SET status = 'interrupted', updated_at_ms = ? WHERE status = 'streaming'`,
		nowMs,
	); err != nil {
		return fmt.Errorf("store: recover streaming messages: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE turns SET state = 'interrupted', updated_at_ms = ? WHERE state = 'running'`,
		nowMs,
	); err != nil {
		return fmt.Errorf("store: recover running turns: %w", err)
	}
	// A follow-up turn never runs for an event of a previous process (spec 11.5).
	if _, err := tx.ExecContext(ctx,
		`UPDATE conversation_events SET follow_up_state = 'skipped' WHERE follow_up_state IN ('pending', 'running')`,
	); err != nil {
		return fmt.Errorf("store: recover follow-ups: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit startup recovery: %w", err)
	}
	return nil
}

func buildSQLiteDSN(dbPath string) string {
	u := url.URL{Scheme: "file", Path: dbPath}
	// Preserve pragma order explicitly: busy_timeout first, then WAL, FULL sync, FK, secure_delete.
	u.RawQuery = "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=foreign_keys(1)&_pragma=secure_delete(1)&_txlock=immediate"
	return u.String()
}

func buildSQLiteReadOnlyDSN(dbPath string) string {
	u := url.URL{Scheme: "file", Path: dbPath}
	u.RawQuery = "mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)"
	return u.String()
}

func verifyPragmas(ctx context.Context, db *sql.DB) error {
	var journalMode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		return fmt.Errorf("store: check journal_mode: %w", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		return fmt.Errorf("store: expected WAL journal mode, got %q", journalMode)
	}

	var syncMode int
	if err := db.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&syncMode); err != nil {
		return fmt.Errorf("store: check synchronous: %w", err)
	}
	if syncMode != 2 {
		return fmt.Errorf("store: expected synchronous=FULL(2), got %d", syncMode)
	}

	var fk int
	if err := db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
		return fmt.Errorf("store: check foreign_keys: %w", err)
	}
	if fk != 1 {
		return fmt.Errorf("store: expected foreign_keys=1, got %d", fk)
	}

	var secureDelete int
	if err := db.QueryRowContext(ctx, `PRAGMA secure_delete`).Scan(&secureDelete); err != nil {
		return fmt.Errorf("store: check secure_delete: %w", err)
	}
	if secureDelete != 1 {
		return fmt.Errorf("store: expected secure_delete=1, got %d", secureDelete)
	}
	return nil
}

func checkSettingsVersionReadOnly(ctx context.Context, db *sql.DB) error {
	var tableName string
	err := db.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'settings'`,
	).Scan(&tableName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: inspect settings table: %w", err)
	}

	var version int
	err = db.QueryRowContext(ctx, `SELECT settings_version FROM settings WHERE id = 1`).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: read settings_version: %w", err)
	}
	if version > CurrentSettingsVersion {
		return fmt.Errorf("%w: found %d, max supported %d", ErrUnsupportedSettingsVersion, version, CurrentSettingsVersion)
	}
	return nil
}

func runMigrations(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin schema_migrations tx: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at_ms INTEGER NOT NULL
		)
	`); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("store: create schema_migrations: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit schema_migrations: %w", err)
	}
	if err := renumberSwapBranchMigrations(ctx, db); err != nil {
		return err
	}
	if err := repairRailgunBranchMigrations(ctx, db); err != nil {
		return err
	}
	if err := refuseEarlierDefiBuild(ctx, db); err != nil {
		return err
	}
	if err := refuseEarlierWebBuild(ctx, db); err != nil {
		return err
	}
	if err := refuseEarlierContextBuild(ctx, db); err != nil {
		return err
	}
	if err := refuseEarlierNotesBuild(ctx, db); err != nil {
		return err
	}
	if err := renumberUIBranchMigration(ctx, db); err != nil {
		return err
	}

	for _, m := range schemaMigrations {
		var exists int
		err := db.QueryRowContext(ctx,
			`SELECT 1 FROM schema_migrations WHERE version = ?`,
			m.version,
		).Scan(&exists)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: check migration %d: %w", m.version, err)
		}

		sqlBytes, err := migrationsFS.ReadFile(m.file)
		if err != nil {
			return fmt.Errorf("store: read migration %s: %w", m.file, err)
		}

		mtx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("store: begin migration %d: %w", m.version, err)
		}
		if _, err := mtx.ExecContext(ctx, string(sqlBytes)); err != nil {
			_ = mtx.Rollback()
			return fmt.Errorf("store: apply migration %d: %w", m.version, err)
		}
		if _, err := mtx.ExecContext(ctx,
			`INSERT INTO schema_migrations (version, applied_at_ms) VALUES (?, ?)`,
			m.version, time.Now().UnixMilli(),
		); err != nil {
			_ = mtx.Rollback()
			return fmt.Errorf("store: record migration %d: %w", m.version, err)
		}
		if err := mtx.Commit(); err != nil {
			return fmt.Errorf("store: commit migration %d: %w", m.version, err)
		}
	}
	return carryRailgunBranchSettings(ctx, db)
}

// renumberSwapBranchMigrations repairs a database written by a desktop-swap-v2
// build from before that branch merged desktop (merge 29b445d). That branch
// recorded fynd_url, swap_route, helpers and simulator_default_on as versions
// 7 to 10. The merge kept their SQL but numbered them 10 to 13 and gave 7 to
// 9 to the aliases and contacts migrations. Without this repair, Open skips
// the contacts migrations and replays swap_route against a table that no
// longer has fynd_url, and the database does not open.
//
// Such a database is the only one with version 7 recorded and no contacts
// table: migration 7 creates contacts in every other build, and no migration
// drops it. The repair moves its versions 7 to 10 up by three, to the numbering of
// desktop-ens-x402-railgun, and repairRailgunBranchMigrations then takes the database on.
func renumberSwapBranchMigrations(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin migration renumbering: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var has7, contacts, above10 int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE version = 7`).Scan(&has7); err != nil {
		return fmt.Errorf("store: check migration numbering: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'contacts'`).Scan(&contacts); err != nil {
		return fmt.Errorf("store: check migration numbering: %w", err)
	}
	if has7 == 0 || contacts > 0 {
		return nil
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE version > 10`).Scan(&above10); err != nil {
		return fmt.Errorf("store: check migration numbering: %w", err)
	}
	if above10 > 0 {
		// The swap branch never had versions above 10: this layout is unknown.
		return fmt.Errorf("store: unknown migration numbering (version 7 without contacts, versions above 10)")
	}
	// Negate first so no step collides with an existing primary key.
	if _, err := tx.ExecContext(ctx, `UPDATE schema_migrations SET version = -version WHERE version BETWEEN 7 AND 10`); err != nil {
		return fmt.Errorf("store: renumber migrations: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE schema_migrations SET version = 3 - version WHERE version < 0`); err != nil {
		return fmt.Errorf("store: renumber migrations: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit migration renumbering: %w", err)
	}
	return nil
}

// railgunBranchVersions are the versions a desktop-ens-x402-railgun build from before its
// merge with feat/chain recorded, and the version each holds after the merge. That branch
// ran fynd_url, swap_route, helpers and simulator_default_on as 10 to 13, ens_resolutions
// as 14, x402_payments as 15 and the three Railgun migrations as 16 to 18. The merge gave 10
// to 13 to configuration, disclosure, privacy_display and chain, dropped the branch's 10 to
// 14 (feat/chain replaced the helper settings and the ENS lookups), and numbered x402 and
// Railgun 14 to 17. Zero marks a version the merge dropped.
var railgunBranchVersions = map[int]int{10: 0, 11: 0, 12: 0, 13: 0, 14: 0, 15: 14, 16: 15, 17: 16, 18: 17}

// legacyBundledAnvilURL is the simulator URL that the branch's migration 13 wrote for its
// bundled Anvil. Migration 10 would read it as the user's own Anvil.
const legacyBundledAnvilURL = "http://127.0.0.1:18545"

// legacyBundledTorAddr is the SOCKS address of the branch's bundled Tor, which the branch
// saved as the Tor address while its bundled Tor was on.
const legacyBundledTorAddr = "127.0.0.1:19050"

// repairRailgunBranchMigrations repairs a database written by a desktop-ens-x402-railgun
// build from before the merge (see railgunBranchVersions). Without it, Open skips
// migrations 10 to 13 and replays the Railgun migrations, and the database does not open.
//
// Such a database is the only one with version 10 recorded and no execution_config.sim_mode
// column: migration 10 adds that column in every other build. The repair:
//   - clears the bundled Anvil URL and the bundled Tor address, so migration 10 reads
//     neither as a service the user runs;
//   - drops the ens_resolutions table of the dropped ENS migration;
//   - when the branch ran its Railgun migration, rebuilds vault_entries with both the
//     amount kind of migration 12 and the zk_address kind of migration 15, adds the
//     alias_bindings column of migration 12, and records 12 and 15, because migration 12
//     alone would refuse the zk_address rows;
//   - records the other branch versions under their merged numbers.
//
// The loop in runMigrations then applies whichever of 10 to 17 the database never ran, and
// carryRailgunBranchSettings moves the branch's helper settings into the new modes.
func repairRailgunBranchMigrations(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin railgun branch repair: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var has10 int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE version = 10`).Scan(&has10); err != nil {
		return fmt.Errorf("store: check railgun branch numbering: %w", err)
	}
	if has10 == 0 {
		return nil
	}
	if ok, err := hasColumn(ctx, tx, "execution_config", "sim_mode"); err != nil || ok {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT version FROM schema_migrations WHERE version >= 10`)
	if err != nil {
		return fmt.Errorf("store: read railgun branch versions: %w", err)
	}
	var recorded []int
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return fmt.Errorf("store: read railgun branch versions: %w", err)
		}
		recorded = append(recorded, v)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("store: read railgun branch versions: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: read railgun branch versions: %w", err)
	}
	ranRailgun := false
	for _, v := range recorded {
		if _, ok := railgunBranchVersions[v]; !ok {
			return fmt.Errorf("store: unknown migration numbering (version 10 without sim_mode, version %d)", v)
		}
		ranRailgun = ranRailgun || v == 16
	}

	if ok, err := hasColumn(ctx, tx, "execution_config", "anvil_bundled"); err != nil {
		return err
	} else if ok {
		if _, err := tx.ExecContext(ctx, `UPDATE execution_config SET sim_anvil_url = '' WHERE anvil_bundled = 1 AND sim_anvil_url = ?`, legacyBundledAnvilURL); err != nil {
			return fmt.Errorf("store: repair railgun branch simulator: %w", err)
		}
	}
	if ok, err := hasColumn(ctx, tx, "execution_config", "tor_bundled"); err != nil {
		return err
	} else if ok {
		// The branch saved its bundled Tor's address as the Tor address. Migration 10 would
		// read it as the user's own Tor, which nothing serves after the merge.
		if _, err := tx.ExecContext(ctx, `UPDATE settings SET tor_socks_addr = ''
			WHERE tor_socks_addr = ? AND EXISTS (SELECT 1 FROM execution_config WHERE id = 1 AND tor_bundled = 1)`, legacyBundledTorAddr); err != nil {
			return fmt.Errorf("store: repair railgun branch Tor: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS ens_resolutions`); err != nil {
		return fmt.Errorf("store: drop branch ens_resolutions: %w", err)
	}
	now := time.Now().UnixMilli()
	merged := make([]int, 0, len(recorded)+1)
	if ranRailgun {
		railgunSQL, err := migrationsFS.ReadFile("migrations/0015_railgun.sql")
		if err != nil {
			return fmt.Errorf("store: read railgun migration: %w", err)
		}
		if _, err := tx.ExecContext(ctx, string(railgunSQL)); err != nil {
			return fmt.Errorf("store: rebuild branch vault_entries: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `ALTER TABLE turns ADD COLUMN alias_bindings TEXT NOT NULL DEFAULT '[]'`); err != nil {
			return fmt.Errorf("store: add branch alias_bindings: %w", err)
		}
		merged = append(merged, 12)
	}
	for _, v := range recorded {
		if to := railgunBranchVersions[v]; to != 0 {
			merged = append(merged, to)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version >= 10`); err != nil {
		return fmt.Errorf("store: renumber railgun branch migrations: %w", err)
	}
	for _, v := range merged {
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at_ms) VALUES (?, ?)`, v, now); err != nil {
			return fmt.Errorf("store: renumber railgun branch migrations: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit railgun branch repair: %w", err)
	}
	return nil
}

// ErrEarlierDefiBuild means that an earlier build of the DeFi branch (PR #22) wrote the
// database. Those builds numbered the DeFi migrations otherwise and created tables that the
// final list drops, so the runner cannot take such a database on.
var ErrEarlierDefiBuild = errors.New("store: an earlier build of the DeFi branch wrote this database; quit the app, move state.db aside, and open the app again")

// refuseEarlierDefiBuild finds a database of an earlier DeFi build before any migration runs:
// one that holds the Uniswap V4 order table or the GMX chat status table, one that holds the
// trading tables without desktop's wallet RPC table, or one that recorded version 28 for the
// trading tables instead of the snapshot specs.
func refuseEarlierDefiBuild(ctx context.Context, db *sql.DB) error {
	var dropped int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name IN ('v4_orders', 'gmx_chat_status')`).Scan(&dropped); err != nil {
		return fmt.Errorf("store: check earlier defi build: %w", err)
	}
	if dropped != 0 {
		return ErrEarlierDefiBuild
	}
	// Every earlier DeFi build recorded the trading tables at version 29, where desktop now
	// ships the wallet RPC token; no such build has the wallet_rpc table.
	var trading, walletRPC int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE name = 'trade_orders'), count(*) FILTER (WHERE name = 'wallet_rpc') FROM sqlite_master WHERE type = 'table'`).Scan(&trading, &walletRPC); err != nil {
		return fmt.Errorf("store: check earlier defi build: %w", err)
	}
	if trading != 0 && walletRPC == 0 {
		return ErrEarlierDefiBuild
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: check earlier defi build: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var has28 int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE version = 28`).Scan(&has28); err != nil {
		return fmt.Errorf("store: check earlier defi build: %w", err)
	}
	if has28 == 0 {
		return nil
	}
	specs, err := hasColumn(ctx, tx, "config_snapshots", "specs_json")
	if err != nil || specs {
		return err
	}
	return ErrEarlierDefiBuild
}

// ErrEarlierWebBuild means that a build of the web pages and memory branch from before its
// rebase on the DeFi domains wrote the database. Those builds recorded web_pages, memory,
// model context windows and turn compaction at versions 29 to 35, which now hold the wallet
// RPC token and the DeFi tables, so the runner would skip those migrations.
var ErrEarlierWebBuild = errors.New("store: an earlier build of the web pages and memory branch wrote this database; quit the app, move state.db aside, and open the app again")

// refuseEarlierWebBuild finds a database of such a build before any migration runs: one that
// holds the web_pages table with no record of version 53, where the final list creates it.
func refuseEarlierWebBuild(ctx context.Context, db *sql.DB) error {
	var pages, recorded int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'web_pages'`).Scan(&pages); err != nil {
		return fmt.Errorf("store: check earlier web build: %w", err)
	}
	if pages == 0 {
		return nil
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE version = 53`).Scan(&recorded); err != nil {
		return fmt.Errorf("store: check earlier web build: %w", err)
	}
	if recorded == 0 {
		return ErrEarlierWebBuild
	}
	return nil
}

// ErrEarlierContextBuild means that a build of the conversation context branch from before
// its rebase on the x402 migrations wrote the database. Those builds recorded the
// conversation_context table at version 57, which now holds the x402 consent table, so the
// runner would skip that migration and fail on version 61.
var ErrEarlierContextBuild = errors.New("store: an earlier build of the conversation context branch wrote this database; quit the app, move state.db aside, and open the app again")

// refuseEarlierContextBuild finds a database of such a build before any migration runs: one
// that holds the conversation_context table with no record of version 61, where the final
// list creates it.
func refuseEarlierContextBuild(ctx context.Context, db *sql.DB) error {
	var tables, recorded int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'conversation_context'`).Scan(&tables); err != nil {
		return fmt.Errorf("store: check earlier context build: %w", err)
	}
	if tables == 0 {
		return nil
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE version = 61`).Scan(&recorded); err != nil {
		return fmt.Errorf("store: check earlier context build: %w", err)
	}
	if recorded == 0 {
		return ErrEarlierContextBuild
	}
	return nil
}

// ErrEarlierNotesBuild means that a build of the memory notes branch from before its
// rebase (PR #55) wrote the database. Those builds recorded the memory_notes table at
// version 60 or 61, which now hold the conversation flags and the conversation context, so
// the runner would skip those migrations.
var ErrEarlierNotesBuild = errors.New("store: an earlier build of the memory notes branch wrote this database; quit the app, move state.db aside, and open the app again")

// refuseEarlierNotesBuild finds a database of such a build before any migration runs: one
// that holds the memory_notes table with no record of version 62, where the final list
// creates it.
func refuseEarlierNotesBuild(ctx context.Context, db *sql.DB) error {
	var tables, recorded int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'memory_notes'`).Scan(&tables); err != nil {
		return fmt.Errorf("store: check earlier notes build: %w", err)
	}
	if tables == 0 {
		return nil
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE version = 62`).Scan(&recorded); err != nil {
		return fmt.Errorf("store: check earlier notes build: %w", err)
	}
	if recorded == 0 {
		return ErrEarlierNotesBuild
	}
	return nil
}

// legacyHelperColumns are the execution_config columns of the branch's migrations 10 to 12
// (see railgunBranchVersions). Migration 12 had already dropped fynd_url and swap_route,
// unless the branch build stopped before it.
var legacyHelperColumns = []string{"fynd_url", "swap_route", "tor_bundled", "anvil_bundled", "helios_enabled", "helios_consensus_url"}

// carryRailgunBranchSettings runs after the migrations on a database that
// repairRailgunBranchMigrations repaired. Bundled Tor and Helios that the branch's helper
// settings turned on become the included modes of migration 10, and the old columns go.
// The branch's beacon API URL is dropped: migration 10 names a consensus server by its ID
// from the app's list, so Helios starts from the list's default.
func carryRailgunBranchSettings(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin railgun branch settings: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var present []string
	for _, col := range legacyHelperColumns {
		ok, err := hasColumn(ctx, tx, "execution_config", col)
		if err != nil {
			return err
		}
		if ok {
			present = append(present, col)
		}
	}
	if len(present) == 0 {
		return nil
	}
	if slices.Contains(present, "tor_bundled") {
		if _, err := tx.ExecContext(ctx, `UPDATE settings SET tor_mode = 'included'
			WHERE tor_mode = 'off' AND EXISTS (SELECT 1 FROM execution_config WHERE id = 1 AND tor_bundled = 1)`); err != nil {
			return fmt.Errorf("store: carry branch Tor setting: %w", err)
		}
	}
	if slices.Contains(present, "helios_enabled") {
		if _, err := tx.ExecContext(ctx, `UPDATE execution_config SET helios_mode = 'included' WHERE helios_enabled = 1 AND helios_mode = 'off'`); err != nil {
			return fmt.Errorf("store: carry branch Helios setting: %w", err)
		}
	}
	for _, col := range present {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE execution_config DROP COLUMN `+col); err != nil {
			return fmt.Errorf("store: drop branch column %s: %w", col, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit railgun branch settings: %w", err)
	}
	return nil
}

// hasColumn reports whether table has the named column.
func hasColumn(ctx context.Context, tx *sql.Tx, table, column string) (bool, error) {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n); err != nil {
		return false, fmt.Errorf("store: check column %s.%s: %w", table, column, err)
	}
	return n > 0, nil
}

// Close closes the underlying SQLite connection cleanly.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Locker returns the exclusive FileLocker guarding this store's data directory.
func (s *Store) Locker() *FileLocker {
	if s == nil {
		return nil
	}
	return s.locker
}

// DBPath returns the canonical path to state.db.
func (s *Store) DBPath() string {
	if s == nil {
		return ""
	}
	return s.dbPath
}

// ExecutionDB gives the execution SQLite adapter access to the existing
// database handle. The adapter owns the execution tables and transaction scope.
func ExecutionDB(s *Store) *sql.DB {
	return s.db
}

// --- Egress Attempts Journal ---

// RecordEgressStart inserts a new started egress attempt row (fail-closed pre-transport).
func (s *Store) RecordEgressStart(ctx context.Context, attempt EgressAttempt) error {
	if attempt.AttemptID == "" {
		return errors.New("store: missing attempt_id")
	}
	if !attempt.Purpose.Valid() {
		return fmt.Errorf("%w: %q", ErrInvalidEgressPurpose, attempt.Purpose)
	}
	if err := attempt.CorrelationID.Validate(); err != nil {
		return fmt.Errorf("store: invalid correlation_id: %w", err)
	}
	if attempt.DestinationLabel == "" {
		return errors.New("store: missing destination_label")
	}
	startedAt := attempt.StartedAtMs
	if startedAt == 0 {
		startedAt = time.Now().UnixMilli()
	}
	scope, party, requestBytes, summary, err := egressDisclosureColumns(attempt)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO egress_attempts (attempt_id, purpose, destination_label, correlation_id, started_at_ms, completed_at_ms, outcome,
			scope, party, request_bytes, summary)
		VALUES (?, ?, ?, ?, ?, NULL, 'started', ?, ?, ?, ?)
	`, attempt.AttemptID, string(attempt.Purpose), attempt.DestinationLabel, string(attempt.CorrelationID), startedAt,
		scope, party, requestBytes, summary)
	if err != nil {
		return fmt.Errorf("store: insert egress attempt: %w", err)
	}
	return nil
}

// FinishEgressAttempt updates an existing egress attempt row with its terminal outcome.
func (s *Store) FinishEgressAttempt(ctx context.Context, attemptID string, outcome EgressOutcome, completedAtMs int64) error {
	switch outcome {
	case EgressOutcomeOK, EgressOutcomeFailed, EgressOutcomeCanceled, EgressOutcomeTimeout:
	default:
		return fmt.Errorf("store: invalid terminal egress outcome %q", outcome)
	}
	if completedAtMs == 0 {
		completedAtMs = time.Now().UnixMilli()
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE egress_attempts
		SET outcome = ?, completed_at_ms = ?
		WHERE attempt_id = ?
	`, string(outcome), completedAtMs, attemptID)
	if err != nil {
		return fmt.Errorf("store: update egress attempt: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListEgressAttempts returns up to limit recent egress attempts ordered newest first.
func (s *Store) ListEgressAttempts(ctx context.Context, limit int) ([]EgressAttempt, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT attempt_id, purpose, destination_label, correlation_id, started_at_ms, completed_at_ms, outcome
		FROM egress_attempts
		ORDER BY started_at_ms DESC, rowid DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list egress attempts: %w", err)
	}
	defer rows.Close()

	var out []EgressAttempt
	for rows.Next() {
		var a EgressAttempt
		var purpose, corr, outcome string
		var completed sql.NullInt64
		if err := rows.Scan(&a.AttemptID, &purpose, &a.DestinationLabel, &corr, &a.StartedAtMs, &completed, &outcome); err != nil {
			return nil, err
		}
		a.Purpose = EgressPurpose(purpose)
		a.CorrelationID = core.CorrelationID(corr)
		a.Outcome = EgressOutcome(outcome)
		if completed.Valid {
			v := completed.Int64
			a.CompletedAtMs = &v
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// --- Settings ---

// ValidateTorSOCKSAddr checks that addr is either empty (Tor disabled) or a canonical
// literal loopback host:port (127.0.0.1:<port> or [::1]:<port>) with port 1..65535.
func ValidateTorSOCKSAddr(addr string) error {
	if addr == "" {
		return nil
	}
	if len(addr) > 64 {
		return ErrInvalidTorSOCKSAddr
	}
	for i := 0; i < len(addr); i++ {
		if addr[i] <= 0x20 || addr[i] == 0x7f {
			return ErrInvalidTorSOCKSAddr
		}
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil || portStr == "" || portStr[0] == '0' {
		return ErrInvalidTorSOCKSAddr
	}
	for i := 0; i < len(portStr); i++ {
		if portStr[i] < '0' || portStr[i] > '9' {
			return ErrInvalidTorSOCKSAddr
		}
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || port == 0 {
		return ErrInvalidTorSOCKSAddr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.Zone() != "" || (ip != ipv4Loopback && ip != ipv6Loopback) {
		return ErrInvalidTorSOCKSAddr
	}
	if net.JoinHostPort(ip.String(), portStr) != addr {
		return ErrInvalidTorSOCKSAddr
	}
	return nil
}

// GetSettings reads the singleton settings row.
func (s *Store) GetSettings(ctx context.Context) (Settings, error) {
	var st Settings
	var defModel, activeRPC sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT settings_version, default_model_id, active_rpc_id, wallet_browser_bundle_id, tor_mode, tor_socks_addr,
			updated_at_ms
		FROM settings WHERE id = 1
	`).Scan(&st.SettingsVersion, &defModel, &activeRPC, &st.WalletBrowserBundleID, &st.TorMode, &st.TorSOCKSAddr,
		&st.UpdatedAtMs)
	if err != nil {
		return Settings{}, fmt.Errorf("store: get settings: %w", err)
	}
	if err := validateTorMode(st.TorMode, st.TorSOCKSAddr); err != nil {
		return Settings{}, err
	}
	st.DefaultModelID = defModel.String
	st.ActiveRPCID = activeRPC.String
	return st, nil
}

// SetDefaultModel updates settings.default_model_id (pass "" to clear).
func (s *Store) SetDefaultModel(ctx context.Context, modelID string, nowMs int64) error {
	var val any
	if modelID != "" {
		val = modelID
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE settings SET default_model_id = ?, updated_at_ms = ? WHERE id = 1`,
		val, nowMs,
	)
	return err
}

// SetActiveRPC updates settings.active_rpc_id (pass "" to clear). The active profile also
// becomes the selected profile of its chain in chain_profiles.
func (s *Store) SetActiveRPC(ctx context.Context, rpcID string, nowMs int64) error {
	var val any
	if rpcID != "" {
		val = rpcID
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`UPDATE settings SET active_rpc_id = ?, updated_at_ms = ? WHERE id = 1`,
		val, nowMs,
	); err != nil {
		return err
	}
	if rpcID != "" {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO chain_profiles (chain_id, profile_id, updated_at_ms)
			SELECT chain_id, id, ? FROM rpc_profiles WHERE id = ?
			ON CONFLICT(chain_id) DO UPDATE SET profile_id = excluded.profile_id, updated_at_ms = excluded.updated_at_ms
		`, nowMs, rpcID); err != nil {
			return fmt.Errorf("store: select chain profile: %w", err)
		}
	}
	return tx.Commit()
}

// ChainProfile returns the RPC profile the user selected for chainID, or ErrNotFound.
// Every request to a chain uses this profile; there is no public fallback (DA-13).
func (s *Store) ChainProfile(ctx context.Context, chainID core.ChainID) (RPCProfile, error) {
	var p RPCProfile
	var chain uint64
	err := s.db.QueryRowContext(ctx, `
		SELECT p.id, p.label, p.chain_id, p.safe_origin, p.secret_ref, p.created_at_ms, p.updated_at_ms
		FROM chain_profiles AS c JOIN rpc_profiles AS p ON p.id = c.profile_id AND p.chain_id = c.chain_id
		WHERE c.chain_id = ?
	`, uint64(chainID)).Scan(&p.ID, &p.Label, &chain, &p.SafeOrigin, &p.SecretRef, &p.CreatedAtMs, &p.UpdatedAtMs)
	if errors.Is(err, sql.ErrNoRows) {
		return RPCProfile{}, ErrNotFound
	}
	if err != nil {
		return RPCProfile{}, err
	}
	p.ChainID = core.ChainID(chain)
	return p, nil
}

// SetWalletBrowser updates settings.wallet_browser_bundle_id.
func (s *Store) SetWalletBrowser(ctx context.Context, bundleID string, nowMs int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE settings SET wallet_browser_bundle_id = ?, updated_at_ms = ? WHERE id = 1`,
		bundleID, nowMs,
	)
	return err
}

// validateTorMode checks that only mode own has a Tor address, and that the address is a
// literal loopback host:port. An empty address in mode own would send traffic direct.
func validateTorMode(mode ServiceMode, ownAddr string) error {
	if !mode.Valid() {
		return fmt.Errorf("%w: %q", ErrInvalidServiceMode, mode)
	}
	if err := ValidateTorSOCKSAddr(ownAddr); err != nil {
		return err
	}
	if (mode == ModeOwn) != (ownAddr != "") {
		return fmt.Errorf("%w: only Tor mode own has an address", ErrInvalidServiceMode)
	}
	return nil
}

// SetTorMode stores the Tor mode and, for mode own, the user's SOCKS5 address. Included
// and off take no address and clear the saved one.
func (s *Store) SetTorMode(ctx context.Context, mode ServiceMode, ownAddr string, nowMs int64) error {
	if err := validateTorMode(mode, ownAddr); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE settings SET tor_mode = ?, tor_socks_addr = ?, updated_at_ms = ? WHERE id = 1`,
		string(mode), ownAddr, nowMs,
	)
	return err
}

// --- Model Connections ---

// UpsertModelConnection inserts or updates a model connection and optionally sets it as default atomically.
// An update keeps the stored forwards_remote: the mark is fixed when the connection is added.
func (s *Store) UpsertModelConnection(ctx context.Context, mc ModelConnection, setDefault bool) error {
	if mc.ID == "" {
		return errors.New("store: missing model connection id")
	}
	var baseURL any
	if !mc.URLInKeychain && mc.BaseURL != "" {
		baseURL = mc.BaseURL
	}
	var secretRef any
	if mc.SecretRef != "" {
		secretRef = mc.SecretRef
	}
	urlInKC := 0
	if mc.URLInKeychain {
		urlInKC = 1
	}
	streamEnabled := 0
	if mc.StreamEnabled {
		streamEnabled = 1
	}
	forwardsRemote := 0
	if mc.ForwardsRemote {
		forwardsRemote = 1
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `
		INSERT INTO model_connections (
			id, label, adapter, preset, safe_origin, base_url, url_in_keychain,
			model_id, auth_kind, secret_ref, stream_enabled, forwards_remote, created_at_ms, updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			label = excluded.label,
			adapter = excluded.adapter,
			preset = excluded.preset,
			safe_origin = excluded.safe_origin,
			base_url = excluded.base_url,
			url_in_keychain = excluded.url_in_keychain,
			model_id = excluded.model_id,
			auth_kind = excluded.auth_kind,
			secret_ref = excluded.secret_ref,
			stream_enabled = excluded.stream_enabled,
			updated_at_ms = excluded.updated_at_ms
	`, mc.ID, mc.Label, mc.Adapter, mc.Preset, mc.SafeOrigin, baseURL, urlInKC,
		mc.ModelID, string(mc.AuthKind), secretRef, streamEnabled, forwardsRemote, mc.CreatedAtMs, mc.UpdatedAtMs)
	if err != nil {
		return fmt.Errorf("store: upsert model connection: %w", err)
	}

	if setDefault {
		if _, err := tx.ExecContext(ctx,
			`UPDATE settings SET default_model_id = ?, updated_at_ms = ? WHERE id = 1`,
			mc.ID, mc.UpdatedAtMs,
		); err != nil {
			return fmt.Errorf("store: set default model: %w", err)
		}
	}
	return tx.Commit()
}

// UpdateModelOptions updates only non-destination metadata (label and stream_enabled).
func (s *Store) UpdateModelOptions(ctx context.Context, id, label string, streamEnabled bool, nowMs int64) error {
	se := 0
	if streamEnabled {
		se = 1
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE model_connections SET label = ?, stream_enabled = ?, updated_at_ms = ? WHERE id = ?`,
		label, se, nowMs, id,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetModelConnection fetches a model connection by ID.
func (s *Store) GetModelConnection(ctx context.Context, id string) (ModelConnection, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, label, adapter, preset, safe_origin, base_url, url_in_keychain,
		       model_id, auth_kind, secret_ref, stream_enabled, forwards_remote, created_at_ms, updated_at_ms
		FROM model_connections WHERE id = ?
	`, id)
	return scanModelConnection(row)
}

// ListModelConnections returns all saved model connections ordered by creation time.
func (s *Store) ListModelConnections(ctx context.Context) ([]ModelConnection, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, label, adapter, preset, safe_origin, base_url, url_in_keychain,
		       model_id, auth_kind, secret_ref, stream_enabled, forwards_remote, created_at_ms, updated_at_ms
		FROM model_connections ORDER BY created_at_ms ASC, id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ModelConnection
	for rows.Next() {
		mc, err := scanModelConnection(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, mc)
	}
	return out, rows.Err()
}

// DeleteModelConnection removes a model connection (ON DELETE SET NULL preserves conversations and clears default).
func (s *Store) DeleteModelConnection(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM model_connections WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanModelConnection(sc rowScanner) (ModelConnection, error) {
	var mc ModelConnection
	var baseURL, secretRef sql.NullString
	var urlInKC, streamEnabled, forwardsRemote int
	var authKind string
	err := sc.Scan(
		&mc.ID, &mc.Label, &mc.Adapter, &mc.Preset, &mc.SafeOrigin, &baseURL, &urlInKC,
		&mc.ModelID, &authKind, &secretRef, &streamEnabled, &forwardsRemote, &mc.CreatedAtMs, &mc.UpdatedAtMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ModelConnection{}, ErrNotFound
	}
	if err != nil {
		return ModelConnection{}, err
	}
	mc.BaseURL = baseURL.String
	mc.SecretRef = secretRef.String
	mc.URLInKeychain = urlInKC == 1
	mc.StreamEnabled = streamEnabled == 1
	mc.ForwardsRemote = forwardsRemote == 1
	mc.AuthKind = AuthKind(authKind)
	return mc, nil
}

// --- RPC Profiles ---

// UpsertRPCProfile inserts or updates an RPC profile (enforcing core.ChainID allow-list)
// and optionally activates it atomically.
func (s *Store) UpsertRPCProfile(ctx context.Context, p RPCProfile, setActive bool) error {
	if p.ID == "" {
		return errors.New("store: missing rpc profile id")
	}
	if err := p.ChainID.Validate(); err != nil {
		return err
	}
	if p.SecretRef == "" {
		return errors.New("store: rpc profile requires secret_ref")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `
		INSERT INTO rpc_profiles (id, label, chain_id, safe_origin, secret_ref, created_at_ms, updated_at_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			label = excluded.label,
			chain_id = excluded.chain_id,
			safe_origin = excluded.safe_origin,
			secret_ref = excluded.secret_ref,
			updated_at_ms = excluded.updated_at_ms
	`, p.ID, p.Label, uint64(p.ChainID), p.SafeOrigin, p.SecretRef, p.CreatedAtMs, p.UpdatedAtMs)
	if err != nil {
		return fmt.Errorf("store: upsert rpc profile: %w", err)
	}
	// A profile serves only its own chain. The first profile saved for a chain becomes its
	// selected profile; activation, or an edit of the active profile, selects it.
	if _, err := tx.ExecContext(ctx, `DELETE FROM chain_profiles WHERE profile_id = ? AND chain_id <> ?`, p.ID, uint64(p.ChainID)); err != nil {
		return fmt.Errorf("store: clear chain profile: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO chain_profiles (chain_id, profile_id, updated_at_ms) VALUES (?, ?, ?)
		ON CONFLICT(chain_id) DO UPDATE SET profile_id = excluded.profile_id, updated_at_ms = excluded.updated_at_ms
		WHERE ? OR excluded.profile_id = (SELECT active_rpc_id FROM settings WHERE id = 1)
	`, uint64(p.ChainID), p.ID, p.UpdatedAtMs, setActive); err != nil {
		return fmt.Errorf("store: select chain profile: %w", err)
	}
	if setActive {
		if _, err := tx.ExecContext(ctx,
			`UPDATE settings SET active_rpc_id = ?, updated_at_ms = ? WHERE id = 1`,
			p.ID, p.UpdatedAtMs,
		); err != nil {
			return fmt.Errorf("store: set active rpc: %w", err)
		}
	}
	return tx.Commit()
}

// GetRPCProfile fetches an RPC profile by ID.
func (s *Store) GetRPCProfile(ctx context.Context, id string) (RPCProfile, error) {
	var p RPCProfile
	var chain uint64
	err := s.db.QueryRowContext(ctx, `
		SELECT id, label, chain_id, safe_origin, secret_ref, created_at_ms, updated_at_ms
		FROM rpc_profiles WHERE id = ?
	`, id).Scan(&p.ID, &p.Label, &chain, &p.SafeOrigin, &p.SecretRef, &p.CreatedAtMs, &p.UpdatedAtMs)
	if errors.Is(err, sql.ErrNoRows) {
		return RPCProfile{}, ErrNotFound
	}
	if err != nil {
		return RPCProfile{}, err
	}
	p.ChainID = core.ChainID(chain)
	return p, nil
}

// ListRPCProfiles returns all saved RPC profiles ordered by creation time.
func (s *Store) ListRPCProfiles(ctx context.Context) ([]RPCProfile, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, label, chain_id, safe_origin, secret_ref, created_at_ms, updated_at_ms
		FROM rpc_profiles ORDER BY created_at_ms ASC, id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RPCProfile
	for rows.Next() {
		var p RPCProfile
		var chain uint64
		if err := rows.Scan(&p.ID, &p.Label, &chain, &p.SafeOrigin, &p.SecretRef, &p.CreatedAtMs, &p.UpdatedAtMs); err != nil {
			return nil, err
		}
		p.ChainID = core.ChainID(chain)
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeleteRPCProfile removes an RPC profile (ON DELETE SET NULL clears active_rpc_id if referenced).
func (s *Store) DeleteRPCProfile(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM rpc_profiles WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Conversations & Messages ---

// CreateConversation creates a new conversation row.
func (s *Store) CreateConversation(ctx context.Context, c Conversation) error {
	var origConn any
	if c.OriginalConnectionID != "" {
		origConn = c.OriginalConnectionID
	}
	nextHandleSeq := c.NextHandleSeq
	if nextHandleSeq <= 0 {
		nextHandleSeq = 1
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO conversations (id, name, original_connection_id, destination_fingerprint, destination_label, next_handle_seq, explain_only, created_at_ms, updated_at_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, c.ID, c.Name, origConn, c.DestinationFingerprint, c.DestinationLabel, nextHandleSeq, c.ExplainOnly, c.CreatedAtMs, c.UpdatedAtMs)
	return err
}

// GetConversation returns a conversation by ID.
func (s *Store) GetConversation(ctx context.Context, id string) (Conversation, error) {
	var c Conversation
	var origConn sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT id, name, original_connection_id, destination_fingerprint, destination_label, next_handle_seq, explain_only, private_read, untrusted_ingested, created_at_ms, updated_at_ms
		FROM conversations WHERE id = ?
	`, id).Scan(&c.ID, &c.Name, &origConn, &c.DestinationFingerprint, &c.DestinationLabel, &c.NextHandleSeq, &c.ExplainOnly, &c.PrivateRead, &c.UntrustedIngested, &c.CreatedAtMs, &c.UpdatedAtMs)
	if errors.Is(err, sql.ErrNoRows) {
		return Conversation{}, ErrNotFound
	}
	if err != nil {
		return Conversation{}, err
	}
	c.OriginalConnectionID = origConn.String
	return c, nil
}

// ListConversations returns all conversations ordered most recently updated first.
func (s *Store) ListConversations(ctx context.Context) ([]Conversation, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, original_connection_id, destination_fingerprint, destination_label, next_handle_seq, explain_only, private_read, untrusted_ingested, created_at_ms, updated_at_ms
		FROM conversations ORDER BY updated_at_ms DESC, id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Conversation
	for rows.Next() {
		var c Conversation
		var origConn sql.NullString
		if err := rows.Scan(&c.ID, &c.Name, &origConn, &c.DestinationFingerprint, &c.DestinationLabel, &c.NextHandleSeq, &c.ExplainOnly, &c.PrivateRead, &c.UntrustedIngested, &c.CreatedAtMs, &c.UpdatedAtMs); err != nil {
			return nil, err
		}
		c.OriginalConnectionID = origConn.String
		out = append(out, c)
	}
	return out, rows.Err()
}

// RenameConversation updates a conversation's display name.
func (s *Store) RenameConversation(ctx context.Context, id, name string, nowMs int64) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE conversations SET name = ?, updated_at_ms = ? WHERE id = ?`,
		name, nowMs, id,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetConversationExplainOnly stores the user's Explain only switch of a conversation. It does
// not change updated_at_ms, so the conversation list keeps its order.
func (s *Store) SetConversationExplainOnly(ctx context.Context, id string, on bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE conversations SET explain_only = ? WHERE id = ?`, on, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkConversationFlags monotonically sets a conversation's sticky policy flags. Once set,
// a flag never clears, and updated_at_ms is unchanged.
func (s *Store) MarkConversationFlags(ctx context.Context, id string, privateRead, untrustedIngested bool) error {
	if !privateRead && !untrustedIngested {
		return nil
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE conversations
		SET private_read = CASE WHEN private_read = 1 OR ? THEN 1 ELSE 0 END,
			untrusted_ingested = CASE WHEN untrusted_ingested = 1 OR ? THEN 1 ELSE 0 END
		WHERE id = ?
	`, privateRead, untrustedIngested, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteConversation deletes a conversation and its cascaded messages, and each config
// snapshot that its turns named and no remaining turn names, so a deleted conversation leaves
// HasActiveExecution reports whether any draft in conversation id has an active payment
// dispatch or contract call action in flight (H-SURV-13).
func (s *Store) HasActiveExecution(ctx context.Context, id string) (bool, error) {
	return hasActiveExecutionTx(ctx, s.db, id)
}

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func hasActiveExecutionTx(ctx context.Context, q queryRower, id string) (bool, error) {
	var has int
	err := q.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM dispatches d
			JOIN drafts dr ON dr.id = d.review_id
			WHERE dr.conversation_id = ? AND d.active = 1
		) OR EXISTS(
			SELECT 1 FROM call_actions ca
			JOIN drafts dr ON dr.id = ca.id OR dr.id = ca.sequence_id
			WHERE dr.conversation_id = ? AND ca.active = 1
		)
	`, id, id).Scan(&has)
	if err != nil {
		return false, err
	}
	return has != 0, nil
}

// DeleteConversation deletes a conversation and any config snapshots left unreferenced, leaving
// no model ID behind. It refuses deletion while a payment dispatch or contract call from the
// conversation is still active (H-SURV-13).
func (s *Store) DeleteConversation(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	active, err := hasActiveExecutionTx(ctx, tx, id)
	if err != nil {
		return err
	}
	if active {
		return ErrActiveExecution
	}
	// turns.config_hash has no index, so only the hashes of this conversation are checked.
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT config_hash FROM turns WHERE conversation_id = ?`, id)
	if err != nil {
		return err
	}
	var hashes []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			rows.Close()
			return err
		}
		hashes = append(hashes, h)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM conversations WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	for _, h := range hashes {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM config_snapshots
			WHERE config_hash = ? AND NOT EXISTS (SELECT 1 FROM turns WHERE turns.config_hash = config_snapshots.config_hash)
		`, h); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AppendMessage inserts the next sequential message (seq = max+1) in a conversation atomically.
// If RequestID is non-empty and already exists in that conversation, returns ErrDuplicateRequest.
func (s *Store) AppendMessage(ctx context.Context, msg Message) (Message, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer func() { _ = tx.Rollback() }()
	saved, err := appendMessageTx(ctx, tx, msg)
	if err != nil {
		return Message{}, err
	}
	if err := tx.Commit(); err != nil {
		return Message{}, err
	}
	return saved, nil
}

// ConversationBinding pins a conversation to its destination on first send (DA-11).
type ConversationBinding struct {
	ConnectionID string
	Fingerprint  string
	Label        string
}

// TurnStart is the first write of a chat turn.
type TurnStart struct {
	ConversationID string
	// Bind is set on the conversation's first send.
	Bind      *ConversationBinding
	User      Message
	Assistant Message
	// Turn, when set, adds the turns row for User.TurnID in state running, with the user
	// message's seq as its turn_seq.
	Turn *NewTurn
	// Close, when set, closes one open question of the conversation first: the question
	// this turn answers or declines, or one it supersedes. A question that is no longer open
	// fails the start with ErrQuestionClosed, so no turn starts.
	Close *QuestionClose
	// FollowUp, when set, makes the turn a follow-up turn: it claims the follow-ups it runs
	// for, or the start fails with ErrNoFollowUp. A turn without it skips every pending
	// follow-up of the conversation, since its request carries their events.
	FollowUp *FollowUpClaim
}

// StartTurn binds the conversation (when Bind is set), appends the user message and the
// assistant placeholder, and inserts the turns row (when Turn is set) in one transaction,
// so a turn is either fully recorded or absent.
func (s *Store) StartTurn(ctx context.Context, t TurnStart) (user, assistant Message, err error) {
	started, err := s.StartTurnEvents(ctx, t)
	return started.User, started.Assistant, err
}

// TurnStarted is what StartTurnEvents wrote and read in its transaction: the turn's two
// messages, the events its user message carries, and the follow-ups it claimed.
type TurnStarted struct {
	User, Assistant Message
	Events          []Event
	FollowUps       []Event
}

// StartTurnEvents is StartTurn that also reads, in the same transaction, the events that the
// new turn carries (TriggerEvents) and the follow-ups that it claimed.
func (s *Store) StartTurnEvents(ctx context.Context, t TurnStart) (_ TurnStarted, err error) {
	var bindings string
	if t.Turn != nil {
		if bindings, err = encodeAliasBindings(t.Turn.AliasBindings); err != nil {
			return TurnStarted{}, err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TurnStarted{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var pinned string
	if err := tx.QueryRowContext(ctx,
		`SELECT destination_fingerprint FROM conversations WHERE id = ?`, t.ConversationID,
	).Scan(&pinned); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return TurnStarted{}, ErrNotFound
		}
		return TurnStarted{}, err
	}
	if t.Bind != nil {
		switch pinned {
		case "":
			if _, err := tx.ExecContext(ctx, `
				UPDATE conversations
				SET original_connection_id = ?, destination_fingerprint = ?, destination_label = ?, updated_at_ms = ?
				WHERE id = ?
			`, t.Bind.ConnectionID, t.Bind.Fingerprint, t.Bind.Label, t.User.CreatedAtMs, t.ConversationID); err != nil {
				return TurnStarted{}, err
			}
		case t.Bind.Fingerprint:
		default:
			return TurnStarted{}, ErrDestinationChanged
		}
	} else if pinned == "" {
		return TurnStarted{}, fmt.Errorf("store: turn on unbound conversation %s without a binding", t.ConversationID)
	}
	if t.Close != nil {
		if err := closeQuestionTx(ctx, tx, t.ConversationID, *t.Close, t.User.CreatedAtMs); err != nil {
			return TurnStarted{}, err
		}
	}

	var out TurnStarted
	t.User.ConversationID = t.ConversationID
	t.Assistant.ConversationID = t.ConversationID
	if out.User, err = appendMessageTx(ctx, tx, t.User); err != nil {
		return TurnStarted{}, err
	}
	if out.Assistant, err = appendMessageTx(ctx, tx, t.Assistant); err != nil {
		return TurnStarted{}, err
	}
	if t.Turn != nil {
		if err := insertTurnTx(ctx, tx, out.User, out.Assistant, *t.Turn, bindings); err != nil {
			return TurnStarted{}, err
		}
		if err := followUpsAtStartTx(ctx, tx, t.ConversationID, out.User.TurnID, t.FollowUp); err != nil {
			return TurnStarted{}, err
		}
		if out.Events, out.FollowUps, err = startedEventsTx(ctx, tx, t.ConversationID, out.User.TurnID, out.User.Seq); err != nil {
			return TurnStarted{}, err
		}
		if d := t.Turn.Diagnostics; d != nil {
			diag := *d
			if diag.Budgets != nil {
				diag.Turn.MaxModelSteps, diag.Turn.MaxToolCalls = diag.Budgets(out.FollowUps)
			}
			// A failed statement rolls back only itself, so the turn's rows still commit.
			_ = insertTurnDiagnosticsTx(ctx, tx, out.User.TurnID, t.Turn.ConfigHash, out.User.CreatedAtMs, diag)
		}
	}
	if err := tx.Commit(); err != nil {
		return TurnStarted{}, err
	}
	return out, nil
}

func appendMessageTx(ctx context.Context, tx *sql.Tx, msg Message) (Message, error) {
	if !msg.Role.Valid() {
		return Message{}, fmt.Errorf("%w: %q", ErrInvalidMessageRole, msg.Role)
	}
	if msg.RequestID != "" {
		var existing int
		err := tx.QueryRowContext(ctx,
			`SELECT 1 FROM messages WHERE conversation_id = ? AND request_id = ?`,
			msg.ConversationID, msg.RequestID,
		).Scan(&existing)
		if err == nil {
			return Message{}, ErrDuplicateRequest
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return Message{}, err
		}
	}

	var maxSeq int
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM messages WHERE conversation_id = ?`,
		msg.ConversationID,
	).Scan(&maxSeq); err != nil {
		return Message{}, err
	}
	nextSeq := maxSeq + 1

	var reqID any
	if msg.RequestID != "" {
		reqID = msg.RequestID
	}
	webTainted := 0
	if msg.WebTainted {
		webTainted = 1
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO messages (conversation_id, seq, role, turn_id, request_id, text, status, web_tainted, created_at_ms, updated_at_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, msg.ConversationID, nextSeq, string(msg.Role), msg.TurnID, reqID, msg.Text, string(msg.Status), webTainted, msg.CreatedAtMs, msg.UpdatedAtMs)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed: messages.conversation_id, messages.request_id") {
			return Message{}, ErrDuplicateRequest
		}
		return Message{}, fmt.Errorf("store: insert message: %w", err)
	}
	id, _ := res.LastInsertId()

	if _, err := tx.ExecContext(ctx,
		`UPDATE conversations SET updated_at_ms = ? WHERE id = ?`,
		msg.UpdatedAtMs, msg.ConversationID,
	); err != nil {
		return Message{}, err
	}

	msg.ID = id
	msg.Seq = nextSeq
	return msg, nil
}

// UpdateMessage updates an existing message's text and status.
func (s *Store) UpdateMessage(ctx context.Context, id int64, text string, status MessageStatus, nowMs int64) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE messages SET text = ?, status = ?, updated_at_ms = ? WHERE id = ?`,
		text, string(status), nowMs, id,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetMessageWebTainted updates the explicit web_tainted provenance flag on a message.
func (s *Store) SetMessageWebTainted(ctx context.Context, id int64, webTainted bool, nowMs int64) error {
	flag := 0
	if webTainted {
		flag = 1
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE messages SET web_tainted = ?, updated_at_ms = ? WHERE id = ?`,
		flag, nowMs, id,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// FindMessageByRequestID returns the user message matching (conversationID, requestID), or ErrNotFound.
func (s *Store) FindMessageByRequestID(ctx context.Context, conversationID, requestID string) (Message, error) {
	if requestID == "" {
		return Message{}, ErrNotFound
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT id, conversation_id, seq, role, turn_id, request_id, text, status, web_tainted, created_at_ms, updated_at_ms
		FROM messages WHERE conversation_id = ? AND request_id = ?
	`, conversationID, requestID)
	return scanMessage(row)
}

// ListMessages loads all messages for a conversation in seq order and enforces gap-free 1..N sequencing.
func (s *Store) ListMessages(ctx context.Context, conversationID string) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, conversation_id, seq, role, turn_id, request_id, text, status, web_tainted, created_at_ms, updated_at_ms
		FROM messages
		WHERE conversation_id = ?
		ORDER BY seq ASC
	`, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Message
	expectedSeq := 1
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		if m.Seq != expectedSeq {
			return nil, fmt.Errorf("%w: expected seq %d, got %d", ErrSequenceGap, expectedSeq, m.Seq)
		}
		expectedSeq++
		out = append(out, m)
	}
	return out, rows.Err()
}

func scanMessage(sc rowScanner) (Message, error) {
	var m Message
	var role, status string
	var reqID sql.NullString
	var webTainted int
	err := sc.Scan(&m.ID, &m.ConversationID, &m.Seq, &role, &m.TurnID, &reqID, &m.Text, &status, &webTainted, &m.CreatedAtMs, &m.UpdatedAtMs)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, ErrNotFound
	}
	if err != nil {
		return Message{}, err
	}
	m.Role = MessageRole(role)
	m.Status = MessageStatus(status)
	m.RequestID = reqID.String
	m.WebTainted = webTainted == 1
	return m, nil
}

// --- Wallet State ---

// SetWalletState replaces the singleton unverified wallet observation row.
func (s *Store) SetWalletState(ctx context.Context, ws WalletState) error {
	if ws.Source != WalletSourceBridge && ws.Source != WalletSourceWatchOnly {
		return fmt.Errorf("store: invalid wallet source %q", ws.Source)
	}
	var chain any
	if ws.ReportedChainID != nil {
		if *ws.ReportedChainID > math.MaxInt64 {
			return errors.New("store: reported chain id overflows int64")
		}
		chain = int64(*ws.ReportedChainID)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO wallet_state (id, source, address, reported_chain_id, updated_at_ms)
		VALUES (1, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			source = excluded.source,
			address = excluded.address,
			reported_chain_id = excluded.reported_chain_id,
			updated_at_ms = excluded.updated_at_ms
	`, string(ws.Source), ws.Address.Checksum(), chain, ws.UpdatedAtMs)
	return err
}

// GetWalletState returns the singleton wallet_state row, or (nil, nil) when unset.
func (s *Store) GetWalletState(ctx context.Context) (*WalletState, error) {
	var src, addrStr string
	var chain sql.NullInt64
	var updated int64
	err := s.db.QueryRowContext(ctx, `
		SELECT source, address, reported_chain_id, updated_at_ms
		FROM wallet_state WHERE id = 1
	`).Scan(&src, &addrStr, &chain, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	addr, err := core.ParseAddress(addrStr)
	if err != nil {
		return nil, fmt.Errorf("store: corrupt wallet address: %w", err)
	}
	ws := &WalletState{
		Source:      WalletSource(src),
		Address:     addr,
		UpdatedAtMs: updated,
	}
	if chain.Valid && chain.Int64 >= 0 {
		v := uint64(chain.Int64)
		ws.ReportedChainID = &v
	}
	return ws, nil
}

// ClearWalletState removes the singleton wallet_state row.
func (s *Store) ClearWalletState(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM wallet_state WHERE id = 1`)
	return err
}

// --- Secret Reference Inventory (for Keychain orphan GC) ---

// ReferencedSecretRefs returns the set of all secret_ref logical IDs currently referenced
// by model connections, RPC profiles, session delegates, the pairing of the user's own
// privacy detector, the mainnet copy's archive endpoint, and Railgun wallets.
func (s *Store) ReferencedSecretRefs(ctx context.Context) (map[string]struct{}, error) {
	refs := make(map[string]struct{})
	rows, err := s.db.QueryContext(ctx, `
		SELECT secret_ref FROM model_connections WHERE secret_ref IS NOT NULL
		UNION
		SELECT secret_ref FROM rpc_profiles WHERE secret_ref IS NOT NULL
		UNION
		SELECT secret_ref FROM session_delegates
		UNION
		SELECT secret_ref FROM privacy_detector WHERE secret_ref IS NOT NULL
		UNION
		SELECT localnet_fork_secret_ref FROM execution_config WHERE localnet_fork_secret_ref <> ''
		UNION
		SELECT secret_ref FROM railgun_wallets
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return nil, err
		}
		if ref != "" {
			refs[ref] = struct{}{}
		}
	}
	return refs, rows.Err()
}

// IsDatabaseError reports whether err came from the local SQLite database, such as a
// refused CHECK constraint, and not from a network.
func IsDatabaseError(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e)
}
