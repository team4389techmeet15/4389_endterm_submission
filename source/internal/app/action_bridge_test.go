package app

import (
	"encoding/json"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
	"accesslayer/internal/walletbridge"
	"accesslayer/internal/xchain"
)

// A dispatched bridge draft records its transfer row under the wallet operation, and the
// wallet's sign_call answer moves it to submitted with the transaction hash, as the arrival
// watcher expects of a transfer from the Wallet view.
func TestBridgeDraftRecordsItsTransfer(t *testing.T) {
	h := newTestHarness(t)
	owner := core.Address{0x42}
	extra, _ := json.Marshal(bridgeExtra{Dest: xchain.BaseSepolia, Asset: "ETH", Amount: "1000", BalanceBefore: "7"})
	cd := &callDraft{Action: "bridge_deposit", Owner: owner, Extra: extra,
		Calls: []chain.Payload{{ChainID: core.Sepolia, From: owner, To: core.Address{0x99}, Value: core.UnitsFromUint64(1000), Data: []byte{1, 2}}}}
	if err := recordBridgeDraft(t.Context(), h.api, cd, walletbridge.Operation{OperationID: "op-bridge"}); err != nil {
		t.Fatal(err)
	}
	var hash [32]byte
	hash[0] = 0xab
	recordBridgeCallResult(t.Context(), h.api, walletbridge.Result{OperationID: "op-bridge", Kind: walletbridge.KindSignCall,
		Status: walletbridge.StatusOK, SignCall: &walletbridge.SignTxResult{TxHash: hash}})
	rows, err := h.store.BridgeHistory(t.Context(), owner.Checksum())
	if err != nil || len(rows) != 1 || rows[0].Status != "submitted" || rows[0].Hash == "" || rows[0].DestChain != xchain.BaseSepolia || rows[0].Asset != "ETH" {
		t.Fatalf("transfer rows %+v, %v", rows, err)
	}
}

// Only the three destinations are offered.
func TestBridgeDestinations(t *testing.T) {
	for name, want := range map[string]bool{"Base Sepolia": true, "OP Sepolia": true, "Arbitrum Sepolia": true, "Ethereum": false, "": false} {
		if _, ok := bridgeDestination(name); ok != want {
			t.Errorf("%q: %v", name, ok)
		}
	}
}
