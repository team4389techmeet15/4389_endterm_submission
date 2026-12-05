package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/disclose"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/execution"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/record"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
	"accesslayer/internal/turn"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

func makeFreshTestHeaderJSON(t *testing.T, number uint64, blockTime uint64) json.RawMessage {
	t.Helper()
	hdr := &types.Header{
		ParentHash:  common.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111"),
		UncleHash:   types.EmptyUncleHash,
		Coinbase:    common.Address{},
		Root:        types.EmptyRootHash,
		TxHash:      types.EmptyTxsHash,
		ReceiptHash: types.EmptyReceiptsHash,
		Difficulty:  big.NewInt(0),
		Number:      new(big.Int).SetUint64(number),
		GasLimit:    30_000_000,
		GasUsed:     0,
		Time:        blockTime,
		Extra:       []byte{},
		BaseFee:     big.NewInt(1_000_000_000),
	}
	raw, err := json.Marshal(hdr)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["hash"] = hdr.Hash().Hex()
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestHeliosLightClientProfileProbeReadBalanceAndOpenChain(t *testing.T) {
	ctx := core.WithRef(t.Context(), "helios-regression-test")
	h := newTestHarness(t)
	h.api.chainReader = realChainReaderAdapter{
		svc: read.NewServiceWithClock(h.api.clock),
	}
	nowUnix := uint64(h.api.clock().Unix())
	hdrJSON := makeFreshTestHeaderJSON(t, 777, nowUnix-5)

	var sawEIP1898, sawNumberPin int
	helios := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var single struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		var batch []struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		var raw json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		handleOne := func(id json.RawMessage, method string, params []json.RawMessage) map[string]any {
			switch method {
			case "eth_chainId":
				return map[string]any{"jsonrpc": "2.0", "id": id, "result": core.Sepolia.Hex()}
			case "eth_getBlockByNumber":
				return map[string]any{"jsonrpc": "2.0", "id": id, "result": hdrJSON}
			case "eth_getBalance":
				if len(params) >= 2 && strings.Contains(string(params[1]), "blockHash") {
					sawEIP1898++
					return map[string]any{
						"jsonrpc": "2.0",
						"id":      id,
						"error":   map[string]any{"code": -32602, "message": "blockHash not supported by light client"},
					}
				}
				sawNumberPin++
				return map[string]any{"jsonrpc": "2.0", "id": id, "result": hexutil.EncodeBig(big.NewInt(2_500_000_000_000_000_000))}
			default:
				return map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32601, "message": "method not found"}}
			}
		}
		if len(raw) > 0 && raw[0] == '[' {
			if err := json.Unmarshal(raw, &batch); err != nil {
				http.Error(w, "bad batch", http.StatusBadRequest)
				return
			}
			resp := make([]map[string]any, 0, len(batch))
			for _, item := range batch {
				resp = append(resp, handleOne(item.ID, item.Method, item.Params))
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		if err := json.Unmarshal(raw, &single); err != nil {
			http.Error(w, "bad single", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(handleOne(single.ID, single.Method, single.Params))
	}))
	defer helios.Close()

	h.prompter.secretBytes = []byte(helios.URL)
	h.prompter.secretOK = true
	capRes, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "rpc_url"})
	if err != nil || !capRes.Confirmed {
		t.Fatalf("CaptureSecret failed: %+v, %v", capRes, err)
	}

	// Without the user's own light client, EIP-1898 -32602 MUST hard-fail.
	if _, err := h.api.TestRPCDraft(ctx, RPCDraftRequest{
		ChainID:             uint64(core.Sepolia),
		RPCURLSecretDraftID: capRes.SecretDraftID,
	}); err == nil || !strings.Contains(err.Error(), "eip1898_unsupported") {
		t.Fatalf("expected eip1898_unsupported without the light client, got %v", err)
	}

	// Helios "My own" is the light-client profile on the active network.
	if _, err := h.api.SetServiceMode(ctx, SetServiceModeRequest{Service: ServiceHelios, Mode: store.ModeOwn}); err != nil {
		t.Fatalf("SetServiceMode(helios, own): %v", err)
	}

	testRes, err := h.api.TestRPCDraft(ctx, RPCDraftRequest{
		ChainID:             uint64(core.Sepolia),
		RPCURLSecretDraftID: capRes.SecretDraftID,
	})
	if err != nil {
		t.Fatalf("TestRPCDraft with Helios enabled failed: %v", err)
	}
	if !testRes.OK || !testRes.Probe.LightClientFallback || testRes.Probe.EIP1898OK {
		t.Fatalf("unexpected Helios probe result: %+v", testRes.Probe)
	}

	if _, err := h.api.ActivateRPC(ctx, RPCDraftRequest{
		DraftID:             testRes.DraftID,
		Revision:            testRes.Revision,
		ChainID:             uint64(core.Sepolia),
		RPCURLSecretDraftID: capRes.SecretDraftID,
		Label:               "Local Helios",
		SetActive:           true,
	}); err != nil {
		t.Fatalf("ActivateRPC failed: %v", err)
	}

	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: "0x1111111111111111111111111111111111111111"}); err != nil {
		t.Fatalf("SetWatchAddress failed: %v", err)
	}

	balRes, err := h.api.ReadBalance(ctx, ReadBalanceRequest{})
	if err != nil {
		t.Fatalf("ReadBalance with Helios enabled failed: %v", err)
	}
	if balRes.Balance.FormattedETH != "2.5" || balRes.Balance.SourceLabel != "Helios light client" {
		t.Fatalf("unexpected Helios balance result: %+v", balRes.Balance)
	}
	if sawEIP1898 == 0 || sawNumberPin == 0 {
		t.Fatalf("expected EIP-1898 probe followed by hex-number fallback; eip1898=%d numberPin=%d", sawEIP1898, sawNumberPin)
	}

	rt, err := h.api.openChain(ctx, core.Sepolia)
	if err != nil {
		t.Fatalf("openChain with Helios enabled failed: %v", err)
	}
	defer rt.close()
	if !rt.reader.LightClient() || rt.reader.LogChunk() != read.LightClientLogChunk {
		t.Fatalf("openChain reader LightClient=%v LogChunk=%d, want true / %d", rt.reader.LightClient(), rt.reader.LogChunk(), read.LightClientLogChunk)
	}
}

