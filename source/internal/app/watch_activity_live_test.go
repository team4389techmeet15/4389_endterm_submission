package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"accesslayer/internal/watch"
)

// TestLiveWatchActivity reads the test wallet's activity on live Sepolia with the
// activity rule alone, and prints it the way chat shows it.
func TestLiveWatchActivity(t *testing.T) {
	h, owner := morphoLiveHarness(t)
	url := os.Getenv("AL_SEPOLIA_RPC")
	ctx := context.Background()
	call := func(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": args})
		resp, err := http.Post(url, "application/json", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		var out struct {
			Result json.RawMessage
			Error  *struct{ Message string }
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return nil, err
		}
		if out.Error != nil {
			return nil, fmt.Errorf("%s", out.Error.Message)
		}
		return out.Result, nil
	}
	src := callerSource{chainID: 11155111, call: call}
	head, err := watch.Head(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	r := &watchPassBuilder{a: h.api, ctx: ctx, src: src, chain: 11155111, owner: owner, ownerKey: owner.Checksum(), head: head, at: head.Number - watch.ConfirmDepth, now: time.Now()}
	start := time.Now()
	r.activity()
	t.Logf("activity pass: %v, %d rows, %d alerts, errors %v", time.Since(start), len(r.pass.Activity), len(r.pass.Alerts), r.errs)
	if len(r.errs) > 0 {
		t.Fatal(r.errs)
	}
	if _, err := h.store.SaveWatchPass(ctx, r.pass); err != nil {
		t.Fatal(err)
	}
	for _, al := range r.pass.Alerts {
		t.Logf("ALERT %s %s: %s", al.Severity, al.Kind, al.Message)
	}
	logDefiRead(t, h.api, "watch_activity")
}
