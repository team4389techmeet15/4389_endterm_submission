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

// openRawAtVersion builds a database that a build already migrated to version, without
// opening it through Open, and returns the raw handle and the data folder.
func openRawAtVersion(t *testing.T, version int) (*sql.DB, string) {
	t.Helper()
	versions := make([]int, version)
	for i := range versions {
		versions[i] = i + 1
	}
	return openRawWithVersions(t, versions)
}

// openRawWithVersions applies only the listed migration versions, in order.
func openRawWithVersions(t *testing.T, versions []int) (*sql.DB, string) {
	t.Helper()
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(filepath.Join(dataDir, dbFileName)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at_ms INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, v := range versions {
		m := schemaMigrations[v-1]
		sqlBytes, err := migrationsFS.ReadFile(m.file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.ExecContext(ctx, string(sqlBytes)); err != nil {
			t.Fatalf("apply %s: %v", m.file, err)
		}
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (?, 1)`, m.version); err != nil {
			t.Fatal(err)
		}
	}
	return rawDB, dataDir
}

type migratedExecutionConfig struct {
	SimAnvilURL     string
	AllowFallback   bool
	SearchURL       string
	SimMode         ServiceMode
	HeliosMode      ServiceMode
	HeliosConsensus string
	LocalnetPort    int
}

// TestMigration0010UpgradesV9Settings opens databases that a build already migrated to
// version 9, as on a machine that ran the build before the bundled services.
func TestMigration0010UpgradesV9Settings(t *testing.T) {
	pairedRef := fmt.Sprintf("%032x", 11)
	for _, tc := range []struct {
		name         string
		seed         string
		wantTor      ServiceMode
		wantTorAddr  string
		wantExec     migratedExecutionConfig
		wantDetector DetectorConfig
	}{
		{
			name: "saved Tor address, paired and enabled detector, no execution row",
			seed: `UPDATE settings SET tor_socks_addr = '127.0.0.1:9050' WHERE id = 1;
				UPDATE privacy_detector SET enabled = 1, port = 42999, secret_ref = '` + pairedRef + `', paired_at_ms = 5 WHERE id = 1;
				INSERT INTO model_connections (id, label, adapter, preset, safe_origin, base_url, url_in_keychain, model_id, auth_kind, secret_ref, stream_enabled, created_at_ms, updated_at_ms)
				VALUES ('m1', 'Local', 'openai', '', 'http://127.0.0.1:11434', 'http://127.0.0.1:11434/v1', 0, 'llama', 'none', NULL, 1, 1, 1);`,
			wantTor:      ModeOwn,
			wantTorAddr:  "127.0.0.1:9050",
			wantExec:     migratedExecutionConfig{SimMode: ModeIncluded, HeliosMode: ModeOff},
			wantDetector: DetectorConfig{Mode: ModeOwn, LocalChats: true, Port: 42999, SecretRef: pairedRef, PairedAtMs: 5},
		},
		{
			name: "own simulator, light client, unpaired detector",
			seed: `INSERT INTO execution_config (id, sim_anvil_url, allow_rpc_simulation_fallback, rpc_light_client, search_url)
				VALUES (1, 'http://127.0.0.1:8546', 1, 1, 'https://search.example.com');`,
			wantTor: ModeOff,
			wantExec: migratedExecutionConfig{
				SimAnvilURL: "http://127.0.0.1:8546", AllowFallback: true, SearchURL: "https://search.example.com",
				SimMode: ModeOwn, HeliosMode: ModeOwn,
			},
			wantDetector: DetectorConfig{Mode: ModeOff, Port: 42873},
		},
		{
			name:         "paired detector switched off",
			seed:         `UPDATE privacy_detector SET enabled = 0, secret_ref = '` + pairedRef + `', paired_at_ms = 6 WHERE id = 1;`,
			wantTor:      ModeOff,
			wantExec:     migratedExecutionConfig{SimMode: ModeIncluded, HeliosMode: ModeOff},
			wantDetector: DetectorConfig{Mode: ModeOwn, Port: 42873, SecretRef: pairedRef, PairedAtMs: 6},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			rawDB, dataDir := openRawAtVersion(t, 9)
			if _, err := rawDB.ExecContext(ctx, tc.seed); err != nil {
				t.Fatalf("seed v9: %v", err)
			}
			if err := rawDB.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(dataDir, dbFileName), 0o600); err != nil {
				t.Fatal(err)
			}
			s, err := Open(ctx, dataDir)
			if err != nil {
				t.Fatalf("Open v9 db: %v", err)
			}
			defer s.Close()

			st, err := s.GetSettings(ctx)
			if err != nil || st.TorMode != tc.wantTor || st.TorSOCKSAddr != tc.wantTorAddr {
				t.Fatalf("settings after upgrade = %+v %v, want Tor %q at %q", st, err, tc.wantTor, tc.wantTorAddr)
			}
			var exec migratedExecutionConfig
			if err := s.db.QueryRowContext(ctx, `
				SELECT sim_anvil_url, allow_rpc_simulation_fallback, search_url, sim_mode, helios_mode, helios_consensus, localnet_port
				FROM execution_config WHERE id = 1`).Scan(&exec.SimAnvilURL, &exec.AllowFallback, &exec.SearchURL,
				&exec.SimMode, &exec.HeliosMode, &exec.HeliosConsensus, &exec.LocalnetPort); err != nil {
				t.Fatalf("execution config after upgrade: %v", err)
			}
			if exec != tc.wantExec {
				t.Fatalf("execution config after upgrade = %+v, want %+v", exec, tc.wantExec)
			}
			det, err := s.GetDetectorConfig(ctx)
			if err != nil || det != tc.wantDetector {
				t.Fatalf("detector after upgrade = %+v %v, want %+v", det, err, tc.wantDetector)
			}
			models, err := s.ListModelConnections(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, mc := range models {
				if mc.ForwardsRemote {
					t.Fatalf("model %q is marked as forwarding after upgrade", mc.ID)
				}
			}
		})
	}
}

// The databases of branch desktop have versions 1 to 9 and 11, because version 10 was
// reserved. Open applies 10 after 11 and maps the old values to the modes.
func TestMigration0010AppliesAfterVersion11(t *testing.T) {
	ctx := context.Background()
	pairedRef := fmt.Sprintf("%032x", 12)
	rawDB, dataDir := openRawWithVersions(t, []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 11})
	if _, err := rawDB.ExecContext(ctx, `UPDATE settings SET tor_socks_addr = '127.0.0.1:9050' WHERE id = 1;
		INSERT INTO execution_config (id, sim_anvil_url, allow_rpc_simulation_fallback, rpc_light_client, search_url)
		VALUES (1, '', 1, 1, '');
		UPDATE privacy_detector SET enabled = 1, port = 42999, secret_ref = '`+pairedRef+`', paired_at_ms = 7 WHERE id = 1;`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dataDir, dbFileName), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open a database at versions 1 to 9 and 11: %v", err)
	}
	defer s.Close()

	var versions, ten int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(*) FILTER (WHERE version = 10) FROM schema_migrations`).Scan(&versions, &ten); err != nil {
		t.Fatal(err)
	}
	if versions != len(schemaMigrations) || ten != 1 {
		t.Fatalf("%d version rows, %d of them version 10; want every migration once", versions, ten)
	}
	st, err := s.GetSettings(ctx)
	if err != nil || st.TorMode != ModeOwn || st.TorSOCKSAddr != "127.0.0.1:9050" {
		t.Fatalf("settings = %+v %v, want own Tor at 127.0.0.1:9050", st, err)
	}
	var exec migratedExecutionConfig
	if err := s.db.QueryRowContext(ctx, `
		SELECT sim_anvil_url, allow_rpc_simulation_fallback, search_url, sim_mode, helios_mode, helios_consensus, localnet_port
		FROM execution_config WHERE id = 1`).Scan(&exec.SimAnvilURL, &exec.AllowFallback, &exec.SearchURL,
		&exec.SimMode, &exec.HeliosMode, &exec.HeliosConsensus, &exec.LocalnetPort); err != nil {
		t.Fatal(err)
	}
	if want := (migratedExecutionConfig{AllowFallback: true, SimMode: ModeIncluded, HeliosMode: ModeOwn}); exec != want {
		t.Fatalf("execution config = %+v, want %+v", exec, want)
	}
	det, err := s.GetDetectorConfig(ctx)
	if want := (DetectorConfig{Mode: ModeOwn, LocalChats: true, Port: 42999, SecretRef: pairedRef, PairedAtMs: 7}); err != nil || det != want {
		t.Fatalf("detector = %+v %v, want %+v", det, err, want)
	}
	// Version 11 stays in place: egress rows still take a party class.
	if _, err := s.db.ExecContext(ctx, `SELECT party FROM egress_attempts LIMIT 1`); err != nil {
		t.Fatalf("the column of version 11 is gone: %v", err)
	}
}

func TestSetTorModeKeepsAnAddressOnlyForOwn(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if st, err := s.GetSettings(ctx); err != nil || st.TorMode != ModeOff || st.TorSOCKSAddr != "" {
		t.Fatalf("fresh settings = %+v %v, want Tor off", st, err)
	}
	for i, step := range []struct {
		mode ServiceMode
		addr string
	}{
		{ModeOwn, "127.0.0.1:9050"},
		{ModeIncluded, ""},
		{ModeOwn, "[::1]:9150"},
		{ModeOff, ""},
		{ModeOwn, "127.0.0.1:9050"},
	} {
		if err := s.SetTorMode(ctx, step.mode, step.addr, int64(100+i)); err != nil {
			t.Fatalf("SetTorMode(%q, %q): %v", step.mode, step.addr, err)
		}
		st, err := s.GetSettings(ctx)
		if err != nil || st.TorMode != step.mode || st.TorSOCKSAddr != step.addr || st.UpdatedAtMs != int64(100+i) {
			t.Fatalf("after SetTorMode(%q, %q): %+v %v", step.mode, step.addr, st, err)
		}
	}

	for _, bad := range []struct {
		mode ServiceMode
		addr string
		want error
	}{
		{ModeOwn, "", ErrInvalidServiceMode},
		{ModeIncluded, "127.0.0.1:9050", ErrInvalidServiceMode},
		{ModeOff, "127.0.0.1:9050", ErrInvalidServiceMode},
		{"", "", ErrInvalidServiceMode},
		{"on", "", ErrInvalidServiceMode},
		{ModeOwn, "localhost:9050", ErrInvalidTorSOCKSAddr},
		{ModeOwn, "10.0.0.1:9050", ErrInvalidTorSOCKSAddr},
	} {
		if err := s.SetTorMode(ctx, bad.mode, bad.addr, 200); !errors.Is(err, bad.want) {
			t.Fatalf("SetTorMode(%q, %q) = %v, want %v", bad.mode, bad.addr, err, bad.want)
		}
	}
	if st, err := s.GetSettings(ctx); err != nil || st.TorMode != ModeOwn || st.TorSOCKSAddr != "127.0.0.1:9050" {
		t.Fatalf("a refused SetTorMode changed the settings: %+v %v", st, err)
	}

	// A row whose mode and address disagree fails closed on read.
	for _, tampered := range []string{
		`UPDATE settings SET tor_mode = 'own', tor_socks_addr = '' WHERE id = 1`,
		`UPDATE settings SET tor_mode = 'included', tor_socks_addr = '127.0.0.1:9050' WHERE id = 1`,
		`UPDATE settings SET tor_mode = 'off', tor_socks_addr = '127.0.0.1:9050' WHERE id = 1`,
	} {
		if _, err := s.db.ExecContext(ctx, tampered); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetSettings(ctx); !errors.Is(err, ErrInvalidServiceMode) {
			t.Fatalf("after %q GetSettings = %v, want ErrInvalidServiceMode", tampered, err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE settings SET tor_mode = 'on' WHERE id = 1`); err == nil {
		t.Fatal("tor_mode accepted a value outside included, own and off")
	}
}

func TestDetectorConfigRefusesUnknownMode(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for _, mode := range []ServiceMode{"", "on", "Own"} {
		if err := s.SetDetectorConfig(ctx, DetectorConfig{Mode: mode, Port: 42873}); !errors.Is(err, ErrInvalidServiceMode) {
			t.Fatalf("SetDetectorConfig(mode %q) = %v, want ErrInvalidServiceMode", mode, err)
		}
	}
	want := DetectorConfig{Mode: ModeIncluded, LocalChats: true, Port: 42873}
	if err := s.SetDetectorConfig(ctx, want); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetDetectorConfig(ctx); err != nil || got != want {
		t.Fatalf("detector config = %+v %v, want %+v", got, err, want)
	}
}

func TestModelConnectionForwardsRemoteRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	mc := ModelConnection{
		ID: "fwd", Label: "Proxy", Adapter: "openai", SafeOrigin: "http://127.0.0.1:4000",
		BaseURL: "http://127.0.0.1:4000/v1", ModelID: "remote-model", AuthKind: AuthNone,
		ForwardsRemote: true, CreatedAtMs: 1, UpdatedAtMs: 1,
	}
	if err := s.UpsertModelConnection(ctx, mc, false); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetModelConnection(ctx, "fwd"); err != nil || got != mc {
		t.Fatalf("GetModelConnection = %+v %v, want %+v", got, err, mc)
	}
	if list, err := s.ListModelConnections(ctx); err != nil || len(list) != 1 || list[0] != mc {
		t.Fatalf("ListModelConnections = %+v %v", list, err)
	}
	plain := mc
	plain.ID, plain.ForwardsRemote = "plain", false
	if err := s.UpsertModelConnection(ctx, plain, false); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetModelConnection(ctx, "plain"); err != nil || got.ForwardsRemote {
		t.Fatalf("unmarked connection = %+v %v", got, err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE model_connections SET forwards_remote = 2 WHERE id = 'fwd'`); err == nil {
		t.Fatal("forwards_remote accepted a value outside 0 and 1")
	}
}

// The forwarding mark is set when a connection is added. An update of the connection keeps
// it, so a caller that leaves the field out cannot clear it.
func TestModelConnectionUpdateKeepsForwardsRemote(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for id, mark := range map[string]bool{"fwd": true, "plain": false} {
		mc := ModelConnection{
			ID: id, Label: "Proxy", Adapter: "openai", SafeOrigin: "http://127.0.0.1:4000",
			BaseURL: "http://127.0.0.1:4000/v1", ModelID: "remote-model", AuthKind: AuthNone,
			ForwardsRemote: mark, CreatedAtMs: 1, UpdatedAtMs: 1,
		}
		if err := s.UpsertModelConnection(ctx, mc, false); err != nil {
			t.Fatal(err)
		}
		mc.ForwardsRemote, mc.ModelID, mc.UpdatedAtMs = !mark, "other-model", 2
		if err := s.UpsertModelConnection(ctx, mc, false); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetModelConnection(ctx, id)
		if err != nil || got.ForwardsRemote != mark || got.ModelID != "other-model" || got.UpdatedAtMs != 2 {
			t.Fatalf("%s after an update = %+v %v, want forwardsRemote %t and the new model", id, got, err, mark)
		}
	}
}
