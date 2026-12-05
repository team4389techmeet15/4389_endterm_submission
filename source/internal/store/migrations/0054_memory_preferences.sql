-- Memory stage 1: preferences the user saved, read by every later turn's [Environment] block
-- and by memory_recall. One row. A NULL value is not set. Values come from closed lists in
-- Go: default_asset is a token symbol, reply_length is short or normal. source says where the
-- latest change came from: the Memory screen (settings) or a confirmed card in a chat (chat).
CREATE TABLE IF NOT EXISTS memory_preferences (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    default_asset TEXT CHECK (default_asset IS NULL OR (length(default_asset) BETWEEN 1 AND 16 AND default_asset NOT GLOB '*[^A-Za-z0-9]*')),
    default_asset_updated_ms INTEGER,
    reply_length TEXT CHECK (reply_length IS NULL OR reply_length IN ('short', 'normal')),
    reply_length_updated_ms INTEGER,
    source TEXT NOT NULL DEFAULT 'settings' CHECK (source IN ('settings', 'chat')),
    updated_at_ms INTEGER NOT NULL
);

-- A payment asset per saved contact: the asset Verity pays that contact in unless the user
-- names another. entity_id is the contact's global entity, so deleting the contact deletes
-- its row. The asset is a token symbol from a closed list in Go; source is as above.
CREATE TABLE IF NOT EXISTS memory_contact_assets (
    entity_id TEXT PRIMARY KEY REFERENCES global_entities(id) ON DELETE CASCADE,
    asset TEXT NOT NULL CHECK (length(asset) BETWEEN 1 AND 16 AND asset NOT GLOB '*[^A-Za-z0-9]*'),
    source TEXT NOT NULL CHECK (source IN ('settings', 'chat')),
    updated_at_ms INTEGER NOT NULL
);
