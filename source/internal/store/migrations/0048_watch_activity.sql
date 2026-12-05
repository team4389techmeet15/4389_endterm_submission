-- Contract watcher activity (DA-99): every transaction and token movement of the user's
-- wallet the watcher reads, on Ethereum Sepolia and Arbitrum Sepolia. log_index is -1 for
-- a transaction itself.
CREATE TABLE watch_activity (
 id INTEGER PRIMARY KEY,
 chain_id INTEGER NOT NULL,
 owner TEXT NOT NULL,
 block INTEGER NOT NULL,
 tx_hash TEXT NOT NULL,
 log_index INTEGER NOT NULL,
 kind TEXT NOT NULL CHECK (kind IN ('tx_sent','tx_received','token_received','token_sent','approval','event')),
 counterparty TEXT NOT NULL DEFAULT '',
 label TEXT NOT NULL DEFAULT '',
 token TEXT NOT NULL DEFAULT '',
 symbol TEXT NOT NULL DEFAULT '',
 decimals INTEGER NOT NULL DEFAULT 18,
 amount TEXT NOT NULL DEFAULT '0',
 ok INTEGER NOT NULL DEFAULT 1,
 flag TEXT NOT NULL DEFAULT '',
 created_ms INTEGER NOT NULL,
 UNIQUE(chain_id, owner, tx_hash, log_index)
);
CREATE INDEX watch_activity_owner_block ON watch_activity(owner, block DESC);
