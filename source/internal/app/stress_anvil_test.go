//go:build anvilstress

package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/lending"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/trade/order"
	"accesslayer/internal/walletbridge"
)

// TestStressReserveRefusals checks the actual pre-signing API and persisted
// results with a fresh wallet on a loopback Sepolia fork.
func TestStressReserveRefusals(t *testing.T) {
	endpoint := os.Getenv("AL_TRADE_SEPOLIA_FORK_RPC")
	if endpoint == "" {
		t.Skip("requires a loopback Anvil fork")
	}
	u, err := url.Parse(endpoint)
	if err != nil || !net.ParseIP(u.Hostname()).IsLoopback() {
		t.Fatal("expected loopback fork")
	}
	ctx := context.Background()
	h := newTestHarness(t)
	h.nowMu.Lock()
	h.now = time.Now()
	h.nowMu.Unlock()
	id, err := secrets.NewID()
	if err != nil {
		t.Fatal(err)
	}
	if err = h.secrets.Put(ctx, id, secrets.New([]byte(endpoint))); err != nil {
		t.Fatal(err)
	}
	if err = h.store.UpsertRPCProfile(ctx, store.RPCProfile{ID: "fork", Label: "Fork", ChainID: core.Sepolia, SafeOrigin: u.Scheme + "://" + u.Host, SecretRef: id, CreatedAtMs: 1, UpdatedAtMs: 1}, true); err != nil {
		t.Fatal(err)
	}
	owner, err := core.ParseAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	if err != nil {
		t.Fatal(err)
	}
	chain := uint64(core.Sepolia)
	if err = h.store.SetWalletState(ctx, store.WalletState{Source: store.WalletSourceBridge, Address: owner, ReportedChainID: &chain, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	bridge := &fakeActionBridge{}
	h.api.actionBridge = bridge
	for _, asset := range []string{"USDC", "WETH", "LINK"} {
		t.Run("SL-05_"+asset, func(t *testing.T) {
			_, err := h.api.RequestLendingAction(ctx, LendingActionRequest{Asset: asset, Action: "withdraw", Amount: "1000000000000000000000000000000"})
			if apiCode(err) != "withdraw_exceeds_supplied" {
				t.Fatalf("withdraw: %v", err)
			}
			if len(bridge.signTx) != 0 {
				t.Fatal("unexpected wallet request")
			}
		})
	}
	t.Run("SL-08", func(t *testing.T) {
		op, err := h.api.RequestLendingAction(ctx, LendingActionRequest{Asset: "WETH", Action: "approve", Amount: "1000000"})
		if err != nil {
			t.Fatal(err)
		}
		handled, err := RecordWalletAction(ctx, h.api, walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignTx, Status: walletbridge.StatusRejected})
		if !handled || err != nil {
			t.Fatalf("result %t %v", handled, err)
		}
		pos, err := h.api.GetLendingPosition(ctx, struct{}{})
		if err != nil || len(pos.History) != 1 || pos.History[0].Status != "rejected" {
			t.Fatalf("history %+v %v", pos.History, err)
		}
	})
	t.Run("SK-05", func(t *testing.T) {
		pos, err := h.api.GetStakingPosition(ctx, struct{}{})
		if err != nil {
			t.Fatal(err)
		}
		before := len(bridge.signTx)
		_, err = h.api.RequestStakingAction(ctx, StakingActionRequest{Action: "submit", Amount: pos.StakeLimit + "0"})
		if err == nil || !strings.Contains(err.Error(), "limit") || len(bridge.signTx) != before {
			t.Fatalf("stake above limit: %v", err)
		}
	})
	rpc := func(t *testing.T, method string, params ...any) json.RawMessage {
		t.Helper()
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params, "id": 1})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), "POST", endpoint, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		client := http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var reply struct {
			Result json.RawMessage
			Error  json.RawMessage
		}
		if err = json.NewDecoder(resp.Body).Decode(&reply); err != nil || len(reply.Error) > 0 {
			t.Fatalf("%s: %s %v", method, reply.Error, err)
		}
		return reply.Result
	}
	if !strings.Contains(strings.ToLower(string(rpc(t, "web3_clientVersion"))), "anvil") {
		t.Fatal("requires Anvil")
	}
	// rpcLong is rpc with a longer client timeout: the first swap on a fresh
	// fork pulls tick state from the upstream RPC and can take minutes.
	rpcLong := func(t *testing.T, method string, params ...any) json.RawMessage {
		t.Helper()
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params, "id": 1})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), "POST", endpoint, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		client := http.Client{Timeout: 4 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var reply struct {
			Result json.RawMessage
			Error  json.RawMessage
		}
		if err = json.NewDecoder(resp.Body).Decode(&reply); err != nil || len(reply.Error) > 0 {
			t.Fatalf("%s: %s %v", method, reply.Error, err)
		}
		return reply.Result
	}
	settle := func(t *testing.T, op WalletOperationInfo) {
		t.Helper()
		r := bridge.signTx[len(bridge.signTx)-1]
		value := "0x" + r.ValueWei.BigInt().Text(16)
		raw := rpc(t, "eth_sendTransaction", map[string]string{"from": owner.Checksum(), "to": r.To, "data": "0x" + hex.EncodeToString(r.Data), "value": value})
		var hash common.Hash
		if err := json.Unmarshal(raw, &hash); err != nil {
			t.Fatal(err)
		}
		rpc(t, "anvil_mine", "0x2")
		ok, err := RecordWalletAction(ctx, h.api, walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignTx, Status: walletbridge.StatusOK, SignTx: &walletbridge.SignTxResult{TxHash: hash}})
		if !ok || err != nil {
			t.Fatal("wallet result", err)
		}
	}
	t.Run("ST-03_19_SS-01_02", func(t *testing.T) {
		ids := make([]string, 50)
		for i := range ids {
			req := limitRequest()
			if i%2 == 0 {
				req.Price = "99999999"
			} else {
				req.AssetIn, req.AssetOut = "USDC", "ETH"
				req.AmountIn = "10"
				req.Price = "1"
				req.Op = "lte"
			}
			res, err := h.api.CreateOrder(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			ids[i] = res.Order.ID
		}
		for pass := 0; pass < 20; pass++ {
			start := time.Now()
			if err := h.api.runTradeEngineOnce(ctx); err != nil {
				t.Fatal(err)
			}
			elapsed := time.Since(start)
			t.Logf("pass %d: %s", pass+1, elapsed)
			if elapsed >= 30*time.Second {
				t.Fatal("engine exceeded pass deadline")
			}
		}
		for _, id := range ids {
			o, err := h.store.GetTradeOrder(ctx, id)
			if err != nil || o.State != "armed" || o.Reason != "waiting_price" {
				t.Fatalf("%s: %+v %v", id, o, err)
			}
		}
		h.nowMu.Lock()
		h.now = h.now.Add(2 * time.Hour)
		h.nowMu.Unlock()
		defer func() { h.nowMu.Lock(); h.now = time.Now(); h.nowMu.Unlock() }()
		for round := 0; round < 20; round++ {
			results := make(chan error, 4)
			for worker := 0; worker < 4; worker++ {
				go func() { results <- h.api.runTradeEngineOnce(ctx) }()
			}
			for worker := 0; worker < 4; worker++ {
				if err := <-results; err != nil {
					t.Fatal(err)
				}
			}
		}
		for _, id := range ids {
			o, err := h.store.GetTradeOrder(ctx, id)
			if err != nil || o.State != "expired" || o.FillsDone != 0 {
				t.Fatalf("%s: %+v %v", id, o, err)
			}
		}
	})
	for _, domain := range []string{"lending", "staking"} {
		t.Run("mismatched_receipt_"+domain, func(t *testing.T) {
			var op WalletOperationInfo
			var err error
			if domain == "lending" {
				op, err = h.api.RequestLendingAction(ctx, LendingActionRequest{Asset: "WETH", Action: "approve", Amount: "1000000"})
			} else {
				op, err = h.api.RequestStakingAction(ctx, StakingActionRequest{Action: "submit", Amount: "1000000000000000"})
			}
			if err != nil {
				t.Fatal(err)
			}
			raw := rpc(t, "eth_sendTransaction", map[string]string{"from": owner.Checksum(), "to": owner.Checksum(), "value": "0x0"})
			var hash common.Hash
			if err := json.Unmarshal(raw, &hash); err != nil {
				t.Fatal(err)
			}
			handled, err := RecordWalletAction(ctx, h.api, walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignTx, Status: walletbridge.StatusOK, SignTx: &walletbridge.SignTxResult{TxHash: hash}})
			if !handled || err != nil {
				t.Fatal("wallet result", err)
			}
			rpc(t, "anvil_mine", "0x2")
			if domain == "lending" {
				pos, err := h.api.GetLendingPosition(ctx, struct{}{})
				if err != nil || len(pos.History) == 0 || pos.History[0].Status != "transaction_mismatch" {
					t.Fatalf("history: %+v %v", pos.History, err)
				}
			} else {
				pos, err := h.api.GetStakingPosition(ctx, struct{}{})
				if err != nil || len(pos.History) == 0 || pos.History[0].Status != "transaction_mismatch" {
					t.Fatalf("history: %+v %v", pos.History, err)
				}
			}
		})
	}
	for _, scenario := range []string{"rejected", "no_answer", "pending_hash"} {
		t.Run("wallet_"+scenario, func(t *testing.T) {
			req := limitRequest()
			req.Price = "1"
			created, err := h.api.CreateOrder(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if err = h.api.runTradeEngineOnce(ctx); err != nil {
				t.Fatal(err)
			}
			id := OrderIDRequest{ID: created.Order.ID}
			review, err := h.api.PrepareOrderFill(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			op, err := h.api.ApproveOrderFill(ctx, ApproveOrderFillRequest{ID: id.ID, RiskHash: review.Review.RiskHash})
			if err != nil {
				t.Fatal(err)
			}
			state, reason := "armed", "wallet_rejected"
			result := walletbridge.Result{OperationID: op.Operation.OperationID, Kind: walletbridge.KindSignTx, Status: walletbridge.StatusRejected}
			if scenario == "pending_hash" {
				result.Status = walletbridge.StatusOK
				result.SignTx = &walletbridge.SignTxResult{TxHash: common.HexToHash("0x1234")}
				state = "filling"
			}
			if scenario != "no_answer" {
				ok, err := RecordWalletAction(ctx, h.api, result)
				if !ok || err != nil {
					t.Fatal("wallet result", err)
				}
			}
			if scenario != "rejected" {
				reason = "wallet_no_answer"
				if scenario == "no_answer" {
					// An unanswered fill may have been sent, so the order ends instead of watching again.
					state = "failed"
				}
				h.nowMu.Lock()
				previous := h.now
				h.now = h.now.Add(11 * time.Minute)
				h.nowMu.Unlock()
				defer func() { h.nowMu.Lock(); h.now = previous; h.nowMu.Unlock() }()
				if err = h.api.runTradeEngineOnce(ctx); err != nil {
					t.Fatal(err)
				}
			}
			o, err := h.store.GetTradeOrder(ctx, id.ID)
			if err != nil || o.State != state || o.FillsDone != 0 || (state != "filling" && (o.Reason != reason || o.PendingOp != "")) {
				t.Fatalf("order %+v: %v", o, err)
			}
		})
	}
	t.Run("cancel_expire", func(t *testing.T) {
		for _, scenario := range []string{"armed", "triggered", "expire_triggered"} {
			req := limitRequest()
			req.Price = "1"
			created, err := h.api.CreateOrder(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			id := OrderIDRequest{ID: created.Order.ID}
			if scenario != "armed" {
				if err = h.api.runTradeEngineOnce(ctx); err != nil {
					t.Fatal(err)
				}
				o, err := h.store.GetTradeOrder(ctx, id.ID)
				if err != nil || o.State != "triggered" {
					t.Fatalf("before cancel/expiry %+v %v", o, err)
				}
			}
			if scenario == "expire_triggered" {
				h.nowMu.Lock()
				prev := h.now
				h.now = h.now.Add(2 * time.Hour)
				h.nowMu.Unlock()
				defer func() { h.nowMu.Lock(); h.now = prev; h.nowMu.Unlock() }()
				if err = h.api.runTradeEngineOnce(ctx); err != nil {
					t.Fatal(err)
				}
				o, err := h.store.GetTradeOrder(ctx, id.ID)
				if err != nil || o.State != "expired" {
					t.Fatalf("expiry %+v %v", o, err)
				}
				continue
			}
			if _, err = h.api.CancelOrder(ctx, id); err != nil {
				t.Fatal(err)
			}
			if _, err = h.api.CancelOrder(ctx, id); apiCode(err) != "order_not_cancellable" {
				t.Fatal("repeat cancellation", err)
			}
		}
	})
	t.Run("bracket_and_floors", func(t *testing.T) {
		for _, scenario := range []string{"profit", "stop_floor", "dca_floor"} {
			var target string
			var sibling string
			if scenario == "dca_floor" {
				o, err := h.api.CreateOrder(ctx, CreateOrderRequest{Kind: "dca", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.002", PriceBase: "ETH", PriceQuote: "USDC", Floor: "99999999", PeriodS: 3600, Fills: 4, ExpiresInS: 86400})
				if err != nil {
					t.Fatal(err)
				}
				target = o.Order.ID
			} else {
				req := CreateBracketRequest{AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01", PriceBase: "ETH", PriceQuote: "USDC", Stop: "1", StopFloor: "0.5", TakeProfit: "2", ExpiresInS: 3600}
				if scenario == "stop_floor" {
					req.Stop = "99999999"
					req.StopFloor = "99999998"
					req.TakeProfit = "100000000"
				}
				b, err := h.api.CreateBracket(ctx, req)
				if err != nil {
					t.Fatal(err)
				}
				target, sibling = b.TakeProfit.ID, b.StopLoss.ID
				if scenario == "stop_floor" {
					target = b.StopLoss.ID
				}
			}
			if err := h.api.runTradeEngineOnce(ctx); err != nil {
				t.Fatal(err)
			}
			if scenario != "profit" {
				o, err := h.store.GetTradeOrder(ctx, target)
				if err != nil || o.State != "armed" || o.Reason != "quote_below_worst_price" {
					t.Fatalf("%s: %+v %v", scenario, o, err)
				}
				continue
			}
			review, err := h.api.PrepareOrderFill(ctx, OrderIDRequest{ID: target})
			if err != nil {
				t.Fatal(err)
			}
			op, err := h.api.ApproveOrderFill(ctx, ApproveOrderFillRequest{ID: target, RiskHash: review.Review.RiskHash})
			if err != nil {
				t.Fatal(err)
			}
			settle(t, op.Operation)
			if err = h.api.runTradeEngineOnce(ctx); err != nil {
				t.Fatal(err)
			}
			o, err := h.store.GetTradeOrder(ctx, sibling)
			if err != nil || o.State != "cancelled" || o.Reason != "oco_filled" {
				t.Fatalf("sibling %+v %v", o, err)
			}
		}
	})
	t.Run("DCA", func(t *testing.T) {
		snap := rpc(t, "evm_snapshot")
		defer rpc(t, "evm_revert", snap)
		h.nowMu.Lock()
		prev := h.now
		h.nowMu.Unlock()
		defer func() { h.nowMu.Lock(); h.now = prev; h.nowMu.Unlock() }()
		req := CreateOrderRequest{Kind: "dca", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.002", PriceBase: "ETH", PriceQuote: "USDC", PeriodS: 3600, Fills: 4, ExpiresInS: 86400}
		created, err := h.api.CreateOrder(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		id := OrderIDRequest{ID: created.Order.ID}
		for i := 0; i < 4; i++ {
			if i > 0 {
				delta := time.Hour
				if i == 1 {
					delta = 3 * time.Hour
				}
				h.nowMu.Lock()
				h.now = h.now.Add(delta)
				at := h.now.Unix()
				h.nowMu.Unlock()
				rpc(t, "evm_mine", at)
			}
			if err = h.api.runTradeEngineOnce(ctx); err != nil {
				t.Fatal(err)
			}
			review, err := h.api.PrepareOrderFill(ctx, id)
			if err != nil {
				t.Fatal(i, err)
			}
			op, err := h.api.ApproveOrderFill(ctx, ApproveOrderFillRequest{ID: id.ID, RiskHash: review.Review.RiskHash})
			if err != nil {
				t.Fatal(i, err)
			}
			settle(t, op.Operation)
			if err = h.api.runTradeEngineOnce(ctx); err != nil {
				t.Fatal(err)
			}
			o, err := h.store.GetTradeOrder(ctx, id.ID)
			if err != nil || o.FillsDone != int64(i+1) || (i == 3 && o.State != "filled") || (i < 3 && (o.State != "armed" || o.NextAtMs <= h.api.clock().UnixMilli())) {
				t.Fatalf("round %d: %+v %v", i, o, err)
			}
		}
	})
	for _, scenario := range []string{"reverted", "reorg"} {
		t.Run("lending_"+scenario, func(t *testing.T) {
			op, err := h.api.RequestLendingAction(ctx, LendingActionRequest{Asset: "WETH", Action: "approve", Amount: "123456789"})
			if err != nil {
				t.Fatal(err)
			}
			r := bridge.signTx[len(bridge.signTx)-1]
			tx := map[string]string{"from": owner.Checksum(), "to": r.To, "data": "0x" + hex.EncodeToString(r.Data), "gas": "0x30d40", "gasPrice": "0x174876e800"}
			if scenario == "reverted" {
				tx["gas"] = "0x5900"
			}
			snap := rpc(t, "evm_snapshot")
			raw := rpc(t, "eth_sendTransaction", tx)
			var hash common.Hash
			if err = json.Unmarshal(raw, &hash); err != nil {
				t.Fatal(err)
			}
			ok, err := RecordWalletAction(ctx, h.api, walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignTx, Status: walletbridge.StatusOK, SignTx: &walletbridge.SignTxResult{TxHash: hash}})
			if !ok || err != nil {
				t.Fatal("wallet result", err)
			}
			check := func(want string) {
				pos, err := h.api.GetLendingPosition(ctx, struct{}{})
				if err != nil || len(pos.History) == 0 || pos.History[0].Status != want || pos.History[0].Operation != op.OperationID {
					t.Fatalf("want %s: %+v %v", want, pos.History, err)
				}
			}
			check("submitted")
			if scenario == "reorg" {
				if string(rpc(t, "evm_revert", snap)) != "true" {
					t.Fatal("snapshot restore failed")
				}
				check("submitted")
				if string(rpc(t, "eth_sendTransaction", tx)) != string(raw) {
					t.Fatal("replacement hash changed")
				}
				check("submitted")
			}
			rpc(t, "anvil_mine", "0x2")
			if scenario == "reorg" {
				check("confirmed")
			} else {
				check("reverted")
			}
		})
	}
	t.Run("fill_sizes", func(t *testing.T) {
		var benchmark *big.Rat
		for _, size := range []string{"0.001", "0.1", "1", "5", "20"} {
			snap := rpc(t, "evm_snapshot")
			req := limitRequest()
			req.Price = "1"
			req.AmountIn = size
			res, err := h.api.CreateOrder(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if err = h.api.runTradeEngineOnce(ctx); err != nil {
				t.Fatal(err)
			}
			r, err := h.api.PrepareOrderFill(ctx, OrderIDRequest{ID: res.Order.ID})
			if err != nil {
				t.Fatal(size, err)
			}
			op, err := h.api.ApproveOrderFill(ctx, ApproveOrderFillRequest{ID: res.Order.ID, RiskHash: r.Review.RiskHash})
			if err != nil {
				t.Fatal(err)
			}
			settle(t, op.Operation)
			if err = h.api.runTradeEngineOnce(ctx); err != nil {
				t.Fatal(err)
			}
			fills, err := h.store.ListTradeFills(ctx, core.Sepolia, owner)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, f := range fills {
				if f.OrderID != res.Order.ID {
					continue
				}
				out, _ := new(big.Int).SetString(f.AmountOut, 10)
				min, _ := new(big.Int).SetString(r.Review.MinOut, 10)
				if out.Cmp(min) < 0 {
					t.Fatal("below minimum", f)
				}
				q, _ := new(big.Rat).SetString(size)
				rate := new(big.Rat).Quo(new(big.Rat).SetInt(out), q)
				if benchmark == nil {
					benchmark = new(big.Rat).Set(rate)
				}
				change := new(big.Rat).Sub(benchmark, rate)
				change.Mul(change, big.NewRat(100, 1)).Quo(change, benchmark)
				t.Logf("ETH %s simulated %s actual %s min %s rate loss vs smallest %% %s", size, r.Review.SimulatedOut, f.AmountOut, r.Review.MinOut, change.FloatString(4))
				if err = h.store.RecordTradeFill(ctx, f); err != nil {
					t.Fatal(err)
				}
				witness, err := h.store.ListTradeFills(ctx, core.Sepolia, owner)
				if err != nil || len(witness) != len(fills) {
					t.Fatal("duplicate receipt", err)
				}
				found = true
			}
			if !found {
				t.Fatal("missing fill", size)
			}
			if string(rpc(t, "evm_revert", snap)) != "true" {
				t.Fatal("restore")
			}
			// Give each synthetic trade a distinct nonce on the restored fork.
			rpc(t, "eth_sendTransaction", map[string]string{"from": owner.Checksum(), "to": owner.Checksum(), "value": "0x0"})
		}
	})
	t.Run("cross_feature", func(t *testing.T) {
		for _, reverse := range []bool{false, true} {
			req := limitRequest()
			req.Price = "1"
			o, err := h.api.CreateOrder(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if err = h.api.runTradeEngineOnce(ctx); err != nil {
				t.Fatal(err)
			}
			review, err := h.api.PrepareOrderFill(ctx, OrderIDRequest{ID: o.Order.ID})
			if err != nil {
				t.Fatal(err)
			}
			tr, err := h.api.ApproveOrderFill(ctx, ApproveOrderFillRequest{ID: o.Order.ID, RiskHash: review.Review.RiskHash})
			if err != nil {
				t.Fatal(err)
			}
			m, err := lending.Reserve(core.Sepolia, "WETH")
			if err != nil {
				t.Fatal(err)
			}
			rpc(t, "eth_sendTransaction", map[string]string{"from": owner.Checksum(), "to": m.Underlying.Checksum(), "data": "0xd0e30db0", "value": "0xde0b6b3a7640000"})
			approval, err := h.api.RequestLendingAction(ctx, LendingActionRequest{Asset: "WETH", Action: "approve", Amount: "1000000000000000"})
			if err != nil {
				t.Fatal(err)
			}
			settle(t, approval)
			loan, err := h.api.RequestLendingAction(ctx, LendingActionRequest{Asset: "WETH", Action: "supply", Amount: "1000000000000000"})
			if err != nil {
				t.Fatal(err)
			}
			calls := []walletbridge.SignTxRequest{bridge.signTx[len(bridge.signTx)-3], bridge.signTx[len(bridge.signTx)-1]}
			ops := []WalletOperationInfo{tr.Operation, loan}
			rpc(t, "evm_setAutomine", false)
			func() {
				defer rpc(t, "evm_setAutomine", true)
				hashes := make([]common.Hash, 2)
				for i, r := range calls {
					raw := rpc(t, "eth_sendTransaction", map[string]string{"from": owner.Checksum(), "to": r.To, "data": "0x" + hex.EncodeToString(r.Data), "gas": "0x1e8480", "value": "0x" + r.ValueWei.BigInt().Text(16)})
					if err = json.Unmarshal(raw, &hashes[i]); err != nil {
						t.Fatal(err)
					}
				}
				for i := range calls {
					j := i
					if reverse {
						j = 1 - i
					}
					ok, err := RecordWalletAction(ctx, h.api, walletbridge.Result{OperationID: ops[j].OperationID, Kind: walletbridge.KindSignTx, Status: walletbridge.StatusOK, SignTx: &walletbridge.SignTxResult{TxHash: hashes[j]}})
					if !ok || err != nil {
						t.Fatal("route", j, err)
					}
				}
				rpc(t, "anvil_mine", "0x3")
			}()
			if err = h.api.runTradeEngineOnce(ctx); err != nil {
				t.Fatal(err)
			}
			result, err := h.store.GetTradeOrder(ctx, o.Order.ID)
			if err != nil || result.State != "filled" {
				t.Fatal("trade", result.State, err)
			}
			pos, err := h.api.GetLendingPosition(ctx, struct{}{})
			if err != nil || len(pos.History) == 0 || pos.History[0].Status != "confirmed" || pos.History[0].Operation != loan.OperationID {
				t.Fatalf("loan %+v %v", pos.History, err)
			}
		}
	})
	t.Run("SF-04", func(t *testing.T) {
		snap := rpc(t, "evm_snapshot")
		defer rpc(t, "evm_revert", snap)
		m, err := lending.Reserve(core.Sepolia, "WETH")
		if err != nil {
			t.Fatal(err)
		}
		rpc(t, "anvil_setCode", m.Receipt.Checksum(), "0x")
		rpc(t, "anvil_mine", "0x1")
		before := len(bridge.signTx)
		_, err = h.api.RequestLendingAction(ctx, LendingActionRequest{Asset: "WETH", Action: "approve", Amount: "100"})
		if apiCode(err) != "reserve_changed" || len(bridge.signTx) != before {
			t.Fatalf("changed reserve: %v", err)
		}
	})
	t.Run("ST-01_06_07_SS-04", func(t *testing.T) {
		before, err := h.store.ListTradeFills(ctx, core.Sepolia, owner)
		if err != nil {
			t.Fatal(err)
		}
		initial, err := h.api.GetPositions(ctx, GetPositionsRequest{})
		if err != nil {
			t.Fatal(err)
		}
		held := func(v GetPositionsResponse) *big.Int {
			for _, p := range v.Positions {
				if p.Asset == "USDC" {
					n, ok := new(big.Int).SetString(p.Held, 10)
					if ok {
						return n
					}
				}
			}
			t.Fatal("missing USDC")
			return nil
		}
		for i := 0; i < 10; i++ {
			req := limitRequest()
			req.Price = "1"
			req.AmountIn = "0.001"
			order, err := h.api.CreateOrder(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if err = h.api.runTradeEngineOnce(ctx); err != nil {
				t.Fatal(err)
			}
			id := OrderIDRequest{ID: order.Order.ID}
			preview, err := h.api.PrepareOrderFill(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			approval := ApproveOrderFillRequest{ID: id.ID, RiskHash: preview.Review.RiskHash}
			if i == 0 {
				count := len(bridge.signTx)
				bad := approval
				bad.RiskHash = "altered"
				if _, err = h.api.ApproveOrderFill(ctx, bad); apiCode(err) != "review_changed" {
					t.Fatal("risk hash", err)
				}
				h.nowMu.Lock()
				h.now = h.now.Add(121 * time.Second)
				h.nowMu.Unlock()
				if _, err = h.api.ApproveOrderFill(ctx, approval); apiCode(err) != "review_expired" {
					t.Fatal("expired", err)
				}
				h.nowMu.Lock()
				h.now = time.Now()
				h.nowMu.Unlock()
				if len(bridge.signTx) != count {
					t.Fatal("wallet opened on invalid review")
				}
				preview, err = h.api.PrepareOrderFill(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				approval.RiskHash = preview.Review.RiskHash
			}
			op, err := h.api.ApproveOrderFill(ctx, approval)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = h.api.CancelOrder(ctx, id); apiCode(err) != "order_not_cancellable" {
				t.Fatal("cancel filling", err)
			}
			settle(t, op.Operation)
			if err = h.api.runTradeEngineOnce(ctx); err != nil {
				t.Fatal(err)
			}
			o, err := h.store.GetTradeOrder(ctx, id.ID)
			if err != nil || o.State != "filled" {
				t.Fatalf("fill %d state %s: %v", i, o.State, err)
			}
			if _, err = h.api.CancelOrder(ctx, id); apiCode(err) != "order_not_cancellable" {
				t.Fatal("cancel filled", err)
			}
		}
		after, err := h.store.ListTradeFills(ctx, core.Sepolia, owner)
		if err != nil || len(after) != len(before)+10 {
			t.Fatalf("ledger size %d: %v", len(after), err)
		}
		total := new(big.Int)
		for _, f := range after[len(before):] {
			n, ok := new(big.Int).SetString(f.AmountOut, 10)
			if !ok {
				t.Fatal(f)
			}
			total.Add(total, n)
		}
		final, err := h.api.GetPositions(ctx, GetPositionsRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if new(big.Int).Sub(held(final), held(initial)).Cmp(total) != 0 {
			t.Fatal("receipt totals differ from chain balance change")
		}
	})
	t.Run("SK-04", func(t *testing.T) {
		snap := rpc(t, "evm_snapshot")
		defer rpc(t, "evm_revert", snap)
		op, err := h.api.RequestStakingAction(ctx, StakingActionRequest{Action: "submit", Amount: "500000000000000000"})
		if err != nil {
			t.Fatal(err)
		}
		settle(t, op)
		for _, allowance := range []string{"0", "200000000000000000"} {
			if allowance != "0" {
				op, err = h.api.RequestStakingAction(ctx, StakingActionRequest{Action: "approve", Amount: allowance})
				if err != nil {
					t.Fatal(err)
				}
				settle(t, op)
			}
			before := len(bridge.signTx)
			_, err = h.api.RequestStakingAction(ctx, StakingActionRequest{Action: "wrap", Amount: "100000000000000000"})
			code := apiCode(err)
			if (code != "simulation_reverted" && code != "simulation_effects") || before != len(bridge.signTx) {
				t.Fatalf("allowance %s: %v", allowance, err)
			}
			t.Logf("allowance %s wrap refused: %s", allowance, code)
		}
	})
	t.Run("SK-01_02_03_08", func(t *testing.T) {
		for i := 0; i < 30; i++ {
			amount := "2000000000000000"
			for _, action := range []string{"submit", "approve", "wrap", "unwrap"} {
				if action == "approve" {
					amount = "1000000000000000"
				}
				op, err := h.api.RequestStakingAction(ctx, StakingActionRequest{Action: action, Amount: amount})
				if err != nil {
					t.Fatal(i, action, err)
				}
				settle(t, op)
				pos, err := h.api.GetStakingPosition(ctx, struct{}{})
				if err != nil || len(pos.History) == 0 || pos.History[0].Operation != op.OperationID || pos.History[0].Status != "confirmed" {
					t.Fatalf("round %d %s settlement: %+v %v", i, action, pos.History, err)
				}
				if action == "wrap" {
					amount = pos.WstETH
					if pos.Allowance != "0" || amount == "0" {
						t.Fatal("wrap balances", pos)
					}
				}
				if action == "unwrap" && pos.WstETH != "0" {
					t.Fatal("unwrap balance", pos.WstETH)
				}
			}
		}
	})
	for _, asset := range []string{"WETH", "LINK"} {
		t.Run("supply_withdraw_"+asset, func(t *testing.T) {
			m, err := lending.Reserve(core.Sepolia, asset)
			if err != nil {
				t.Fatal(err)
			}
			amount := big.NewInt(500000000000000000)
			word := func(s string) string { return fmt.Sprintf("%064s", strings.TrimPrefix(strings.ToLower(s), "0x")) }
			fund := map[string]string{"from": owner.Checksum(), "gas": "0x7a120", "to": "0xC959483DBa39aa9E78757139af0e9a2EDEb3f42D", "data": "0xc6c3bbe6" + word(m.Underlying.Checksum()) + word(owner.Checksum()) + word("de0b6b3a7640000")}
			if asset == "WETH" {
				fund["to"] = m.Underlying.Checksum()
				fund["data"] = "0xd0e30db0"
				fund["value"] = "0xde0b6b3a7640000"
			}
			seed := rpc(t, "eth_sendTransaction", fund)
			rpc(t, "anvil_mine", "0x1")
			var receipt struct{ Status string }
			if err = json.Unmarshal(rpc(t, "eth_getTransactionReceipt", seed), &receipt); err != nil || receipt.Status != "0x1" {
				t.Fatalf("seed: %v %+v", err, receipt)
			}
			if asset == "WETH" {
				for _, allowance := range []string{"0", "1000000000000000000"} {
					if allowance != "0" {
						op, err := h.api.RequestLendingAction(ctx, LendingActionRequest{Asset: asset, Action: "approve", Amount: allowance})
						if err != nil {
							t.Fatal(err)
						}
						settle(t, op)
					}
					before := len(bridge.signTx)
					_, err := h.api.RequestLendingAction(ctx, LendingActionRequest{Asset: asset, Action: "supply", Amount: amount.String()})
					code := apiCode(err)
					if code != "simulation_effects" || len(bridge.signTx) != before {
						t.Fatalf("allowance %s: %v", allowance, err)
					}
					t.Logf("allowance %s supply refused: %s", allowance, code)
				}
			}
			cycles := 1
			if asset == "WETH" {
				cycles = 20
			}
			for i := 0; i < cycles; i++ {
				withdrawAmount := amount.String()
				for _, action := range []string{"approve", "supply", "withdraw"} {
					requested := amount.String()
					if action == "withdraw" {
						requested = withdrawAmount
					}
					op, err := h.api.RequestLendingAction(ctx, LendingActionRequest{Asset: asset, Action: action, Amount: requested})
					if err != nil {
						t.Fatal(i, action, err)
					}
					settle(t, op)
					pos, err := h.api.GetLendingPosition(ctx, struct{}{})
					if action == "supply" {
						for _, r := range pos.Reserves {
							if r.Asset == asset {
								withdrawAmount = r.Supplied
							}
						}
					}
					if err != nil || len(pos.History) == 0 || pos.History[0].Status != "confirmed" || pos.History[0].Operation != op.OperationID {
						t.Fatalf("round %d %s: %+v %v", i, action, pos.History, err)
					}
				}
			}
		})
	}

	// --- Plan rows added 2026-11-27 -------------------------------------

	limitID := func(t *testing.T, req CreateOrderRequest) OrderIDRequest {
		t.Helper()
		created, err := h.api.CreateOrder(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		return OrderIDRequest{ID: created.Order.ID}
	}
	trigger := func(t *testing.T, id OrderIDRequest) store.TradeOrder {
		t.Helper()
		if err := h.api.runTradeEngineOnce(ctx); err != nil {
			t.Fatal(err)
		}
		o, err := h.store.GetTradeOrder(ctx, id.ID)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	// approveAndSend prepares and approves a fill, then plays the wallet by
	// sending the reviewed call from the impersonated fork account.
	approveAndSend := func(t *testing.T, id OrderIDRequest, gas string) (common.Hash, WalletOperationInfo) {
		t.Helper()
		review, err := h.api.PrepareOrderFill(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		op, err := h.api.ApproveOrderFill(ctx, ApproveOrderFillRequest{ID: id.ID, RiskHash: review.Review.RiskHash})
		if err != nil {
			t.Fatal(err)
		}
		r := bridge.signTx[len(bridge.signTx)-1]
		tx := map[string]string{"from": owner.Checksum(), "to": r.To, "data": "0x" + hex.EncodeToString(r.Data), "value": "0x" + r.ValueWei.BigInt().Text(16), "gas": gas}
		raw := rpc(t, "eth_sendTransaction", tx)
		var hash common.Hash
		if err := json.Unmarshal(raw, &hash); err != nil {
			t.Fatal(err)
		}
		return hash, op.Operation
	}
	fillsFor := func(t *testing.T, id string) int {
		t.Helper()
		fills, err := h.store.ListTradeFills(ctx, core.Sepolia, owner)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, f := range fills {
			if f.OrderID == id {
				n++
			}
		}
		return n
	}
	word := func(a core.Address) string {
		s := strings.ToLower(strings.TrimPrefix(a.Checksum(), "0x"))
		return strings.Repeat("0", 64-len(s)) + s
	}
	// swapETH sells wei of ETH into the allowed 0.05% USDC pool, which moves
	// the spot price down. Nothing is signed by the product.
	swapETH := func(t *testing.T, wei *big.Int, fee uint32) {
		t.Helper()
		reg, err := registry.Load(core.Sepolia)
		if err != nil {
			t.Fatal(err)
		}
		v, _ := reg.V3TradeVenue()
		usdc, _ := reg.BySymbol("USDC")
		n := fmt.Sprintf("%064s", strings.TrimPrefix(wei.Text(16), "0x"))
		n = strings.ReplaceAll(n, " ", "0")
		data := "0x04e45aaf" + word(v.WETH9) + word(usdc.Address) + fmt.Sprintf("%064x", fee) + word(owner) + n + strings.Repeat("0", 64) + strings.Repeat("0", 64)
		// A failing probe stops here with the revert reason in the message.
		_ = rpc(t, "eth_call", map[string]string{"from": owner.Checksum(), "to": v.Router.Checksum(), "data": data, "value": "0x" + wei.Text(16)}, "latest")
		raw := rpcLong(t, "eth_sendTransaction", map[string]string{"from": owner.Checksum(), "to": v.Router.Checksum(), "data": data, "value": "0x" + wei.Text(16), "gas": "0x7a1200"})
		var receipt struct {
			Status  string `json:"status"`
			GasUsed string `json:"gasUsed"`
			Logs    []struct {
				Address string `json:"address"`
			} `json:"logs"`
		}
		rpc(t, "anvil_mine", "0x1")
		if err := json.Unmarshal(rpc(t, "eth_getTransactionReceipt", json.RawMessage(raw)), &receipt); err != nil {
			t.Fatalf("swap receipt: %v", err)
		}
		if receipt.Status != "0x1" {
			t.Fatalf("swap %s fee %d reverted: gasUsed %s: %s", wei, fee, receipt.GasUsed, string(raw))
		}
	}

	t.Run("ST-11_reorg", func(t *testing.T) {
		req := limitRequest()
		req.Price = "1"
		id := limitID(t, req)
		if o := trigger(t, id); o.State != "triggered" {
			t.Fatalf("trigger: %+v", o)
		}
		review, err := h.api.PrepareOrderFill(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		op, err := h.api.ApproveOrderFill(ctx, ApproveOrderFillRequest{ID: id.ID, RiskHash: review.Review.RiskHash})
		if err != nil {
			t.Fatal(err)
		}
		// Snapshot before the fill is mined, so the mined block can be
		// discarded exactly as anvil_reorg would.
		snap := rpc(t, "evm_snapshot")
		r := bridge.signTx[len(bridge.signTx)-1]
		raw := rpc(t, "eth_sendTransaction", map[string]string{"from": owner.Checksum(), "to": r.To, "data": "0x" + hex.EncodeToString(r.Data), "value": "0x" + r.ValueWei.BigInt().Text(16), "gas": "0x30d40"})
		var hash common.Hash
		if err := json.Unmarshal(raw, &hash); err != nil {
			t.Fatal(err)
		}
		ok, err := RecordWalletAction(ctx, h.api, walletbridge.Result{OperationID: op.Operation.OperationID, Kind: walletbridge.KindSignTx, Status: walletbridge.StatusOK, SignTx: &walletbridge.SignTxResult{TxHash: hash}})
		if !ok || err != nil {
			t.Fatal("wallet result", err)
		}
		if err := h.api.runTradeEngineOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if o, _ := h.store.GetTradeOrder(ctx, id.ID); o.State != "filling" || fillsFor(t, id.ID) != 0 {
			t.Fatalf("before confirmations: %+v fills %d", o, fillsFor(t, id.ID))
		}
		// Discard the block that holds the fill.
		if string(rpc(t, "evm_revert", snap)) != "true" {
			t.Fatal("revert failed")
		}
		if err := h.api.runTradeEngineOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if o, _ := h.store.GetTradeOrder(ctx, id.ID); o.State != "filling" || fillsFor(t, id.ID) != 0 {
			t.Fatalf("after reorg: %+v fills %d", o, fillsFor(t, id.ID))
		}
		// Re-send the same call and give it two descendants. The node may
		// re-mine the old transaction or accept a new one with the same fields.
		rpc(t, "anvil_mine", "0x2")
		if rawNow := rpc(t, "eth_getTransactionReceipt", json.RawMessage(raw)); string(rawNow) == "null" {
			again := rpc(t, "eth_sendTransaction", map[string]string{"from": owner.Checksum(), "to": r.To, "data": "0x" + hex.EncodeToString(r.Data), "value": "0x" + r.ValueWei.BigInt().Text(16), "gas": "0x30d40"})
			var second common.Hash
			if err := json.Unmarshal(again, &second); err != nil {
				t.Fatal(err)
			}
			if second != hash {
				if ok, err := RecordWalletAction(ctx, h.api, walletbridge.Result{OperationID: op.Operation.OperationID, Kind: walletbridge.KindSignTx, Status: walletbridge.StatusOK, SignTx: &walletbridge.SignTxResult{TxHash: second}}); err != nil {
					t.Fatalf("re-record: %v %t", err, ok)
				}
			}
			rpc(t, "anvil_mine", "0x2")
		}
		if err := h.api.runTradeEngineOnce(ctx); err != nil {
			t.Fatal(err)
		}
		o, err := h.store.GetTradeOrder(ctx, id.ID)
		if err != nil || o.State != "filled" || fillsFor(t, id.ID) != 1 {
			t.Fatalf("after confirmations: %+v fills %d: %v", o, fillsFor(t, id.ID), err)
		}
	})

	t.Run("ST-12_duplicate_hash", func(t *testing.T) {
		req := limitRequest()
		req.Price = "1"
		id := limitID(t, req)
		if o := trigger(t, id); o.State != "triggered" {
			t.Fatalf("trigger: %+v", o)
		}
		hash, op := approveAndSend(t, id, "0x30d40")
		ok, err := RecordWalletAction(ctx, h.api, walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignTx, Status: walletbridge.StatusOK, SignTx: &walletbridge.SignTxResult{TxHash: hash}})
		if !ok || err != nil {
			t.Fatal("wallet result", err)
		}
		rpc(t, "anvil_mine", "0x2")
		if err := h.api.runTradeEngineOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if n := fillsFor(t, id.ID); n != 1 {
			t.Fatalf("fills after the receipt: %d", n)
		}
		// The same wallet answer and the same receipt recorded again.
		_, _ = RecordWalletAction(ctx, h.api, walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignTx, Status: walletbridge.StatusOK, SignTx: &walletbridge.SignTxResult{TxHash: hash}})
		fills, err := h.store.ListTradeFills(ctx, core.Sepolia, owner)
		if err != nil {
			t.Fatal(err)
		}
		var mine store.TradeFill
		for _, f := range fills {
			if f.OrderID == id.ID {
				mine = f
			}
		}
		if err := h.store.RecordTradeFill(ctx, mine); err != nil {
			t.Fatal("idempotent record", err)
		}
		if err := h.api.runTradeEngineOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if n := fillsFor(t, id.ID); n != 1 {
			t.Fatalf("duplicate fill rows: %d", n)
		}
	})

	t.Run("ST-13_fill_reverted", func(t *testing.T) {
		req := limitRequest()
		req.Price = "1"
		id := limitID(t, req)
		if o := trigger(t, id); o.State != "triggered" {
			t.Fatalf("trigger: %+v", o)
		}
		hash, op := approveAndSend(t, id, "0x186a0") // 100k gas: below the fill's needs
		ok, err := RecordWalletAction(ctx, h.api, walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignTx, Status: walletbridge.StatusOK, SignTx: &walletbridge.SignTxResult{TxHash: hash}})
		if !ok || err != nil {
			t.Fatal("wallet result", err)
		}
		var receipt struct{ Status string }
		if err := json.Unmarshal(rpc(t, "eth_getTransactionReceipt", hash), &receipt); err != nil || receipt.Status != "0x0" {
			t.Fatalf("receipt: %v %+v", err, receipt)
		}
		rpc(t, "anvil_mine", "0x2")
		if err := h.api.runTradeEngineOnce(ctx); err != nil {
			t.Fatal(err)
		}
		o, err := h.store.GetTradeOrder(ctx, id.ID)
		if err != nil || o.State != "armed" || o.Reason != "fill_reverted" || o.PendingTx != ([32]byte{}) {
			t.Fatalf("reverted fill: %+v %v", o, err)
		}
		if n := fillsFor(t, id.ID); n != 0 {
			t.Fatalf("fills after a revert: %d", n)
		}
	})

	t.Run("ST-04_05_price_and_twap", func(t *testing.T) {
		defer func() {
			h.nowMu.Lock()
			h.now = time.Now()
			h.nowMu.Unlock()
			rpc(t, "evm_mine", fmt.Sprintf("%d", time.Now().Unix()))
		}()
		ethWei := func(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(1e18)) }
		advance := func(t *testing.T, d time.Duration) {
			t.Helper()
			h.nowMu.Lock()
			h.now = time.Now().Add(d)
			at := h.now.Unix()
			h.nowMu.Unlock()
			rpc(t, "evm_mine", fmt.Sprintf("%d", at))
		}

		// moveMarket sells ETH into the fee-100 and fee-500 USDC pools, so the
		// pool a small order quotes from has moved either way.
		moveMarket := func(t *testing.T) {
			t.Helper()
			swapETH(t, big.NewInt(500000000000000000), 100)
			swapETH(t, ethWei(12), 500)
			swapETH(t, ethWei(6), 3000)
			swapETH(t, ethWei(120), 10000)
			// Uniswap records the tick in force at the start of a block, so the
			// big swaps above leave the last observation at the old tick. One
			// more swap per pool in a later block records the moved tick.
			for _, fee := range []uint32{100, 500, 3000, 10000} {
				swapETH(t, big.NewInt(1000000), fee)
			}
		}

		// ST-04: a limit the market does not meet, then one big swap.
		func() {
			snap := rpc(t, "evm_snapshot")
			defer func() { rpc(t, "evm_revert", snap) }()
			notMet := CreateOrderRequest{Kind: "limit", AssetIn: "USDC", AssetOut: "ETH", AmountIn: "0.1", PriceBase: "ETH", PriceQuote: "USDC", Op: "lte", Price: "41000", ExpiresInS: 3600}
			id := limitID(t, notMet)
			if o := trigger(t, id); o.State != "armed" || o.Reason != "waiting_price" {
				t.Fatalf("before the swap: %+v", o)
			}
			moveMarket(t)
			if o := trigger(t, id); o.State != "armed" || o.Reason != "waiting_price" {
				t.Fatalf("the order must wait for the time-weighted price: %+v", o)
			}
			advance(t, 900*time.Second)
			if o := trigger(t, id); o.State != "triggered" {
				t.Fatalf("after the window moved: %+v", o)
			}
		}()

		// ST-05: an order that is met, then a swap that moves the price away.
		func() {
			snap := rpc(t, "evm_snapshot")
			defer func() { rpc(t, "evm_revert", snap) }()
			advance(t, 0)
			met := CreateOrderRequest{Kind: "limit", AssetIn: "ETH", AssetOut: "USDC", AmountIn: "0.01", PriceBase: "ETH", PriceQuote: "USDC", Op: "gte", Price: "42000", ExpiresInS: 3600}
			id := limitID(t, met)
			if o := trigger(t, id); o.State != "triggered" {
				t.Fatalf("trigger: %+v", o)
			}
			moveMarket(t)
			advance(t, 900*time.Second)
			reg, _ := registry.Load(core.Sepolia)
			v, _ := reg.V3TradeVenue()
			data := "0x883bdbfd" + fmt.Sprintf("%064x", 32) + fmt.Sprintf("%064x", 2) + fmt.Sprintf("%064x", 600) + fmt.Sprintf("%064x", 0)
			for _, p := range v.Pools {
				raw := rpc(t, "eth_call", map[string]string{"to": p.Address.Checksum(), "data": data}, "latest")
				b, _ := hexutil.Decode(string(raw))
				if len(b) >= 96 {
					first := new(big.Int).SetBytes(b[64:96])
					second := new(big.Int).SetBytes(b[96:128])
					delta := new(big.Int).Sub(second, first)
					delta.Div(delta, big.NewInt(600))
					t.Logf("pool %d: 600 s mean tick %s after the move", p.Fee, delta)
				}
			}
			review, err := h.api.PrepareOrderFill(ctx, id)
			if apiCode(err) != "price_moved" {
				t.Logf("review: %+v err %v", review.Review, err)
				t.Fatalf("PrepareOrderFill: %v (%s)", err, apiCode(err))
			}
			if o, _ := h.store.GetTradeOrder(ctx, id.ID); o.State != "armed" || o.Reason != "price_moved" {
				t.Fatalf("order after price_moved: %+v", o)
			}
		}()
	})

	t.Run("SS-03_cancel_race", func(t *testing.T) {
		legal := func(evts []store.TradeOrderEvent) bool {
			prev := ""
			for _, e := range evts {
				if e.FromState == "" { // creation
					prev = e.ToState
					continue
				}
				if e.FromState != prev || !order.CanMove(order.State(e.FromState), order.State(e.ToState)) {
					return false
				}
				prev = e.ToState
			}
			return true
		}
		for i := 0; i < 100; i++ {
			req := limitRequest()
			req.Price = "1"
			id := limitID(t, req)
			o, err := h.store.GetTradeOrder(ctx, id.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := h.api.moveOrder(ctx, o, order.Triggered, "test"); !ok {
				t.Fatalf("round %d: could not trigger", i)
			}
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); _, _ = h.api.CancelOrder(ctx, id) }()
			go func() { defer wg.Done(); _ = h.api.runTradeEngineOnce(ctx) }()
			wg.Wait()
			final, err := h.store.GetTradeOrder(ctx, id.ID)
			if err != nil {
				t.Fatal(err)
			}
			if final.State != "cancelled" && final.State != "triggered" {
				t.Fatalf("round %d: final state %s", i, final.State)
			}
			evts, err := h.store.ListTradeOrderEvents(ctx, id.ID)
			if err != nil || !legal(evts) {
				t.Fatalf("round %d: events %+v: %v", i, evts, err)
			}
			if final.State == "triggered" {
				if _, err := h.api.CancelOrder(ctx, id); err != nil {
					t.Fatalf("round %d: cleanup cancel: %v", i, err)
				}
			}
		}
	})

	t.Run("SF-05_pool_code", func(t *testing.T) {
		snap := rpc(t, "evm_snapshot")
		defer func() {
			if string(rpc(t, "evm_revert", snap)) != "true" {
				t.Error("revert failed")
			}
		}()
		req := limitRequest()
		req.Price = "1"
		id := limitID(t, req)
		if o := trigger(t, id); o.State != "triggered" {
			t.Fatalf("trigger: %+v", o)
		}
		reg, err := registry.Load(core.Sepolia)
		if err != nil {
			t.Fatal(err)
		}
		v, _ := reg.V3TradeVenue()
		for _, p := range v.Pools {
			rpc(t, "anvil_setCode", p.Address.Checksum(), "0x")
		}
		rpc(t, "anvil_mine", "0x1")
		before := len(bridge.signTx)
		if _, err := h.api.PrepareOrderFill(ctx, id); err == nil {
			t.Fatal("PrepareOrderFill accepted a pool with no code")
		} else {
			t.Logf("PrepareOrderFill on a removed pool: %v", err)
		}
		if len(bridge.signTx) != before {
			t.Fatal("wallet opened")
		}
		if err := h.api.runTradeEngineOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if o, _ := h.store.GetTradeOrder(ctx, id.ID); o.State == "filled" {
			t.Fatalf("order filled with no pool: %+v", o)
		}
	})

	t.Run("SF-02_stale_head", func(t *testing.T) {
		// The reader refuses a head older than two minutes, measured against
		// the API clock. Move that clock past the limit instead of waiting.
		h.nowMu.Lock()
		previous := h.now
		h.now = time.Now().Add(3 * time.Minute)
		h.nowMu.Unlock()
		defer func() { h.nowMu.Lock(); h.now = previous; h.nowMu.Unlock() }()
		if _, err := h.api.GetStakingPosition(ctx, struct{}{}); apiCode(err) != "rpc_stale_head" {
			t.Fatalf("stale read: %v (%s)", err, apiCode(err))
		}
		if _, err := h.api.GetLendingPosition(ctx, struct{}{}); apiCode(err) != "rpc_stale_head" {
			t.Fatalf("stale lending read: %v (%s)", err, apiCode(err))
		}
		// A fresh head is accepted again once the clock agrees.
		h.nowMu.Lock()
		h.now = time.Now()
		h.nowMu.Unlock()
		rpc(t, "evm_mine", fmt.Sprintf("%d", time.Now().Unix()))
		if _, err := h.api.GetStakingPosition(ctx, struct{}{}); err != nil {
			t.Fatalf("after mining: %v", err)
		}
	})

}
