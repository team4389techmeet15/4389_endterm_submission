CREATE TABLE lp_positions (
 token_id TEXT PRIMARY KEY,
 owner TEXT NOT NULL,
 status TEXT NOT NULL CHECK (status IN ('open','closed'))
);
CREATE TABLE lp_actions (
 operation TEXT PRIMARY KEY,
 owner TEXT NOT NULL,
 token_id TEXT NOT NULL DEFAULT '',
 kind TEXT NOT NULL CHECK (kind IN ('approve','mint','increase','decrease','collect','burn')),
 status TEXT NOT NULL,
 tx_hash TEXT NOT NULL DEFAULT '',
 calldata TEXT NOT NULL,
 error_code TEXT NOT NULL DEFAULT '',
 error_message TEXT NOT NULL DEFAULT ''
);
CREATE INDEX lp_actions_owner_status ON lp_actions(owner,status);
