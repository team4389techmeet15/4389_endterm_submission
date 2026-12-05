package store

import (
	"context"
	"path/filepath"
	"testing"
)

// The json_fallback column from migration 21 is no longer read or written; a connection and
// its options still round-trip, and the column keeps its CHECK constraint.
func TestModelConnectionRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	mc := ModelConnection{
		ID: "m", Label: "Local", Adapter: "openai", Preset: "llama-server", SafeOrigin: "http://127.0.0.1:8080",
		BaseURL: "http://127.0.0.1:8080/v1", ModelID: "qwen", AuthKind: AuthNone,
		CreatedAtMs: 1, UpdatedAtMs: 1,
	}
	if err := s.UpsertModelConnection(ctx, mc, false); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetModelConnection(ctx, "m"); err != nil || got != mc {
		t.Fatalf("GetModelConnection = %+v %v, want %+v", got, err, mc)
	}
	if list, err := s.ListModelConnections(ctx); err != nil || len(list) != 1 || list[0] != mc {
		t.Fatalf("ListModelConnections = %+v %v", list, err)
	}
	if err := s.UpdateModelOptions(ctx, "m", "Renamed", true, 3); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetModelConnection(ctx, "m"); err != nil || got.Label != "Renamed" || !got.StreamEnabled || got.UpdatedAtMs != 3 {
		t.Fatalf("after UpdateModelOptions = %+v %v", got, err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE model_connections SET json_fallback = 2 WHERE id = 'm'`); err == nil {
		t.Fatal("json_fallback accepted a value outside 0 and 1")
	}
}

// A connection saved before migration 21 keeps working.
func TestMigration0021KeepsExistingConnections(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	rawDB, apply := rawMigratedDB(t, dataDir)
	for _, m := range schemaMigrations[:20] {
		apply(shippedFile(t, m), m.version)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO model_connections
		(id, label, adapter, preset, safe_origin, base_url, url_in_keychain, model_id, auth_kind, stream_enabled, forwards_remote, created_at_ms, updated_at_ms)
		VALUES ('old', 'Local', 'openai', 'llama-server', 'http://127.0.0.1:8080', 'http://127.0.0.1:8080/v1', 0, 'qwen', 'none', 1, 0, 1, 1)`); err != nil {
		t.Fatalf("seed v20 db: %v", err)
	}
	closeRawDB(t, rawDB, dataDir)

	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open v20 db: %v", err)
	}
	defer s.Close()
	got, err := s.GetModelConnection(ctx, "old")
	if err != nil || got.Preset != "llama-server" || !got.StreamEnabled {
		t.Fatalf("connection after the upgrade = %+v %v", got, err)
	}
}
