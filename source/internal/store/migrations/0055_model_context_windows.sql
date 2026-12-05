-- The context window a model provider stated, by connection and model, so the app still
-- knows it after a restart and can compact before a request is refused
-- (docs/design/web-results-and-caching.md, Section 6.1). Only Go writes it, from a
-- context-length refusal; deleting the connection deletes its rows.
CREATE TABLE IF NOT EXISTS model_context_windows (
    connection_id TEXT NOT NULL REFERENCES model_connections(id) ON DELETE CASCADE,
    model_id TEXT NOT NULL CHECK (length(model_id) BETWEEN 1 AND 256),
    context_window INTEGER NOT NULL CHECK (context_window > 0),
    updated_at_ms INTEGER NOT NULL,
    PRIMARY KEY (connection_id, model_id)
);
