-- probes counts the proposal calls of a conversation whose amount the user did not type
-- literally in the call's asset and unit, while a hosted model sees amounts as references.
-- Each such call may learn whether a hidden balance covers an amount, so the count is capped
-- per conversation (spec 7.2 rule 3). It never decreases.
CREATE TABLE probe_budget (
    conversation_id TEXT PRIMARY KEY REFERENCES conversations(id) ON DELETE CASCADE,
    probes INTEGER NOT NULL CHECK (probes > 0)
);
