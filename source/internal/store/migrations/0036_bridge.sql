CREATE TABLE bridge_transfers (
 operation TEXT PRIMARY KEY, owner TEXT NOT NULL,
 dest_chain INTEGER NOT NULL CHECK (dest_chain IN (84532, 11155420)),
 amount TEXT NOT NULL, dest_balance_before TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL, tx_hash TEXT NOT NULL DEFAULT '', sent_at_ms INTEGER NOT NULL DEFAULT 0,
 calldata TEXT NOT NULL DEFAULT '', tx_value TEXT NOT NULL DEFAULT '',
 asset TEXT NOT NULL DEFAULT 'ETH', min_receive TEXT NOT NULL DEFAULT ''
);
CREATE INDEX bridge_owner ON bridge_transfers(owner);

