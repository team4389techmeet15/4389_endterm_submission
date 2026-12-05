-- An x402 payment names the set of facilitators that may redeem it (DA-51), as MetaMask's
-- extra.facilitatorAddresses does. facilitator holds 1 to 8 checksummed addresses,
-- ascending and comma-separated: a comma at every 43rd character and nowhere else.
CREATE TABLE x402_payments_new (
    id TEXT PRIMARY KEY CHECK (length(id) BETWEEN 1 AND 64),
    kind TEXT NOT NULL CHECK (kind IN ('fetch', 'search', 'model')),
    resource_origin TEXT NOT NULL CHECK (length(resource_origin) BETWEEN 1 AND 300),
    chain_id INTEGER NOT NULL CHECK (chain_id > 0),
    asset TEXT NOT NULL CHECK (length(asset) = 42),
    asset_symbol TEXT NOT NULL CHECK (length(asset_symbol) BETWEEN 1 AND 16),
    amount TEXT NOT NULL CHECK (length(amount) BETWEEN 1 AND 78),
    pay_to TEXT NOT NULL CHECK (length(pay_to) = 42),
    facilitator TEXT NOT NULL CHECK (length(facilitator) BETWEEN 42 AND 343 AND (length(facilitator) + 1) % 43 = 0
        AND length(replace(facilitator, ',', '')) * 43 = (length(facilitator) + 1) * 42
        AND substr(facilitator, 43, 1) IN (',', '') AND substr(facilitator, 86, 1) IN (',', '') AND substr(facilitator, 129, 1) IN (',', '') AND substr(facilitator, 172, 1) IN (',', '') AND substr(facilitator, 215, 1) IN (',', '') AND substr(facilitator, 258, 1) IN (',', '') AND substr(facilitator, 301, 1) IN (',', '')),
    grant_id TEXT NOT NULL CHECK (length(grant_id) BETWEEN 1 AND 128),
    delegator TEXT NOT NULL CHECK (length(delegator) = 42),
    session TEXT NOT NULL CHECK (length(session) = 42),
    redelegation_hash TEXT NOT NULL CHECK (length(redelegation_hash) = 66),
    expiry INTEGER NOT NULL CHECK (expiry > 0),
    confirmed INTEGER NOT NULL CHECK (confirmed IN (0, 1)),
    status TEXT NOT NULL CHECK (status IN ('signed', 'settled', 'failed')),
    settlement_tx TEXT NOT NULL DEFAULT '' CHECK (settlement_tx = '' OR length(settlement_tx) = 66),
    error_reason TEXT NOT NULL DEFAULT '' CHECK (length(error_reason) <= 64),
    created_at_ms INTEGER NOT NULL CHECK (created_at_ms > 0),
    updated_at_ms INTEGER NOT NULL CHECK (updated_at_ms > 0),
    authorized_block INTEGER NOT NULL DEFAULT 0,
    settlement_block INTEGER NOT NULL DEFAULT 0,
    merchant_status TEXT NOT NULL DEFAULT '',
    reconcile_at_ms INTEGER NOT NULL DEFAULT 0,
    scan_from_block INTEGER NOT NULL DEFAULT 0,
    scan_complete INTEGER NOT NULL DEFAULT 0
);

INSERT INTO x402_payments_new SELECT
    id, kind, resource_origin, chain_id, asset, asset_symbol, amount, pay_to, facilitator, grant_id,
    delegator, session, redelegation_hash, expiry, confirmed, status, settlement_tx, error_reason,
    created_at_ms, updated_at_ms, authorized_block, settlement_block, merchant_status,
    reconcile_at_ms, scan_from_block, scan_complete
FROM x402_payments;

DROP TABLE x402_payments;

ALTER TABLE x402_payments_new RENAME TO x402_payments;

CREATE INDEX IF NOT EXISTS idx_x402_payments_created ON x402_payments (created_at_ms);
CREATE INDEX x402_pending ON x402_payments (chain_id, delegator, status, scan_complete, reconcile_at_ms);

CREATE TABLE x402_consents_new (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK (kind IN ('fetch', 'search', 'model')),
    destination TEXT NOT NULL,
    chain_id INTEGER NOT NULL CHECK (chain_id > 0),
    asset TEXT NOT NULL CHECK (length(asset) = 42),
    pay_to TEXT NOT NULL CHECK (length(pay_to) = 42),
    facilitator TEXT NOT NULL CHECK (length(facilitator) BETWEEN 42 AND 343 AND (length(facilitator) + 1) % 43 = 0
        AND length(replace(facilitator, ',', '')) * 43 = (length(facilitator) + 1) * 42
        AND substr(facilitator, 43, 1) IN (',', '') AND substr(facilitator, 86, 1) IN (',', '') AND substr(facilitator, 129, 1) IN (',', '') AND substr(facilitator, 172, 1) IN (',', '') AND substr(facilitator, 215, 1) IN (',', '') AND substr(facilitator, 258, 1) IN (',', '') AND substr(facilitator, 301, 1) IN (',', '')),
    grant_id TEXT NOT NULL,
    delegator TEXT NOT NULL CHECK (length(delegator) = 42),
    UNIQUE (kind, destination, chain_id, asset, pay_to, facilitator, grant_id, delegator)
);

INSERT INTO x402_consents_new SELECT
    id, kind, destination, chain_id, asset, pay_to, facilitator, grant_id, delegator
FROM x402_consents;

DROP TABLE x402_consents;

ALTER TABLE x402_consents_new RENAME TO x402_consents;
