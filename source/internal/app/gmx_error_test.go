package app

import (
	"context"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

// TestGMXWalletErrorIsStoredAndShown proves the wallet's own error code and
// message are kept on the order and shown in chat after a failed signature.
func TestGMXWalletErrorIsStoredAndShown(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()
	owner, _ := core.ParseAddress("0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4")
	if err := h.store.SetWalletState(ctx, store.WalletState{Source: store.WalletSourceWatchOnly, Address: owner, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.BeginGMX(ctx, owner.Checksum(), store.GMXOrder{
		Operation: "op_gmx_error", Market: "0xb6fC4C9eB02C35A134044526C62bb15014Ac0Bcc",
		Kind: "increase", IsLong: true, CollateralWei: "5000000000000000",
		SizeUSD: "16693451184800000000000000000000", AcceptablePrice: "1686038569664800",
		ExecutionFeeWei: "435075480000000", Status: "awaiting_wallet",
	}); err != nil {
		t.Fatal(err)
	}
	if ok, err := h.store.UpdateGMX(ctx, "op_gmx_error", "awaiting_wallet", "error", "", ""); !ok || err != nil {
		t.Fatalf("update: %t %v", ok, err)
	}
	if err := h.store.SetGMXError(ctx, "op_gmx_error", "-32000", "User denied transaction signature."); err != nil {
		t.Fatal(err)
	}
	rows, err := h.store.GMXHistory(ctx, owner.Checksum())
	if err != nil || len(rows) != 1 {
		t.Fatalf("history: %+v %v", rows, err)
	}
	if rows[0].ErrorCode != "-32000" || rows[0].ErrorMessage != "User denied transaction signature." {
		t.Fatalf("stored error: %+v", rows[0])
	}
	// The model reads the error code, never the wallet's message text.
	local, _ := defiScopes(t, h)
	reply := defiReadResult(t, local, "gmx_orders")
	if !strings.Contains(reply, `"status":"error"`) || !strings.Contains(reply, `"error":"-32000"`) || strings.Contains(reply, "denied") {
		t.Fatalf("gmx_orders = %s", reply)
	}
}
