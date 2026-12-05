CREATE TABLE messages_new (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL CHECK (seq >= 1),
    role TEXT NOT NULL CHECK (length(role) > 0),
    turn_id TEXT NOT NULL,
    request_id TEXT,
    text TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('streaming', 'complete', 'stopped', 'interrupted', 'error')),
    web_tainted INTEGER NOT NULL DEFAULT 0 CHECK (web_tainted IN (0, 1)),
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL,
    UNIQUE (conversation_id, seq)
);

INSERT INTO messages_new (
    id, conversation_id, seq, role, turn_id, request_id, text, status, web_tainted, created_at_ms, updated_at_ms
)
SELECT
    id, conversation_id, seq, role, turn_id, request_id, text, status, 0, created_at_ms, updated_at_ms
FROM messages;

DROP TABLE messages;

ALTER TABLE messages_new RENAME TO messages;

CREATE UNIQUE INDEX IF NOT EXISTS idx_messages_conv_request_id
    ON messages (conversation_id, request_id)
    WHERE request_id IS NOT NULL;

ALTER TABLE conversations
    ADD COLUMN next_handle_seq INTEGER NOT NULL DEFAULT 1 CHECK (next_handle_seq >= 1);

CREATE TABLE IF NOT EXISTS vault_entries (
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    seq_num INTEGER NOT NULL CHECK (seq_num >= 1),
    handle TEXT NOT NULL,
    trust_class TEXT NOT NULL CHECK (trust_class IN ('trusted', 'external')),
    kind TEXT NOT NULL CHECK (kind IN ('wallet', 'address', 'contact', 'tx', 'url')),
    canonical_value TEXT NOT NULL,
    turn_seq INTEGER NOT NULL DEFAULT 0,
    contact_id TEXT NOT NULL DEFAULT '',
    created_at_ms INTEGER NOT NULL,
    PRIMARY KEY (conversation_id, seq_num),
    UNIQUE (conversation_id, handle)
);

CREATE INDEX IF NOT EXISTS idx_vault_entries_conv_trust_kind_val
    ON vault_entries (conversation_id, trust_class, kind, canonical_value);
