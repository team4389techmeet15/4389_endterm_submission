CREATE TABLE egress_attempts_new (
    attempt_id TEXT PRIMARY KEY,
    purpose TEXT NOT NULL CHECK (length(purpose) > 0),
    destination_label TEXT NOT NULL,
    correlation_id TEXT NOT NULL,
    started_at_ms INTEGER NOT NULL,
    completed_at_ms INTEGER,
    outcome TEXT NOT NULL CHECK (outcome IN ('started', 'ok', 'failed', 'canceled', 'timeout'))
);

INSERT INTO egress_attempts_new (
    attempt_id, purpose, destination_label, correlation_id, started_at_ms, completed_at_ms, outcome
)
SELECT
    attempt_id, purpose, destination_label, correlation_id, started_at_ms, completed_at_ms, outcome
FROM egress_attempts;

DROP TABLE egress_attempts;

ALTER TABLE egress_attempts_new RENAME TO egress_attempts;

CREATE INDEX IF NOT EXISTS idx_egress_attempts_started_at
    ON egress_attempts (started_at_ms DESC);

CREATE INDEX IF NOT EXISTS idx_egress_attempts_correlation
    ON egress_attempts (correlation_id);

ALTER TABLE settings ADD COLUMN tor_socks_addr TEXT NOT NULL DEFAULT '';

UPDATE settings SET settings_version = 2 WHERE id = 1 AND settings_version < 2;
