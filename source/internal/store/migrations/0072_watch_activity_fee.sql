-- The network fee of a transaction the wallet sent, in wei, from its receipt's gas used
-- times its effective gas price. Empty when the receipt did not say.
ALTER TABLE watch_activity ADD COLUMN fee_wei TEXT NOT NULL DEFAULT '';
