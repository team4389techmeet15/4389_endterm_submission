package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

func TestOpenChainDoesNotUseTheActiveAnvilAsSimulator(t *testing.T) {
	ctx := core.WithRef(t.Context(), "chain-runtime-test")
	fixture, err := os.ReadFile(filepath.Join("..", "chain", "read", "testdata", "anvil-amsterdam-block.json"))
	if err != nil {
		t.Fatal(err)
	}
	var header struct {
		Result json.RawMessage
	}
	if err := json.Unmarshal(fixture, &header); err != nil {
		t.Fatal(err)
	}
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/private-keychain-path" {
			http.Error(w, "incorrect path", http.StatusBadRequest)
			return
		}
		var req struct {
			ID     uint64
			Method string
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var result any
		switch req.Method {
		case "eth_getBlockByNumber":
			result = header.Result
		case "eth_chainId":
			result = "0x7a69"
		default:
			http.Error(w, "unexpected method", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer node.Close()

	h := newTestHarness(t)
	// No simulator at all: neither the bundled one nor the user's own.
	cfg, err := h.api.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SimMode = store.ModeOff
	if err := h.api.executionStore.SetExecutionConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	p := store.RPCProfile{
		ID: "anvil", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: node.URL,
		SecretRef: "00000000000000000000000000000001", CreatedAtMs: 100, UpdatedAtMs: 100,
	}
	url := secrets.New([]byte(node.URL + "/private-keychain-path"))
	defer url.Zero()
	if err := h.secrets.Put(ctx, p.SecretRef, url); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, p, true); err != nil {
		t.Fatal(err)
	}

	rt, err := h.api.openChain(ctx, core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.close()
	if !rt.amsterdam {
		t.Fatal("Amsterdam header did not enable native transfer-log checks")
	}
	if _, err := rt.simulator.Simulate(ctx, sim.Request{}); !errors.Is(err, sim.ErrRPCFallbackDisabled) {
		t.Fatalf("unconfigured simulator should refuse before contacting the active node: %v", err)
	}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := h.api.openChain(cancelledCtx, core.Anvil); !errors.Is(err, context.Canceled) {
		t.Fatalf("concurrent reader crossed the Anvil gate: %v", err)
	}
	rows, err := h.store.ListEgressAttempts(ctx, 5)
	if err != nil {
		t.Fatal(err)
	}
	purposes := map[store.EgressPurpose]int{}
	for _, row := range rows {
		purposes[row.Purpose]++
		if row.CorrelationID != "chain-runtime-test" || row.DestinationLabel != node.URL {
			t.Fatalf("unsafe egress journal row: %+v", row)
		}
	}
	if len(rows) != 1 || purposes[store.PurposeRPC] != 1 {
		t.Fatalf("egress attempts = %v, want one read and no simulator calls", purposes)
	}
}
