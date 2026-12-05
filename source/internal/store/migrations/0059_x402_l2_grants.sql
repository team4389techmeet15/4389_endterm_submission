-- x402 budgets run on the L2 test networks too, where MetaMask's x402 facilitator settles
-- them (DA-51). The session key, its nonces and the grant requests therefore take the
-- chain table of 0052. Every other grant kind stays on Sepolia and Anvil, because Go
-- refuses it on an L2 (RequestGrant, grant_l2_x402_only). As in 0052, SQLite cannot alter
-- a CHECK constraint, so each table is rebuilt under its own name. grants,
-- grant_pending_transactions, grant_dispatch_keys and mandate_entries reference these
-- tables without ON DELETE actions; the checks are deferred, and the copied rows satisfy
-- them again before the migration commits.
PRAGMA defer_foreign_keys = ON;

CREATE TEMP TABLE _session_delegates AS SELECT * FROM session_delegates;
DROP TABLE session_delegates;
CREATE TABLE session_delegates (
    chain_id INTEGER NOT NULL CHECK (chain_id IN (11155111, 31337, 84532, 11155420, 421614)),
    owner BLOB NOT NULL CHECK (length(owner) = 20),
    signer BLOB NOT NULL CHECK (length(signer) = 20 AND signer <> owner),
    secret_ref TEXT NOT NULL UNIQUE CHECK (length(secret_ref) = 32),
    PRIMARY KEY (chain_id, owner),
    UNIQUE (chain_id, signer)
);
INSERT INTO session_delegates (chain_id, owner, signer, secret_ref)
    SELECT chain_id, owner, signer, secret_ref FROM temp._session_delegates;
DROP TABLE temp._session_delegates;

CREATE TEMP TABLE _grant_nonces AS SELECT * FROM grant_nonces;
DROP TABLE grant_nonces;
CREATE TABLE grant_nonces (
    chain_id INTEGER NOT NULL CHECK (chain_id IN (11155111, 31337, 84532, 11155420, 421614)),
    signer BLOB NOT NULL CHECK (length(signer) = 20),
    next_nonce BLOB NOT NULL CHECK (length(next_nonce) = 8),
    PRIMARY KEY (chain_id, signer)
);
INSERT INTO grant_nonces (chain_id, signer, next_nonce)
    SELECT chain_id, signer, next_nonce FROM temp._grant_nonces;
DROP TABLE temp._grant_nonces;

CREATE TEMP TABLE _grant_requests AS SELECT * FROM grant_requests;
DROP TABLE grant_requests;
CREATE TABLE grant_requests (
    operation_id TEXT PRIMARY KEY,
    chain_id INTEGER NOT NULL CHECK (chain_id IN (11155111, 31337, 84532, 11155420, 421614)),
    owner BLOB NOT NULL CHECK (length(owner) = 20),
    rpc_profile_id TEXT NOT NULL,
    rpc_profile_updated_at_ms INTEGER NOT NULL,
    expires_at_ms INTEGER NOT NULL,
    snapshot BLOB NOT NULL,
    result BLOB,
    status TEXT NOT NULL CHECK (status IN ('waiting', 'returned', 'rejected', 'error', 'verified'))
);
INSERT INTO grant_requests (operation_id, chain_id, owner, rpc_profile_id, rpc_profile_updated_at_ms, expires_at_ms, snapshot, result, status)
    SELECT operation_id, chain_id, owner, rpc_profile_id, rpc_profile_updated_at_ms, expires_at_ms, snapshot, result, status FROM temp._grant_requests;
DROP TABLE temp._grant_requests;
CREATE INDEX grant_requests_scope ON grant_requests(chain_id, owner, rpc_profile_id, rpc_profile_updated_at_ms);
