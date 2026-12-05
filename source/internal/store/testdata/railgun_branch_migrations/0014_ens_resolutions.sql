-- ENS names resolved before screening, with the origin of each answer (DA-24).
-- purpose is 'chat' for a name in a user message, 'review' or 'dispatch' for the
-- re-check of a recipient before a payment review or wallet dispatch.
CREATE TABLE IF NOT EXISTS ens_resolutions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    turn_seq INTEGER NOT NULL DEFAULT 0 CHECK (turn_seq >= 0),
    purpose TEXT NOT NULL CHECK (purpose IN ('chat', 'review', 'dispatch')),
    name TEXT NOT NULL CHECK (length(name) BETWEEN 5 AND 1024),
    normalized_name TEXT NOT NULL CHECK (length(normalized_name) BETWEEN 5 AND 253),
    namehash TEXT NOT NULL CHECK (length(namehash) = 66),
    address TEXT NOT NULL CHECK (length(address) = 42),
    chain_id INTEGER NOT NULL CHECK (chain_id > 0),
    universal_resolver TEXT NOT NULL CHECK (length(universal_resolver) = 42),
    resolver TEXT NOT NULL CHECK (length(resolver) = 42),
    block_number INTEGER NOT NULL CHECK (block_number >= 0),
    block_hash TEXT NOT NULL CHECK (length(block_hash) = 66),
    rpc_origin TEXT NOT NULL DEFAULT '',
    resolved_at_ms INTEGER NOT NULL CHECK (resolved_at_ms > 0)
);

CREATE INDEX IF NOT EXISTS idx_ens_resolutions_conv_address
    ON ens_resolutions (conversation_id, address, id);
