-- Per-order slippage tolerance (docs/reference/SLIPPAGE-HANDLING.md).
-- Basis points of the live quote the user allows the fill to fall below:
-- 1 (0.01%) to 500 (5%), with 50 (0.5%) as the default for existing orders.
-- Zero is kept as "use the app default" for rows written before this column
-- had a value; the app always stores an explicit value.
ALTER TABLE trade_orders ADD COLUMN slippage_bps INTEGER NOT NULL DEFAULT 50
    CHECK (slippage_bps BETWEEN 0 AND 500);
