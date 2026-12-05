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

// morphoLiveHarness points a harness at a real Sepolia RPC with the test wallet as a
// connected browser wallet. Set AL_MORPHO_LIVE=1 and AL_SEPOLIA_RPC.
func morphoLiveHarness(t *testing.T) (*testHarness, core.Address) {
	t.Helper()
	url := strings.TrimSpace(os.Getenv("AL_SEPOLIA_RPC"))
	if os.Getenv("AL_MORPHO_LIVE") != "1" || url == "" {
		t.Skip("set AL_MORPHO_LIVE=1 and AL_SEPOLIA_RPC")
	}
	h := newTestHarness(t)
	ctx := context.Background()
	ref, _ := secrets.NewID()
	if err := h.secrets.Put(ctx, ref, secrets.New([]byte(url))); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{ID: "sep", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: url, SecretRef: ref, CreatedAtMs: 1, UpdatedAtMs: 1}, true); err != nil {
		t.Fatal(err)
	}
	owner, _ := core.ParseAddress("0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4")
	if raw := os.Getenv("AL_MORPHO_OWNER"); raw != "" {
		owner, _ = core.ParseAddress(raw)
	}
	chain := uint64(core.Sepolia)
	if err := h.store.SetWalletState(ctx, store.WalletState{Source: store.WalletSourceBridge, Address: owner, ReportedChainID: &chain, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	// The harness clock must be near the real time: the reader refuses an old head.
	h.nowMu.Lock()
	h.now = time.Now()
	h.nowMu.Unlock()
	return h, owner
}

func TestLiveMorphoReads(t *testing.T) {
	h, _ := morphoLiveHarness(t)
	view, err := h.api.GetMorpho(context.Background(), struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Markets) < 2 || len(view.Vaults) != 4 || view.Block == 0 {
		t.Fatalf("view = %+v", view)
	}
	for _, m := range view.Markets {
		t.Logf("market %s: supply %s borrow %s liquidity %s util %s%% supplyAPY %s%% borrowAPY %s%% price %s lltv %s%%", m.Key, m.SupplyAssets, m.BorrowAssets, m.Liquidity, m.UtilizationPct, m.SupplyAPYPct, m.BorrowAPYPct, m.OraclePrice, m.LLTVPct)
		if m.OraclePrice == "" || m.LLTVPct == "" {
			t.Errorf("market %s view %+v", m.Key, m)
		}
	}
	for _, v := range view.Vaults {
		t.Logf("vault %s: total %s %s apy %s%% fee %s%% markets %d timelock %d curator %s", v.Key, v.TotalAssets, v.Asset, v.APYPct, v.FeePct, v.Markets, v.TimelockSec, v.Curator)
	}
	for _, what := range []string{"vaults", "markets", "positions"} {
		logDefiRead(t, h.api, "morpho_"+what)
	}
}

// On live Sepolia, creating a vault simulates with the network's own gas estimate and
// reaches the review and the wallet request.
func TestLiveMorphoVaultCreationSimulates(t *testing.T) {
	h, _ := morphoLiveHarness(t)
	h.api.actionBridge = &morphoForkBridge{}
	if _, err := h.api.RequestMorphoManage(context.Background(), MorphoManageRequest{Action: "create_vault", Asset: "USDC", Name: "Live Check"}); err != nil {
		t.Fatal(err)
	}
	r := h.prompter.confirmReqs[len(h.prompter.confirmReqs)-1]
	t.Logf("%s\n%s", r.Message, r.Detail)
}
