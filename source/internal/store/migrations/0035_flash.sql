CREATE TABLE flash_runs (
 operation TEXT PRIMARY KEY,
 owner TEXT NOT NULL,
 kind TEXT NOT NULL CHECK (kind IN ('deploy', 'arb')),
 source TEXT NOT NULL DEFAULT '' CHECK (source IN ('', 'balancer', 'uniswap')),
 loan_fee_tier INTEGER NOT NULL DEFAULT 0,
 loan_fee TEXT NOT NULL DEFAULT '', token TEXT NOT NULL DEFAULT '', amount TEXT NOT NULL DEFAULT '',
 buy_fee INTEGER NOT NULL DEFAULT 0, sell_fee INTEGER NOT NULL DEFAULT 0,
 min_profit TEXT NOT NULL DEFAULT '', quoted_profit TEXT NOT NULL DEFAULT '', realized_profit TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL, tx_hash TEXT NOT NULL DEFAULT '',
 receiver TEXT NOT NULL DEFAULT '', calldata TEXT NOT NULL DEFAULT ''
);
CREATE INDEX flash_owner ON flash_runs(owner);

