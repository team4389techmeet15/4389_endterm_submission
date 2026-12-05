package urlgate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFeedStatus(t *testing.T) {
	week := 7 * 24 * time.Hour
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)

	if got := FeedStatus("", now, week); !strings.Contains(got, "no phishing feeds configured") {
		t.Errorf("no dir: %q", got)
	}

	dir := t.TempDir()
	if got := FeedStatus(dir, now, week); !strings.Contains(got, "were never synced") || !strings.Contains(got, dir) {
		t.Errorf("never synced: %q", got)
	}

	// Empty object lacking fetched_at must be treated as unsynced/invalid.
	if err := os.WriteFile(filepath.Join(dir, "sources.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSyncMeta(dir); err == nil {
		t.Error("ReadSyncMeta accepted empty sources.json without fetched_at")
	}
	if got := FeedStatus(dir, now, week); !strings.Contains(got, "were never synced") {
		t.Errorf("missing fetched_at: %q", got)
	}

	// Malformed JSON is rejected.
	if err := os.WriteFile(filepath.Join(dir, "sources.json"), []byte(`{bad`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSyncMeta(dir); err == nil {
		t.Error("ReadSyncMeta accepted malformed JSON")
	}

	write := func(at time.Time) {
		data, err := json.Marshal(SyncMeta{FetchedAt: at})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "sources.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write(now.Add(-10 * 24 * time.Hour))
	if got := FeedStatus(dir, now, week); !strings.Contains(got, "10 days old") || !strings.Contains(got, dir) {
		t.Errorf("stale: %q", got)
	}

	write(now.Add(-time.Hour))
	if got := FeedStatus(dir, now, week); got != "" {
		t.Errorf("fresh: %q", got)
	}
}

func TestReadSyncMetaParsesPythonSyncFormat(t *testing.T) {
	dir := t.TempDir()
	// Exact shape emitted by scripts/sync-urlgate-feeds.py (UTC +00:00 offset).
	raw := `{
  "conflicts": {
    "flag_overridden_by_allow": ["metamask.com"],
    "listed_protocol_flagged": ["example.bad"]
  },
  "fetched_at": "2026-11-24T11:30:00+00:00",
  "sources": {
    "metamask": {
      "url": "https://example.invalid/config.json",
      "sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      "bytes": 4096
    }
  },
  "counts": {
    "flag_feed": 1500,
    "allow_vetted": 200,
    "allow_feed": 1200
  }
}
`
	if err := os.WriteFile(filepath.Join(dir, "sources.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	meta, err := ReadSyncMeta(dir)
	if err != nil {
		t.Fatalf("ReadSyncMeta: %v", err)
	}
	wantTime := time.Date(2026, 11, 24, 11, 30, 0, 0, time.UTC)
	if !meta.FetchedAt.Equal(wantTime) {
		t.Fatalf("FetchedAt = %v, want %v", meta.FetchedAt, wantTime)
	}
	if meta.Counts["flag_feed"] != 1500 || meta.Sources["metamask"].Bytes != 4096 {
		t.Fatalf("unexpected meta: %+v", meta)
	}
	if len(meta.Conflicts.FlagOverriddenByAllow) != 1 || meta.Conflicts.FlagOverriddenByAllow[0] != "metamask.com" {
		t.Fatalf("unexpected conflicts: %+v", meta.Conflicts)
	}
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	if got := FeedStatus(dir, now, 7*24*time.Hour); got != "" {
		t.Fatalf("FeedStatus = %q, want empty", got)
	}
}
