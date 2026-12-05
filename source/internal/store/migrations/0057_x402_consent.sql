CREATE TABLE x402_consents (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK (kind IN ('fetch', 'search', 'model')),
    destination TEXT NOT NULL,
    chain_id INTEGER NOT NULL CHECK (chain_id > 0),
    asset TEXT NOT NULL CHECK (length(asset) = 42),
    pay_to TEXT NOT NULL CHECK (length(pay_to) = 42),
    facilitator TEXT NOT NULL CHECK (length(facilitator) = 42),
    grant_id TEXT NOT NULL,
    delegator TEXT NOT NULL CHECK (length(delegator) = 42),
    UNIQUE (kind, destination, chain_id, asset, pay_to, facilitator, grant_id, delegator)
);

ALTER TABLE x402_payments ADD COLUMN authorized_block INTEGER NOT NULL DEFAULT 0;
ALTER TABLE x402_payments ADD COLUMN settlement_block INTEGER NOT NULL DEFAULT 0;
ALTER TABLE x402_payments ADD COLUMN merchant_status TEXT NOT NULL DEFAULT '';

ALTER TABLE x402_payments ADD COLUMN reconcile_at_ms INTEGER NOT NULL DEFAULT 0;
ALTER TABLE x402_payments ADD COLUMN scan_from_block INTEGER NOT NULL DEFAULT 0;
ALTER TABLE x402_payments ADD COLUMN scan_complete INTEGER NOT NULL DEFAULT 0;
CREATE INDEX x402_pending ON x402_payments (chain_id, delegator, status, scan_complete, reconcile_at_ms);
