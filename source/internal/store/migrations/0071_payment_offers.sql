-- Unified external payment handoff: provenance tags for external handles and immutable
-- single-use payment offers created by offer_external_payment before native confirmation.

CREATE TABLE IF NOT EXISTS external_handle_sources (
    conversation_id TEXT NOT NULL,
    handle          TEXT NOT NULL,
    source_kind     TEXT NOT NULL
        CHECK (source_kind IN ('document', 'note', 'user_web', 'untrusted_web', 'chain_read')),
    source_ref      TEXT NOT NULL DEFAULT '',
    source_label    TEXT NOT NULL DEFAULT '',
    created_at_ms   INTEGER NOT NULL,
    PRIMARY KEY (conversation_id, handle),
    FOREIGN KEY (conversation_id) REFERENCES conversations(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS payment_offers (
    id                TEXT PRIMARY KEY,
    conversation_id   TEXT NOT NULL,
    turn_id           TEXT NOT NULL,
    message_id        TEXT NOT NULL DEFAULT '',
    chain_id          INTEGER NOT NULL,
    recipient_address TEXT NOT NULL,
    recipient_handle  TEXT NOT NULL,
    recipient_label   TEXT NOT NULL DEFAULT '',
    recipient_source  TEXT NOT NULL,
    recipient_external INTEGER NOT NULL DEFAULT 0 CHECK (recipient_external IN (0, 1)),
    amount_decimal    TEXT NOT NULL,
    amount_handle     TEXT NOT NULL DEFAULT '',
    amount_source     TEXT NOT NULL,
    asset             TEXT NOT NULL,
    unit              TEXT NOT NULL DEFAULT '',
    expr              TEXT NOT NULL DEFAULT '',
    source_note       TEXT NOT NULL DEFAULT '',
    warnings_json     TEXT NOT NULL DEFAULT '[]',
    status            TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'confirmed', 'dismissed', 'expired')),
    draft_id          TEXT NOT NULL DEFAULT '',
    created_at_ms     INTEGER NOT NULL,
    updated_at_ms     INTEGER NOT NULL,
    FOREIGN KEY (conversation_id) REFERENCES conversations(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_payment_offers_conv
    ON payment_offers (conversation_id, created_at_ms, id);

CREATE INDEX IF NOT EXISTS idx_payment_offers_turn
    ON payment_offers (turn_id, created_at_ms, id);
