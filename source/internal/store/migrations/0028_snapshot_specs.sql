-- Store the static Spec of every tool in the catalog snapshot so offline counterfactual
-- forks can enforce turn.Decide and accept --mock-results for tools that the source turn
-- never called. Holds closed capability enums and booleans only; config_hash is unchanged.
ALTER TABLE config_snapshots ADD COLUMN specs_json TEXT CHECK (specs_json IS NULL OR json_valid(specs_json));
