package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

// The chat's gas tool reads the latest verified header and prices a plain transfer. It waits
// for a chain operation that holds the gate, where GetChainHead answers chain_busy.
func TestChainGasToolWaitsForTheChainAndReadsTheHead(t *testing.T) {
	header := makeFreshTestHeaderJSON(t, 6021488, 1760000000) // base fee 1 gwei
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			result = header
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
	ctx := t.Context()
	cfg, err := h.api.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SimMode = store.ModeOff
	if err := h.api.executionStore.SetExecutionConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	p := store.RPCProfile{ID: "anvil", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: node.URL,
		SecretRef: "00000000000000000000000000000001", CreatedAtMs: 100, UpdatedAtMs: 100}
	url := secrets.New([]byte(node.URL))
	defer url.Zero()
	if err := h.secrets.Put(ctx, p.SecretRef, url); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, p, true); err != nil {
		t.Fatal(err)
	}
	h.api.now = func() time.Time { return time.Unix(1760000012, 0) }

	h.api.chainGate <- struct{}{}
	go func() { time.Sleep(100 * time.Millisecond); <-h.api.chainGate }()
	raw, err := (&toolScope{api: h.api, rpcProfile: p}).chainGas(ctx, nil)
	if err != nil {
		t.Fatalf("chainGas: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["base_fee_gwei"] != "1" || got["plain_transfer_fee_eth"] != "0.000021" || got["block"] != float64(6021488) || got["block_age_seconds"] != float64(12) {
		t.Fatalf("chainGas = %s", raw)
	}
}
