//go:build live

package app

import (
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/relay"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestCopyLive(t *testing.T) {
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	leaseHelperHost(t, h)

	ctx := t.Context()
	source := startAnvil(t, "--chain-id", "1")
	relayServer := relay.Start()
	t.Cleanup(func() { _ = relayServer.Close() })
	if !relayServer.Available() {
		t.Fatal(relayServer.UnavailableReason())
	}
	ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL: source, Journal: h.api.journal,
	}, egress.PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ep.Close)
	url, close := relayServer.OpenForkSession(ep, "test-copy-live", "test-copy-live")
	t.Cleanup(close)
	if url == "" {
		t.Fatal("relay did not open a fork session")
	}
	testAddress := "0x000000000000000000000000000000000000bEEF"
	for _, action := range []struct {
		method string
		params []any
	}{
		{"anvil_setCode", []any{anvilAccount0, "0xef0100" + strings.Repeat("00", 19) + "ee"}},
		{"anvil_mine", nil},
	} {
		if _, err := anvilCall(source, action.method, action.params...); err != nil {
			t.Fatal(err)
		}
	}
	const block = 1
	if err := h.api.archiveCheck(ctx, url, block); err != nil {
		t.Fatal(err)
	}
	sess := &localnetCopySession{url: url, block: block, close: func() {}}

	init := func(generation uint64) (string, HostSnapshot) {
		t.Helper()
		node := startAnvil(t, "--chain-id", "31337")
		host.setServices(HostServiceStatus{
			Service: ServiceLocalnet, State: "ready", Addr: strings.TrimPrefix(node, "http://"), Generation: generation,
		})
		snap, err := h.api.helperHost.LeasedSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.api.initializeLocalnetCopyLocked(ctx, snap, sess); err != nil {
			t.Fatal(err)
		}
		return node, snap
	}
	node, snap := init(1)
	if code, err := anvilCall(node, "eth_getCode", anvilAccount0, "latest"); err != nil || string(code) != `"0x"` {
		t.Fatalf("default account code = %s, %v", code, err)
	}
	if _, err := anvilCall(node, "eth_sendTransaction", map[string]any{
		"from": anvilAccount0, "to": testAddress, "value": "0x1234",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := anvilCall(node, "anvil_mine"); err != nil {
		t.Fatal(err)
	}
	if balance, err := anvilCall(node, "eth_getBalance", testAddress, "latest"); err != nil || string(balance) != `"0x1234"` {
		t.Fatalf("balance before saving = %s, %v", balance, err)
	}
	if err := h.api.saveLocalnetCopyLocked(ctx, snap); err != nil {
		t.Fatal(err)
	}
	node, _ = init(2)
	balance, err := anvilCall(node, "eth_getBalance", testAddress, "latest")
	if err != nil || string(balance) != `"0x1234"` {
		t.Fatalf("restored balance = %s, %v", balance, err)
	}
	if h.api.localnetCopy.restarted.Load() {
		t.Fatal("restored copy was marked as a fresh start")
	}
}

func TestCopyLiveStakingAndPaymentLog(t *testing.T) {
	url := os.Getenv("AL_LIVE_COPY_ANVIL_URL")
	if url == "" {
		t.Skip("AL_LIVE_COPY_ANVIL_URL names no local mainnet copy")
	}
	dest, err := egress.ValidateRPCURL(url)
	if err != nil || dest.Class != egress.ClassLoopbackHTTP {
		t.Fatal("AL_LIVE_COPY_ANVIL_URL must be a loopback URL")
	}
	protocols, err := registry.LoadProtocols(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	rpcCall := func(method string, args ...any) json.RawMessage {
		t.Helper()
		reply, err := anvilCall(url, method, args...)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		return reply
	}
	if chainID := rpcCall("eth_chainId"); string(chainID) != `"0x7a69"` {
		t.Fatalf("chain ID = %s, want 31337", chainID)
	}
	block, err := strconv.ParseUint(strings.TrimPrefix(strings.Trim(string(rpcCall("eth_blockNumber")), `"`), "0x"), 16, 64)
	if err != nil || block < protocols.VerifiedAtBlock {
		t.Fatalf("local copy block = %d, want at least %d", block, protocols.VerifiedAtBlock)
	}
	var snapshot string
	if err := json.Unmarshal(rpcCall("evm_snapshot"), &snapshot); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ok, err := anvilCall(url, "evm_revert", snapshot)
		if err != nil || string(ok) != "true" {
			t.Errorf("evm_revert = %s, %v", ok, err)
		}
	})

	owner, err := core.ParseAddress(anvilAccount0)
	if err != nil {
		t.Fatal(err)
	}
	stake := core.UnitsFromUint64(100_000_000_000_000_000)
	send := func(payload chain.Payload) []*types.Log {
		t.Helper()
		raw := rpcCall("eth_sendTransaction", map[string]any{
			"from": payload.From.Checksum(), "to": payload.To.Checksum(),
			"value": "0x" + payload.Value.BigInt().Text(16), "data": "0x" + hex.EncodeToString(payload.Data),
		})
		var hash string
		if err := json.Unmarshal(raw, &hash); err != nil {
			t.Fatal(err)
		}
		rpcCall("anvil_mine")
		var receipt *types.Receipt
		if err := json.Unmarshal(rpcCall("eth_getTransactionReceipt", hash), &receipt); err != nil || receipt == nil || receipt.Status != types.ReceiptStatusSuccessful {
			t.Fatalf("transaction %s did not succeed: %+v, %v", hash, receipt, err)
		}
		return receipt.Logs
	}
	tokenBalance := func(token core.Address) *big.Int {
		t.Helper()
		result := rpcCall("eth_call", map[string]string{
			"to": token.Checksum(), "data": "0x70a08231" + strings.Repeat("0", 24) + hex.EncodeToString(owner[:]),
		}, "latest")
		var hexBalance string
		err := json.Unmarshal(result, &hexBalance)
		balance, ok := new(big.Int).SetString(strings.TrimPrefix(hexBalance, "0x"), 16)
		if err != nil || !ok {
			t.Fatalf("balanceOf = %s, %v", result, err)
		}
		return balance
	}

	stETH := protocols.Lido.StETH
	before := tokenBalance(stETH)
	submit, err := build.LidoSubmit(core.Anvil, owner, stETH, stake)
	if err != nil {
		t.Fatal(err)
	}
	send(submit)
	if tokenBalance(stETH).Cmp(before) <= 0 {
		t.Fatal("Lido did not credit stETH")
	}
	rETH := protocols.RocketPool.RETH
	before = tokenBalance(rETH)
	deposit, err := build.RocketDeposit(core.Anvil, owner, protocols.RocketPool.DepositPool, stake)
	if err != nil {
		t.Fatal(err)
	}
	send(deposit)
	if tokenBalance(rETH).Cmp(before) <= 0 {
		t.Fatal("Rocket Pool did not credit rETH")
	}
	payment := chain.Payment{
		ChainID: core.Anvil, From: owner, To: core.Address{0: 0x5d, 19: 1},
		Asset: "stETH", Token: stETH, Decimals: 18, Amount: core.UnitsFromUint64(1_000_000_000_000_000),
	}
	transfer, err := build.Transfer(payment)
	if err != nil {
		t.Fatal(err)
	}
	rawLogs := send(transfer)
	logs := make([]types.Log, len(rawLogs))
	for i, log := range rawLogs {
		logs[i] = *log
	}
	if differences := sim.CheckLogs(payment, logs, false, false); len(differences) != 0 {
		t.Fatalf("stETH payment log check: %v", differences)
	}
}
