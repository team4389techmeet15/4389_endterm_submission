-- Background drafts (step 5 of the lead's review of PR #22, Proposal DA-111).

-- Owner refs: an ID that identifies the owner on chain (a liquidity token ID, a GMX
-- position key, a saved order) reaches the model only as a ref of the conversation, such as
-- P1 or O1. Go resolves the ref to the ID when a tool runs.
CREATE TABLE owner_refs (
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    ref TEXT NOT NULL CHECK (ref GLOB '[PO][1-9]*' AND length(ref) <= 8),
    kind TEXT NOT NULL CHECK (kind IN ('position', 'order')),
    domain TEXT NOT NULL CHECK (length(domain) BETWEEN 1 AND 32),
    value TEXT NOT NULL CHECK (length(value) BETWEEN 1 AND 128),
    created_at_ms INTEGER NOT NULL,
    PRIMARY KEY (conversation_id, ref),
    UNIQUE (conversation_id, kind, domain, value)
);

-- Saved orders: a typed trigger that save_order stores after a native dialog. A worker
-- watches only these approved rows; when one triggers, it opens a trigger turn that saves
-- the draft of action_json, and the user approves that draft on its card.
CREATE TABLE saved_orders (
    id TEXT PRIMARY KEY,
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    owner BLOB NOT NULL CHECK (length(owner) = 20),
    chain_id INTEGER NOT NULL CHECK (chain_id > 0),
    source TEXT NOT NULL CHECK (source IN ('chainlink')),
    direction TEXT NOT NULL CHECK (direction IN ('above', 'below')),
    threshold TEXT NOT NULL CHECK (length(threshold) BETWEEN 1 AND 40),
    action_json TEXT NOT NULL CHECK (json_valid(action_json)),
    state TEXT NOT NULL CHECK (state IN ('open', 'drafted', 'cancelled', 'expired', 'failed')),
    draft_id TEXT,
    reason TEXT NOT NULL DEFAULT '',
    expires_at_ms INTEGER NOT NULL,
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL,
    CHECK ((state = 'drafted') = (draft_id IS NOT NULL))
);

CREATE INDEX saved_orders_open ON saved_orders (state) WHERE state = 'open';

-- The event table's closed list of kinds gains the background lifecycle facts.
CREATE TABLE conversation_events_new (
    id TEXT PRIMARY KEY,
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('draft_created', 'draft_discarded', 'draft_expired', 'approved', 'not_sent',
        'submitted', 'confirmed', 'reverted', 'replaced', 'dropped',
        'order_triggered', 'order_filled', 'order_expired', 'bridge_arrived', 'attestation_ready', 'gmx_executed', 'gmx_cancelled')),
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
