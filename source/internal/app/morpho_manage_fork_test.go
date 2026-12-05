package app

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/morpho"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// morphoFork is a harness on a loopback Anvil fork of Sepolia, with the test wallet
// impersonated as the connected browser wallet.
type morphoFork struct {
	t      *testing.T
	ctx    context.Context
	url    string
	h      *testHarness
	bridge *morphoForkBridge
	owner  core.Address
}

func newMorphoFork(t *testing.T) *morphoFork {
	t.Helper()
	url := os.Getenv("AL_MORPHO_FORK_RPC")
	if url == "" {
		t.Skip("set AL_MORPHO_FORK_RPC to a loopback Anvil fork of Sepolia")
	}
	ctx := context.Background()
	h := newTestHarness(t)
	ref, _ := secrets.NewID()
	if err := h.secrets.Put(ctx, ref, secrets.New([]byte(url))); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{ID: "fork", Label: "Sepolia fork", ChainID: core.Sepolia, SafeOrigin: url, SecretRef: ref, CreatedAtMs: 1, UpdatedAtMs: 1}, true); err != nil {
		t.Fatal(err)
	}
	owner, _ := core.ParseAddress("0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4")
	chain := uint64(core.Sepolia)
	if err := h.store.SetWalletState(ctx, store.WalletState{Source: store.WalletSourceBridge, Address: owner, ReportedChainID: &chain, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	// Each run starts from the same fork state and leaves it unchanged.
	var snap string
	_ = json.Unmarshal(forkRPC(t, url, "evm_snapshot"), &snap)
	t.Cleanup(func() { forkRPC(t, url, "evm_revert", snap) })
	f := &morphoFork{t: t, ctx: ctx, url: url, h: h, bridge: &morphoForkBridge{}, owner: owner}
	h.api.actionBridge = f.bridge
	forkRPC(t, url, "evm_setNextBlockTimestamp", time.Now().Unix())
	forkRPC(t, url, "evm_mine")
	forkRPC(t, url, "anvil_impersonateAccount", owner.LowerHex())
	forkRPC(t, url, "anvil_setCode", owner.LowerHex(), "0x")
	f.syncClock()
	return f
}

func (f *morphoFork) syncClock() {
	f.h.nowMu.Lock()
	f.h.now = time.Now()
	f.h.nowMu.Unlock()
}

// send sends one transaction from an impersonated account and waits for its receipt.
func (f *morphoFork) send(from, to core.Address, data []byte, value *big.Int) string {
	f.t.Helper()
	v := "0x0"
	if value != nil && value.Sign() > 0 {
		v = "0x" + value.Text(16)
	}
	var hash string
	_ = json.Unmarshal(forkRPC(f.t, f.url, "eth_sendTransaction", map[string]string{"from": from.LowerHex(), "to": to.LowerHex(), "data": fmt.Sprintf("0x%x", data), "value": v, "gas": "0x7a1200"}), &hash)
	forkRPC(f.t, f.url, "evm_mine")
	var rc struct{ Status string }
	for j := 0; j < 50; j++ {
		raw := forkRPC(f.t, f.url, "eth_getTransactionReceipt", hash)
		if string(raw) != "null" {
			_ = json.Unmarshal(raw, &rc)
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if rc.Status != "0x1" {
		f.t.Fatalf("transaction to %s did not succeed on the fork", to.Checksum())
	}
	return hash
}

// execute sends the last wallet request's calls and reports the wallet's answer the way
// the bridge does.
func (f *morphoFork) execute() {
	f.t.Helper()
	calls := f.bridge.calls[len(f.bridge.calls)-1]
	var actionHash string
	for _, c := range calls {
		to, _ := core.ParseAddress(c.To)
		hash := f.send(f.owner, to, c.Data, c.ValueWei.BigInt())
		if c.Summary.Kind != "morpho_approve" && c.Summary.Kind != "morpho_approve_vault" && c.Summary.Kind != "weth_wrap" && actionHash == "" {
			actionHash = hash
		}
	}
	var txHash [32]byte
	copy(txHash[:], hexBytes(f.t, actionHash))
	result := walletbridge.Result{OperationID: fmt.Sprintf("morpho_fork_%d", len(f.bridge.calls)-1), Status: walletbridge.StatusOK}
	if len(calls) > 1 {
		result.Kind, result.SendBatch = walletbridge.KindSendBatch, &walletbridge.SendBatchResult{TxHash: txHash, From: f.owner, ChainID: core.Sepolia}
	} else {
		result.Kind, result.SignTx = walletbridge.KindSignTx, &walletbridge.SignTxResult{TxHash: txHash, From: f.owner, ChainID: core.Sepolia}
	}
	if handled, err := RecordWalletAction(f.ctx, f.h.api, result); !handled || err != nil {
		f.t.Fatalf("wallet result not recorded: %v %v", handled, err)
	}
	f.syncClock()
}

func (f *morphoFork) review() string {
	r := f.h.prompter.confirmReqs
	return r[len(r)-1].Message
}

func (f *morphoFork) action(req MorphoActionRequest) {
	f.t.Helper()
	if _, err := f.h.api.RequestMorphoAction(f.ctx, req); err != nil {
		f.t.Fatalf("%+v: %v", req, err)
	}
	f.t.Logf("%s %s: %s", req.Action, req.Target, f.review())
	f.execute()
}

func (f *morphoFork) manage(req MorphoManageRequest) {
	f.t.Helper()
	if _, err := f.h.api.RequestMorphoManage(f.ctx, req); err != nil {
		f.t.Fatalf("%+v: %v", req, err)
	}
	f.t.Logf("%s: %s", req.Action, f.review())
	f.execute()
}

func (f *morphoFork) settle() {
	f.t.Helper()
	for i := 0; i < 3; i++ {
		forkRPC(f.t, f.url, "evm_mine")
	}
	f.syncClock()
	if err := f.h.api.reconcileMorpho(f.ctx, f.owner); err != nil {
		f.t.Fatal(err)
	}
}

func (f *morphoFork) view() MorphoView {
	f.t.Helper()
	v, err := f.h.api.GetMorpho(f.ctx, struct{}{})
	if err != nil {
		f.t.Fatal(err)
	}
	return v
}

func (v MorphoView) vault(key string) (MorphoVaultView, bool) {
	for _, x := range v.Vaults {
		if x.Key == key {
			return x, true
		}
	}
	return MorphoVaultView{}, false
}

func (v MorphoView) market(key string) (MorphoMarketView, bool) {
	for _, x := range v.Markets {
		if x.Key == key {
			return x, true
		}
	}
	return MorphoMarketView{}, false
}

// TestMorphoManageOnASepoliaFork runs tiers 3 and 4 and Vault V2 through the real app
// path on a fork, executing every wallet request: a Vault V2 deposit and withdrawals;
// creating a market and lending in it; creating an own vault, settling it from its
// receipt, setting caps, depositing, reallocating, setting a fee, and withdrawing; then a
// borrower made unhealthy by an oracle price drop, found by the liquidation scan, and
// liquidated.
//
//	anvil --fork-url <sepolia rpc> --chain-id 11155111 --port 8548 --block-time 2
//	AL_MORPHO_FORK_RPC=http://127.0.0.1:8548 go test -run TestMorphoManageOnASepoliaFork ./internal/app
func TestMorphoManageOnASepoliaFork(t *testing.T) {
	f := newMorphoFork(t)

	// Vault V2.
	f.action(MorphoActionRequest{Action: "vault_deposit", Target: "morpho-usdc-v2", Amount: "2"})
	if v, _ := f.view().vault("morpho-usdc-v2"); isZeroDecimal(v.Value) || v.Version != 2 {
		t.Fatalf("after the V2 deposit: %+v", v)
	}
	f.action(MorphoActionRequest{Action: "vault_withdraw", Target: "morpho-usdc-v2", Amount: "1"})
	f.action(MorphoActionRequest{Action: "vault_withdraw", Target: "morpho-usdc-v2", All: true})
	if v, _ := f.view().vault("morpho-usdc-v2"); v.Shares != "0" {
		t.Fatalf("after the V2 withdraw all: %+v", v)
	}

	// Create a market and lend in it.
	fresh := ""
	for _, k := range f.view().Creatable {
		if strings.HasPrefix(k, "weth-usdc-") && !strings.Contains(k, "p") {
			fresh = k
			break
		}
	}
	if fresh == "" {
		t.Skip("no uncreated weth-usdc market left on this Sepolia state")
	}
	m77, _ := morpho.MarketByKey(fresh)
	f.manage(MorphoManageRequest{Action: "create_market", Market: fresh})
	if _, err := f.h.api.RequestMorphoManage(f.ctx, MorphoManageRequest{Action: "create_market", Market: fresh}); !isAPIError(err, "market_exists") {
		t.Fatalf("creating it again: %v", err)
	}
	f.action(MorphoActionRequest{Action: "supply", Target: fresh, Amount: "3"})
	if m, ok := f.view().market(fresh); !ok || m.Supplied == "0" || m.LLTVPct != morpho.LLTVPercent(m77.Params.LLTV) {
		t.Fatalf("new market: %+v", m)
	}

	// Own vault: create, settle, caps, deposit, reallocate, fee, withdraw.
	f.manage(MorphoManageRequest{Action: "create_vault", Asset: "USDC", Name: "Fork Test Vault", Timelock: "0"})
	if _, ok := f.view().vault("my-fork-test-vault"); ok {
		t.Fatal("the vault was offered before its creation settled")
	}
	f.settle()
	if v, ok := f.view().vault("my-fork-test-vault"); !ok || !v.Own {
		t.Fatalf("own vault after settling: %+v %v", v, ok)
	}
	f.manage(MorphoManageRequest{Action: "vault_cap", Vault: "my-fork-test-vault", Market: "weth-usdc", Amount: "100"})
	f.manage(MorphoManageRequest{Action: "vault_cap", Vault: "my-fork-test-vault", Market: fresh, Amount: "50"})
	f.action(MorphoActionRequest{Action: "vault_deposit", Target: "my-fork-test-vault", Amount: "4"})
	f.manage(MorphoManageRequest{Action: "vault_reallocate", Vault: "my-fork-test-vault", Market: "weth-usdc", ToMarket: fresh, Amount: "2"})
	f.manage(MorphoManageRequest{Action: "vault_fee", Vault: "my-fork-test-vault", Amount: "5"})
	v, _ := f.view().vault("my-fork-test-vault")
	if v.FeePct != "5.00" || len(v.Allocations) != 2 || !strings.EqualFold(v.FeeRecipient, f.owner.Checksum()) {
		t.Fatalf("own vault after curation: %+v", v)
	}
	for _, al := range v.Allocations {
		t.Logf("allocation %s: cap %s supplied %s in queue %v", al.Market, al.Cap, al.Supplied, al.InQueue)
		if !al.InQueue || isZeroDecimal(al.Supplied) {
			t.Errorf("allocation %+v", al)
		}
	}
	logDefiRead(t, f.h.api, "morpho_my_vaults")
	if _, err := f.h.api.RequestMorphoManage(f.ctx, MorphoManageRequest{Action: "vault_fee", Vault: "my-fork-test-vault", Amount: "51"}); !isAPIError(err, "invalid_fee") {
		t.Fatalf("a 51%% fee: %v", err)
	}
	f.action(MorphoActionRequest{Action: "vault_withdraw", Target: "my-fork-test-vault", All: true})
	if v, _ := f.view().vault("my-fork-test-vault"); !isZeroDecimal(v.Value) && v.Value != "0.000001" {
		t.Fatalf("own vault after withdraw all: %+v", v) // at most one unit lost to rounding stays
	}
	// Rename: the owner's setName and setSymbol; the saved name and key follow once settled.
	if _, err := f.h.api.RequestMorphoManage(f.ctx, MorphoManageRequest{Action: "vault_rename", Vault: "my-fork-test-vault", Name: "[PERSON_1]"}); !isAPIError(err, "invalid_name") {
		t.Fatalf("a placeholder name: %v", err)
	}
	f.manage(MorphoManageRequest{Action: "vault_rename", Vault: "my-fork-test-vault", Name: "Fork Renamed", Symbol: "mvFR"})
	f.settle()
	if v, ok := f.view().vault("my-fork-renamed"); !ok || v.Name != "Fork Renamed" || !v.Own {
		t.Fatalf("vault after rename: %+v %v", v, ok)
	}
	if _, err := f.h.api.RequestMorphoManage(f.ctx, MorphoManageRequest{Action: "vault_rename", Vault: "my-fork-renamed", Name: "Fork Renamed", Symbol: "mvFR"}); !isAPIError(err, "name_unchanged") {
		t.Fatalf("an unchanged name: %v", err)
	}

	// A borrower in weth-usdc-77, made unhealthy by an oracle price drop on the fork.
	borrower := morpho.Must("0x70997970C51812dc3A010C7d01b50e0d17dc79C8") // Anvil's default account 1
	forkRPC(t, f.url, "anvil_setBalance", borrower.LowerHex(), "0xde0b6b3a7640000")
	forkRPC(t, f.url, "anvil_setCode", borrower.LowerHex(), "0x")
	forkRPC(t, f.url, "anvil_impersonateAccount", borrower.LowerHex())
	m := m77
	coll := big.NewInt(10_000_000_000_000_000) // 0.01 WETH
	f.send(borrower, morpho.WETH9, []byte{0xd0, 0xe3, 0x0d, 0xb0}, coll)
	d, _ := morpho.Approve(morpho.Blue, coll)
	f.send(borrower, morpho.WETH9, d, nil)
	d, _ = morpho.SupplyCollateral(m.Params, coll, borrower)
	f.send(borrower, morpho.Blue, d, nil)
	d, _ = morpho.Borrow(m.Params, big.NewInt(2_000_000), borrower, borrower)
	f.send(borrower, morpho.Blue, d, nil)
	f.syncClock()
	if _, err := f.h.api.RequestMorphoManage(f.ctx, MorphoManageRequest{Action: "liquidate", Market: fresh, Borrower: borrower.Checksum()}); !isAPIError(err, "not_liquidatable") {
		t.Fatalf("a healthy position was offered for liquidation: %v", err)
	}
	// The oracle now answers a sixteenth of its price: PUSH32 price, MSTORE, RETURN 32 bytes.
	raw := forkRPC(t, f.url, "eth_call", map[string]string{"to": m.Params.Oracle.LowerHex(), "data": fmt.Sprintf("0x%x", morpho.SelPrice)}, "latest")
	var priceHex string
	_ = json.Unmarshal(raw, &priceHex)
	price, _ := new(big.Int).SetString(strings.TrimPrefix(priceHex, "0x"), 16)
	low := new(big.Int).Quo(price, big.NewInt(16))
	forkRPC(t, f.url, "anvil_setCode", m.Params.Oracle.LowerHex(), fmt.Sprintf("0x7f%x60005260206000f3", low.FillBytes(make([]byte, 32))))
	forkRPC(t, f.url, "evm_mine")
	f.syncClock()

	list, err := f.h.api.GetMorphoLiquidations(f.ctx, struct{}{})
	if err != nil {
		t.Fatalf("liquidation scan: %v", err)
	}
	found := false
	for _, c := range list {
		if c.Borrower == borrower.Checksum() && c.Market == fresh && c.Liquidatable {
			found = true
		}
	}
	if !found {
		t.Fatalf("the unhealthy borrower is not in the scan: %+v", list)
	}
	logDefiRead(t, f.h.api, "morpho_liquidations")
	f.manage(MorphoManageRequest{Action: "liquidate", Market: fresh, Borrower: borrower.Checksum()})
	pos := forkRPC(t, f.url, "eth_call", map[string]string{"to": morpho.Blue.LowerHex(), "data": fmt.Sprintf("0x%x", morpho.Call(morpho.SelPosition, morpho.IDWord(m.Params.ID()), morpho.AddrWord(borrower)))}, "latest")
	var posHex string
	_ = json.Unmarshal(pos, &posHex)
	if len(posHex) < 2+3*64 || strings.Trim(posHex[2+64:2+128], "0") != "" {
		t.Fatalf("the borrower still has debt after liquidation: %s", posHex)
	}

	// Every action settles as confirmed.
	f.settle()
	rows, err := f.h.store.MorphoActions(f.ctx, f.owner.Checksum(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Status != "confirmed" {
			t.Errorf("%s %s settled as %s", r.Action, r.TargetKey, r.Status)
		}
	}
	logDefiRead(t, f.h.api, "morpho_history")
}
