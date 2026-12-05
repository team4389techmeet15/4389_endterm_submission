-- Contract watcher (DA-99): scan cursors, local alerts, code baselines and rule state.
-- Alerts stay on this computer. A venue is held while it has an unacknowledged alert
-- with that hold_venue, so the hold has one source of truth.

CREATE TABLE watch_cursors (
  chain_id   INTEGER NOT NULL,
  rule_id    TEXT    NOT NULL,
  owner      TEXT    NOT NULL,
  next_block INTEGER NOT NULL,
  last_hash  TEXT    NOT NULL DEFAULT '',
  last_error TEXT    NOT NULL DEFAULT '',
  updated_ms INTEGER NOT NULL,
  PRIMARY KEY (chain_id, rule_id, owner)
);

CREATE TABLE watch_alerts (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  dedupe_key TEXT    NOT NULL UNIQUE,
  chain_id   INTEGER NOT NULL,
  owner      TEXT    NOT NULL,
  rule_id    TEXT    NOT NULL,
  kind       TEXT    NOT NULL,
  severity   TEXT    NOT NULL CHECK (severity IN ('info','warning','critical')),
  subject    TEXT    NOT NULL,
  block      INTEGER NOT NULL,
  tx_hash    TEXT    NOT NULL DEFAULT '',
  message    TEXT    NOT NULL,
  hold_venue TEXT    NOT NULL DEFAULT '',
  detail     TEXT    NOT NULL DEFAULT '',
  created_ms INTEGER NOT NULL,
  acked_ms   INTEGER
);
CREATE INDEX watch_alerts_open ON watch_alerts(owner, acked_ms);

CREATE TABLE watch_baselines (
  chain_id       INTEGER NOT NULL,
  address        TEXT    NOT NULL,
  code_hash      TEXT    NOT NULL,
  impl           TEXT    NOT NULL DEFAULT '',
  admin          TEXT    NOT NULL DEFAULT '',
  beacon         TEXT    NOT NULL DEFAULT '',
  recorded_block INTEGER NOT NULL,
  PRIMARY KEY (chain_id, address)
);

CREATE TABLE watch_state (
  owner      TEXT    NOT NULL,
  key        TEXT    NOT NULL,
  value      TEXT    NOT NULL,
  updated_ms INTEGER NOT NULL,
  PRIMARY KEY (owner, key)
);
