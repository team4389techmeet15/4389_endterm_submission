-- A shield or private transfer started in chat remembers its conversation, so the chat
-- hears when Railgun's check passes or the operation fails after it was sent.
ALTER TABLE railgun_operations ADD COLUMN conversation_id TEXT NOT NULL DEFAULT '';

-- The event table's closed list of kinds gains the private operation outcomes.
CREATE TABLE conversation_events_new (
    id TEXT PRIMARY KEY,
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('draft_created', 'draft_discarded', 'draft_expired', 'approved', 'not_sent',
        'submitted', 'confirmed', 'reverted', 'replaced', 'dropped',
        'order_triggered', 'order_filled', 'order_expired', 'bridge_arrived', 'attestation_ready', 'gmx_executed', 'gmx_cancelled',
        'private_done', 'private_failed')),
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

INSERT INTO conversation_events_new SELECT id, conversation_id, kind, subject_id, payload_json, model_text, display_text,
    after_turn_seq, follow_up_state, follow_up_turn_id, created_at_ms FROM conversation_events;

DROP TABLE conversation_events;

ALTER TABLE conversation_events_new RENAME TO conversation_events;

CREATE INDEX conversation_events_conversation ON conversation_events (conversation_id, after_turn_seq);

CREATE INDEX conversation_events_follow_up ON conversation_events (follow_up_state)
    WHERE follow_up_state IN ('pending', 'running');

CREATE TRIGGER conversation_events_immutable
BEFORE UPDATE OF id, conversation_id, kind, subject_id, payload_json, model_text, display_text, after_turn_seq, created_at_ms
ON conversation_events
BEGIN
    SELECT RAISE(ABORT, 'conversation event is immutable');
END;

CREATE TRIGGER conversation_events_one_follow_up BEFORE UPDATE OF follow_up_turn_id ON conversation_events
WHEN OLD.follow_up_turn_id IS NOT NULL AND NEW.follow_up_turn_id IS NOT OLD.follow_up_turn_id
BEGIN
    SELECT RAISE(ABORT, 'conversation event already has a follow-up turn');
END;
