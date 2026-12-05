-- Read-only destination RPC profiles (Base, OP, and Arbitrum Sepolia).
-- SQLite cannot alter a CHECK constraint, so the table is rebuilt. The
-- settings row is saved first because dropping the old table fires the
-- ON DELETE SET NULL on settings.active_rpc_id.
CREATE TEMP TABLE _active_rpc AS SELECT active_rpc_id FROM settings;
PRAGMA defer_foreign_keys = ON;
CREATE TABLE rpc_profiles_new (
    id TEXT PRIMARY KEY,
    label TEXT NOT NULL,
    chain_id INTEGER NOT NULL CHECK (chain_id IN (11155111, 31337, 84532, 11155420, 421614)),
    safe_origin TEXT NOT NULL,
    secret_ref TEXT NOT NULL CHECK (length(secret_ref) > 0),
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL
);
INSERT INTO rpc_profiles_new (id, label, chain_id, safe_origin, secret_ref, created_at_ms, updated_at_ms)
    SELECT id, label, chain_id, safe_origin, secret_ref, created_at_ms, updated_at_ms FROM rpc_profiles;
DROP TABLE rpc_profiles;
ALTER TABLE rpc_profiles_new RENAME TO rpc_profiles;
UPDATE settings SET active_rpc_id = (SELECT active_rpc_id FROM _active_rpc);
DROP TABLE _active_rpc;
