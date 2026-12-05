CREATE TABLE card_profiles (
 id TEXT PRIMARY KEY,
 provider TEXT NOT NULL,
 nickname TEXT NOT NULL COLLATE NOCASE UNIQUE
);

CREATE TABLE card_imports (
 profile_id TEXT NOT NULL REFERENCES card_profiles(id) ON DELETE CASCADE,
 digest TEXT NOT NULL,
 imported_ms INTEGER NOT NULL,
 PRIMARY KEY (profile_id, digest)
);

CREATE TABLE card_activity (
 profile_id TEXT NOT NULL,
 digest TEXT NOT NULL,
 source_id TEXT NOT NULL,
 date TEXT NOT NULL,
 kind TEXT NOT NULL,
 currency TEXT NOT NULL,
 minor INTEGER NOT NULL CHECK (minor > 0),
 PRIMARY KEY (profile_id, source_id),
 FOREIGN KEY (profile_id, digest) REFERENCES card_imports(profile_id, digest) ON DELETE CASCADE
);
CREATE INDEX card_activity_dates ON card_activity(profile_id, date DESC, source_id);

CREATE TABLE card_demo_accounts (
 profile_id TEXT PRIMARY KEY REFERENCES card_profiles(id) ON DELETE CASCADE,
 linked INTEGER NOT NULL CHECK (linked IN (0,1)),
 frozen INTEGER NOT NULL CHECK (frozen IN (0,1)),
 limit_minor INTEGER NOT NULL CHECK (limit_minor >= 0),
 version INTEGER NOT NULL
);

CREATE TABLE card_demo_reviews (
 id TEXT PRIMARY KEY,
 profile_id TEXT NOT NULL REFERENCES card_profiles(id) ON DELETE CASCADE,
 action TEXT NOT NULL CHECK (action IN ('freeze','unfreeze','limit')),
 limit_minor INTEGER NOT NULL CHECK (limit_minor >= 0),
 version INTEGER NOT NULL,
 expires_ms INTEGER NOT NULL,
 status TEXT NOT NULL CHECK (status IN ('awaiting_review','applied','cancelled','expired','stale'))
);
