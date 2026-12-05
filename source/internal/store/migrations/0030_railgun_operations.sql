-- Railgun shields and private transfers that Go follows (DA-81). One row per operation, so
-- the progress survives a restart and a new operation never hides one still in flight.
CREATE TABLE IF NOT EXISTS railgun_operations (
    id TEXT PRIMARY KEY,
    owner TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('shield', 'transfer')),
    state TEXT NOT NULL CHECK (state IN ('running', 'waiting_wallet', 'sent', 'mined', 'done', 'failed', 'reverted', 'unknown')),
    asset TEXT NOT NULL DEFAULT '',
    amount TEXT NOT NULL DEFAULT '',
    started_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL,
    ended_at_ms INTEGER NOT NULL DEFAULT 0,
    operation_id TEXT NOT NULL DEFAULT '',
    wallet_expires_at_ms INTEGER NOT NULL DEFAULT 0,
    sent_at_ms INTEGER NOT NULL DEFAULT 0,
    mined_at_ms INTEGER NOT NULL DEFAULT 0,
    tx_hash TEXT NOT NULL DEFAULT '',
    block_number INTEGER NOT NULL DEFAULT 0,
    code TEXT NOT NULL DEFAULT '',
    message TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS railgun_operations_started ON railgun_operations (started_at_ms);
