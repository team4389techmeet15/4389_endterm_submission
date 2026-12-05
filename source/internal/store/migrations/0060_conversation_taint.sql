-- Conversation-level sticky policy flags and mid-turn discovered context window diagnostics.
-- Once a conversation reads private data or ingests outside text (a web page, document, or
-- contract source), the flag stays set for the rest of the conversation so cross-turn policy
-- rules survive restarts and compaction.
ALTER TABLE conversations ADD COLUMN private_read INTEGER NOT NULL DEFAULT 0 CHECK (private_read IN (0, 1));
ALTER TABLE conversations ADD COLUMN untrusted_ingested INTEGER NOT NULL DEFAULT 0 CHECK (untrusted_ingested IN (0, 1));

UPDATE conversations
SET untrusted_ingested = 1
WHERE EXISTS (SELECT 1 FROM turns WHERE turns.conversation_id = conversations.id AND turns.tainted = 1);

UPDATE conversations
SET private_read = 1
WHERE EXISTS (
    SELECT 1
    FROM turns t
    JOIN step_diagnostics sd ON sd.turn_id = t.id
    WHERE t.conversation_id = conversations.id
      AND sd.policy_trace_json IS NOT NULL
      AND json_valid(sd.policy_trace_json)
      AND json_extract(sd.policy_trace_json, '$.flags_after.private_read') = 1
);

-- A context-length refusal during a turn can discover or lower the model's context window
-- mid-turn. Recording it on the refused model step lets offline replay reproduce later
-- near-window compactions in the same turn byte-for-byte.
ALTER TABLE step_diagnostics ADD COLUMN context_window INTEGER CHECK (context_window IS NULL OR context_window > 0);
