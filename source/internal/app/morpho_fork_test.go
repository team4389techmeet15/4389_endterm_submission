package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/execution"
	"accesslayer/internal/model"
	"accesslayer/internal/morpho"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/walletbridge"
)

// morphoForkBridge captures the wallet request the app opens, like a browser wallet would
// receive it, so the test can execute it on the fork.
type morphoForkBridge struct {
	fakeActionBridge
	calls [][]walletbridge.BatchCallSpec
}

func (b *morphoForkBridge) StartSendBatch(ctx context.Context, _ string, req walletbridge.SendBatchRequest) (walletbridge.Operation, error) {
	op := walletbridge.Operation{OperationID: fmt.Sprintf("morpho_fork_%d", len(b.calls)), Kind: walletbridge.KindSendBatch, MatchingCode: "TEST", TargetChainID: core.Sepolia, ExpiresAt: time.Now().Add(time.Minute)}
	if req.BeforeOpen != nil {
		if err := req.BeforeOpen(ctx, op); err != nil {
			return walletbridge.Operation{}, err
		}
	}
	b.calls = append(b.calls, req.Calls)
	return op, nil
}

func (b *morphoForkBridge) StartSignTx(ctx context.Context, _ string, req walletbridge.SignTxRequest) (walletbridge.Operation, error) {
	op := walletbridge.Operation{OperationID: fmt.Sprintf("morpho_fork_%d", len(b.calls)), Kind: walletbridge.KindSignTx, MatchingCode: "TEST", TargetChainID: core.Sepolia, ExpiresAt: time.Now().Add(time.Minute)}
	if req.BeforeOpen != nil {
		if err := req.BeforeOpen(ctx, op); err != nil {
			return walletbridge.Operation{}, err
		}
	}
	b.calls = append(b.calls, []walletbridge.BatchCallSpec{{To: req.To, Data: req.Data, ValueWei: req.ValueWei, Summary: req.Summary}})
	return op, nil
}

