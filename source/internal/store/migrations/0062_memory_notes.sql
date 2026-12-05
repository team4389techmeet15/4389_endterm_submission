-- Memory notes: what the user asked Verity to remember, as the user typed it (DA-126,
-- Proposed). A chat saves a note only from the user's own message, after a native dialog,
-- and only in a chat that holds no outside text; the Memory screen adds and deletes notes.
-- A model reads notes only through memory_recall, which marks the read as private. Notes
-- never pay or approve anything. source says where the note came from: a confirmed dialog
-- in a chat (chat) or the Memory screen (settings).
CREATE TABLE IF NOT EXISTS memory_notes (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    text TEXT NOT NULL CHECK (length(text) BETWEEN 1 AND 280),
    source TEXT NOT NULL CHECK (source IN ('settings', 'chat')),
    created_at_ms INTEGER NOT NULL
);
