-- A question that an ask_user call left for the user (spec 9). call_id names the call in
-- its turn. choices_json holds the options as Go built them, each a token for the model and
-- a label for the screen, and answer_json the user's answer; both stay on this Mac, and the
-- model reads only the call's stored result. scope_json is the request scope of the turn
-- that asked, which the answer turn continues.
CREATE TABLE turn_questions (
    id TEXT PRIMARY KEY,
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    turn_id TEXT NOT NULL REFERENCES turns(id) ON DELETE CASCADE,
    call_id TEXT NOT NULL CHECK (length(call_id) > 0),
    kind TEXT NOT NULL CHECK (kind IN ('choice', 'confirm', 'value')),
    value_type TEXT NOT NULL DEFAULT '' CHECK (value_type IN ('', 'address', 'name', 'amount', 'text')),
    question TEXT NOT NULL CHECK (length(question) > 0),
    choices_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(choices_json)),
    scope_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(scope_json)),
    status TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'answered', 'declined', 'superseded')),
    answer_json TEXT CHECK (answer_json IS NULL OR json_valid(answer_json)),
    created_at_ms INTEGER NOT NULL,
    resolved_at_ms INTEGER,
    CHECK ((status = 'open') = (resolved_at_ms IS NULL)),
    CHECK ((kind = 'value') = (value_type <> '')),
    UNIQUE (turn_id, call_id)
);

CREATE INDEX turn_questions_conversation ON turn_questions (conversation_id, created_at_ms);

-- A conversation has at most one open question.
CREATE UNIQUE INDEX turn_questions_one_open ON turn_questions (conversation_id) WHERE status = 'open';

-- A question closes once: a closed row never changes.
CREATE TRIGGER turn_questions_close_once BEFORE UPDATE ON turn_questions
WHEN OLD.status <> 'open'
BEGIN
    SELECT RAISE(ABORT, 'turn question already closed');
END;

-- A stored call result is written once and never changed (spec 12.1). The call of an open
-- question has no result until the question closes.
CREATE TRIGGER turn_steps_result_write_once BEFORE UPDATE OF result_json ON turn_steps
WHEN OLD.result_json IS NOT NULL AND NEW.result_json IS NOT OLD.result_json
BEGIN
    SELECT RAISE(ABORT, 'turn step result already written');
END;

-- A lifecycle fact that Go recorded in a conversation (spec 11.4). subject_id names what
-- the event is about, such as a draft or a payment, so one fact is recorded once.
-- model_text is what a model reads and display_text what the screen shows. after_turn_seq is
-- the highest turn_seq of the conversation when the row was written: the event travels with
-- the first turn after it, and rows keep their insert order (rowid) within it.
CREATE TABLE conversation_events (
    id TEXT PRIMARY KEY,
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('draft_created', 'draft_discarded', 'draft_expired', 'approved', 'not_sent',
        'submitted', 'confirmed', 'reverted', 'replaced', 'dropped')),
    subject_id TEXT NOT NULL CHECK (length(subject_id) > 0),
    payload_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(payload_json)),
    model_text TEXT NOT NULL,
    display_text TEXT NOT NULL,
    after_turn_seq INTEGER NOT NULL CHECK (after_turn_seq >= 0),
    follow_up_state TEXT NOT NULL DEFAULT 'none' CHECK (follow_up_state IN ('none', 'pending', 'running', 'done', 'skipped')),
    follow_up_turn_id TEXT REFERENCES turns(id) ON DELETE CASCADE,
    created_at_ms INTEGER NOT NULL,
    CHECK (follow_up_state = 'skipped'
        OR (follow_up_state IN ('none', 'pending')) = (follow_up_turn_id IS NULL)),
    UNIQUE (conversation_id, kind, subject_id)
);

CREATE INDEX conversation_events_conversation ON conversation_events (conversation_id, after_turn_seq);

CREATE INDEX conversation_events_follow_up ON conversation_events (follow_up_state)
    WHERE follow_up_state IN ('pending', 'running');

-- An event is immutable except for its follow-up state.
CREATE TRIGGER conversation_events_immutable
BEFORE UPDATE OF id, conversation_id, kind, subject_id, payload_json, model_text, display_text, after_turn_seq, created_at_ms
ON conversation_events
BEGIN
    SELECT RAISE(ABORT, 'conversation event is immutable');
END;

-- An event gets at most one follow-up turn, ever.
CREATE TRIGGER conversation_events_one_follow_up BEFORE UPDATE OF follow_up_turn_id ON conversation_events
WHEN OLD.follow_up_turn_id IS NOT NULL AND NEW.follow_up_turn_id IS NOT OLD.follow_up_turn_id
BEGIN
    SELECT RAISE(ABORT, 'conversation event already has a follow-up turn');
END;

-- Settlement follow-up turns of hosted models: off until the user turns them on in Settings
-- (spec 11.5). Models on this Mac follow up on their own.
ALTER TABLE settings
    ADD COLUMN hosted_follow_ups INTEGER NOT NULL DEFAULT 0 CHECK (hosted_follow_ups IN (0, 1));