func forkRPC(t *testing.T, url, method string, params ...any) json.RawMessage {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	resp, err := http.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Result json.RawMessage
		Error  *struct{ Message string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Error != nil {
		t.Fatalf("%s: %s", method, out.Error.Message)
	}
	return out.Result
}

// TestMorphoPipelineOnASepoliaFork runs every Morpho action through the real app path:
// plan, build, simulate with probes, check effects, review, wallet request. It then sends
// the exact wallet calls on a local Anvil fork of Sepolia from the impersonated test
// wallet and checks the state after each step.
//
//	anvil --fork-url <sepolia rpc> --chain-id 11155111 --port 8548 --block-time 2
//	AL_MORPHO_FORK_RPC=http://127.0.0.1:8548 go test -run TestMorphoPipelineOnASepoliaFork ./internal/app
func TestMorphoPipelineOnASepoliaFork(t *testing.T) {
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
	h.nowMu.Lock()
	h.now = time.Now()
	h.nowMu.Unlock()
	bridge := &morphoForkBridge{}
	h.api.actionBridge = bridge
	// A fork starts at its fork block's time, older than the app's two-minute head limit;
	// move the fork's clock to now.
	forkRPC(t, url, "evm_setNextBlockTimestamp", time.Now().Unix())
	forkRPC(t, url, "evm_mine")
	forkRPC(t, url, "anvil_impersonateAccount", owner.LowerHex())
	// The test wallet's public Sepolia state may hold an EIP-7702 delegation; the fork
	// sends as a plain account.
	forkRPC(t, url, "anvil_setCode", owner.LowerHex(), "0x")

	execute := func(t *testing.T) {
		t.Helper()
		calls := bridge.calls[len(bridge.calls)-1]
		var actionHash string
		for i, c := range calls {
			value := "0x0"
			if v := c.ValueWei.BigInt(); v.Sign() > 0 {
				value = "0x" + v.Text(16)
			}
			var hash string
			raw := forkRPC(t, url, "eth_sendTransaction", map[string]string{"from": owner.LowerHex(), "to": strings.ToLower(c.To), "data": fmt.Sprintf("0x%x", c.Data), "value": value, "gas": "0x7a1200"})
			_ = json.Unmarshal(raw, &hash)
			forkRPC(t, url, "evm_mine")
			var rc struct{ Status string }
			for j := 0; j < 50; j++ {
				raw = forkRPC(t, url, "eth_getTransactionReceipt", hash)
				if string(raw) != "null" {
					_ = json.Unmarshal(raw, &rc)
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if rc.Status != "0x1" {
				t.Fatalf("call %d (%s) did not succeed on the fork: %+v", i, c.Summary.Kind, rc)
			}
			if c.Summary.Kind != "morpho_approve" && c.Summary.Kind != "weth_wrap" {
				actionHash = hash
			}
		}
		// Report the wallet's answer the way the bridge does. A real EIP-5792 batch is one
		// transaction; here the action's own transaction carries the target's logs.
		var txHash [32]byte
		copy(txHash[:], hexBytes(t, actionHash))
		result := walletbridge.Result{OperationID: fmt.Sprintf("morpho_fork_%d", len(bridge.calls)-1), Status: walletbridge.StatusOK}
		if len(calls) > 1 {
			result.Kind, result.SendBatch = walletbridge.KindSendBatch, &walletbridge.SendBatchResult{TxHash: txHash, From: owner, ChainID: core.Sepolia}
		} else {
			result.Kind, result.SignTx = walletbridge.KindSignTx, &walletbridge.SignTxResult{TxHash: txHash, From: owner, ChainID: core.Sepolia}
		}
		if handled, err := RecordWalletAction(ctx, h.api, result); !handled || err != nil {
			t.Fatalf("wallet result not recorded: %v %v", handled, err)
		}
		h.nowMu.Lock()
		h.now = time.Now()
		h.nowMu.Unlock()
	}
	step := func(t *testing.T, req MorphoActionRequest) {
		t.Helper()
		before := len(h.prompter.confirmReqs)
		if _, err := h.api.RequestMorphoAction(ctx, req); err != nil {
			t.Fatalf("%+v: %v", req, err)
		}
		if len(h.prompter.confirmReqs) == before {
			t.Fatalf("%+v opened no review", req)
		}
		t.Logf("%s %s: %s", req.Action, req.Target, h.prompter.confirmReqs[len(h.prompter.confirmReqs)-1].Message)
		execute(t)
	}
	view := func() MorphoView {
		v, err := h.api.GetMorpho(ctx, struct{}{})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	market := func(v MorphoView, key string) MorphoMarketView {
		for _, m := range v.Markets {
			if m.Key == key {
				return m
			}
		}
		t.Fatalf("no market %s", key)
		return MorphoMarketView{}
	}
	vault := func(v MorphoView, key string) MorphoVaultView {
		for _, x := range v.Vaults {
			if x.Key == key {
				return x
			}
		}
		t.Fatalf("no vault %s", key)
		return MorphoVaultView{}
	}
	allowance := func(token, spender core.Address) *big.Int {
		raw := forkRPC(t, url, "eth_call", map[string]string{"to": token.LowerHex(), "data": fmt.Sprintf("0x%x", morpho.Call(morpho.SelAllowance, morpho.AddrWord(owner), morpho.AddrWord(spender)))}, "latest")
		var s string
		_ = json.Unmarshal(raw, &s)
		n, _ := new(big.Int).SetString(strings.TrimPrefix(s, "0x"), 16)
		return n
	}

	// Vault: deposit, partial withdraw, withdraw all.
	step(t, MorphoActionRequest{Action: "vault_deposit", Target: "optimex-usdc", Amount: "5"})
	if v := vault(view(), "optimex-usdc"); isZeroDecimal(v.Value) || allowance(morpho.USDC, morpho.Must("0x74E591d403Ac4D47d8F3fAe9bf77B271AA807FCA")).Sign() != 0 {
		t.Fatalf("after deposit: %+v", v)
	}
	step(t, MorphoActionRequest{Action: "vault_withdraw", Target: "optimex-usdc", Amount: "2"})
	step(t, MorphoActionRequest{Action: "vault_withdraw", Target: "optimex-usdc", All: true})
	if v := vault(view(), "optimex-usdc"); v.Shares != "0" {
		t.Fatalf("after withdraw all: %+v", v)
	}

	// Lend, add collateral (wrapping ETH), borrow, refuse an unhealthy borrow, repay,
	// repay all, remove all collateral, and withdraw all lent.
	// More than the wallet holds is refused before any wallet request.
	if _, err := h.api.RequestMorphoAction(ctx, MorphoActionRequest{Action: "supply", Target: "weth-usdc", Amount: "100000000"}); !isAPIError(err, "insufficient_funds") {
		t.Fatalf("supply beyond the balance: %v", err)
	}
	step(t, MorphoActionRequest{Action: "supply", Target: "weth-usdc", Amount: "5"})
	step(t, MorphoActionRequest{Action: "collateral_supply", Target: "weth-usdc", Amount: "0.01"})
	step(t, MorphoActionRequest{Action: "borrow", Target: "weth-usdc", Amount: "3"})
	m := market(view(), "weth-usdc")
	if m.HealthFactor == "" || m.Borrowed == "0" || m.Collateral != "0.01" {
		t.Fatalf("after borrow: %+v", m)
	}
	t.Logf("position: lent %s, collateral %s, borrowed %s, health %s, liquidation at %s", m.Supplied, m.Collateral, m.Borrowed, m.HealthFactor, m.LiquidationAt)
	// The watcher's Morpho health rule: quiet at a healthy factor, a warning under 1.2.
	healthPass := func() []store.WatchAlert {
		head := forkHead(t, url)
		src := callerSource{chainID: uint64(core.Sepolia), call: func(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
			return forkRPC(t, url, method, args...), nil
		}}
		r := &watchPassBuilder{a: h.api, ctx: ctx, src: src, chain: uint64(core.Sepolia), owner: owner, ownerKey: owner.Checksum(), at: head, now: time.Now()}
		r.morphoHealth()
		if len(r.errs) > 0 {
			t.Fatalf("morpho health rule: %v", r.errs)
		}
		if _, err := h.store.SaveWatchPass(ctx, r.pass); err != nil {
			t.Fatal(err)
		}
		return r.pass.Alerts
	}
	if alerts := healthPass(); len(alerts) != 0 {
		t.Fatalf("alerts at health %s: %+v", m.HealthFactor, alerts)
	}
	// Borrow down to a health factor of about 1.15 at the fork's oracle price, under the
	// watcher's 1.2 warning and above the 1.10 floor. MaxBorrowExtra is the room to the
	// liquidation line (health 1.0).
	borrowed, _ := strconv.ParseFloat(m.Borrowed, 64)
	room, _ := strconv.ParseFloat(m.MaxBorrowExtra, 64)
	step(t, MorphoActionRequest{Action: "borrow", Target: "weth-usdc", Amount: strconv.FormatFloat((borrowed+room)/1.15-borrowed, 'f', 2, 64)})
	alerts := healthPass()
	if len(alerts) != 1 || alerts[0].Kind != "morpho_health" || alerts[0].Severity != "warning" {
		t.Fatalf("alerts near liquidation: %+v", alerts)
	}
	t.Logf("watcher: %s", alerts[0].Message)
	if again := healthPass(); len(again) != 0 {
		t.Fatalf("the same level alerted twice: %+v", again)
	}
	// All the room left to the liquidation line ends under 1.10 at any price.
	if _, err := h.api.RequestMorphoAction(ctx, MorphoActionRequest{Action: "borrow", Target: "weth-usdc", Amount: market(view(), "weth-usdc").MaxBorrowExtra}); !isAPIError(err, "health_too_low") {
		t.Fatalf("a borrow under health 1.10 was offered: %v", err)
	}
	if _, err := h.api.RequestMorphoAction(ctx, MorphoActionRequest{Action: "borrow", Target: "weth-usdc", Amount: "1000"}); !isAPIError(err, "borrow_exceeds_available") {
		t.Fatalf("a borrow above liquidity was offered: %v", err)
	}
	step(t, MorphoActionRequest{Action: "repay", Target: "weth-usdc", Amount: "1"})
	step(t, MorphoActionRequest{Action: "repay", Target: "weth-usdc", All: true})
	if m := market(view(), "weth-usdc"); !isZeroDecimal(m.Borrowed) || allowance(morpho.USDC, morpho.Blue).Sign() != 0 {
		t.Fatalf("after repay all: %+v, allowance %s", m, allowance(morpho.USDC, morpho.Blue))
	}
	step(t, MorphoActionRequest{Action: "collateral_withdraw", Target: "weth-usdc", All: true})
	step(t, MorphoActionRequest{Action: "withdraw", Target: "weth-usdc", All: true})
	if m := market(view(), "weth-usdc"); !isZeroDecimal(m.Supplied) || !isZeroDecimal(m.Collateral) {
		t.Fatalf("after closing everything: %+v", m)
	}
	// Chat saves a draft. The test approves it through the same entry point as the card.
	setupMorphoForkDrafts(t, h, url, owner)
	if code := runMorphoForkDraft(t, h, `{"action":"vault_deposit","target":"test-usdc","amount":"1"}`); code != "" {
		t.Fatalf("Morpho deposit draft: %s", code)
	}
	execute(t)
	if code := runMorphoForkDraft(t, h, `{"action":"vault_withdraw","target":"test-usdc","all":true}`); code != "" {
		t.Fatalf("Morpho withdrawal draft: %s", code)
	}
	execute(t)
	if code := runMorphoForkDraft(t, h, `{"action":"borrow","target":"weth-usdc","amount":"1"}`); code != "no_collateral" {
		t.Fatalf("a borrow without collateral: %s", code)
	}
	var reply string
	for _, what := range []string{"morpho_vaults", "morpho_markets", "morpho_positions"} {
		if reply = runDefiTool(t, h, "defi_read", `{"what":"`+what+`"}`); !strings.Contains(reply, "Morpho") {
			t.Fatalf("%s = %s", what, reply)
		}
	}
	// Privacy: a hosted model gets amounts and prices hidden; a local model reads them.
	view0 := view()
	price := market(view0, "weth-usdc").OraclePrice
	hosted := &toolScope{api: h.api, out: newResultBuilder(thread.ModeHostedStrict, nil, 1)}
	raw, err := hosted.defiReadTool(ctx, json.RawMessage(`{"what":"morpho_markets"}`))
	if err != nil || strings.Contains(string(raw), price) || !strings.Contains(string(raw), "weth-usdc") {
		t.Fatalf("hosted markets reply = %s (%v)", raw, err)
	}
	if local := runDefiTool(t, h, "defi_read", `{"what":"morpho_markets"}`); !strings.Contains(local, price) {
		t.Fatalf("local markets reply lacks the price %s: %s", price, local)
	}
	// Every action was recorded for history.
	rows, err := h.store.MorphoActions(ctx, owner.Checksum(), false)
	if err != nil || len(rows) != 13 {
		t.Fatalf("history rows %d, %v", len(rows), err)
	}
	// Receipts two blocks deep settle every action as confirmed.
	for i := 0; i < 3; i++ {
		forkRPC(t, url, "evm_mine")
	}
	h.nowMu.Lock()
	h.now = time.Now()
	h.nowMu.Unlock()
	if err := h.api.reconcileMorpho(ctx, owner); err != nil {
		t.Fatal(err)
	}
	rows, _ = h.store.MorphoActions(ctx, owner.Checksum(), false)
	for _, r := range rows {
		if r.Status != "confirmed" {
			t.Errorf("%s %s settled as %s", r.Action, r.TargetKey, r.Status)
		}
	}
	logDefiRead(t, h.api, "morpho_history")
}

func forkHead(t *testing.T, url string) uint64 {
	t.Helper()
	var s string
	_ = json.Unmarshal(forkRPC(t, url, "eth_blockNumber"), &s)
	n, _ := new(big.Int).SetString(strings.TrimPrefix(s, "0x"), 16)
	return n.Uint64()
}

func hexBytes(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The test fork uses an isolated snapshot simulator on 31337. The app still plans
// and approves within the Sepolia scope. Only the unsigned simulation calls use 31337.
type morphoFixtureSimulator struct {
	backend     *sim.AnvilSimulator
	url, source string
}

func (s morphoFixtureSimulator) SimulateCalls(ctx context.Context, req sim.CallsRequest) (sim.CallsResult, error) {
	if _, err := anvilCall(s.url, "anvil_reset", map[string]any{
		"forking": map[string]any{"jsonRpcUrl": s.source, "blockNumber": req.Head.Number},
	}); err != nil {
		return sim.CallsResult{}, err
	}
	req.Calls = slices.Clone(req.Calls)
	for i := range req.Calls {
		req.Calls[i].ChainID = core.Anvil
	}
	return s.backend.SimulateCalls(ctx, req)
}

func setupMorphoForkDrafts(t *testing.T, h *testHarness, url string, owner core.Address) {
	t.Helper()
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, url)
	setBridgeWallet(t, h, owner, core.Sepolia)
	endpoint := func(raw, label string) *egress.RPCEndpoint {
		ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: raw, DestinationLabel: label, Journal: quietTestJournal{}}, egress.PurposeSim)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(ep.Close)
		return ep
	}
	simURL := startAnvil(t, "--fork-url", url, "--chain-id", "31337")
	fork, err := sim.NewAnvilSimulator(sim.AnvilConfig{ChainID: core.Anvil, AnvilEndpoint: endpoint(simURL, "test simulator")})
	if err != nil {
		t.Fatal(err)
	}
	h.api.callChain = func(ctx context.Context, chainID core.ChainID, from core.Address) (*execution.Coordinator, func(), error) {
		if err := h.api.checkSigner(ctx, from, chainID); err != nil {
			return nil, nil, err
		}
		rt, err := h.api.openChain(ctx, chainID)
		if err != nil {
			return nil, nil, err
		}
		rt.calls = morphoFixtureSimulator{backend: fork, url: simURL, source: url}
		return h.api.executionFor(rt), rt.close, nil
	}
}

func runMorphoForkDraft(t *testing.T, h *testHarness, args string) string {
	t.Helper()
	conv := newConversation(t, h)
	var res turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		callStep("morpho_action", func([]string) json.RawMessage { return json.RawMessage(args) }),
		keepResult(t, &res, replyStep("Done.")),
	}}
	done := sendAndWait(t, h, conv, "Prepare the Morpho action", "morpho-fork-draft")
	if res.Status == turn.StatusError {
		return res.Code
	}
	list, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
	if err != nil || done.State != "proposed" || len(list.Proposals) != 1 || list.Proposals[0].Call == nil {
		t.Fatalf("Morpho fork draft: %s, %+v, %v", done.State, list, err)
	}
	if _, err := h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: list.Proposals[0].ID}); err != nil {
		t.Fatalf("Morpho fork draft approval: %v", err)
	}
	return ""
}
