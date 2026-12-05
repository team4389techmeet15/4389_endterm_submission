ALTER TABLE contacts
    ADD COLUMN source TEXT NOT NULL DEFAULT 'settings' CHECK (source IN ('settings', 'chat'));
