-- Conversation context (docs/design/conversation-context.md). Each compaction of a chat writes one
-- new version: the facts the user stated, the open items, a rolling discussion, and the
-- exact conversation context text a request carries in place of the turns it covers, up to and including
-- through_turn_seq. Versions are never changed; the highest is the chat's conversation context. Each turn
-- records the version it started with (turns.context_version), so a replay or a fork of the
-- turn sends the same bytes. Deleting the chat deletes its conversation context.
CREATE TABLE IF NOT EXISTS conversation_context (
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    version INTEGER NOT NULL CHECK (version > 0),
    through_turn_seq INTEGER NOT NULL CHECK (through_turn_seq > 0),
    facts_json TEXT NOT NULL CHECK (json_valid(facts_json) AND json_type(facts_json) = 'array'),
    open_items_json TEXT NOT NULL CHECK (json_valid(open_items_json) AND json_type(open_items_json) = 'array'),
    discussion TEXT NOT NULL CHECK (length(discussion) <= 16384),
    context_text TEXT NOT NULL CHECK (length(context_text) BETWEEN 1 AND 65536),
    turns_covered INTEGER NOT NULL CHECK (turns_covered > 0),
    model_id TEXT NOT NULL CHECK (length(model_id) BETWEEN 1 AND 256),
    input_tokens INTEGER NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens INTEGER NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    created_at_ms INTEGER NOT NULL,
    PRIMARY KEY (conversation_id, version)
);
ALTER TABLE turns ADD COLUMN context_version INTEGER CHECK (context_version IS NULL OR context_version > 0);
