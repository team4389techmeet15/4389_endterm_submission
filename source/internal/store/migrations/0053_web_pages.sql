-- Web pages and search results that a turn read, stored whole so the model reads them on
-- demand (web_read_page) instead of carrying them in the prompt. n numbers the pages of one
-- conversation from 1 and is the N of the model's [PAGE_N] handle, so a handle never names a
-- page of another conversation. blocks_json is the JSON array of the page's blocks
-- ({"h": heading level or absent, "t": text}) after the privacy screen. source_ref is the URL
-- handle the page came from, or '' for a search. Only Go writes these rows; saving a page
-- deletes the conversation's pages older than its 10 newest (store.KeepWebPages), except the
-- saving turn's own, and the app reads a page for 24 hours after created_ms.
CREATE TABLE IF NOT EXISTS web_pages (
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    n INTEGER NOT NULL CHECK (n >= 1),
    turn_id TEXT NOT NULL REFERENCES turns(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('page', 'search')),
    source_ref TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    blocks_json TEXT NOT NULL CHECK (json_valid(blocks_json) AND json_type(blocks_json) = 'array'),
    text_bytes INTEGER NOT NULL CHECK (text_bytes >= 0),
    truncated INTEGER NOT NULL DEFAULT 0 CHECK (truncated IN (0, 1)),
    created_ms INTEGER NOT NULL,
    PRIMARY KEY (conversation_id, n)
);

CREATE INDEX IF NOT EXISTS idx_web_pages_turn ON web_pages (turn_id);
