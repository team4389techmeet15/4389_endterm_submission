-- Amount handles: trusted for amounts the user typed, external for amounts read from the
-- chain. An amount always keeps its value, and no alias can hold one.
CREATE TABLE vault_entries_new (
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    seq_num INTEGER NOT NULL CHECK (seq_num >= 1),
    handle TEXT NOT NULL,
    trust_class TEXT NOT NULL CHECK (trust_class IN ('trusted', 'external', 'alias')),
    kind TEXT NOT NULL CHECK (kind IN (
        'wallet', 'address', 'contact', 'tx', 'url', 'amount',
        'person', 'email', 'phone', 'street_address', 'account_id', 'order_id', 'label',
        'contact_alias', 'wallet_alias'
    )),
    canonical_value TEXT NOT NULL,
    turn_seq INTEGER NOT NULL DEFAULT 0,
    contact_id TEXT NOT NULL DEFAULT '',
    created_at_ms INTEGER NOT NULL,
    PRIMARY KEY (conversation_id, seq_num),
    UNIQUE (conversation_id, handle),
    CHECK ((trust_class = 'alias') = (kind IN ('person', 'email', 'phone', 'street_address', 'account_id', 'order_id', 'label', 'contact_alias', 'wallet_alias'))),
    CHECK (kind IN ('email', 'phone', 'street_address', 'account_id', 'order_id', 'label') OR canonical_value <> ''),
    CHECK (kind IN ('wallet', 'address', 'contact', 'tx', 'url', 'amount', 'person', 'contact_alias', 'wallet_alias') OR canonical_value = '')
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

-- Each turn records how it bound its naming aliases: a JSON list of
-- {alias, surface, bound, label}. Go checks every record on write and on read.
ALTER TABLE turns ADD COLUMN alias_bindings TEXT NOT NULL DEFAULT '[]';
