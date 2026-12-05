package app

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

// Drives desktop chat through production reads, simulation and native review.
// The test bridge captures the reviewed transaction without broadcasting it.
func TestFlashAnvilChat(t *testing.T) {
	url := os.Getenv("AL_FLASH_ANVIL_RPC")
	if url == "" {
		t.Skip("set AL_FLASH_ANVIL_RPC and AL_FLASH_ANVIL_OWNER for a prepared profitable Sepolia fork")
	}
	owner, err := core.ParseAddress(os.Getenv("AL_FLASH_ANVIL_OWNER"))
	if err != nil {
		t.Fatal(err)
	}
	h := newTestHarness(t)
	h.nowMu.Lock()
	h.now = time.Now()
	h.nowMu.Unlock()
	ref, err := secrets.NewID()
	if err != nil {
		t.Fatal(err)
	}
	if err = h.secrets.Put(t.Context(), ref, secrets.New([]byte(url))); err != nil {
		t.Fatal(err)
	}
	if err = h.store.UpsertRPCProfile(t.Context(), store.RPCProfile{ID: "fork", Label: "Fork", ChainID: core.Anvil, SafeOrigin: url, SecretRef: ref, CreatedAtMs: 1, UpdatedAtMs: 1}, true); err != nil {
		t.Fatal(err)
	}
	chain := uint64(core.Anvil)
	if err := h.store.SetWalletState(t.Context(), store.WalletState{Source: store.WalletSourceBridge, Address: owner, ReportedChainID: &chain}); err != nil {
		t.Fatal(err)
	}
	bridge := &fakeActionBridge{}
	h.api.actionBridge = bridge
	for _, step := range []struct{ tool, args, want string }{
		{"defi_read", `{"what":"flash_status"}`, "verified on Anvil"},
		{"defi_read", `{"what":"flash_quote","asset":"USDC","amount":"1000","source":"balancer"}`, "before network fees"},
		{"flash_arbitrage_action", `{"action":"run","asset":"USDC","amount":"1000","source":"balancer"}`, "Opened your browser wallet"},
	} {
		toolCtx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		reply := runDefiToolCtx(t, toolCtx, h, step.tool, step.args)
		cancel()
		t.Log(reply)
		if !strings.Contains(reply, step.want) {
			t.Fatal(step.args, reply)
		}
	}
	if len(bridge.signTx) != 1 || bridge.signTx[0].ChainID != core.Anvil || bridge.signTx[0].Summary.Kind != "flash_arb" {
		t.Fatal("missing Anvil wallet handoff")
	}
}
