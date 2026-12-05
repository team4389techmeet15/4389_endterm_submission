-- JSON fallback mode: the user's per-connection choice of the JSON fallback tool wire, for a
-- server or model without native tool calling. Off by default.
ALTER TABLE model_connections
    ADD COLUMN json_fallback INTEGER NOT NULL DEFAULT 0 CHECK (json_fallback IN (0, 1));
