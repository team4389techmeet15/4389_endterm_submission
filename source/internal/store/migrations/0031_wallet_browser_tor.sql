-- Wallet browser through Tor (DA-83). enabled = 1 opens the wallet browser as a separate
-- Chromium profile, started by the helper host, whose whole traffic uses the app's Tor.
CREATE TABLE IF NOT EXISTS wallet_browser_tor (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    enabled INTEGER NOT NULL CHECK (enabled IN (0, 1))
);
