package app

import (
	"context"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/lp"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/trade/price"
	"accesslayer/internal/trade/venue"
	"accesslayer/internal/walletbridge"
)

func TestLiveV3LiquiditySequence(t *testing.T) {
	url := strings.TrimSpace(os.Getenv("AL_SEPOLIA_RPC"))
	if os.Getenv("AL_LP_LIVE") != "1" || url == "" {
		t.Skip("set AL_LP_LIVE=1 and AL_SEPOLIA_RPC")
	}
	h := newTestHarness(t)
	ctx := t.Context()
	ref, _ := secrets.NewID()
	if err := h.secrets.Put(ctx, ref, secrets.New([]byte(url))); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{ID: "sep", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: url, SecretRef: ref, CreatedAtMs: 1, UpdatedAtMs: 1}, true); err != nil {
		t.Fatal(err)
	}
	poolState, err := h.api.GetPoolState(ctx, V3PoolRequest{Fee: 3000})
	if err != nil {
		t.Fatal(err)
	}
	quote, err := h.api.GetQuote(ctx, V3QuoteRequest{Fee: 3000, AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.001"})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("pool block %d, price %s, quote %s %s", poolState.Block, poolState.Price, quote.AmountOut, quote.AssetOut)
	rt, err := h.api.openChain(ctx, core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.close()
	var slot venue.Slot0
	var pool registry.V3Pool
	v, _ := rt.registry.V3TradeVenue()
	pool, err = lpPool(v, 3000)
	if err != nil {
		t.Fatal(err)
	}
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		var e error
		slot, e = venue.ReadSlot0(ctx, p, pool)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	owner, _ := core.ParseAddress("0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4")
	// Use a single-sided WETH range and wrap native test ETH in the
	// simulation, so no live USDC balance or token allowance is needed.
	upper := slot.Tick/60*60 - 120
	lower := upper - 600
	lo, _ := price.SqrtRatioAtTick(lower)
	hi, _ := price.SqrtRatioAtTick(upper)
	amount := big.NewInt(100_000_000_000_000)
	zero := new(big.Int)
	liq := lpLiquidity(zero, amount, lo, hi, slot.SqrtPriceX96)
	_, want := lpAmounts(liq, lo, hi, slot.SqrtPriceX96)
	mint := lp.Action{Kind: "mint", Lower: lower, Upper: upper, Amount0: zero, Amount1: amount, Min0: zero, Min1: lpSlippageMin(want), Deadline: head.TimeUnix + 540}
	build := func(action lp.Action) sim.LPCall {
		data, e := lp.Build(owner, pool, action)
		if e != nil {
			t.Fatal(e)
		}
		if e = decode.LP("lp_"+action.Kind, lp.Manager(), owner, data, time.Unix(int64(head.TimeUnix), 0)); e != nil {
			t.Fatal(e)
		}
		return sim.LPCall{To: lp.Manager(), Data: data}
	}
	wrap := sim.LPCall{To: pool.Token1, Data: lp.Encode("deposit()"), Value: new(big.Int).Mul(amount, big.NewInt(2))}
	approve := sim.LPCall{To: pool.Token1, Data: lp.Encode("approve(address,uint256)", gmxAddrWord(lp.Manager()), amount.FillBytes(make([]byte, 32)))}
	calls := []sim.LPCall{{To: wrap.To, Value: wrap.Value, Data: wrap.Data}, approve, build(mint)}
	initial, err := sim.SimulateLPBatch(ctx, rt.rpc, head, owner, calls)
	if err != nil {
		t.Fatal(err)
	}
	data := initial.ReturnData[2]
	if len(data) != 128 {
		t.Fatalf("mint returned %d bytes", len(data))
	}
	id := new(big.Int).SetBytes(data[:32])
	if lpReceiptID("mint", "", owner, initial.Logs[2]) != id.String() {
		t.Fatal("position mint event mismatch")
	}
	liquidity := new(big.Int).Mul(new(big.Int).SetBytes(data[32:64]), big.NewInt(2))
	_, withdraw := lpAmounts(liquidity, lo, hi, slot.SqrtPriceX96)
	increase := mint
	increase.Kind, increase.ID = "increase", id
	remove := lp.Action{Kind: "decrease", ID: id, Liquidity: liquidity, Min0: zero, Min1: lpSlippageMin(withdraw), Deadline: mint.Deadline}
	calls = append(calls, approve, build(increase), build(remove), build(lp.Action{Kind: "burn", ID: id}))
	result, err := sim.SimulateLPBatch(ctx, rt.rpc, head, owner, calls)
	if err != nil {
		t.Fatal(err)
	}
	if lpReceiptID("increase", id.String(), owner, result.Logs[4]) == "" ||
		lpReceiptID("decrease", id.String(), owner, result.Logs[5]) == "" ||
		lpReceiptID("collect", id.String(), owner, result.Logs[5]) == "" ||
		lpReceiptID("burn", id.String(), owner, result.Logs[6]) == "" {
		t.Fatal("missing liquidity sequence events")
	}
	t.Logf("mint, increase, decrease, collect and burn simulated at block %d", head.Number)
	rt.close()
	chain := uint64(core.Sepolia)
	if err := h.store.SetWalletState(ctx, store.WalletState{Source: store.WalletSourceBridge, Address: owner, ReportedChainID: &chain}); err != nil {
		t.Fatal(err)
	}
	bridge := &lpLiveBridge{}
	h.api.actionBridge = bridge
	toolCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	// A WETH-only position needs its range above the live price (WETH is token1), so the
	// range follows the pool: 10% to 30% above the price read at the start of the test.
	livePrice, err := strconv.ParseFloat(strings.ReplaceAll(poolState.Price, ",", ""), 64)
	if err != nil || livePrice <= 0 {
		t.Fatalf("pool price %q", poolState.Price)
	}
	args := fmt.Sprintf(`{"action":"add_new","weth_amount":"0.0001","usdc_amount":"0","fee_tier":"0.3","lower_price":"%.0f","upper_price":"%.0f"}`, livePrice*1.1, livePrice*1.3)
	reply := runDefiToolCtx(t, toolCtx, h, "uniswap_liquidity_action", args)
	if !strings.Contains(reply, "Opened your browser wallet") || len(bridge.batches) != 1 {
		t.Fatalf("tool result %q, wallet batches %d", reply, len(bridge.batches))
	}
	batch := bridge.batches[0]
	if batch.ChainID != core.Sepolia || batch.Calls[len(batch.Calls)-1].Summary.Kind != "lp_mint" {
		t.Fatal("unexpected V3 LP chat wallet handoff")
	}

}

type lpLiveBridge struct {
	fakeActionBridge
	batches []walletbridge.SendBatchRequest
}

func (b *lpLiveBridge) StartSendBatch(ctx context.Context, _ string, req walletbridge.SendBatchRequest) (walletbridge.Operation, error) {
	op := walletbridge.Operation{OperationID: "lp_live_fixture", Kind: walletbridge.KindSendBatch,
		MatchingCode: "TEST", TargetChainID: core.Sepolia, ExpiresAt: time.Now().Add(time.Minute)}
	if req.BeforeOpen != nil {
		if err := req.BeforeOpen(ctx, op); err != nil {
			return walletbridge.Operation{}, err
		}
	}
	b.batches = append(b.batches, req)
	return op, nil
}
