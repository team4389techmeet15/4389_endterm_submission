ALTER TABLE execution_config ADD COLUMN swap_route TEXT NOT NULL DEFAULT 'uniswap_v2';
-- Before this column, a set Fynd URL meant swaps went through Fynd.
UPDATE execution_config SET swap_route = 'fynd' WHERE fynd_url != '';
