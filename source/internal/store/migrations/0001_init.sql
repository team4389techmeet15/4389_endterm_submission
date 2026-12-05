CREATE TABLE IF NOT EXISTS egress_attempts (
    attempt_id TEXT PRIMARY KEY,
    purpose TEXT NOT NULL CHECK (purpose IN ('model', 'rpc')),
    destination_label TEXT NOT NULL,
    correlation_id TEXT NOT NULL,
    started_at_ms INTEGER NOT NULL,
    completed_at_ms INTEGER,
    outcome TEXT NOT NULL CHECK (outcome IN ('started', 'ok', 'failed', 'canceled', 'timeout'))
);

CREATE INDEX IF NOT EXISTS idx_egress_attempts_started_at
    ON egress_attempts (started_at_ms DESC);

CREATE INDEX IF NOT EXISTS idx_egress_attempts_correlation
    ON egress_attempts (correlation_id);

CREATE TABLE IF NOT EXISTS model_connections (
    id TEXT PRIMARY KEY,
    label TEXT NOT NULL,
    adapter TEXT NOT NULL CHECK (adapter IN ('openai')),
    preset TEXT NOT NULL DEFAULT '',
    safe_origin TEXT NOT NULL,
    base_url TEXT,
    url_in_keychain INTEGER NOT NULL CHECK (url_in_keychain IN (0, 1)),
    model_id TEXT NOT NULL,
    auth_kind TEXT NOT NULL CHECK (auth_kind IN ('none', 'api_key')),
    secret_ref TEXT,
    stream_enabled INTEGER NOT NULL CHECK (stream_enabled IN (0, 1)),
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL,
    CHECK (
        (url_in_keychain = 1 AND base_url IS NULL AND secret_ref IS NOT NULL AND length(secret_ref) > 0)
        OR
        (url_in_keychain = 0 AND auth_kind = 'none' AND base_url IS NOT NULL AND length(base_url) > 0 AND secret_ref IS NULL)
    )
);

CREATE TABLE IF NOT EXISTS rpc_profiles (
    id TEXT PRIMARY KEY,
    label TEXT NOT NULL,
    chain_id INTEGER NOT NULL CHECK (chain_id IN (11155111, 31337)),
    safe_origin TEXT NOT NULL,
    secret_ref TEXT NOT NULL CHECK (length(secret_ref) > 0),
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS settings (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    settings_version INTEGER NOT NULL,
    default_model_id TEXT REFERENCES model_connections(id) ON DELETE SET NULL,
    active_rpc_id TEXT REFERENCES rpc_profiles(id) ON DELETE SET NULL,
    wallet_browser_bundle_id TEXT NOT NULL DEFAULT '',
    updated_at_ms INTEGER NOT NULL
);

INSERT OR IGNORE INTO settings (id, settings_version, default_model_id, active_rpc_id, wallet_browser_bundle_id, updated_at_ms)
VALUES (1, 1, NULL, NULL, '', 0);

CREATE TABLE IF NOT EXISTS conversations (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    original_connection_id TEXT REFERENCES model_connections(id) ON DELETE SET NULL,
    destination_fingerprint TEXT NOT NULL DEFAULT '',
    destination_label TEXT NOT NULL DEFAULT '',
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_conversations_updated_at
    ON conversations (updated_at_ms DESC);

CREATE TABLE IF NOT EXISTS messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL CHECK (seq >= 1),
    role TEXT NOT NULL CHECK (role IN ('user', 'assistant')),
    turn_id TEXT NOT NULL,
    request_id TEXT,
    text TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('streaming', 'complete', 'stopped', 'interrupted', 'error')),
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL,
    UNIQUE (conversation_id, seq)
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_messages_conv_request_id
    ON messages (conversation_id, request_id)
    WHERE request_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS wallet_state (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    source TEXT NOT NULL CHECK (source IN ('bridge', 'watch_only')),
    address TEXT NOT NULL,
    reported_chain_id INTEGER,
    updated_at_ms INTEGER NOT NULL
);
