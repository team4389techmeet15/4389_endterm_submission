-- Staking (DA-23 Proposal, docs/design/staking-plan.md): the minimum local
-- record of each wallet-signed Lido action on Ethereum Sepolia. Positions are
-- always read on chain; these rows track what was asked for and its receipt.
CREATE TABLE staking_actions (
 operation TEXT PRIMARY KEY,
 owner TEXT NOT NULL,
 action TEXT NOT NULL CHECK (action IN ('submit', 'approve', 'wrap', 'unwrap')),
 amount TEXT NOT NULL CHECK (amount GLOB '[1-9]*' AND amount NOT GLOB '*[^0-9]*'),
 status TEXT NOT NULL,
 tx_hash TEXT NOT NULL DEFAULT ''
);
CREATE INDEX staking_owner ON staking_actions(owner);
