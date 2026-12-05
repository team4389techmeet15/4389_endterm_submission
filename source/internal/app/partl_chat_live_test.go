package app

import (
	"context"
	"encoding/json"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/cctp"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
	"accesslayer/internal/xchain"
)

// TestPartLChatOnSepolia drives every Part L DeFi tool call on live Sepolia. Only the wallet bridge is a test double, so nothing can be
// signed; the chain bridges, destination reads, and Circle fee read are real.
//
//	AL_TRADE_SEPOLIA_RPC=https://ethereum-sepolia-rpc.publicnode.com \
//	  go test -tags purego -run TestPartLChatOnSepolia -v ./internal/app/
func TestPartLChatOnSepolia(t *testing.T) {
	url := strings.TrimSpace(os.Getenv("AL_TRADE_SEPOLIA_RPC"))
	if url == "" {
		t.Skip("set AL_TRADE_SEPOLIA_RPC")
	}
	for _, wallet := range []struct{ name, address string }{
		{"smart account", "0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4"},
		{"plain EOA", "0x75C0c372da875a4Fc78E8A37f58618a6D18904e8"},
	} {
		t.Run(wallet.name, func(t *testing.T) {
			runPartLChat(t, url, wallet.address)
		})
	}
}

func runPartLChat(t *testing.T, url, rawOwner string) {
	t.Helper()
	ctx := context.Background()
	h := newTestHarness(t)
	h.nowMu.Lock()
	h.now = time.Now()
	h.nowMu.Unlock()
	owner, err := core.ParseAddress(rawOwner)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := secrets.NewID()
	if err := h.secrets.Put(ctx, id, secrets.New([]byte(url))); err != nil {
		t.Fatal(err)
	}
	origin := url
	if i := strings.Index(origin[len("https://"):], "/"); i >= 0 {
		origin = origin[:len("https://")+i]
	}
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: "sepolia", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: origin,
		SecretRef: id, CreatedAtMs: 1, UpdatedAtMs: 1,
	}, true); err != nil {
		t.Fatal(err)
	}
	chain := uint64(core.Sepolia)
	if err := h.store.SetWalletState(ctx, store.WalletState{
		Source: store.WalletSourceBridge, Address: owner, ReportedChainID: &chain, UpdatedAtMs: 1,
	}); err != nil {
		t.Fatal(err)
	}
	bridge := &fakeActionBridge{}
	h.api.actionBridge = bridge

	// Block numbers for the section 12 record.
	ep, _ := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, Journal: nopTestJournal{}, DestinationLabel: origin}, egress.PurposeRPC)
	defer ep.Close()
	client, _ := rpc.New(ep)
	block := func() uint64 {
		raw, err := client.Call(ctx, "eth_blockNumber")
		if err != nil {
			return 0
		}
		var hexBlock string
		if json.Unmarshal(raw, &hexBlock) != nil {
			return 0
		}
		n, _ := new(big.Int).SetString(strings.TrimPrefix(hexBlock, "0x"), 16)
		if n == nil {
			return 0
		}
		return n.Uint64()
	}

	// Each chat request of the earlier grammar is now the tool call a model makes for it.
	calls := map[string][2]string{
		"set up flash loans":                   {"flash_arbitrage_action", `{"action":"setup"}`},
		"flash status":                         {"defi_read", `{"what":"flash_status"}`},
		"find a flash arbitrage":               {"defi_read", `{"what":"flash_quote"}`},
		"flash arbitrage 100 USDC":             {"flash_arbitrage_action", `{"action":"run","asset":"USDC","amount":"100"}`},
		"bridge 0.001 ETH to Base Sepolia":     {"bridge_action", `{"action":"bridge_eth","destination":"Base Sepolia","amount":"0.001"}`},
		"bridge 0.001 ETH to OP Sepolia":       {"bridge_action", `{"action":"bridge_eth","destination":"OP Sepolia","amount":"0.001"}`},
		"bridge 0.001 ETH to Arbitrum Sepolia": {"bridge_action", `{"action":"bridge_eth","destination":"Arbitrum Sepolia","amount":"0.001"}`},
		"send 1 USDC to Base Sepolia":          {"bridge_action", `{"action":"send_usdc","destination":"Base Sepolia","amount":"1"}`},
		"show my bridge transfers":             {"defi_read", `{"what":"bridge_history"}`},
		"show my flash loans":                  {"defi_read", `{"what":"flash_history"}`},
	}
	send := func(t *testing.T, text string) string {
		t.Helper()
		call, ok := calls[text]
		if !ok {
			t.Fatalf("no tool call for %q", text)
		}
		toolCtx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		reply := runDefiToolCtx(t, toolCtx, h, call[0], call[1])
		t.Logf("block %d: %q -> %q", block(), text, reply)
		return reply
	}
	last := func(t *testing.T) walletbridge.SignTxRequest { return bridge.signTx[len(bridge.signTx)-1] }

	setupReply := send(t, "set up flash loans")
	setupRequests := len(bridge.signTx)
	switch setupRequests {
	case 0:
		if !strings.Contains(setupReply, "already set up") {
			t.Fatalf("setup did not reach the wallet: %q", setupReply)
		}
		if reply := send(t, "flash status"); !strings.Contains(reply, "is verified") {
			t.Fatalf("existing receiver was not verified: %q", reply)
		}
	case 1:
		req := last(t)
		if req.Summary.Kind != "flash_deploy" || !strings.EqualFold(req.To, "0x4e59b44847b379578588920cA78FbF26c0B4956C") {
			t.Fatalf("setup request %+v", req.Summary)
		}
	default:
		t.Fatalf("unexpected setup requests %d: %q", setupRequests, setupReply)
	}

	reply := send(t, "find a flash arbitrage")
	if !strings.Contains(reply, "No opportunity at block") && !strings.Contains(reply, "best route borrows") {
		t.Fatalf("find reply %q", reply)
	}
	if n := len(bridge.signTx); n != setupRequests {
		t.Fatalf("find opened a wallet request")
	}

	reply = send(t, "flash arbitrage 100 USDC")
	// With a live opportunity, an owner whose receiver this test only asked the wallet to
	// deploy (the fixture bridge never sends it) is told to set up first, and nothing opens.
	notDeployed := setupRequests == 1 && strings.Contains(reply, "Say set up flash loans first")
	if !notDeployed && !strings.Contains(reply, "No opportunity at block") && !strings.Contains(reply, "Opened your browser wallet to run a 100 USDC flash arbitrage") {
		t.Fatalf("run reply %q", reply)
	}
	if notDeployed && len(bridge.signTx) != setupRequests {
		t.Fatal("a run without a deployed receiver opened a wallet request")
	}
	if strings.Contains(reply, "Opened your browser wallet") {
		if req := last(t); req.Summary.Kind != "flash_arb" {
			t.Fatalf("run request %+v", req.Summary)
		}
	}

	for _, dest := range []struct {
		command, to string
		value       string
	}{
		{"bridge 0.001 ETH to Base Sepolia", "0xfd0Bf71F60660E2f608ed56e1659C450eB113120", "1000000000000000"},
		{"bridge 0.001 ETH to OP Sepolia", "0xFBb0621E0B23b5478B630BD55a5f21f67730B0F1", "1000000000000000"},
		{"bridge 0.001 ETH to Arbitrum Sepolia", "0xaAe29B0366299461418F5324a79Afc425BE5ae21", ""},
	} {
		before := len(bridge.signTx)
		reply = send(t, dest.command)
		if !strings.Contains(reply, "Opened your browser wallet") || len(bridge.signTx) != before+1 {
			t.Fatalf("%s: %q", dest.command, reply)
		}
		req := last(t)
		if req.Summary.Kind != "bridge_deposit" || !strings.EqualFold(req.To, dest.to) || req.ChainID != core.Sepolia {
			t.Fatalf("%s request %+v to %s", dest.command, req.Summary, req.To)
		}
		if dest.value != "" && req.ValueWei.String() != dest.value {
			t.Fatalf("%s value %s", dest.command, req.ValueWei)
		}
		if dest.value == "" && req.ValueWei.BigInt().Cmp(big.NewInt(1e15)) <= 0 {
			t.Fatalf("Arbitrum value %s does not cover the fee buffer", req.ValueWei)
		}
		if req.Summary.Recipient != owner.Checksum() {
			t.Fatalf("%s recipient %s", dest.command, req.Summary.Recipient)
		}
	}

	// Without an exact allowance the approval and the burn go as one batch; with one, the burn alone.
	before, batches := len(bridge.signTx), len(bridge.batches)
	reply = send(t, "send 1 USDC to Base Sepolia")
	if !strings.Contains(reply, "Opened your browser wallet") || len(bridge.signTx)+len(bridge.batches) != before+batches+1 {
		t.Fatalf("cctp transfer: %q", reply)
	}
	if len(bridge.batches) > batches {
		calls := bridge.batches[len(bridge.batches)-1].Calls
		if len(calls) != 2 || calls[0].Summary.Kind != "cctp_approve" || !strings.EqualFold(calls[0].To, "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238") || calls[1].Summary.Kind != "cctp_burn" {
			t.Fatalf("cctp batch %+v", calls)
		}
	} else if req := last(t); req.Summary.Kind != "cctp_burn" {
		t.Fatalf("cctp request %+v", req.Summary)
	}

	if got := send(t, "show my bridge transfers"); !strings.Contains(got, "bridge") && !strings.Contains(got, "Recent bridge transfers") {
		t.Fatalf("bridge history %q", got)
	}
	// The history names the receiver deployment or, once a run was requested, the run.
	if got := send(t, "show my flash loans"); !strings.Contains(got, "Flash receiver") && !strings.Contains(got, "Flash arbitrage for") && !strings.Contains(got, "no tracked flash activity") {
		t.Fatalf("flash history %q", got)
	}
}

