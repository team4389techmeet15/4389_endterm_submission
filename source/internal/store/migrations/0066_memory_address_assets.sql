-- A payment asset per address the user typed: the asset Verity pays that address in unless
-- the user names another, for an address that is no saved contact. address is the
-- checksummed 0x address. A saved contact's own asset (memory_contact_assets) wins over this
-- one. The asset is a token symbol from a closed list in Go; source is as in
-- memory_contact_assets.
CREATE TABLE IF NOT EXISTS memory_address_assets (
    address TEXT PRIMARY KEY CHECK (length(address) = 42 AND substr(address, 1, 2) = '0x' AND substr(address, 3) NOT GLOB '*[^0-9A-Fa-f]*'),
    asset TEXT NOT NULL CHECK (length(asset) BETWEEN 1 AND 16 AND asset NOT GLOB '*[^A-Za-z0-9]*'),
    source TEXT NOT NULL CHECK (source IN ('settings', 'chat')),
    updated_at_ms INTEGER NOT NULL
);
