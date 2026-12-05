-- Version 12 belongs to another branch. The runner applies each missing version on its
-- own, so this file touches no table that versions 11 and 12 rebuild.

-- A closed dispatch leaves the active nonce index and stays watched until watch_until_ms.
ALTER TABLE dispatches
    ADD COLUMN watch_until_ms INTEGER NOT NULL DEFAULT 0 CHECK (watch_until_ms >= 0);

-- One row per typed call that the user signs: a revoke, a grant disable, a DeFi call or one
-- step of a sequence. The active nonce index of dispatches and this one form one nonce
-- space, which BeginCallAction and BeginExecution check in one transaction.
CREATE TABLE call_actions (
    id TEXT PRIMARY KEY,
    chain_id INTEGER NOT NULL CHECK (chain_id IN (31337, 11155111)),
    sender BLOB NOT NULL CHECK (length(sender) = 20),
    nonce BLOB NOT NULL CHECK (length(nonce) = 8),
    kind TEXT NOT NULL CHECK (kind IN ('revoke_allowance','disable_grant','defi_call','sequence_step')),
    grant_id TEXT REFERENCES grants(id),
    sequence_id TEXT,
    step_index INTEGER CHECK (step_index IS NULL OR step_index >= 0),
    state TEXT NOT NULL CHECK (state <> ''),
    active INTEGER NOT NULL CHECK (active IN (0, 1)),
    watch_until_ms INTEGER NOT NULL DEFAULT 0 CHECK (watch_until_ms >= 0),
    operation_id TEXT UNIQUE,
    tx_hash BLOB CHECK (tx_hash IS NULL OR length(tx_hash) = 32),
    snapshot BLOB NOT NULL,
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL CHECK (updated_at_ms >= created_at_ms),
    CHECK ((sequence_id IS NULL) = (step_index IS NULL))
);

CREATE UNIQUE INDEX call_actions_active_nonce ON call_actions (chain_id, sender, nonce) WHERE active = 1;

-- No two call actions claim one transaction, as dispatch_transaction_claims does for payments.
CREATE UNIQUE INDEX call_actions_tx_hash ON call_actions (chain_id, tx_hash) WHERE tx_hash IS NOT NULL;

-- What the user asked, approved and signed for one call action: a revoke, a grant disable or
-- calls sent one at a time. The entries link by hash as mandate_entries do. The click and the
-- dialog come before the call action row, so call_action_id has no foreign key.
CREATE TABLE call_mandate_entries (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    call_action_id TEXT NOT NULL CHECK (length(call_action_id) BETWEEN 1 AND 64),
    kind TEXT NOT NULL CHECK (kind IN ('asked', 'approved', 'signed')),
    action_id TEXT NOT NULL CHECK (length(action_id) BETWEEN 1 AND 64),
    hash BLOB NOT NULL CHECK (length(hash) = 32),
    body TEXT NOT NULL CHECK (length(body) <= 32768 AND json_valid(body)),
    created_at_ms INTEGER NOT NULL,
    UNIQUE (call_action_id, hash)
);

CREATE INDEX call_mandate_entries_action ON call_mandate_entries (action_id, kind);
CREATE INDEX call_mandate_entries_hash ON call_mandate_entries (hash);

-- The Approval-log scan keeps one cursor per chain, owner and token, and the spenders it found.
CREATE TABLE approval_scans (
    chain_id INTEGER NOT NULL CHECK (chain_id IN (31337, 11155111)),
    owner BLOB NOT NULL CHECK (length(owner) = 20),
    token BLOB NOT NULL CHECK (length(token) = 20),
    from_block INTEGER NOT NULL CHECK (from_block >= 0),
    to_block INTEGER NOT NULL CHECK (to_block >= from_block),
    updated_at_ms INTEGER NOT NULL,
    PRIMARY KEY (chain_id, owner, token)
);

CREATE TABLE approval_spenders (
    chain_id INTEGER NOT NULL,
    owner BLOB NOT NULL CHECK (length(owner) = 20),
    token BLOB NOT NULL CHECK (length(token) = 20),
    spender BLOB NOT NULL CHECK (length(spender) = 20),
    first_block INTEGER NOT NULL CHECK (first_block >= 0),
    PRIMARY KEY (chain_id, owner, token, spender),
    FOREIGN KEY (chain_id, owner, token) REFERENCES approval_scans (chain_id, owner, token) ON DELETE CASCADE
);

-- User-typed ENS names behind [NAME_N] handles. A new table, so vault_entries stays as it is.
CREATE TABLE ens_names (
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    handle TEXT NOT NULL,
    name TEXT NOT NULL,
    created_at_ms INTEGER NOT NULL,
    PRIMARY KEY (conversation_id, handle),
    UNIQUE (conversation_id, name)
);

-- The mainnet copy of the local test network. The archive endpoint lives in the Keychain
-- under localnet_fork_secret_ref, and only its origin is stored here for display.
ALTER TABLE execution_config
    ADD COLUMN localnet_mode TEXT NOT NULL DEFAULT 'plain' CHECK (localnet_mode IN ('plain','mainnet_copy'));

ALTER TABLE execution_config
    ADD COLUMN localnet_fork_secret_ref TEXT NOT NULL DEFAULT ''
        CHECK (localnet_fork_secret_ref = '' OR length(localnet_fork_secret_ref) = 32);

ALTER TABLE execution_config
    ADD COLUMN localnet_fork_origin TEXT NOT NULL DEFAULT '';

CREATE TABLE localnet_copy_state (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    fork_block INTEGER NOT NULL CHECK (fork_block > 0),
    state BLOB NOT NULL CHECK (length(state) > 0),
    saved_at_ms INTEGER NOT NULL
);
