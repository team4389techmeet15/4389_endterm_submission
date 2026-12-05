CREATE TABLE gmx_orders (
 operation TEXT PRIMARY KEY,
 owner TEXT NOT NULL,
 order_key TEXT NOT NULL DEFAULT '',
 market TEXT NOT NULL,
 kind TEXT NOT NULL CHECK (kind IN ('increase','decrease','stop_loss','take_profit','cancel')),
 is_long INTEGER NOT NULL,
 collateral_wei TEXT NOT NULL DEFAULT '',
 size_usd TEXT NOT NULL DEFAULT '',
 acceptable_price TEXT NOT NULL DEFAULT '',
 execution_fee_wei TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL,
 tx_hash TEXT NOT NULL DEFAULT '',
 calldata TEXT NOT NULL DEFAULT '',
 tx_value TEXT NOT NULL DEFAULT ''
);
CREATE INDEX gmx_orders_owner_status ON gmx_orders(owner,status);
