-- Lending (DA-22, docs/design/lending-plan.md section 6): the minimum local
-- record of each wallet-signed Aave action. Positions are always read on chain;
-- these rows only track what was asked for and what its receipt showed.
CREATE TABLE lending_actions (
 operation TEXT PRIMARY KEY,
 owner TEXT NOT NULL,
 asset TEXT NOT NULL DEFAULT 'USDC' CHECK (asset IN ('USDC', 'WETH', 'LINK')),
 action TEXT NOT NULL CHECK (action IN ('approve', 'supply', 'withdraw')),
 amount TEXT NOT NULL CHECK (amount GLOB '[1-9]*' AND amount NOT GLOB '*[^0-9]*'),
 status TEXT NOT NULL,
 tx_hash TEXT NOT NULL DEFAULT ''
);
CREATE INDEX lending_owner ON lending_actions(owner);
