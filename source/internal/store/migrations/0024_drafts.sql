-- A draft has its own id. It belongs to a conversation, records the turn that saved it, and
-- holds an ordered list of typed calls in snapshot, whose SHA-256 is evidence. ref is the
-- short reference the model uses for the draft, numbered per conversation from 1.
CREATE TABLE drafts (
    id TEXT PRIMARY KEY,
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    turn_id TEXT NOT NULL REFERENCES turns(id) ON DELETE CASCADE,
    ref INTEGER NOT NULL CHECK (ref >= 1),
    snapshot BLOB NOT NULL,
    evidence BLOB NOT NULL CHECK (length(evidence) = 32),
    discarded INTEGER NOT NULL DEFAULT 0 CHECK (discarded IN (0, 1)),
    created_at_ms INTEGER NOT NULL,
    UNIQUE (conversation_id, ref)
);

CREATE INDEX drafts_turn ON drafts (turn_id);

-- Each intent request becomes a draft with the turn's id as its id, so the reviews, records
-- and mandate entries an older build wrote still name it. Its snapshot and evidence are kept
-- byte for byte. intent_requests stays for the builds that still read it.
INSERT INTO drafts (id, conversation_id, turn_id, ref, snapshot, evidence, discarded, created_at_ms)
SELECT i.turn_id, t.conversation_id, i.turn_id,
       ROW_NUMBER() OVER (PARTITION BY t.conversation_id ORDER BY t.turn_seq, t.id),
       i.snapshot, i.evidence, i.discarded, t.created_at_ms
FROM intent_requests i JOIN turns t ON t.id = i.turn_id;
