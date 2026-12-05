-- Railgun private payments are opt-in. enabled = 0 means no private wallet features and
-- no background engine. Installs that already created a private wallet keep it on.
ALTER TABLE railgun_settings ADD COLUMN enabled INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1));
UPDATE railgun_settings SET enabled = 1 WHERE EXISTS (SELECT 1 FROM railgun_wallets);
