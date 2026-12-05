package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/egress"
)

const limitExceeded = `{"code":-32005,"message":"limit exceeded"}`

func shortRateLimitDelay(t *testing.T) {
	old := rateLimitDelay
	rateLimitDelay = time.Millisecond
	t.Cleanup(func() { rateLimitDelay = old })
}

// A read the provider refused for its rate limit waits and tries again.
func TestRateLimitedReadRetries(t *testing.T) {
	shortRateLimitDelay(t)
	c, n := simServer(t, 2, limitExceeded)
	if _, err := c.Call(context.Background(), "eth_getLogs", map[string]any{}); err != nil {
		t.Fatalf("err = %v after %d requests", err, n.Load())
	}
	if n.Load() != 3 {
		t.Fatalf("requests = %d, want 3", n.Load())
	}
}

func TestRateLimitRetryIsBounded(t *testing.T) {
	shortRateLimitDelay(t)
	c, n := simServer(t, 10, limitExceeded)
	_, err := c.Call(context.Background(), "eth_getLogs", map[string]any{})
	var re *RemoteError
	if !errors.As(err, &re) || re.Code != -32005 || n.Load() != 1+rateLimitRetries {
		t.Fatalf("err = %v, requests = %d", err, n.Load())
	}
}

// An HTTP 429 is the same limit.
func TestHTTP429Retries(t *testing.T) {
	shortRateLimitDelay(t)
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		var req struct {
			ID int64 `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		id, _ := json.Marshal(req.ID)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(id) + `,"result":"0x1"}`))
	}))
	t.Cleanup(srv.Close)
	ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: srv.URL, Journal: nopJournal{}}, egress.PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ep.Close)
	c, err := New(ep)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Call(context.Background(), "eth_blockNumber"); err != nil || n.Load() != 2 {
		t.Fatalf("err = %v after %d requests, want success on the second", err, n.Load())
	}
}
