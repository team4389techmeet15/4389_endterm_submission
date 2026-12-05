-- Record why a GMX wallet signature failed: the wallet's own error code and
-- message are shown in chat and kept next to the order.
ALTER TABLE gmx_orders ADD COLUMN error_code TEXT NOT NULL DEFAULT '';
ALTER TABLE gmx_orders ADD COLUMN error_message TEXT NOT NULL DEFAULT '';
