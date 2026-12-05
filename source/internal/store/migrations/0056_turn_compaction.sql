-- The compaction each turn started and ended with, and the context window it used
-- (docs/design/web-results-and-caching.md, Section 6). The next turn starts from the last
-- turn's end state, a fork of a turn starts from that turn's start state, and both survive a
-- restart. Values are the JSON of turn.CompactionState; Go writes them.
ALTER TABLE turns ADD COLUMN compaction_start TEXT;
ALTER TABLE turns ADD COLUMN compaction_end TEXT;
ALTER TABLE turns ADD COLUMN context_window INTEGER CHECK (context_window IS NULL OR context_window > 0);