func TestPaymentReviewContractGatePrivateNoteAndErrorMapping(t *testing.T) {
	ctx := core.WithRef(t.Context(), "payment-hardening-test")
	h := newTestHarness(t)

	// 1. toReviewView surfaces contract recipients and warning in deterministic order.
	sender := core.Address{0x11}
	contractTo := core.Address{0x22}
	eoaTo := core.Address{0x33}
	amt, _ := core.ParseUnits("100000000000000000")
	maxFee, _ := core.ParseUnits("2000000000")
	rev := execution.Review{
		ID: "rev_contract_1",
		Members: []execution.Member{
			{
				IntentID: "intent_1",
				Record: record.Snapshot{
					Identity: record.Identity{ID: "rec_1", PlanID: "intent_1", ThreadID: "conv_1", TurnID: "intent_1"},
					Payment: chain.Payment{
						ChainID: core.Anvil, From: sender, To: contractTo, Asset: "ETH", Amount: amt, Decimals: 18,
					},
				},
			},
			{
				IntentID: "intent_2",
				Record: record.Snapshot{
					Identity: record.Identity{ID: "rec_2", PlanID: "intent_2", ThreadID: "conv_1", TurnID: "intent_2"},
					Payment: chain.Payment{
						ChainID: core.Anvil, From: sender, To: eoaTo, Asset: "ETH", Amount: amt, Decimals: 18,
					},
				},
			},
		},
		Payload:    chain.Payload{ChainID: core.Anvil, From: sender, To: contractTo},
		FeeCap:     amt,
		Quote:      attempt.FeeQuote{GasLimit: 21000, MaxFee: maxFee, PriorityFee: maxFee},
		Mode:       sim.ModeRPCSimulateV1,
		Recipients: map[core.Address]bool{contractTo: true, eoaTo: false},
		Public:     []disclose.Field{disclose.Sender, disclose.Recipient},
		CreatedAt:  h.api.clock(),
	}
	view := toReviewView(rev)
	if len(view.ContractRecipients) != 1 || view.ContractRecipients[0] != contractTo.Checksum() {
		t.Fatalf("ContractRecipients = %v, want [%s]", view.ContractRecipients, contractTo.Checksum())
	}
	foundWarn := false
	for _, w := range view.Warnings {
		if strings.Contains(w, contractTo.Checksum()) && strings.Contains(w, "bytecode") {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("expected contract recipient bytecode warning in %v", view.Warnings)
	}

	// 2. ApprovePayment rejects watch-only, signer mismatch, and wrong chain BEFORE popping native Confirm.
	if err := h.api.executionStore.SaveExecutionReview(ctx, rev); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertModelConnection(ctx, store.ModelConnection{
		ID: "m1", Label: "Local", Adapter: "openai", Preset: "llama-server", SafeOrigin: "http://127.0.0.1:8080",
		BaseURL: "http://127.0.0.1:8080/v1", ModelID: "qwen", AuthKind: store.AuthNone, CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	convID := newConversation(t, h)
	saveProposedIntent := func(turnID string, bind bool) {
		t.Helper()
		ts := store.TurnStart{
			ConversationID: convID,
			User:           store.Message{Role: store.RoleUser, TurnID: turnID, Text: "send", Status: store.StatusComplete, CreatedAtMs: 100, UpdatedAtMs: 100},
			Assistant:      store.Message{Role: store.RoleAssistant, TurnID: turnID, Status: store.StatusStreaming, CreatedAtMs: 100, UpdatedAtMs: 100},
			Turn:           &store.NewTurn{ConfigHash: "cfg", ScreenedUserText: "send"},
		}
		if bind {
			ts.Bind = &store.ConversationBinding{ConnectionID: "m1", Fingerprint: "fp1", Label: "local"}
		}
		if _, _, err := h.store.StartTurn(ctx, ts); err != nil {
			t.Fatal(err)
		}
		blob, _ := json.Marshal(admittedPayment{Proposal: paymentProposal{ID: turnID, Kind: "admit", Mode: "send"}})
		if _, err := h.store.SaveDraft(ctx, turnID, turnID, blob, 100); err != nil {
			t.Fatal(err)
		}
		if err := h.store.FinishTurn(ctx, store.TurnFinish{
			TurnID: turnID, Status: store.StatusComplete, State: store.TurnProposed, NowMs: 101,
		}); err != nil {
			t.Fatal(err)
		}
	}
	saveProposedIntent("intent_1", true)
	saveProposedIntent("intent_2", false)
	h.api.actionBridge = &stubActionBridge{}
	risk := rev.RiskHash()
	riskHex := hex.EncodeToString(risk[:])

	// Watch-only wallet must fail with wallet_required before any prompt.
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: sender.Checksum()}); err != nil {
		t.Fatal(err)
	}
	h.prompter.confirmReqs = nil
	if _, err := h.api.ApprovePayment(ctx, ApprovePaymentRequest{ID: rev.ID, RiskHash: riskHex}); err == nil || !strings.Contains(err.Error(), "wallet_required") {
		t.Fatalf("watch-only ApprovePayment err = %v, want wallet_required", err)
	}
	if len(h.prompter.confirmReqs) != 0 {
		t.Fatalf("watch-only ApprovePayment popped native confirm %d times", len(h.prompter.confirmReqs))
	}

	// Bridge wallet with different account must fail with signer_mismatch before confirm.
	anvilChain := uint64(core.Anvil)
	if err := h.store.SetWalletState(ctx, store.WalletState{
		Source: store.WalletSourceBridge, Address: core.Address{0x99}, ReportedChainID: &anvilChain, UpdatedAtMs: 100,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.ApprovePayment(ctx, ApprovePaymentRequest{ID: rev.ID, RiskHash: riskHex}); err == nil || !strings.Contains(err.Error(), "signer_mismatch") {
		t.Fatalf("wrong-account ApprovePayment err = %v, want signer_mismatch", err)
	}
	if len(h.prompter.confirmReqs) != 0 {
		t.Fatalf("wrong-account ApprovePayment popped native confirm %d times", len(h.prompter.confirmReqs))
	}

	// Bridge wallet on wrong chain must fail with wallet_wrong_chain before confirm.
	sepChain := uint64(core.Sepolia)
	if err := h.store.SetWalletState(ctx, store.WalletState{
		Source: store.WalletSourceBridge, Address: sender, ReportedChainID: &sepChain, UpdatedAtMs: 101,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.ApprovePayment(ctx, ApprovePaymentRequest{ID: rev.ID, RiskHash: riskHex}); err == nil || !strings.Contains(err.Error(), "wallet_wrong_chain") {
		t.Fatalf("wrong-chain ApprovePayment err = %v, want wallet_wrong_chain", err)
	}
	if len(h.prompter.confirmReqs) != 0 {
		t.Fatalf("wrong-chain ApprovePayment popped native confirm %d times", len(h.prompter.confirmReqs))
	}

	// 3. PrivateNote validation, persistence, and ListPayments hydration.
	if _, err := sanitizePrivateNote(strings.Repeat("a", maxPrivateNoteBytes+1)); err == nil {
		t.Fatal("expected overlong private note to be rejected")
	}
	if _, err := sanitizePrivateNote(strings.Repeat(" ", maxPrivateNoteBytes*4+1)); err == nil {
		t.Fatal("expected oversized whitespace-padded private note to be rejected upfront")
	}
	if _, err := sanitizePrivateNote(string([]byte{0xff, 0xfe})); err == nil {
		t.Fatal("expected invalid UTF-8 private note to be rejected")
	}
	cleanNote, err := sanitizePrivateNote("  Rent \u202einvoice #42\x00\u200b\nPaid locally  ")
	if err != nil || cleanNote != "Rent invoice #42\nPaid locally" {
		t.Fatalf("sanitizePrivateNote = %q, %v", cleanNote, err)
	}
	if err := h.api.executionStore.SetPrivateExecutionNote(ctx, rev.Members[0].Record.ID, cleanNote); err != nil {
		t.Fatal(err)
	}
	gotNote, err := h.api.executionStore.PrivateExecutionNote(ctx, rev.Members[0].Record.ID)
	if err != nil || gotNote != cleanNote {
		t.Fatalf("PrivateExecutionNote = %q, %v", gotNote, err)
	}

	// 4. paymentError maps all specific safe error sentinels without collapsing to payment_failed.
	cases := []struct {
		err      error
		wantCode string
	}{
		{egress.ErrTorDown, "tor_down"},
		{execution.ErrInsufficientBalance, "insufficient_balance"},
		{execution.ErrUnsafeRecipient, "unsafe_recipient"},
		{execution.ErrSenderContractCode, "sender_contract_unsupported"},
		{execution.ErrUnsupportedAsset, "unsupported_asset"},
		{read.ErrToken, "unsupported_asset"},
		{execution.ErrInvalidBatch, "invalid_batch"},
		{sim.ErrGasFunds, "insufficient_gas_funds"},
		{sim.ErrGasCap, "gas_cap_exceeded"},
		{sim.ErrReverted, "simulation_reverted"},
		{sim.ErrEffects, "simulation_effects"},
		{sim.ErrSimulateV1Unsupported, "simulate_v1_unsupported"},
		{fmt.Errorf("%w: %w", sim.ErrUnavailable, read.ErrHeaderHash), "header_invalid"},
		{sim.ErrRPCFallbackDisabled, "simulator_off"},
		{sim.ErrAnvilUnreachable, "simulator_not_ready"},
		{sim.ErrRelayUnavailable, "simulator_relay_down"},
		{sim.ErrUnavailable, "simulation_unavailable"},
		{fmt.Errorf("%w: %w", sim.ErrUnavailable, sim.ErrSwapNeedsAnvil), "simulator_off"},
		{fmt.Errorf("%w: %w", sim.ErrUnavailable, sim.ErrAnvilTimeout), "simulator_slow"},
		{sim.ErrBlockChanged, "review_changed"},
		{read.ErrStale, "rpc_stale_head"},
		{read.ErrWrongFork, "wrong_fork"},
	}
	for _, tc := range cases {
		mapped := paymentError(tc.err)
		var apiErr *APIError
		if !errors.As(mapped, &apiErr) || apiErr.Code != tc.wantCode {
			t.Errorf("paymentError(%v) = %v, want code %q", tc.err, mapped, tc.wantCode)
		}
	}
}

type stubActionBridge struct{}

func (stubActionBridge) StartSignTx(context.Context, string, walletbridge.SignTxRequest) (walletbridge.Operation, error) {
	return walletbridge.Operation{}, errors.New("unused")
}
func (stubActionBridge) StartSendBatch(context.Context, string, walletbridge.SendBatchRequest) (walletbridge.Operation, error) {
	return walletbridge.Operation{}, errors.New("unused")
}
func (stubActionBridge) StartRequestGrant(context.Context, string, walletbridge.RequestGrantRequest) (walletbridge.Operation, error) {
	return walletbridge.Operation{}, errors.New("unused")
}
func (stubActionBridge) StartSignCall(context.Context, string, walletbridge.SignCallRequest) (walletbridge.Operation, error) {
	return walletbridge.Operation{}, errors.New("unused")
}
func (stubActionBridge) StartDisableGrant(context.Context, string, walletbridge.DisableGrantRequest) (walletbridge.Operation, error) {
	return walletbridge.Operation{}, errors.New("unused")
}

func TestAllowRPCSimulationFallbackWorksOnAnvil(t *testing.T) {
	ctx := core.WithRef(t.Context(), "anvil-rpcv1-fallback-test")
	hdrJSON := loadRPCFixtureJSON(t, "anvil-amsterdam-block.json")
	var simV1Hits int
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     uint64 `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_chainId":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": core.Anvil.Hex()})
		case "eth_getBlockByNumber":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": hdrJSON})
		case "eth_simulateV1":
			simV1Hits++
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "unsupported"}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": "0x0"})
		}
	}))
	defer node.Close()

	h := newTestHarness(t)
	p := store.RPCProfile{
		ID: "anvil-fb", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: node.URL,
		SecretRef: "00000000000000000000000000000009", CreatedAtMs: 100, UpdatedAtMs: 100,
	}
	sec := secrets.New([]byte(node.URL))
	defer sec.Zero()
	if err := h.secrets.Put(ctx, p.SecretRef, sec); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, p, true); err != nil {
		t.Fatal(err)
	}

	if _, err := h.api.SetExecutionConfig(ctx, executionConfigView{ExecutionConfig: executionstore.ExecutionConfig{AllowRPCSimulationFallback: true}}); err != nil {
		t.Fatal(err)
	}
	rt, err := h.api.openChain(ctx, core.Anvil)
	if err != nil {
		t.Fatalf("openChain with AllowRPCSimulationFallback on Anvil failed: %v", err)
	}
	defer rt.close()
	// Router must have RPCV1 wired instead of returning ErrRPCFallbackDisabled.
	_, simErr := rt.simulator.Simulate(ctx, sim.Request{})
	if errors.Is(simErr, sim.ErrRPCFallbackDisabled) {
		t.Fatalf("expected RPCV1 simulator to be wired on Anvil when AllowRPCSimulationFallback=true, got %v", simErr)
	}
	if !errors.Is(simErr, sim.ErrInvalidRequest) {
		t.Fatalf("expected RPCV1 request validation error, got %v", simErr)
	}
	_ = simV1Hits
}

func TestActivityToolOfferedRegardlessOfPhrasing(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: "rpc1", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: "http://127.0.0.1:8545",
		SecretRef: "00000000000000000000000000000001",
	}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: "0x1111111111111111111111111111111111111111"}); err != nil {
		t.Fatal(err)
	}
	convID := newConversation(t, h)
	prompts := []string{
		"did my last transaction go through?",
		"did i send anything earlier?",
		"show my recent activity",
		"whats my current balance",
	}
	for i, prompt := range prompts {
		coord, screened, err := h.api.screenUserTurn(ctx, convID, i+1, prompt, nil, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		scope := toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, i+1), turnID: "t", screened: screened, seq: i + 1}
		cat, err := scope.catalog(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !offered(cat, chainActivityTool) {
			t.Errorf("prompt %q did not offer chain activity", prompt)
		}
		if !offered(cat, chainBalanceTool) {
			t.Errorf("prompt %q did not offer chain balance", prompt)
		}
	}
}

// assertPlainReadMessage checks that a read failure message is a plain sentence
// that names no host and carries no internal code.
func assertPlainReadMessage(t *testing.T, label, msg string) {
	t.Helper()
	if msg == "" || strings.Contains(msg, "_") || strings.Contains(msg, "://") ||
		strings.Contains(msg, "leaky-host") || strings.Contains(msg, "RPC") || !strings.HasSuffix(msg, ".") {
		t.Errorf("%s: message %q is not a plain sentence free of hosts and codes", label, msg)
	}
}

// A chain read that fails because the data is old or the provider limits
// requests says so in chat, instead of "A tool failed".
func TestReadFailureSaysStaleOrRateLimited(t *testing.T) {
	h := newTestHarness(t)
	ctx := t.Context()
	cases := []struct {
		name string
		errs []error
		code string
	}{
		{name: "stale", code: "rpc_stale_head", errs: []error{
			fmt.Errorf("read https://rpc.leaky-host.example/v3/key: %w", read.ErrStale),
			mapChainAPIError(read.ErrStale),
		}},
		{name: "rate limited", code: "rpc_rate_limited", errs: []error{
			fmt.Errorf("read https://rpc.leaky-host.example/v3/key: %w", &rpc.HTTPStatusError{StatusCode: 429}),
			fmt.Errorf("read https://rpc.leaky-host.example/v3/key: %w", &rpc.RemoteError{Code: -32005}),
			mapChainAPIError(&rpc.HTTPStatusError{StatusCode: 429}),
		}},
	}
	for _, tc := range cases {
		for _, err := range tc.errs {
			code, msg := h.api.classifyToolError(ctx, err)
			if code != tc.code {
				t.Errorf("%s: classifyToolError(%v) code = %q, want %q", tc.name, err, code, tc.code)
			}
			assertPlainReadMessage(t, tc.name, msg)
		}
	}
	for _, err := range []error{errors.New("something else"), &rpc.RemoteError{Code: -32000}, &rpc.HTTPStatusError{StatusCode: 500}} {
		if code, msg := h.api.classifyToolError(ctx, err); code != "" || msg != "" {
			t.Errorf("classifyToolError(%v) = %q %q, want the generic tool failure", err, code, msg)
		}
	}
}

// While bundled Helios checks chain data, an old or refused read means Helios
// is behind. A Helios the user runs is the active network itself, so its reads
// keep the network provider wording.
func TestReadFailureSaysHeliosIsBehind(t *testing.T) {
	h := newTestHarness(t)
	ctx := t.Context()
	setHelios := func(mode store.ServiceMode) {
		t.Helper()
		cfg, err := h.api.executionStore.GetExecutionConfig(ctx)
		if err != nil {
			t.Fatal(err)
		}
		cfg.HeliosMode = mode
		if err := h.api.executionStore.SetExecutionConfig(ctx, cfg); err != nil {
			t.Fatal(err)
		}
	}
	stale := fmt.Errorf("read: %w", read.ErrStale)
	addProfile(t, h, "sepolia", core.Sepolia, true)

	setHelios(store.ModeIncluded)
	for _, err := range []error{stale, &rpc.RemoteError{Code: -32000}, mapChainAPIError(&rpc.RemoteError{Code: -32000})} {
		code, msg := h.api.classifyToolError(ctx, err)
		if code != "helios_behind" {
			t.Errorf("Helios included: classifyToolError(%v) = %q, want helios_behind", err, code)
		}
		assertPlainReadMessage(t, "helios_behind", msg)
	}
	if code, _ := h.api.classifyToolError(ctx, &rpc.HTTPStatusError{StatusCode: 429}); code != "rpc_rate_limited" {
		t.Errorf("Helios included: rate limit = %q, want rpc_rate_limited", code)
	}
	notReady := NewError("helios_not_ready", "The chain data check is catching up with the network. Nothing was read from the network.")
	if code, msg := h.api.classifyToolError(ctx, notReady); code != "helios_not_ready" || msg != notReady.Message {
		t.Errorf("Helios not ready: classifyToolError = %q %q, want its own code and sentence", code, msg)
	}

	// Helios checks only Sepolia, so on chain 31337 a stale read is the network's.
	addProfile(t, h, "anvil", core.Anvil, true)
	if code, _ := h.api.classifyToolError(ctx, stale); code != "rpc_stale_head" {
		t.Errorf("Helios included on chain 31337: stale read = %q, want rpc_stale_head", code)
	}
	addProfile(t, h, "sepolia", core.Sepolia, true)

	setHelios(store.ModeOwn)
	if code, _ := h.api.classifyToolError(ctx, stale); code != "rpc_stale_head" {
		t.Errorf("own Helios: stale read = %q, want rpc_stale_head", code)
	}
}

// A read tool opens the chain before it reads, and that first request maps its
// error to an API error. When the provider answers 429 to it, the chat turn
// ends with the rate-limit message, not "A tool failed".
func TestChatSaysWhenTheProviderLimitsARead(t *testing.T) {
	ctx := t.Context()
	var hits atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":429,"message":"too many requests"}}`))
	}))
	defer node.Close()

	h := newTestHarness(t)
	p := store.RPCProfile{
		ID: "anvil", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: node.URL,
		SecretRef: "00000000000000000000000000000001", CreatedAtMs: 100, UpdatedAtMs: 100,
	}
	url := secrets.New([]byte(node.URL + "/leaky-host-key"))
	defer url.Zero()
	if err := h.secrets.Put(ctx, p.SecretRef, url); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, p, true); err != nil {
		t.Fatal(err)
	}

	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: (core.Address{0x43}).Checksum()}); err != nil {
		t.Fatal(err)
	}
	// The llama-server preset takes a call as one JSON object in the reply text.
	call, _ := json.Marshal(map[string]any{"tool": "chain_get_balance", "args": map[string]string{"account": vault.MyWalletHandle}})
	result := readFailureModel(t, string(call), "Your provider is busy; ask again in a minute.")
	llama := newFakeLlama(t, result.reply)
	activateLoopbackModel(t, h, llama.srv)
	convID := newConversation(t, h)
	done := sendAndWait(t, h, convID, "Show my ETH balance", "r1")
	if hits.Load() == 0 {
		t.Fatalf("the read tool never reached the provider; chat.done = %+v", done)
	}
	// The failure is a result the model reads, and the turn goes on to its answer.
	got := result.get()
	if done.State != "answered" || done.Text != "Your provider is busy; ask again in a minute." ||
		got.Status != turn.StatusError || got.Code != "network_busy" || got.Retry != turn.RetryLater {
		t.Fatalf("chat.done = %+v, tool result %+v; want network_busy and an answer", done, got)
	}
	assertPlainReadMessage(t, "chat rate limit", got.Message)
}

// readFailureResult is a scripted local model that calls a tool, then records the tool's
// result and answers in words.
type readFailureResult struct {
	mu     sync.Mutex
	result turn.Result
	reply  func(http.ResponseWriter, *http.Request, string)
}

func (r *readFailureResult) get() turn.Result {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.result
}

func readFailureModel(t *testing.T, call, answer string) *readFailureResult {
	r := &readFailureResult{}
	r.reply = func(w http.ResponseWriter, req *http.Request, body string) {
		msgs := chatMessages(t, body)
		last := msgs[len(msgs)-1]
		if !strings.HasPrefix(last, toolResultPrefix) {
			replyWith(call)(w, req, body)
			return
		}
		var res turn.Result
		if _, raw, ok := strings.Cut(last, "] "); !ok || json.Unmarshal([]byte(raw), &res) != nil {
			t.Errorf("tool result %q is not JSON", last)
		}
		r.mu.Lock()
		r.result = res
		r.mu.Unlock()
		replyWith(answer)(w, req, body)
	}
	return r
}
