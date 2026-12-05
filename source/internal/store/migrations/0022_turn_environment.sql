-- environment is the [Environment] block that Go built for the turn's trigger and sent after
-- the screened user text. Replay sends it again with the same bytes. It is NULL for a turn
-- recorded before the block was stored.
ALTER TABLE turns ADD COLUMN environment TEXT;