// nopTestJournal satisfies egress.Journal for the chat record.
type nopTestJournal struct{}

func (nopTestJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (nopTestJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

// TestPartLEgressReads records the two external reads Part L needs, through
// the same egress layer the app uses.
func TestPartLEgressReads(t *testing.T) {
	url := strings.TrimSpace(os.Getenv("AL_TRADE_SEPOLIA_RPC"))
	if url == "" {
		t.Skip("set AL_TRADE_SEPOLIA_RPC")
	}
	ctx := context.Background()
	h := newTestHarness(t)
	ep, _ := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, Journal: nopTestJournal{}}, egress.PurposeRPC)
	defer ep.Close()
	client, _ := rpc.New(ep)
	raw, err := client.Call(ctx, "eth_blockNumber")
	if err != nil {
		t.Fatal(err)
	}
	var hexBlock string
	_ = json.Unmarshal(raw, &hexBlock)
	block, _ := new(big.Int).SetString(strings.TrimPrefix(hexBlock, "0x"), 16)

	gas, err := h.api.destinationCall(ctx, xchain.ArbitrumSepolia, "eth_gasPrice")
	if err != nil {
		t.Fatalf("Arbitrum gas price: %v", err)
	}
	var gasHex string
	_ = json.Unmarshal(gas, &gasHex)
	gasWei, _ := new(big.Int).SetString(strings.TrimPrefix(gasHex, "0x"), 16)
	t.Logf("block %s: Arbitrum Sepolia eth_gasPrice via egress = %s wei", block, gasWei)

	fee, err := h.api.cctpFee(ctx, cctp.BaseDomain, big.NewInt(1_000_000))
	if err != nil {
		t.Fatalf("Circle forwarding fee: %v", err)
	}
	t.Logf("block %s: Circle Iris sandbox forwarding fee for 1 USDC to Base = %s base units (max fee used in the review)", block, fee)
}
