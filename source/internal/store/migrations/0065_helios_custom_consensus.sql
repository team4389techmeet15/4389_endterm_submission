-- The user's own consensus server for bundled Helios (audit gap UC1). It is set only while
-- helios_consensus is 'custom', and holds a public https base URL that Go validated. The name
-- differs from helios_consensus_url, a column of an old branch build that the repair drops.
ALTER TABLE execution_config
    ADD COLUMN helios_custom_consensus_url TEXT NOT NULL DEFAULT '';
