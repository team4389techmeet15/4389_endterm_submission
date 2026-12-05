-- The flight recorder. These tables hold structural data only: IDs, codes and values from
-- closed lists in Go, counters, durations, byte counts, and static configuration strings.
-- No text from a user, a model, a provider, a web page or a contract is stored here.
-- NULL means the value was not measured or not reported; 0 is a measured zero.
CREATE TABLE config_snapshots (
    config_hash TEXT PRIMARY KEY CHECK (length(config_hash) = 64),
    system_prompt TEXT NOT NULL,
    catalog_json TEXT NOT NULL CHECK (json_valid(catalog_json)),
    wire TEXT NOT NULL CHECK (wire IN ('native', 'json_fallback')),
    destination_fingerprint TEXT NOT NULL,
    model_id TEXT NOT NULL,
    created_at_ms INTEGER NOT NULL
);

CREATE TABLE turn_diagnostics (
    turn_id TEXT PRIMARY KEY REFERENCES turns(id) ON DELETE CASCADE,
    trigger_kind TEXT NOT NULL CHECK (trigger_kind IN ('user', 'answer', 'event')),
    privacy_mode TEXT NOT NULL CHECK (privacy_mode IN ('hosted_strict', 'local_standard', 'local_strict')),
    profile_name TEXT NOT NULL,
    build_revision TEXT NOT NULL DEFAULT '',
    stream INTEGER NOT NULL CHECK (stream IN (0, 1)),
    explain_only INTEGER NOT NULL CHECK (explain_only IN (0, 1)),
    max_model_steps INTEGER NOT NULL,
    max_tool_calls INTEGER NOT NULL,
    max_calls_per_step INTEGER NOT NULL,
    ingress_ms INTEGER,
    screen_ms INTEGER,
    probe_count_end INTEGER
);

CREATE TABLE step_diagnostics (
    turn_id TEXT NOT NULL,
    n INTEGER NOT NULL,
    ttft_ms INTEGER,
    retry_count INTEGER,
    finish_reason TEXT CHECK (finish_reason IS NULL OR finish_reason IN ('stop', 'length', 'tool_calls', 'content_filter', 'other')),
    cache_read_tokens INTEGER,
    request_bytes INTEGER,
    request_digest TEXT CHECK (request_digest IS NULL OR length(request_digest) = 64),
    prefix_reused_bytes INTEGER,
    prefix_break_index INTEGER,
    budget_notice INTEGER CHECK (budget_notice IS NULL OR budget_notice IN (0, 1)),
    policy_trace_json TEXT CHECK (policy_trace_json IS NULL OR (length(policy_trace_json) <= 4096 AND json_valid(policy_trace_json))),
    PRIMARY KEY (turn_id, n),
    FOREIGN KEY (turn_id, n) REFERENCES turn_steps(turn_id, n) ON DELETE CASCADE
);
