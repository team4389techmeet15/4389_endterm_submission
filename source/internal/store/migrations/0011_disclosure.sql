ALTER TABLE egress_attempts ADD COLUMN scope TEXT
    CHECK (scope IS NULL OR length(scope) BETWEEN 1 AND 64);

ALTER TABLE egress_attempts ADD COLUMN party TEXT
    CHECK (party IS NULL OR party IN ('local', 'remote', 'forwarding'));

ALTER TABLE egress_attempts ADD COLUMN request_bytes INTEGER
    CHECK (request_bytes IS NULL OR request_bytes >= 0);

ALTER TABLE egress_attempts ADD COLUMN summary TEXT
    CHECK (summary IS NULL OR (length(summary) <= 4096 AND json_valid(summary)));

CREATE INDEX IF NOT EXISTS idx_egress_attempts_scope
    ON egress_attempts (scope, started_at_ms)
    WHERE scope IS NOT NULL;

CREATE TABLE mandate_entries (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    turn_id TEXT REFERENCES turns(id) ON DELETE CASCADE,
    grant_operation_id TEXT REFERENCES grant_requests(operation_id),
    kind TEXT NOT NULL CHECK (kind IN ('asked', 'approved', 'signed')),
    action_id TEXT NOT NULL CHECK (length(action_id) BETWEEN 1 AND 64),
    hash BLOB NOT NULL CHECK (length(hash) = 32),
    body TEXT NOT NULL CHECK (length(body) <= 32768 AND json_valid(body)),
    created_at_ms INTEGER NOT NULL,
    CHECK ((turn_id IS NULL) <> (grant_operation_id IS NULL)),
    UNIQUE (turn_id, hash),
    UNIQUE (grant_operation_id, hash)
);

CREATE INDEX IF NOT EXISTS idx_mandate_entries_action
    ON mandate_entries (action_id, kind);

CREATE INDEX IF NOT EXISTS idx_mandate_entries_hash
    ON mandate_entries (hash);
