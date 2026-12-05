package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/xchain"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

// fakeDestination serves one destination chain: its chain ID, a balance, and the receipts.
func fakeDestination(t *testing.T, h *testHarness, dest uint64, balance string, receipts map[string]any) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params []any           `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var result any
		switch req.Method {
		case "eth_chainId":
			result = hexutil.EncodeUint64(dest)
		case "eth_getBalance":
			result = balance
		case "eth_getTransactionReceipt":
			result = receipts[req.Params[0].(string)]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(srv.Close)
	ref, err := secrets.NewID()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := h.secrets.Put(ctx, ref, secrets.New([]byte(srv.URL))); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: hexutil.EncodeUint64(dest), Label: "destination", ChainID: core.ChainID(dest), SafeOrigin: srv.URL,
		SecretRef: ref, CreatedAtMs: 1, UpdatedAtMs: 1,
	}, false); err != nil {
		t.Fatal(err)
	}
}

func TestBridgeWatchReadsDepositReceiptsAndCountsInSendOrder(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()
	owner, _ := core.ParseAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	relayed := "0x" + "11" + "00000000000000000000000000000000000000000000000000000000000000"
	unseen := "0x" + "22" + "00000000000000000000000000000000000000000000000000000000000000"
	fakeDestination(t, h, xchain.BaseSepolia, "0xffffffffffffffff", map[string]any{
		relayed: map[string]any{"status": "0x1", "logs": []any{map[string]any{
			"address": xchain.L2Messenger.LowerHex(),
			"topics":  []string{hexutil.Encode(xchain.TopicRelayedMessage[:]), hexutil.Encode(make([]byte, 32))},
		}}},
	})
	// Two Arbitrum deposits of 50 each from a balance of 100. The balance shows only the first.
	fakeDestination(t, h, xchain.ArbitrumSepolia, "0xa0", nil) // 160

	sent := h.clock().UnixMilli()
	for _, b := range []store.BridgeTransfer{
		{Operation: "base-relayed", DestChain: xchain.BaseSepolia, Amount: "1", BalanceBefore: "0", Asset: "ETH", DestHash: relayed},
		{Operation: "base-unseen", DestChain: xchain.BaseSepolia, Amount: "1", BalanceBefore: "0", Asset: "ETH", DestHash: unseen},
		{Operation: "arb-first", DestChain: xchain.ArbitrumSepolia, Amount: "50", BalanceBefore: "100", Asset: "ETH"},
		{Operation: "arb-second", DestChain: xchain.ArbitrumSepolia, Amount: "50", BalanceBefore: "100", Asset: "ETH"},
	} {
		b.Status, b.Hash, b.SentAtMS = "sent", "0x01", sent
		if err := h.store.BeginBridge(ctx, owner.Checksum(), b); err != nil {
			t.Fatal(err)
		}
		if b.DestHash != "" {
			if err := h.store.SetBridgeDestHash(ctx, b.Operation, b.DestHash); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := h.api.watchBridgeDestinations(ctx, owner); err != nil {
		t.Fatal(err)
	}
	rows, err := h.store.BridgeHistory(ctx, owner.Checksum())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"base-relayed": "arrived",
		// The Base balance is high, but only the deposit's own receipt settles it.
		"base-unseen": "in_flight",
		"arb-first":   "arrived",
		// Before the fix, one arrival of 50 settled both transfers.
		"arb-second": "in_flight",
	}
	for _, r := range rows {
		if r.Status != want[r.Operation] {
			t.Errorf("%s: %s, want %s", r.Operation, r.Status, want[r.Operation])
		}
	}
}
