-- x402 payments the local delegate authorized through a redelegation (DA-51).
-- status 'signed' means the PAYMENT-SIGNATURE was sent and no settlement is known yet.
CREATE TABLE IF NOT EXISTS x402_payments (
    id TEXT PRIMARY KEY CHECK (length(id) BETWEEN 1 AND 64),
    kind TEXT NOT NULL CHECK (kind IN ('fetch', 'search', 'model')),
    resource_origin TEXT NOT NULL CHECK (length(resource_origin) BETWEEN 1 AND 300),
    chain_id INTEGER NOT NULL CHECK (chain_id > 0),
    asset TEXT NOT NULL CHECK (length(asset) = 42),
    asset_symbol TEXT NOT NULL CHECK (length(asset_symbol) BETWEEN 1 AND 16),
    amount TEXT NOT NULL CHECK (length(amount) BETWEEN 1 AND 78),
    pay_to TEXT NOT NULL CHECK (length(pay_to) = 42),
    facilitator TEXT NOT NULL CHECK (length(facilitator) = 42),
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
    updated_at_ms INTEGER NOT NULL CHECK (updated_at_ms > 0)
);

CREATE INDEX IF NOT EXISTS idx_x402_payments_created ON x402_payments (created_at_ms);
