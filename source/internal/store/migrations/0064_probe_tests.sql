-- probe_tests keeps a digest of each test that a conversation already paid a probe for
-- (probe_budget). A simulate and then a draft of the same transfer try the same amount
-- against the same hidden balance, so only the first try counts (IP6). The test is kept only
-- as a SHA-256 digest, never as an amount or a handle.
CREATE TABLE probe_tests (
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    test TEXT NOT NULL,
    PRIMARY KEY (conversation_id, test)
);
