-- DA-148: the walk over the transactions an account sent, to find every approval it sent
-- on any token without a log search. For each nonce the walk finds the block of that
-- transaction and reads the block's receipts. Nonces from low up to top - 1 are walked;
-- low_block and top_block are the blocks of nonces low and top - 1.
CREATE TABLE owner_nonce_walks (
    chain_id INTEGER NOT NULL CHECK (chain_id IN (11155111, 31337, 84532, 11155420, 421614)),
    owner BLOB NOT NULL CHECK (length(owner) = 20),
    low INTEGER NOT NULL CHECK (low >= 0),
    low_block INTEGER NOT NULL CHECK (low_block >= 0),
    top INTEGER NOT NULL CHECK (top >= low),
    top_block INTEGER NOT NULL CHECK (top_block >= low_block),
    updated_at_ms INTEGER NOT NULL,
    PRIMARY KEY (chain_id, owner)
);

-- The token and spender of each Approval for the account found in a walked block.
CREATE TABLE owner_walk_approvals (
    chain_id INTEGER NOT NULL,
    owner BLOB NOT NULL CHECK (length(owner) = 20),
    token BLOB NOT NULL CHECK (length(token) = 20),
    spender BLOB NOT NULL CHECK (length(spender) = 20),
    block INTEGER NOT NULL CHECK (block >= 0),
    PRIMARY KEY (chain_id, owner, token, spender),
    FOREIGN KEY (chain_id, owner) REFERENCES owner_nonce_walks (chain_id, owner) ON DELETE CASCADE
);
