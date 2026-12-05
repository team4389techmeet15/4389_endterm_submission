-- DA-146: the Approval-log scan of one account over every token, not only the listed ones.
-- One cursor per account and chain, like approval_scans, and the token and spender pairs
-- it found. A token here is not verified: the app does not know what the contract is.
CREATE TABLE owner_approval_scans (
    chain_id INTEGER NOT NULL CHECK (chain_id IN (11155111, 31337, 84532, 11155420, 421614)),
    owner BLOB NOT NULL CHECK (length(owner) = 20),
    from_block INTEGER NOT NULL CHECK (from_block >= 0),
    to_block INTEGER NOT NULL CHECK (to_block >= from_block),
    updated_at_ms INTEGER NOT NULL,
    PRIMARY KEY (chain_id, owner)
);

CREATE TABLE owner_approvals (
    chain_id INTEGER NOT NULL,
    owner BLOB NOT NULL CHECK (length(owner) = 20),
    token BLOB NOT NULL CHECK (length(token) = 20),
    spender BLOB NOT NULL CHECK (length(spender) = 20),
    first_block INTEGER NOT NULL CHECK (first_block >= 0),
    PRIMARY KEY (chain_id, owner, token, spender),
    FOREIGN KEY (chain_id, owner) REFERENCES owner_approval_scans (chain_id, owner) ON DELETE CASCADE
);
