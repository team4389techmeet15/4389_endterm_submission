package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestScaffoldUIMigrationSurvivesRebase(t *testing.T) {
	for _, tc := range []struct {
		ui       int
		contacts int
	}{
		{57, 0},
		{61, 0},
		{61, 62},
		{66, 0},
		{66, 67},
	} {
		t.Run(fmt.Sprintf("ui_%d_contacts_%d", tc.ui, tc.contacts), func(t *testing.T) {
			ctx := t.Context()
			db, err := sql.Open("sqlite", buildSQLiteDSN(filepath.Join(t.TempDir(), "state.db")))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at_ms INTEGER NOT NULL)`); err != nil {
				t.Fatal(err)
			}
			for _, migration := range schemaMigrations {
				version := migration.version
				switch {
				case migration.file == "migrations/0067_ui_preferences.sql":
					version = tc.ui
				case migration.file == "migrations/0068_contact_details.sql" && tc.contacts != 0:
					version = tc.contacts
				case version >= tc.ui:
					continue
				}
				data, err := migrationsFS.ReadFile(migration.file)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, string(data)); err != nil {
					t.Fatalf("apply %s: %v", migration.file, err)
				}
				if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (?, 1)`, version); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO ui_preferences VALUES (1, 'light', 'wallet', 123)`); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := runMigrations(ctx, db); err != nil {
					t.Fatal(err)
				}
			}
			var theme, view string
			var updated int
			if err := db.QueryRowContext(ctx, `SELECT theme, last_view, updated_at_ms FROM ui_preferences WHERE id = 1`).Scan(&theme, &view, &updated); err != nil {
				t.Fatal(err)
			}
			if theme != "light" || view != "wallet" || updated != 123 {
				t.Fatalf("preferences changed: %s %s %d", theme, view, updated)
			}
			for _, table := range []string{"x402_consents", "conversation_context", "memory_notes", "memory_address_assets"} {
				var present bool
				if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?)`, table).Scan(&present); err != nil || !present {
					t.Fatalf("missing table %s: %v", table, err)
				}
			}
			var uiApplied, contactsApplied int
			if err := db.QueryRowContext(ctx, `SELECT
				(SELECT applied_at_ms FROM schema_migrations WHERE version = 67),
				(SELECT applied_at_ms FROM schema_migrations WHERE version = 68)
			`).Scan(&uiApplied, &contactsApplied); err != nil {
				t.Fatal(err)
			}
			if uiApplied != 1 || (contactsApplied == 1) != (tc.contacts != 0) {
				t.Fatalf("expected to preserve migration records: ui %d, contacts %d", uiApplied, contactsApplied)
			}
		})
	}
}
