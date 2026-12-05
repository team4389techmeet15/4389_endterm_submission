-- Global Vault (global_entities) and upgraded per-session handle table (vault_entries).
-- Backfills pre-existing saved contacts into global_entities and preserves all non-legacy
-- vault_entries rows while dropping only legacy alias kinds (label, contact_alias, wallet_alias).

CREATE TABLE IF NOT EXISTS global_entities (
    id TEXT PRIMARY KEY CHECK (id LIKE 'ent_%' AND length(id) BETWEEN 8 AND 64),
    kind TEXT NOT NULL CHECK (kind IN ('wallet', 'contact', 'amount')),
    label TEXT NOT NULL CHECK (length(label) BETWEEN 1 AND 128),
    label_key TEXT NOT NULL CHECK (length(label_key) BETWEEN 1 AND 128),
    -- Checksummed 0x address for wallet/contact; exact display amount (e.g. '1200 USDC') for amount:
    canonical_value TEXT NOT NULL CHECK (length(canonical_value) BETWEEN 1 AND 128),
    -- Safe generic role ONLY from closed allowlist (e.g., 'mom', 'friend', 'landlord') or '':
    generic_role TEXT NOT NULL DEFAULT '',
    -- Optional JSON metadata (e.g. {"asset":"USDC","decimals":6,"base_units":"1200000000"} for amount):
    meta_json TEXT NOT NULL DEFAULT '' CHECK (meta_json = '' OR json_valid(meta_json)),
    source TEXT NOT NULL CHECK (source IN ('wallet', 'settings', 'chat', 'promoted', 'memory')),
    confirmed_at_ms INTEGER NOT NULL CHECK (confirmed_at_ms > 0),
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_global_entities_unique_addr
    ON global_entities (canonical_value) WHERE kind IN ('wallet', 'contact');
CREATE INDEX IF NOT EXISTS idx_global_entities_label_key
    ON global_entities (kind, label_key);
CREATE INDEX IF NOT EXISTS idx_global_entities_role
    ON global_entities (generic_role) WHERE generic_role <> '';

-- Backfill pre-existing saved contacts into global_entities so upgraded contacts remain resolvable.
INSERT OR IGNORE INTO global_entities (
    id, kind, label, label_key, canonical_value, generic_role, meta_json,
    source, confirmed_at_ms, created_at_ms, updated_at_ms
)
SELECT
    CASE
        WHEN id LIKE 'ent_%' AND length(id) BETWEEN 8 AND 64 THEN id
        WHEN length('ent_c_' || id) >= 8 THEN substr('ent_c_' || id, 1, 64)
        ELSE 'ent_c_00' || id
    END,
    'contact',
    label,
    label_key,
    address,
    CASE lower(trim(label_key))
        WHEN 'mom' THEN 'mom'
        WHEN 'mother' THEN 'mother'
        WHEN 'dad' THEN 'dad'
        WHEN 'father' THEN 'father'
        WHEN 'parent' THEN 'parent'
        WHEN 'brother' THEN 'brother'
        WHEN 'sister' THEN 'sister'
        WHEN 'sibling' THEN 'sibling'
        WHEN 'wife' THEN 'wife'
        WHEN 'husband' THEN 'husband'
        WHEN 'spouse' THEN 'spouse'
        WHEN 'partner' THEN 'partner'
        WHEN 'friend' THEN 'friend'
        WHEN 'landlord' THEN 'landlord'
        WHEN 'roommate' THEN 'roommate'
        WHEN 'coworker' THEN 'coworker'
        WHEN 'boss' THEN 'boss'
        ELSE ''
    END,
    '',
    CASE WHEN source IN ('settings', 'chat') THEN source ELSE 'settings' END,
    CASE WHEN confirmed_at_ms > 0 THEN confirmed_at_ms ELSE 1 END,
    created_at_ms,
    created_at_ms
FROM contacts
WHERE length(trim(label)) BETWEEN 1 AND 128
  AND length(trim(label_key)) BETWEEN 1 AND 128
  AND length(address) = 42;

CREATE TABLE vault_entries_new (
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    seq_num INTEGER NOT NULL CHECK (seq_num >= 1),
    handle TEXT NOT NULL,
    trust_class TEXT NOT NULL CHECK (trust_class IN ('trusted', 'external', 'alias', 'derived')),
    kind TEXT NOT NULL CHECK (kind IN (
        'wallet', 'contact', 'address', 'ens_name', 'tx', 'url', 'amount', 'zk_address',
        'person', 'email', 'phone', 'street_address', 'account_id', 'order_id'
    )),
    canonical_value TEXT NOT NULL,
    -- Pinned local human label at bind time (e.g. 'Mom' for [CONTACT_1], 'Bob' for [PERSON_1]):
    display_label TEXT NOT NULL DEFAULT '',
    -- Pointer to global_entities.id for projected durable entities ('' for session-only):
    entity_id TEXT NOT NULL DEFAULT '',
    -- Provenance of how this handle entered the session:
    source_origin TEXT NOT NULL DEFAULT 'user'
        CHECK (source_origin IN ('user', 'contact_book', 'chain_read', 'web', 'calc', 'global_memory')),
    -- Structured amount metadata JSON for kind='amount' (asset, decimals, base_units, origin, expr, inputs):
    amount_meta TEXT NOT NULL DEFAULT '' CHECK (amount_meta = '' OR json_valid(amount_meta)),
    turn_seq INTEGER NOT NULL DEFAULT 0,
    contact_id TEXT NOT NULL DEFAULT '',
    created_at_ms INTEGER NOT NULL,
    PRIMARY KEY (conversation_id, seq_num),
    UNIQUE (conversation_id, handle),
    CHECK ((trust_class = 'alias') = (kind IN ('person', 'email', 'phone', 'street_address', 'account_id', 'order_id'))),
    CHECK (trust_class <> 'derived' OR kind = 'amount'),
    CHECK (kind IN ('email', 'phone', 'street_address', 'account_id', 'order_id') OR canonical_value <> ''),
    CHECK (kind NOT IN ('email', 'phone', 'street_address', 'account_id', 'order_id') OR canonical_value = '')
);

-- Preserve all non-legacy vault handles (wallets, contacts, addresses, amounts, txs, URLs, zk_address, PII aliases).
-- Only legacy alias kinds (label, contact_alias, wallet_alias) are dropped.
INSERT INTO vault_entries_new (
    conversation_id, seq_num, handle, trust_class, kind, canonical_value,
    display_label, entity_id, source_origin, amount_meta, turn_seq, contact_id, created_at_ms
)
SELECT
    v.conversation_id,
    v.seq_num,
    v.handle,
    v.trust_class,
    v.kind,
    v.canonical_value,
    CASE
        WHEN v.kind = 'wallet' THEN 'your wallet'
        WHEN v.kind = 'contact' THEN COALESCE(
            (SELECT c.label FROM contacts c WHERE c.id = v.contact_id),
            (SELECT ge.label FROM global_entities ge WHERE ge.kind = 'contact' AND ge.canonical_value = v.canonical_value),
            ''
        )
        ELSE ''
    END,
    CASE
        WHEN v.kind = 'contact' THEN COALESCE(
            (SELECT ge.id FROM global_entities ge WHERE ge.kind = 'contact' AND ge.canonical_value = v.canonical_value),
            ''
        )
        ELSE ''
    END,
    CASE
        WHEN v.kind = 'contact' THEN 'contact_book'
        WHEN v.trust_class = 'external' AND v.kind = 'amount' THEN 'chain_read'
        WHEN v.trust_class = 'external' AND v.kind = 'url' THEN 'web'
        ELSE 'user'
    END,
    '',
    v.turn_seq,
    v.contact_id,
    v.created_at_ms
FROM vault_entries v
WHERE v.kind NOT IN ('label', 'contact_alias', 'wallet_alias');

DROP TABLE vault_entries;

ALTER TABLE vault_entries_new RENAME TO vault_entries;

CREATE INDEX idx_vault_entries_conv_trust_kind_val
    ON vault_entries (conversation_id, trust_class, kind, canonical_value);
CREATE INDEX idx_vault_entries_conv_entity
    ON vault_entries (conversation_id, entity_id) WHERE entity_id <> '';
