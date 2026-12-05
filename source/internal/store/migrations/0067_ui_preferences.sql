-- The theme and the last view the desktop UI restores on launch. One row. The WebView data
-- store is not persistent, so these live here. Values come from closed lists in Go.
CREATE TABLE IF NOT EXISTS ui_preferences (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    theme TEXT NOT NULL CHECK (theme IN ('dark', 'light')),
    last_view TEXT NOT NULL CHECK (last_view IN ('agent', 'overview', 'approvals', 'contacts', 'wallet', 'settings')),
    updated_at_ms INTEGER NOT NULL
);
