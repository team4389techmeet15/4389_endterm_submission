CREATE TABLE vault_entries_new (
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    seq_num INTEGER NOT NULL CHECK (seq_num >= 1),
    handle TEXT NOT NULL,
    trust_class TEXT NOT NULL CHECK (trust_class IN ('trusted', 'external', 'alias')),
    kind TEXT NOT NULL CHECK (kind IN (
        'wallet', 'address', 'contact', 'tx', 'url',
        'person', 'email', 'phone', 'street_address', 'account_id', 'order_id', 'label'
    )),
    canonical_value TEXT NOT NULL,
    turn_seq INTEGER NOT NULL DEFAULT 0,
    contact_id TEXT NOT NULL DEFAULT '',
    created_at_ms INTEGER NOT NULL,
    PRIMARY KEY (conversation_id, seq_num),
    UNIQUE (conversation_id, handle),
    CHECK ((trust_class = 'alias') = (kind IN ('person', 'email', 'phone', 'street_address', 'account_id', 'order_id', 'label'))),
    CHECK (kind IN ('person', 'email', 'phone', 'street_address', 'account_id', 'order_id', 'label') OR canonical_value <> ''),
    CHECK (kind IN ('wallet', 'address', 'contact', 'tx', 'url', 'person') OR canonical_value = '')
);

INSERT INTO vault_entries_new (
    conversation_id, seq_num, handle, trust_class, kind, canonical_value, turn_seq, contact_id, created_at_ms
)
SELECT
    conversation_id, seq_num, handle, trust_class, kind, canonical_value, turn_seq, contact_id, created_at_ms
FROM vault_entries;

DROP TABLE vault_entries;

ALTER TABLE vault_entries_new RENAME TO vault_entries;

CREATE INDEX IF NOT EXISTS idx_vault_entries_conv_trust_kind_val
    ON vault_entries (conversation_id, trust_class, kind, canonical_value);

CREATE TABLE IF NOT EXISTS contacts (
    id TEXT PRIMARY KEY CHECK (length(id) BETWEEN 1 AND 64),
    label TEXT NOT NULL CHECK (length(label) BETWEEN 1 AND 128),
    label_key TEXT NOT NULL CHECK (length(label_key) BETWEEN 1 AND 128),
    address TEXT NOT NULL UNIQUE CHECK (length(address) = 42),
    confirmed_at_ms INTEGER NOT NULL CHECK (confirmed_at_ms > 0),
    created_at_ms INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_contacts_label_key ON contacts (label_key);

CREATE TABLE IF NOT EXISTS privacy_detector (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    enabled INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1)),
    port INTEGER NOT NULL DEFAULT 42873 CHECK (port BETWEEN 1024 AND 65535),
    secret_ref TEXT NOT NULL DEFAULT '' CHECK (secret_ref = '' OR length(secret_ref) = 32),
    paired_at_ms INTEGER NOT NULL DEFAULT 0
);

INSERT OR IGNORE INTO privacy_detector (id) VALUES (1);
