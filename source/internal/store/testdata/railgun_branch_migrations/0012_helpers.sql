-- Background helpers the app runs through launchd (DA-22).
ALTER TABLE execution_config ADD COLUMN tor_bundled INTEGER NOT NULL DEFAULT 0;
ALTER TABLE execution_config ADD COLUMN anvil_bundled INTEGER NOT NULL DEFAULT 0;
ALTER TABLE execution_config ADD COLUMN helios_enabled INTEGER NOT NULL DEFAULT 0;
ALTER TABLE execution_config ADD COLUMN helios_consensus_url TEXT NOT NULL DEFAULT '';
-- Swaps go through the Uniswap V2 router only: the Fynd route (0010, 0011)
-- is removed.
ALTER TABLE execution_config DROP COLUMN fynd_url;
ALTER TABLE execution_config DROP COLUMN swap_route;
