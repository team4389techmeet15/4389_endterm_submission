package urlgate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const metaFile = "sources.json"

// SourceInfo records metadata for one synced offline feed source.
type SourceInfo struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
}

// SyncMeta matches the sources.json metadata file written by
// scripts/sync-urlgate-feeds.py.
type SyncMeta struct {
	FetchedAt time.Time             `json:"fetched_at"`
	Sources   map[string]SourceInfo `json:"sources"`
	Counts    map[string]int        `json:"counts"`
	Conflicts struct {
		FlagOverriddenByAllow []string `json:"flag_overridden_by_allow"`
		ListedProtocolFlagged []string `json:"listed_protocol_flagged"`
	} `json:"conflicts"`
}

// ReadSyncMeta reads and validates dir/sources.json offline.
func ReadSyncMeta(dir string) (SyncMeta, error) {
	if dir == "" {
		return SyncMeta{}, errors.New("urlgate: empty feeds directory")
	}
	data, err := os.ReadFile(filepath.Join(dir, metaFile))
	if err != nil {
		return SyncMeta{}, err
	}
	var meta SyncMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return SyncMeta{}, fmt.Errorf("urlgate: %s: %w", metaFile, err)
	}
	if meta.FetchedAt.IsZero() {
		return SyncMeta{}, fmt.Errorf("urlgate: %s: missing fetched_at timestamp", metaFile)
	}
	return meta, nil
}

// FeedStatus returns "" when the feeds in dir are present and were synced
// within maxAge of now, and otherwise a one-line warning for the operator.
// Without feeds the gate still catches brand lookalikes, but not known
// phishing domains.
func FeedStatus(dir string, now time.Time, maxAge time.Duration) string {
	if dir == "" {
		return `url gate: no phishing feeds configured; run "scripts/sync-urlgate-feeds.py --output-dir DIR"`
	}
	meta, err := ReadSyncMeta(dir)
	if err != nil {
		return fmt.Sprintf(`url gate: feeds in %s were never synced; run "scripts/sync-urlgate-feeds.py --output-dir %s"`, dir, dir)
	}
	if age := now.Sub(meta.FetchedAt); age > maxAge {
		return fmt.Sprintf(`url gate: phishing feeds are %d days old; run "scripts/sync-urlgate-feeds.py --output-dir %s"`, int(age.Hours()/24), dir)
	}
	return ""
}
