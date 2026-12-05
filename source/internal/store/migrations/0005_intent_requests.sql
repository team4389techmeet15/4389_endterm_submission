CREATE TABLE intent_requests (
    turn_id TEXT PRIMARY KEY REFERENCES turns(id) ON DELETE CASCADE,
    snapshot BLOB NOT NULL,
    evidence BLOB NOT NULL CHECK (length(evidence) = 32),
    discarded INTEGER NOT NULL DEFAULT 0 CHECK (discarded IN (0, 1))
);
