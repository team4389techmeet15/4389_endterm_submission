-- Attached documents of a conversation, with their text-layer, OCR and re-read results.
-- Replaces unindexed per-file JSON scanning in <dataDir>/documents/ and cascades on
-- conversation deletion. Transient raw .src bytes still live under <dataDir>/documents/
-- only while a file is waiting to be read.
CREATE TABLE IF NOT EXISTS documents (
    id TEXT PRIMARY KEY,
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    turn_id TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL,
    sha256 TEXT NOT NULL,
    size_bytes INTEGER NOT NULL CHECK (size_bytes >= 0),
    kind TEXT NOT NULL CHECK (kind IN ('pdf', 'image', 'text')),
    state TEXT NOT NULL CHECK (state IN ('attached', 'reading', 'read', 'failed')),
    read_error TEXT NOT NULL DEFAULT '',
    engine TEXT NOT NULL DEFAULT '',
    pages_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(pages_json) AND json_type(pages_json) = 'array'),
    blank_ocr_pages_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(blank_ocr_pages_json) AND json_type(blank_ocr_pages_json) = 'array'),
    rereads_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(rereads_json) AND json_type(rereads_json) = 'array'),
    read_ms INTEGER NOT NULL DEFAULT 0 CHECK (read_ms >= 0),
    created_at_ms INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_documents_conv_created ON documents (conversation_id, created_at_ms, id);
CREATE INDEX IF NOT EXISTS idx_documents_conv_sha ON documents (conversation_id, sha256);
