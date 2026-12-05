-- DA-28 adds Arbitrum Sepolia (421614) to bridge_transfers. SQLite cannot
-- alter a CHECK constraint, so the table is rebuilt with every 0011 column.
CREATE TABLE bridge_transfers_new (
 operation TEXT PRIMARY KEY, owner TEXT NOT NULL,
 dest_chain INTEGER NOT NULL CHECK (dest_chain IN (84532, 11155420, 421614)),
 amount TEXT NOT NULL, dest_balance_before TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL, tx_hash TEXT NOT NULL DEFAULT '', sent_at_ms INTEGER NOT NULL DEFAULT 0,
 calldata TEXT NOT NULL DEFAULT '', tx_value TEXT NOT NULL DEFAULT '',
 asset TEXT NOT NULL DEFAULT 'ETH', min_receive TEXT NOT NULL DEFAULT ''
);
INSERT INTO bridge_transfers_new (operation, owner, dest_chain, amount, dest_balance_before, status, tx_hash, sent_at_ms, calldata, tx_value, asset, min_receive)
    SELECT operation, owner, dest_chain, amount, dest_balance_before, status, tx_hash, sent_at_ms, calldata, tx_value, asset, min_receive FROM bridge_transfers;
DROP TABLE bridge_transfers;
ALTER TABLE bridge_transfers_new RENAME TO bridge_transfers;
CREATE INDEX IF NOT EXISTS bridge_owner ON bridge_transfers(owner);
