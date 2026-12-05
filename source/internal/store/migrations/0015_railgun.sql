-- Railgun private payments (DA-52).
-- 1. Vault entries may hold 0zk addresses as [ZK_ADDR_N] / [EXT_ZK_ADDR_N] handles.
CREATE TABLE vault_entries_new (
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    seq_num INTEGER NOT NULL CHECK (seq_num >= 1),
    handle TEXT NOT NULL,
    trust_class TEXT NOT NULL CHECK (trust_class IN ('trusted', 'external', 'alias')),
    kind TEXT NOT NULL CHECK (kind IN (
        'wallet', 'address', 'contact', 'tx', 'url', 'amount', 'zk_address',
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
    CHECK (kind IN ('wallet', 'address', 'contact', 'tx', 'url', 'amount', 'zk_address', 'person', 'contact_alias', 'wallet_alias') OR canonical_value = '')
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

-- 2. One Railgun wallet per chain and owner. The mnemonic lives in the Keychain under
-- secret_ref; zk_address is the 0zk address the engine reported for it.
CREATE TABLE IF NOT EXISTS railgun_wallets (
    chain_id INTEGER NOT NULL CHECK (chain_id > 0),
    owner TEXT NOT NULL CHECK (length(owner) = 42),
    secret_ref TEXT NOT NULL UNIQUE CHECK (length(secret_ref) = 32),
    zk_address TEXT NOT NULL DEFAULT '' CHECK (zk_address = '' OR (length(zk_address) BETWEEN 100 AND 127 AND zk_address LIKE '0zk1%')),
    viewing_public_key TEXT NOT NULL CHECK (length(viewing_public_key) = 64),
    created_at_ms INTEGER NOT NULL CHECK (created_at_ms > 0),
    backed_up_at_ms INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (chain_id, owner)
);
