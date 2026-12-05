-- Trading (DA-21 Proposal, docs/design/trading-plan.md section 10).
-- Amounts and prices are decimal strings: amounts in integer base units,
-- prices as plain decimals of quote per base. Addresses and hashes are raw bytes.

CREATE TABLE trade_orders (
    id TEXT PRIMARY KEY,
    chain_id INTEGER NOT NULL CHECK (chain_id IN (31337, 11155111)),
    owner BLOB NOT NULL CHECK (length(owner) = 20),
    kind TEXT NOT NULL CHECK (kind IN ('limit', 'stop_loss', 'take_profit', 'dca')),
    asset_in TEXT NOT NULL CHECK (length(asset_in) BETWEEN 1 AND 16),
    asset_out TEXT NOT NULL CHECK (length(asset_out) BETWEEN 1 AND 16 AND asset_out <> asset_in),
    amount_in TEXT NOT NULL CHECK (amount_in GLOB '[1-9]*' AND amount_in NOT GLOB '*[^0-9]*'),
    price_base TEXT NOT NULL,
    price_quote TEXT NOT NULL,
    price_op TEXT NOT NULL CHECK (price_op IN ('', 'lte', 'gte')),
    price TEXT NOT NULL,
    floor_price TEXT NOT NULL DEFAULT '',
    period_s INTEGER NOT NULL DEFAULT 0 CHECK (period_s >= 0),
    fills_total INTEGER NOT NULL DEFAULT 1 CHECK (fills_total BETWEEN 1 AND 1000),
    fills_done INTEGER NOT NULL DEFAULT 0 CHECK (fills_done BETWEEN 0 AND fills_total),
    next_at_ms INTEGER NOT NULL DEFAULT 0,
    expires_at_ms INTEGER NOT NULL CHECK (expires_at_ms > 0),
    mode TEXT NOT NULL CHECK (mode IN ('wallet')),
    oco_group TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL CHECK (state IN ('armed', 'triggered', 'filling', 'filled', 'expired', 'cancelled', 'failed')),
    reason TEXT NOT NULL DEFAULT '',
    pending_op TEXT NOT NULL DEFAULT '',
    pending_tx BLOB CHECK (pending_tx IS NULL OR length(pending_tx) = 32),
    revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL
);

CREATE INDEX trade_orders_open ON trade_orders (chain_id, state);

CREATE TABLE trade_order_events (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    order_id TEXT NOT NULL REFERENCES trade_orders (id) ON DELETE CASCADE,
    revision INTEGER NOT NULL,
    from_state TEXT NOT NULL,
    to_state TEXT NOT NULL,
    reason TEXT NOT NULL,
    at_ms INTEGER NOT NULL
);

CREATE TABLE trade_fills (
    id TEXT PRIMARY KEY,
    order_id TEXT REFERENCES trade_orders (id) ON DELETE SET NULL,
    chain_id INTEGER NOT NULL CHECK (chain_id IN (31337, 11155111)),
    owner BLOB NOT NULL CHECK (length(owner) = 20),
    tx_hash BLOB NOT NULL CHECK (length(tx_hash) = 32),
    block_number INTEGER NOT NULL CHECK (block_number > 0),
    seq INTEGER NOT NULL,
    pool BLOB NOT NULL CHECK (length(pool) = 20),
    asset_in TEXT NOT NULL,
    amount_in TEXT NOT NULL CHECK (amount_in GLOB '[1-9]*' AND amount_in NOT GLOB '*[^0-9]*'),
    asset_out TEXT NOT NULL CHECK (asset_out <> asset_in),
    amount_out TEXT NOT NULL CHECK (amount_out GLOB '[1-9]*' AND amount_out NOT GLOB '*[^0-9]*'),
    fee_wei TEXT NOT NULL CHECK (fee_wei GLOB '[0-9]*' AND fee_wei NOT GLOB '*[^0-9]*'),
    created_at_ms INTEGER NOT NULL,
    UNIQUE (chain_id, tx_hash)
);

CREATE INDEX trade_fills_owner ON trade_fills (chain_id, owner, seq);
