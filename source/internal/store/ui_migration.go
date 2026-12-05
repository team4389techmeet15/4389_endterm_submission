package store

import (
	"context"
	"database/sql"
	"fmt"
)

// renumberUIBranchMigration frees the desktop migration numbers used by earlier frontend builds.
func renumberUIBranchMigration(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin UI migration repair: %w", err)
	}
	defer tx.Rollback()

	var ui, consent, conversation, addressAssets, contacts, version66 bool
	var latest int
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'ui_preferences'),
		EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'x402_consents'),
		EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'conversation_context'),
		EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'memory_address_assets'),
		EXISTS(SELECT 1 FROM pragma_table_info('contacts') WHERE name = 'favourite'),
		EXISTS(SELECT 1 FROM schema_migrations WHERE version = 66),
		COALESCE((SELECT max(version) FROM schema_migrations), 0)
	`).Scan(&ui, &consent, &conversation, &addressAssets, &contacts, &version66, &latest); err != nil {
		return fmt.Errorf("store: inspect UI migration: %w", err)
	}
	if !ui {
		return nil
	}

	var uiVersion, contactVersion int
	switch {
	case latest == 57 && !consent:
		uiVersion = 57
	case (latest == 61 || latest == 62) && !conversation:
		uiVersion = 61
		if latest == 62 && contacts {
			contactVersion = 62
		}
	case (latest == 66 || latest == 67) && version66 && !addressAssets:
		uiVersion = 66
		if latest == 67 && contacts {
			contactVersion = 67
		}
	default:
		return nil
	}

	// Move contacts first because the new UI version can overlap the old contacts version.
	if contactVersion != 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE schema_migrations SET version = 68 WHERE version = ?`, contactVersion); err != nil {
			return fmt.Errorf("store: renumber contact details migration: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE schema_migrations SET version = 67 WHERE version = ?`, uiVersion); err != nil {
		return fmt.Errorf("store: renumber UI migration: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit UI migration repair: %w", err)
	}
	return nil
}
