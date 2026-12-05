-- Explain only: the user's per-conversation switch that keeps every tool with an effect from
-- running. Off by default. Only the user changes it; no tool reads or writes it.
ALTER TABLE conversations
    ADD COLUMN explain_only INTEGER NOT NULL DEFAULT 0 CHECK (explain_only IN (0, 1));
