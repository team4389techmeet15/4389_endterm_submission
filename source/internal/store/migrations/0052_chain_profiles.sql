-- One RPC profile per chain that the user selects. Every request to a chain uses the
-- selected profile of that chain, and a chain without one has no RPC (DA-13).
CREATE TABLE chain_profiles (
    chain_id INTEGER PRIMARY KEY CHECK (chain_id IN (11155111, 31337, 84532, 11155420, 421614)),
    profile_id TEXT NOT NULL REFERENCES rpc_profiles(id) ON DELETE CASCADE,
    updated_at_ms INTEGER NOT NULL
);
-- The active profile is the selection of its chain. Another chain keeps its oldest
-- profile, which is the profile the destination reads used before.
INSERT INTO chain_profiles (chain_id, profile_id, updated_at_ms)
    SELECT p.chain_id, p.id, p.updated_at_ms FROM rpc_profiles AS p JOIN settings AS s ON s.active_rpc_id = p.id;
INSERT OR IGNORE INTO chain_profiles (chain_id, profile_id, updated_at_ms)
    SELECT chain_id, id, updated_at_ms FROM rpc_profiles ORDER BY created_at_ms, id;

-- The tables of payments and calls take the whole chain table, so the wallet can sign on
-- the L2 test networks. SQLite cannot alter a CHECK constraint, so each table is rebuilt
-- under its own name. Dropping a table cascades to ledger and approval_spenders, so their
-- rows are saved first and written back at the end; a row that no longer fits fails the
-- migration. The other child tables reference the
-- rebuilt tables with deferred checks, which the copied rows satisfy again.
CREATE TEMP TABLE _ledger AS SELECT * FROM ledger;
CREATE TEMP TABLE _approval_spenders AS SELECT * FROM approval_spenders;
PRAGMA defer_foreign_keys = ON;

CREATE TEMP TABLE _dispatches AS SELECT * FROM dispatches;
DROP TABLE dispatches;
CREATE TABLE dispatches (
    review_id TEXT PRIMARY KEY REFERENCES confirmations(review_id),
    chain_id INTEGER NOT NULL CHECK (chain_id IN (11155111, 31337, 84532, 11155420, 421614)),
    sender BLOB NOT NULL CHECK (length(sender) = 20),
    nonce BLOB NOT NULL CHECK (length(nonce) = 8),
    version INTEGER NOT NULL CHECK (version > 0),
    active INTEGER NOT NULL CHECK (active IN (0, 1)),
    wallet_operation_id TEXT UNIQUE,
    snapshot BLOB NOT NULL
, watch_until_ms INTEGER NOT NULL DEFAULT 0 CHECK (watch_until_ms >= 0));
INSERT INTO dispatches (review_id, chain_id, sender, nonce, version, active, wallet_operation_id, snapshot, watch_until_ms)
    SELECT review_id, chain_id, sender, nonce, version, active, wallet_operation_id, snapshot, watch_until_ms FROM temp._dispatches;
DROP TABLE temp._dispatches;
CREATE UNIQUE INDEX dispatches_active_nonce ON dispatches (chain_id, sender, nonce) WHERE active = 1;

CREATE TEMP TABLE _dispatch_transaction_claims AS SELECT * FROM dispatch_transaction_claims;
DROP TABLE dispatch_transaction_claims;
CREATE TABLE dispatch_transaction_claims (
    chain_id INTEGER NOT NULL CHECK (chain_id IN (11155111, 31337, 84532, 11155420, 421614)),
    tx_hash BLOB NOT NULL CHECK (length(tx_hash) = 32),
    review_id TEXT NOT NULL REFERENCES dispatches(review_id),
    PRIMARY KEY (chain_id, tx_hash)
);
INSERT INTO dispatch_transaction_claims (chain_id, tx_hash, review_id)
    SELECT chain_id, tx_hash, review_id FROM temp._dispatch_transaction_claims;
DROP TABLE temp._dispatch_transaction_claims;

CREATE TEMP TABLE _receipts AS SELECT * FROM receipts;
DROP TABLE receipts;
CREATE TABLE receipts (
    chain_id INTEGER NOT NULL CHECK (chain_id IN (11155111, 31337, 84532, 11155420, 421614)),
    tx_hash BLOB NOT NULL CHECK (length(tx_hash) = 32),
    record_id TEXT NOT NULL REFERENCES records(id),
    review_id TEXT NOT NULL REFERENCES dispatches(review_id),
    snapshot BLOB NOT NULL,
    PRIMARY KEY (chain_id, tx_hash, record_id)
);
INSERT INTO receipts (chain_id, tx_hash, record_id, review_id, snapshot)
    SELECT chain_id, tx_hash, record_id, review_id, snapshot FROM temp._receipts;
DROP TABLE temp._receipts;

CREATE TEMP TABLE _call_actions AS SELECT * FROM call_actions;
DROP TABLE call_actions;
CREATE TABLE call_actions (
    id TEXT PRIMARY KEY,
    chain_id INTEGER NOT NULL CHECK (chain_id IN (11155111, 31337, 84532, 11155420, 421614)),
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
INSERT INTO call_actions (id, chain_id, sender, nonce, kind, grant_id, sequence_id, step_index, state, active, watch_until_ms, operation_id, tx_hash, snapshot, created_at_ms, updated_at_ms)
    SELECT id, chain_id, sender, nonce, kind, grant_id, sequence_id, step_index, state, active, watch_until_ms, operation_id, tx_hash, snapshot, created_at_ms, updated_at_ms FROM temp._call_actions;
DROP TABLE temp._call_actions;
CREATE UNIQUE INDEX call_actions_active_nonce ON call_actions (chain_id, sender, nonce) WHERE active = 1;
CREATE UNIQUE INDEX call_actions_tx_hash ON call_actions (chain_id, tx_hash) WHERE tx_hash IS NOT NULL;

CREATE TEMP TABLE _approval_scans AS SELECT * FROM approval_scans;
DROP TABLE approval_scans;
CREATE TABLE approval_scans (
    chain_id INTEGER NOT NULL CHECK (chain_id IN (11155111, 31337, 84532, 11155420, 421614)),
    owner BLOB NOT NULL CHECK (length(owner) = 20),
    token BLOB NOT NULL CHECK (length(token) = 20),
    from_block INTEGER NOT NULL CHECK (from_block >= 0),
    to_block INTEGER NOT NULL CHECK (to_block >= from_block),
    updated_at_ms INTEGER NOT NULL,
    PRIMARY KEY (chain_id, owner, token)
);
INSERT INTO approval_scans (chain_id, owner, token, from_block, to_block, updated_at_ms)
    SELECT chain_id, owner, token, from_block, to_block, updated_at_ms FROM temp._approval_scans;
DROP TABLE temp._approval_scans;

INSERT INTO ledger SELECT * FROM temp._ledger;
INSERT INTO approval_spenders SELECT * FROM temp._approval_spenders;
DROP TABLE temp._ledger;
DROP TABLE temp._approval_spenders;
