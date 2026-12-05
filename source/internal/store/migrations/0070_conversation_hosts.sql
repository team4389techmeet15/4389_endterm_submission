-- Persisted host provenance per conversation for DA-136 (unverified site names in replies
-- and web_open_link disguised-site refusal). Hosts survive across turns and restarts, and
-- disguised is monotonic (once disguised in outside text, it stays disguised).
CREATE TABLE IF NOT EXISTS conversation_hosts (
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    host TEXT NOT NULL CHECK (length(host) BETWEEN 1 AND 255),
    source TEXT NOT NULL CHECK (source IN ('user', 'outside')),
    disguised INTEGER NOT NULL DEFAULT 0 CHECK (disguised IN (0, 1)),
    updated_at_ms INTEGER NOT NULL,
    PRIMARY KEY (conversation_id, host, source)
);
