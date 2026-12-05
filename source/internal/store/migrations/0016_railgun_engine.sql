-- Railgun engine state (DA-52).
-- spending_public_key is the BabyJubJub public key the engine derived once (128 hex).
-- balances_json holds the last balances the engine reported, with synced_at_ms.
ALTER TABLE railgun_wallets ADD COLUMN spending_public_key TEXT NOT NULL DEFAULT ''
    CHECK (spending_public_key = '' OR length(spending_public_key) = 128);
ALTER TABLE railgun_wallets ADD COLUMN balances_json TEXT NOT NULL DEFAULT '';
ALTER TABLE railgun_wallets ADD COLUMN synced_at_ms INTEGER NOT NULL DEFAULT 0;

-- poi_url is the Proof of Innocence aggregator; empty until the user sets one.
-- indexer_enabled lets the engine use the Railgun event indexer for fast sync.
CREATE TABLE IF NOT EXISTS railgun_settings (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    poi_url TEXT NOT NULL DEFAULT '' CHECK (length(poi_url) <= 512),
    indexer_enabled INTEGER NOT NULL DEFAULT 0 CHECK (indexer_enabled IN (0, 1))
);

INSERT OR IGNORE INTO railgun_settings (id) VALUES (1);
