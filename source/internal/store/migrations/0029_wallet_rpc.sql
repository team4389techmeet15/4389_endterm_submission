-- Wallet RPC relay (DA-79). token is the random path secret of the loopback address
-- http://127.0.0.1:42871/rpc/<chainId>/<token> that the user pastes into the browser wallet.
CREATE TABLE IF NOT EXISTS wallet_rpc (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    token TEXT NOT NULL CHECK (length(token) = 64)
);
