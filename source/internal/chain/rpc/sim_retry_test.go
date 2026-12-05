package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"accesslayer/internal/egress"
)

// simServer answers the first failures requests with err and later ones with a result.
func simServer(t *testing.T, failures int32, errBody string) (*Client, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID int64 `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		id, _ := json.Marshal(req.ID)
		if n.Add(1) <= failures {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(id) + `,"error":` + errBody + `}`))
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(id) + `,"result":[]}`))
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
	return c, &n
}

const blockNotFound = `{"code":-32000,"message":"block not found: 0xbab473"}`

func TestSimulationRetriesALaggingNode(t *testing.T) {
	c, n := simServer(t, 2, blockNotFound)
	if _, err := c.Call(context.Background(), "eth_simulateV1", map[string]any{}, "0x1"); err != nil {
		t.Fatalf("err = %v after %d requests", err, n.Load())
	}
	if n.Load() != 3 {
		t.Fatalf("requests = %d, want 3", n.Load())
	}
}

func TestSimulationRetryIsBounded(t *testing.T) {
	c, n := simServer(t, 10, blockNotFound)
	_, err := c.Call(context.Background(), "eth_simulateV1", map[string]any{}, "0x1")
	var re *RemoteError
	if !errors.As(err, &re) || re.Code != -32000 || n.Load() != 1+simRetries {
		t.Fatalf("err = %v, requests = %d", err, n.Load())
	}
}

// Other methods, other codes and revert data are answered at once.
func TestOnlyLaggingSimulationsRetry(t *testing.T) {
	for _, tc := range []struct {
		method, body string
	}{
		{"eth_call", blockNotFound},
		{"eth_simulateV1", `{"code":-32602,"message":"invalid params"}`},
		{"eth_simulateV1", `{"code":-32000,"message":"execution reverted","data":"0x08c379a0"}`},
	} {
		c, n := simServer(t, 10, tc.body)
		if _, err := c.Call(context.Background(), tc.method, map[string]any{}, "0x1"); err == nil || n.Load() != 1 {
			t.Errorf("%s %s: err %v after %d requests, want one request", tc.method, tc.body, err, n.Load())
		}
	}
}
