package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"accesslayer/internal/store"
	"accesslayer/internal/xchain"
)

// defiReadResult runs defi_read for one read and returns what the model reads.
func defiReadResult(t *testing.T, scope *toolScope, what string) string {
	t.Helper()
	raw, err := scope.defiReadTool(context.Background(), json.RawMessage(`{"what":"`+what+`"}`))
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	return string(raw)
}

// The watcher reads of defi_read give the alert and status codes, never the Go text of an
// alert, so the amounts in that text reach no model.
func TestDefiReadWatcherReadsGiveCodes(t *testing.T) {
	ctx := context.Background()
	e := newWatchTestEnv(t)
	if _, err := e.h.store.SaveWatchPass(ctx, store.WatchPass{Alerts: []store.WatchAlert{{
		DedupeKey: "k-defi-read", ChainID: xchain.ArbitrumSepolia, Owner: e.owner.Checksum(),
		RuleID: "gmx_health", Kind: "gmx_liquidation_risk", Severity: "critical", Subject: "Long ETH", CreatedMs: 1,
		Message: "GMX Long ETH: mark 1,646.87 USD, estimated liquidation price 1,580.00 USD. Liquidation risk: CRITICAL (under 5%).",
	}}}); err != nil {
		t.Fatal(err)
	}
	local, hosted := defiScopes(t, e.h)
	for _, scope := range []*toolScope{local, hosted} {
		got := defiReadResult(t, scope, "watch_alerts")
		if strings.Contains(got, "1,646.87") || strings.Contains(got, "1,580.00") ||
			!strings.Contains(got, `"kind":"gmx_liquidation_risk"`) || !strings.Contains(got, `"severity":"critical"`) {
			t.Errorf("watch_alerts:\n%s", got)
		}
		if got := defiReadResult(t, scope, "watch_status"); !strings.Contains(got, `"running"`) || !strings.Contains(got, `"open_alerts":1`) {
			t.Errorf("watch_status:\n%s", got)
		}
	}
}
