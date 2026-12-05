-- Expected payments for the contract watcher: the user says a payment is coming, and the
-- watcher alerts when matching transfers arrive, or when a deadline passes without them.
-- amount is a decimal in the token's units ('' means any amount); received is in base
-- units with decimals, set by the first matching transfer. token is '' for native ETH.
CREATE TABLE watch_expectations (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 chain_id INTEGER NOT NULL,
 owner TEXT NOT NULL,
 token TEXT NOT NULL DEFAULT '',
 symbol TEXT NOT NULL,
 amount TEXT NOT NULL DEFAULT '',
 sender TEXT NOT NULL DEFAULT '',
 note TEXT NOT NULL DEFAULT '',
 from_block INTEGER NOT NULL DEFAULT 0,
 received TEXT NOT NULL DEFAULT '0',
 decimals INTEGER NOT NULL DEFAULT 0,
 status TEXT NOT NULL CHECK (status IN ('open','met','overdue','cancelled')),
 deadline_ms INTEGER NOT NULL DEFAULT 0,
 met_tx TEXT NOT NULL DEFAULT '',
 created_ms INTEGER NOT NULL,
 closed_ms INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX watch_expectations_open ON watch_expectations(owner, chain_id, status);
