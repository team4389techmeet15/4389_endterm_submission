package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/gmx"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/xchain"
)

// TestGMXExecutionFeeBufferCoversTheRealRevert uses the real failed order
// (tx 0x4db4ad11…49c52 on Arbitrum Sepolia): the app sent 442,000,640,000,000
// wei and the keeper required 442,973,041,408,000 wei, so createOrder reverted
// with InsufficientExecutionFee. A 20% margin on the gas price covers the
// 0.22% drift, and the same buffered price is used for the transaction's
// maxFeePerGas.
func TestGMXExecutionFeeBufferCoversTheRealRevert(t *testing.T) {
	gas := big.NewInt(20_000_000) // the fee divided by this reproduces the sent value exactly
	limit := new(big.Int).Div(big.NewInt(442_000_640_000_000), gas)
	sent := new(big.Int).Mul(limit, gas)
	required := big.NewInt(442_973_041_408_000)
	if sent.Cmp(big.NewInt(442_000_640_000_000)) != 0 {
		t.Fatalf("sent fee reconstruction = %v", sent)
	}
	if sent.Cmp(required) >= 0 {
		t.Fatal("test setup: the old fee was not short")
	}
	buffered := new(big.Int).Mul(limit, gmxBufferedGasPrice(gas))
	if buffered.Cmp(required) < 0 {
		t.Fatalf("buffered fee %v is below the required %v", buffered, required)
	}
}

// TestGMXGasPriceBufferCoversTheRealBaseFeeBump uses the real rejection:
// the signed maxFeePerGas was 20,022,000 wei and the next block's base fee was
// 20,044,000 wei, so the node refused the raw transaction.
func TestGMXGasPriceBufferCoversTheRealBaseFeeBump(t *testing.T) {
	signed := big.NewInt(20_022_000)
	baseFee := big.NewInt(20_044_000)
	if signed.Cmp(baseFee) >= 0 {
		t.Fatal("test setup: the signed fee was not below the base fee")
	}
	buffered := gmxBufferedGasPrice(signed)
	if buffered == nil || buffered.Cmp(baseFee) <= 0 {
		t.Fatalf("buffered max fee per gas %v does not clear the base fee %v", buffered, baseFee)
	}
	if buffered.Cmp(big.NewInt(24_026_400)) != 0 {
		t.Fatalf("buffered max fee per gas = %v, want 24026400", buffered)
	}
}

// TestGMXSimulationDetectsInsufficientExecutionFee proves the app's own
// eth_simulateV1 check catches GMX's InsufficientExecutionFee revert with the
// real 0x5dac504d payload before the wallet is opened.
func TestGMXSimulationDetectsInsufficientExecutionFee(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "eth_chainId" {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": "0x66eee"})
			return
		}
		// Three calls: two vault balance reads succeed, the order call reverts.
		call := func(status int, data string) map[string]any {
			return map[string]any{"status": fmt.Sprintf("%#x", status), "returnData": data, "logs": []any{}}
		}
		revert := "0x5dac504d" +
			"000000000000000000000000000000000000000000000000000192e1b2c73800" +
			"000000000000000000000000000000000000000000000000000191ff4b234000"
		result := []any{map[string]any{"calls": []any{
			call(1, "0x"+strings.Repeat("0", 63)+"1"),
			map[string]any{"status": "0x0", "returnData": revert, "logs": []any{},
				"error": map[string]any{"code": -3200, "message": "execution reverted", "data": revert}},
			call(1, "0x"+strings.Repeat("0", 63)+"1"),
		}}}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer srv.Close()
	ref, _ := secrets.NewID()
	if err := h.secrets.Put(ctx, ref, secrets.New([]byte(srv.URL))); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: "arb", Label: "Arbitrum Sepolia", ChainID: core.ChainID(xchain.ArbitrumSepolia),
		SafeOrigin: srv.URL, SecretRef: ref, CreatedAtMs: 1, UpdatedAtMs: 1,
	}, false); err != nil {
		t.Fatal(err)
	}
	owner, _ := core.ParseAddress("0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4")
	err := h.api.simulateGMXOrder(ctx, owner, gmx.Call{To: gmx.ExchangeRouter, Value: big.NewInt(1), Data: []byte{0xac, 0x96, 0x50, 0xd8}}, big.NewInt(24_004_800))
	if !errors.Is(err, errGMXExecutionFeeChanged) {
		t.Fatalf("simulation error = %v, want the execution-fee sentinel", err)
	}
	attempts, err := h.store.ListEgressAttempts(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) == 0 {
		t.Fatal("expected GMX eth_simulateV1 egress attempts")
	}
	for _, att := range attempts {
		if att.Purpose != store.EgressPurposeSim {
			t.Fatalf("expected GMX eth_simulateV1 to journal under PurposeSim, got %+v", attempts)
		}
	}
}

// TestGMXGasLimitBufferCoversTheRealParameterDrift uses the real revert in
// Arbitrum Sepolia tx 0xf34b5aad…aacfd: tx gas price 24,004,800 wei (equal to
// the signed max fee), sent fee 586,613,747,289,600 wei, required
// 621,244,224,000,000 wei because GMX's keeper gas parameters rose between
// quote and execution.
func TestGMXGasLimitBufferCoversTheRealParameterDrift(t *testing.T) {
	price := big.NewInt(24_004_800)
	quoted := new(big.Int).Div(big.NewInt(586_613_747_289_600), price)
	required := big.NewInt(621_244_224_000_000)
	if new(big.Int).Mul(quoted, price).Cmp(required) >= 0 {
		t.Fatal("test setup: the old fee was not short")
	}
	fee := new(big.Int).Mul(gmxBufferedGasLimit(quoted), price)
	if fee.Cmp(required) < 0 {
		t.Fatalf("buffered fee %v is below the required %v", fee, required)
	}
	if fee.Cmp(big.NewInt(5e15)) > 0 {
		t.Fatalf("buffered fee %v exceeds the 0.005 ETH decoder ceiling", fee)
	}
}
