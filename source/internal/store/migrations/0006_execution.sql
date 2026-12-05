CREATE TABLE session_delegates (
    chain_id INTEGER NOT NULL CHECK (chain_id IN (31337, 11155111)),
    owner BLOB NOT NULL CHECK (length(owner) = 20),
    signer BLOB NOT NULL CHECK (length(signer) = 20 AND signer <> owner),
    secret_ref TEXT NOT NULL UNIQUE CHECK (length(secret_ref) = 32),
    PRIMARY KEY (chain_id, owner),
    UNIQUE (chain_id, signer)
);

CREATE TABLE grant_nonces (
    chain_id INTEGER NOT NULL CHECK (chain_id IN (31337, 11155111)),
    signer BLOB NOT NULL CHECK (length(signer) = 20),
    next_nonce BLOB NOT NULL CHECK (length(next_nonce) = 8),
    PRIMARY KEY (chain_id, signer)
);

CREATE TABLE grant_pending_transactions (
    chain_id INTEGER NOT NULL,
    signer BLOB NOT NULL,
    nonce BLOB NOT NULL CHECK (length(nonce) = 8),
    tx_hash BLOB NOT NULL CHECK (length(tx_hash) = 32),
    acknowledged INTEGER NOT NULL DEFAULT 0 CHECK (acknowledged IN (0, 1)),
    signed_transaction BLOB NOT NULL,
    PRIMARY KEY (chain_id, signer, nonce),
    UNIQUE (chain_id, tx_hash),
    FOREIGN KEY (chain_id, signer) REFERENCES grant_nonces (chain_id, signer)
);

CREATE TABLE grant_dispatch_keys (
    chain_id INTEGER NOT NULL,
    signer BLOB NOT NULL,
    dispatch_key TEXT NOT NULL,
    PRIMARY KEY (chain_id, signer, dispatch_key),
    FOREIGN KEY (chain_id, signer) REFERENCES grant_nonces (chain_id, signer)
);

CREATE TABLE reviews (
    id TEXT PRIMARY KEY,
    snapshot BLOB NOT NULL
);

CREATE TABLE records (
    id TEXT PRIMARY KEY,
    review_id TEXT NOT NULL REFERENCES reviews(id),
    snapshot BLOB NOT NULL
);

CREATE TABLE confirmations (
    review_id TEXT PRIMARY KEY REFERENCES reviews(id),
    risk_hash BLOB NOT NULL CHECK (length(risk_hash) = 32),
    confirmed_at_ms INTEGER NOT NULL
);

CREATE TABLE dispatches (
    review_id TEXT PRIMARY KEY REFERENCES confirmations(review_id),
    chain_id INTEGER NOT NULL CHECK (chain_id IN (31337, 11155111)),
    sender BLOB NOT NULL CHECK (length(sender) = 20),
    nonce BLOB NOT NULL CHECK (length(nonce) = 8),
    version INTEGER NOT NULL CHECK (version > 0),
    active INTEGER NOT NULL CHECK (active IN (0, 1)),
    wallet_operation_id TEXT UNIQUE,
    snapshot BLOB NOT NULL
);

CREATE UNIQUE INDEX dispatches_active_nonce ON dispatches (chain_id, sender, nonce) WHERE active = 1;

CREATE TABLE dispatch_transaction_claims (
    chain_id INTEGER NOT NULL CHECK (chain_id IN (31337, 11155111)),
    tx_hash BLOB NOT NULL CHECK (length(tx_hash) = 32),
    review_id TEXT NOT NULL REFERENCES dispatches(review_id),
    PRIMARY KEY (chain_id, tx_hash)
);

CREATE TABLE attempts (
    id TEXT PRIMARY KEY,
    review_id TEXT NOT NULL REFERENCES dispatches(review_id),
    record_id TEXT NOT NULL REFERENCES records(id),
    snapshot BLOB NOT NULL
);

CREATE TABLE receipts (
    chain_id INTEGER NOT NULL CHECK (chain_id IN (31337, 11155111)),
    tx_hash BLOB NOT NULL CHECK (length(tx_hash) = 32),
    record_id TEXT NOT NULL REFERENCES records(id),
    review_id TEXT NOT NULL REFERENCES dispatches(review_id),
    snapshot BLOB NOT NULL,
    PRIMARY KEY (chain_id, tx_hash, record_id)
);

CREATE TABLE ledger (
    chain_id INTEGER NOT NULL,
    tx_hash BLOB NOT NULL,
    record_id TEXT NOT NULL,
    payment BLOB NOT NULL,
    PRIMARY KEY (chain_id, tx_hash, record_id),
    FOREIGN KEY (chain_id, tx_hash, record_id)
        REFERENCES receipts (chain_id, tx_hash, record_id) ON DELETE CASCADE
);

CREATE TABLE grants (
    id TEXT PRIMARY KEY,
    chain_id INTEGER NOT NULL,
    owner BLOB NOT NULL CHECK (length(owner) = 20),
    delegate BLOB NOT NULL CHECK (length(delegate) = 20),
    delegation_hash BLOB NOT NULL CHECK (length(delegation_hash) = 32),
    risk_hash BLOB NOT NULL CHECK (length(risk_hash) = 32),
    snapshot BLOB NOT NULL,
    UNIQUE (chain_id, delegation_hash),
    FOREIGN KEY (chain_id, owner) REFERENCES session_delegates (chain_id, owner),
    FOREIGN KEY (chain_id, delegate) REFERENCES session_delegates (chain_id, signer)
);

CREATE TABLE private_notes (
    record_id TEXT PRIMARY KEY REFERENCES records(id) ON DELETE CASCADE,
    text TEXT NOT NULL
);

CREATE TABLE execution_config (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    sim_anvil_url TEXT NOT NULL,
    allow_rpc_simulation_fallback INTEGER NOT NULL CHECK (allow_rpc_simulation_fallback IN (0, 1)),
    rpc_light_client INTEGER NOT NULL CHECK (rpc_light_client IN (0, 1)),
    search_url TEXT NOT NULL
);

CREATE TABLE grant_requests (
    operation_id TEXT PRIMARY KEY,
    chain_id INTEGER NOT NULL CHECK (chain_id IN (31337, 11155111)),
    owner BLOB NOT NULL CHECK (length(owner) = 20),
    rpc_profile_id TEXT NOT NULL,
    rpc_profile_updated_at_ms INTEGER NOT NULL,
    expires_at_ms INTEGER NOT NULL,
    snapshot BLOB NOT NULL,
    result BLOB,
    status TEXT NOT NULL CHECK (status IN ('waiting', 'returned', 'rejected', 'error', 'verified'))
);

CREATE INDEX grant_requests_scope ON grant_requests(chain_id, owner, rpc_profile_id, rpc_profile_updated_at_ms);
