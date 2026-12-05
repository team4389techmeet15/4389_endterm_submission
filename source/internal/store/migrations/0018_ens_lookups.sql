-- One row per ENS name that a chat turn resolved before the model saw the turn: the
-- address it pointed to on the active network at the head the lookup read, and whether
-- that address names it back. The review and the dispatch resolve the name again.
CREATE TABLE ens_lookups (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    turn_seq INTEGER NOT NULL CHECK (turn_seq >= 0),
    name TEXT NOT NULL CHECK (length(name) BETWEEN 5 AND 255),
    address BLOB NOT NULL CHECK (length(address) = 20),
    chain_id INTEGER NOT NULL CHECK (chain_id > 0),
    block_number INTEGER NOT NULL CHECK (block_number >= 0),
    points_back INTEGER NOT NULL CHECK (points_back IN (0, 1)),
    resolved_at_ms INTEGER NOT NULL CHECK (resolved_at_ms > 0)
);

CREATE INDEX idx_ens_lookups_conversation ON ens_lookups (conversation_id, name, id);
