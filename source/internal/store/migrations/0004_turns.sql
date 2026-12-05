CREATE TABLE IF NOT EXISTS turns (
    id TEXT PRIMARY KEY,
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    user_message_id INTEGER NOT NULL,
    assistant_message_id INTEGER NOT NULL,
    turn_seq INTEGER NOT NULL CHECK (turn_seq >= 1),
    state TEXT NOT NULL CHECK (state IN ('running', 'awaiting_user', 'answered', 'proposed', 'refused', 'stopped', 'failed', 'interrupted')),
    config_hash TEXT NOT NULL,
    screened_user_text TEXT NOT NULL,
    tainted INTEGER NOT NULL DEFAULT 0 CHECK (tainted IN (0, 1)),
    question_json TEXT,
    outcome_json TEXT,
    outcome_code TEXT NOT NULL DEFAULT '',
    model_calls INTEGER NOT NULL DEFAULT 0 CHECK (model_calls >= 0),
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_turns_conversation_seq
    ON turns (conversation_id, turn_seq);

CREATE TABLE IF NOT EXISTS turn_steps (
    turn_id TEXT NOT NULL REFERENCES turns(id) ON DELETE CASCADE,
    n INTEGER NOT NULL CHECK (n >= 1),
    kind TEXT NOT NULL CHECK (kind IN ('model', 'tool', 'pause', 'repair')),
    tool TEXT NOT NULL DEFAULT '',
    call_id TEXT NOT NULL DEFAULT '',
    args_json TEXT,
    result_json TEXT,
    outcome TEXT NOT NULL DEFAULT '',
    code TEXT NOT NULL DEFAULT '',
    prompt_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    dropped INTEGER NOT NULL DEFAULT 0 CHECK (dropped >= 0),
    started_ms INTEGER NOT NULL,
    ended_ms INTEGER,
    PRIMARY KEY (turn_id, n)
);
