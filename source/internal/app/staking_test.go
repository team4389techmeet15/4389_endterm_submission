package app

import (
	"context"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// fakeActionBridge records wallet requests instead of opening a browser.
type fakeActionBridge struct {
	signTx  []walletbridge.SignTxRequest
	batches []walletbridge.SendBatchRequest
}

func (f *fakeActionBridge) StartSignTx(ctx context.Context, _ string, req walletbridge.SignTxRequest) (walletbridge.Operation, error) {
	op := walletbridge.Operation{OperationID: fmt.Sprintf("op_%s_%d", req.Summary.Kind, len(f.signTx)), Kind: walletbridge.KindSignTx, MatchingCode: "TEST", TargetChainID: req.ChainID, ExpiresAt: time.Now().Add(time.Minute)}
	if req.BeforeOpen != nil {
		if err := req.BeforeOpen(ctx, op); err != nil {
			return walletbridge.Operation{}, err
		}
	}
	f.signTx = append(f.signTx, req)
	return op, nil
}

func (f *fakeActionBridge) StartSendBatch(ctx context.Context, _ string, req walletbridge.SendBatchRequest) (walletbridge.Operation, error) {
	op := walletbridge.Operation{OperationID: fmt.Sprintf("op_batch_%d", len(f.batches)), Kind: walletbridge.KindSendBatch, MatchingCode: "TEST", TargetChainID: req.ChainID, ExpiresAt: time.Now().Add(time.Minute)}
	if req.BeforeOpen != nil {
		if err := req.BeforeOpen(ctx, op); err != nil {
			return walletbridge.Operation{}, err
		}
	}
	f.batches = append(f.batches, req)
	return op, nil
}

func (f *fakeActionBridge) StartRequestGrant(context.Context, string, walletbridge.RequestGrantRequest) (walletbridge.Operation, error) {
	return walletbridge.Operation{}, nil
}

func (f *fakeActionBridge) StartSignCall(context.Context, string, walletbridge.SignCallRequest) (walletbridge.Operation, error) {
	return walletbridge.Operation{}, fmt.Errorf("fakeActionBridge: StartSignCall unused")
}

func (f *fakeActionBridge) StartDisableGrant(context.Context, string, walletbridge.DisableGrantRequest) (walletbridge.Operation, error) {
	return walletbridge.Operation{}, fmt.Errorf("fakeActionBridge: StartDisableGrant unused")
}

func TestStakingRequestRefusalsOffline(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()
	if _, err := h.api.RequestStakingAction(ctx, StakingActionRequest{Action: "submit", Amount: "1"}); err == nil {
		t.Error("staking without a bridge accepted")
	}
	h.api.actionBridge = &fakeActionBridge{}
	if _, err := h.api.RequestStakingAction(ctx, StakingActionRequest{Action: "submit", Amount: "1"}); err == nil || !strings.Contains(err.Error(), "browser wallet") {
		t.Errorf("no wallet: %v", err)
	}
	chain := uint64(core.Sepolia)
	if err := h.store.SetWalletState(ctx, store.WalletState{Source: store.WalletSourceBridge, Address: core.Address{19: 1}, ReportedChainID: &chain, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	for _, req := range []StakingActionRequest{{Action: "submit", Amount: "0"}, {Action: "submit", Amount: "-1"}, {Action: "withdraw", Amount: "1"}} {
		if _, err := h.api.RequestStakingAction(ctx, req); err == nil {
			t.Errorf("%+v accepted", req)
		}
	}
	anvil := uint64(core.Anvil)
	_ = h.store.SetWalletState(ctx, store.WalletState{Source: store.WalletSourceBridge, Address: core.Address{19: 1}, ReportedChainID: &anvil, UpdatedAtMs: 2})
	if _, err := h.api.RequestStakingAction(ctx, StakingActionRequest{Action: "submit", Amount: "1"}); err == nil {
		t.Error("wallet on Anvil accepted")
	}
}

// TestStakingFullPathOnSepolia drives a stake through the app's real path on
// live Sepolia up to the wallet (a fake bridge records the request), then a
// wallet rejection. It also reads the position and refuses a wrap without
// stETH. Nothing is signed or sent.
//
//	AL_TRADE_SEPOLIA_RPC=https://ethereum-sepolia-rpc.publicnode.com AL_TRADE_OWNER=0x... \
//	  go test -tags purego -run TestStakingFullPathOnSepolia -v ./internal/app/
func TestStakingFullPathOnSepolia(t *testing.T) {
	url, rawOwner := os.Getenv("AL_TRADE_SEPOLIA_RPC"), os.Getenv("AL_TRADE_OWNER")
	if url == "" || rawOwner == "" {
		t.Skip("set AL_TRADE_SEPOLIA_RPC and AL_TRADE_OWNER (a Sepolia account with at least 0.02 ETH)")
	}
	owner, err := core.ParseAddress(rawOwner)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	h := newTestHarness(t)
	h.nowMu.Lock()
	h.now = time.Now()
	h.nowMu.Unlock()
	id, _ := secrets.NewID()
	if err := h.secrets.Put(ctx, id, secrets.New([]byte(url))); err != nil {
		t.Fatal(err)
	}
	origin := url
	if i := strings.Index(origin[len("https://"):], "/"); i >= 0 {
		origin = origin[:len("https://")+i]
	}
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{ID: "sepolia", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: origin, SecretRef: id, CreatedAtMs: 1, UpdatedAtMs: 1}, true); err != nil {
		t.Fatal(err)
	}
	chain := uint64(core.Sepolia)
	if err := h.store.SetWalletState(ctx, store.WalletState{Source: store.WalletSourceBridge, Address: owner, ReportedChainID: &chain, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	bridge := &fakeActionBridge{}
	h.api.actionBridge = bridge

	pos, err := h.api.GetStakingPosition(ctx, struct{}{})
	if err != nil {
		t.Fatalf("GetStakingPosition: %v", err)
	}
	if pos.Paused || pos.StakeLimit == "0" || pos.StETHPerWstETH == "" || pos.Block == 0 {
		t.Fatalf("position = %+v", pos)
	}
	t.Logf("position at block %d: eth %s steth %s wsteth %s limit %s, 1 wstETH = %s stETH", pos.Block, pos.ETH, pos.StETH, pos.WstETH, pos.StakeLimit, pos.StETHPerWstETH)

	op, err := h.api.RequestStakingAction(ctx, StakingActionRequest{Action: "submit", Amount: "10000000000000000"})
	if err != nil {
		t.Fatalf("stake request: %v", err)
	}
	if len(bridge.signTx) != 1 {
		t.Fatalf("wallet requests = %d", len(bridge.signTx))
	}
	req := bridge.signTx[0]
	if req.Summary.Kind != "stake_submit" || req.Summary.Asset != "ETH" || req.ValueWei.String() != "10000000000000000" || req.ChainID != core.Sepolia {
		t.Errorf("wallet request = %+v", req.Summary)
	}
	if last := h.prompter.confirmReqs[len(h.prompter.confirmReqs)-1]; !strings.Contains(last.Message, "Stake 0.01 ETH") || !strings.Contains(last.Detail, "RPC-trusted") {
		t.Errorf("review dialog = %+v", last)
	}
	hist, _ := h.store.StakingHistory(ctx, owner.Checksum())
	if len(hist) != 1 || hist[0].Status != "awaiting_wallet" || hist[0].Operation != op.OperationID {
		t.Fatalf("history = %+v", hist)
	}
	if handled, err := RecordWalletAction(ctx, h.api, walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignTx, Status: walletbridge.StatusRejected}); !handled || err != nil {
		t.Fatalf("result routing: %v %v", handled, err)
	}
	hist, _ = h.store.StakingHistory(ctx, owner.Checksum())
	if hist[0].Status != "rejected" {
		t.Errorf("after rejection: %+v", hist[0])
	}

	// The same stake from chat (DA-95) reaches the wallet through the same path.
	if reply := runDefiToolCtx(t, ctx, h, "lido_staking_action", `{"action":"stake","amount":"0.01"}`); !strings.Contains(reply, "Opened your browser wallet to stake 0.01 ETH") || len(bridge.signTx) != 2 ||
		bridge.signTx[1].Summary.Kind != "stake_submit" || bridge.signTx[1].ValueWei.String() != "10000000000000000" {
		t.Errorf("chat stake: %q, wallet requests %d", reply, len(bridge.signTx))
	}
	// The chat reads are the tools the model calls.
	if reply := runDefiToolCtx(t, ctx, h, "lido_staking_balances", `{}`); !strings.Contains(reply, `"wsteth"`) || !strings.Contains(reply, `"block"`) {
		t.Errorf("staking read: %q", reply)
	}
	reply := runDefiToolCtx(t, ctx, h, "aave_lending_balances", `{}`)
	if strings.Contains(reply, "pinned block changed during verification") {
		reply = runDefiToolCtx(t, ctx, h, "aave_lending_balances", `{}`)
	}
	if !strings.Contains(reply, `"WETH"`) || !strings.Contains(reply, `"supplied"`) {
		t.Errorf("lending read: %q", reply)
	}
	if reply := runDefiToolCtx(t, ctx, h, "trading_orders", `{}`); strings.Contains(reply, `"state"`) {
		t.Errorf("orders read lists orders on a fresh wallet: %q", reply)
	}
	if reply := runDefiToolCtx(t, ctx, h, "lido_staking_action", `{"action":"wrap","amount":"1000"}`); !strings.Contains(reply, "less stETH") {
		t.Errorf("chat over-wrap: %q", reply)
	}

	// A wrap whose exact approval is missing goes to the wallet as one atomic batch of the
	// approval and the wrap. It needs an account that already holds at least 0.001 stETH.
	if steth, ok := new(big.Int).SetString(pos.StETH, 10); ok && steth.Cmp(big.NewInt(1e15)) >= 0 && pos.Allowance != "1000000000000000" {
		if _, err := h.api.RequestStakingAction(ctx, StakingActionRequest{Action: "wrap", Amount: "1000000000000000"}); err != nil {
			t.Fatalf("wrap without approval: %v", err)
		}
		if len(bridge.batches) != 1 || len(bridge.batches[0].Calls) != 2 ||
			bridge.batches[0].Calls[0].Summary.Kind != "stake_approve" || bridge.batches[0].Calls[1].Summary.Kind != "stake_wrap" {
			t.Fatalf("wallet batches = %+v", bridge.batches)
		}
		if last := h.prompter.confirmReqs[len(h.prompter.confirmReqs)-1]; !strings.Contains(last.Message, "Approve and wrap 0.001 stETH") || !strings.Contains(last.Message, "One atomic wallet batch") {
			t.Errorf("batch review dialog = %+v", last)
		}
	} else {
		t.Log("skipping the approve-and-wrap batch: the account holds less than 0.001 stETH or has that exact approval")
	}

	if _, err := h.api.RequestStakingAction(ctx, StakingActionRequest{Action: "wrap", Amount: "1000000000000000000000"}); err == nil || !strings.Contains(err.Error(), "less stETH") {
		t.Errorf("wrap beyond stETH balance: %v", err)
	}
	if _, err := h.api.RequestStakingAction(ctx, StakingActionRequest{Action: "unwrap", Amount: "1000000000000000000000"}); err == nil || !strings.Contains(err.Error(), "less wstETH") {
		t.Errorf("unwrap beyond wstETH balance: %v", err)
	}
}
