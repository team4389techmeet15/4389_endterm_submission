-- A model step can hold several tool calls and the text that the model wrote with them.
-- calls_json is the JSON array of the step's calls ({"id", "name", "args"}) in the model's
-- order, and text is the screened text of a model step that also called tools. A model
-- step of an older turn keeps its one call in tool, call_id and args_json.
ALTER TABLE turn_steps ADD COLUMN calls_json TEXT CHECK (calls_json IS NULL OR json_valid(calls_json));
ALTER TABLE turn_steps ADD COLUMN text TEXT;
