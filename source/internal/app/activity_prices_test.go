package app

import (
	"strings"
	"testing"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

func TestActivityAssetRestoresIdentityWithoutTrustingSpoofedSymbols(t *testing.T) {
	native := activityAsset(store.WatchActivity{Kind: "tx_sent", Amount: "10000000000000000"})
	if native.Symbol != "ETH" || native.Decimals != 18 || native.PriceAsset != "ETH" {
		t.Fatalf("native metadata: %+v", native)
	}
	system := activityAsset(store.WatchActivity{Kind: "token_sent", Token: registry.EIP7708System.LowerHex(), Symbol: "", Decimals: 18})
	if system.Symbol != "ETH" || system.PriceAsset != "ETH" {
		t.Fatalf("ETH system event: %+v", system)
	}
	builder := &watchPassBuilder{}
	meta := builder.tokenInfo(registry.EIP7708System)
	if meta.symbol != "ETH" || meta.decimals != 18 {
		t.Fatalf("ETH system metadata: %+v", meta)
	}

	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	for _, symbol := range []string{"WETH", "USDC"} {
		token, ok := reg.BySymbol(symbol)
		if !ok {
			t.Fatal(symbol)
		}
		row := activityAsset(store.WatchActivity{ChainID: uint64(core.Sepolia), Kind: "token_received", Token: token.Address.Checksum()})
		if row.Symbol != symbol || row.Decimals != int(token.Decimals) {
			t.Fatalf("registry metadata: %+v", row)
		}
		if (row.PriceAsset == "ETH") != (symbol == "WETH") {
			t.Fatalf("unexpected oracle mapping: %+v", row)
		}
	}
	spoof := activityAsset(store.WatchActivity{ChainID: uint64(core.Sepolia), Kind: "token_received", Token: core.Address{19: 0xff}.Checksum(), Symbol: "WETH", Decimals: 18})
	if spoof.PriceAsset != "" {
		t.Fatal("unknown contract received the WETH oracle price")
	}
}

func TestListWatchActivityUsesFreshOracleWithoutLosingActivityOnFailure(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	wallet, err := h.store.GetWalletState(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	row := store.WatchActivity{ChainID: uint64(core.Sepolia), Owner: wallet.Address.Checksum(), Block: 1, TxHash: "0x" + strings.Repeat("ab", 32), LogIndex: -1, Kind: "tx_sent", Amount: "10000000000000000", OK: true}
	if _, err := h.store.SaveWatchPass(t.Context(), store.WatchPass{Activity: []store.WatchActivity{row}}); err != nil {
		t.Fatal(err)
	}
	view, err := h.api.ListWatchActivity(t.Context(), ListWatchActivityRequest{Limit: 20})
	if err != nil || view.USDQuote != nil || len(view.Activity) != 1 || view.Activity[0].Symbol != "ETH" {
		t.Fatalf("without quote: %+v, %v", view, err)
	}
	h.payments.setFeed(newTestFeed(t, core.Sepolia, fakeHeadTime-600))
	view, err = h.api.ListWatchActivity(t.Context(), ListWatchActivityRequest{Limit: 20, WithPrices: true})
	if err != nil || view.USDQuote == nil {
		t.Fatalf("fresh quote: %+v, %v", view, err)
	}
	q := view.USDQuote
	if q.ChainID != core.Sepolia || q.PriceUSD != "2345.67891234" || q.Asset != "ETH" || q.Block == 0 || q.Feed == "" {
		t.Fatalf("quote: %+v", q)
	}
	h.payments.setFeed(newTestFeed(t, core.Sepolia, fakeHeadTime-48*60*60))
	view, err = h.api.ListWatchActivity(t.Context(), ListWatchActivityRequest{Limit: 20, WithPrices: true})
	if err != nil || view.USDQuote != nil || len(view.Activity) != 1 {
		t.Fatalf("stale oracle lost history or returned a price: %+v, %v", view, err)
	}
}

func TestActivityQuoteUnavailableOnNetworkWithoutFeed(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, "")
	view, err := h.api.ListWatchActivity(t.Context(), ListWatchActivityRequest{WithPrices: true})
	if err != nil || view.USDQuote != nil {
		t.Fatalf("unconfigured feed: %+v, %v", view, err)
	}
}
