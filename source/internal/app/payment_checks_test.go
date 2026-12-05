package app

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/record"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

// providerNode is an RPC provider that answers enough to open a chain
// runtime and counts every request it gets.
func providerNode(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	fixture, err := os.ReadFile(filepath.Join("..", "chain", "read", "testdata", "anvil-amsterdam-block.json"))
	if err != nil {
		t.Fatal(err)
	}
	var header struct{ Result json.RawMessage }
	if err := json.Unmarshal(fixture, &header); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var req struct {
			ID     uint64
			Method string
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var result any = "0x0"
		switch req.Method {
		case "eth_getBlockByNumber":
			result = header.Result
		case "eth_chainId":
			result = "0x7a69"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(node.Close)
	return node, &hits
}

// activateProvider makes node the active Anvil RPC profile "rpc", which
// seedProposal names.
func activateProvider(t *testing.T, h *testHarness, node *httptest.Server) {
	t.Helper()
	p := store.RPCProfile{
		ID: "rpc", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: node.URL,
		SecretRef: "00000000000000000000000000000001", CreatedAtMs: 100, UpdatedAtMs: 100,
	}
	url := secrets.New([]byte(node.URL))
	defer url.Zero()
	if err := h.secrets.Put(t.Context(), p.SecretRef, url); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(t.Context(), p, true); err != nil {
		t.Fatal(err)
	}
}

func setBridgeWallet(t *testing.T, h *testHarness, addr core.Address, chainID core.ChainID) {
	t.Helper()
	id := uint64(chainID)
	if err := h.store.SetWalletState(t.Context(), store.WalletState{
		Source: store.WalletSourceBridge, Address: addr, ReportedChainID: &id, UpdatedAtMs: h.api.clock().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
}

func egressRows(t *testing.T, h *testHarness) []store.EgressAttempt {
	t.Helper()
	rows, err := h.store.ListEgressAttempts(t.Context(), 100)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestPrepareChecksWalletBeforeRPC(t *testing.T) {
	sender := core.Address{0x12}
	for _, tc := range []struct {
		name   string
		wallet func(*testHarness)
		code   string
	}{
		{"no wallet", func(*testHarness) {}, "wallet_required"},
		{"watch-only address", func(h *testHarness) {
			if _, err := h.api.SetWatchAddress(t.Context(), SetWatchAddressRequest{Address: sender.Checksum()}); err != nil {
				t.Fatal(err)
			}
		}, "wallet_required"},
		{"another account", func(h *testHarness) { setBridgeWallet(t, h, core.Address{0x99}, core.Anvil) }, "signer_mismatch"},
		{"another network", func(h *testHarness) { setBridgeWallet(t, h, sender, core.Sepolia) }, "wallet_wrong_chain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			seedModelConnection(t, h)
			node, hits := providerNode(t)
			activateProvider(t, h, node)
			row := seedProposal(t, h, newConversation(t, h), "turn-wallet", 1)
			tc.wallet(h)
			_, err := h.api.PreparePayment(t.Context(), PreparePaymentRequest{IDs: []string{row.ID}})
			if apiCode(err) != tc.code {
				t.Fatalf("PreparePayment error = %v, want %s", err, tc.code)
			}
			if rows := egressRows(t, h); len(rows) != 0 || hits.Load() != 0 {
				t.Fatalf("wallet check ran after chain traffic: %d journal rows, %d provider requests", len(rows), hits.Load())
			}
		})
	}
}

func TestDeadSimulatorSendsNoProviderTraffic(t *testing.T) {
	h := newTestHarness(t)
	seedModelConnection(t, h)
	node, hits := providerNode(t)
	activateProvider(t, h, node)
	row := seedProposal(t, h, newConversation(t, h), "turn-dead-sim", 1)
	setBridgeWallet(t, h, core.Address{0x12}, core.Anvil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + ln.Addr().String()
	_ = ln.Close()
	cfg, err := h.api.executionStore.GetExecutionConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cfg.SimMode, cfg.SimAnvilURL, cfg.AllowRPCSimulationFallback = store.ModeOwn, dead, false
	if err := h.api.executionStore.SetExecutionConfig(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	h.api.simRelay = fakeRelay{}

	_, err = h.api.PreparePayment(t.Context(), PreparePaymentRequest{IDs: []string{row.ID}})
	if apiCode(err) != "simulator_not_ready" {
		t.Fatalf("PreparePayment error = %v, want simulator_not_ready", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("provider got %d requests while the simulator was down", hits.Load())
	}
	rows := egressRows(t, h)
	for _, r := range rows {
		if r.Purpose != store.PurposeSim || strings.Contains(r.DestinationLabel, strings.TrimPrefix(node.URL, "http://")) {
			t.Fatalf("journal row for the provider: %+v", r)
		}
	}
	if len(rows) == 0 {
		t.Fatal("the simulator probe left no journal row")
	}
}

// TestContractRecipientNeedsAck runs a real proposal to a contract recipient through
// ApprovePayment, so the disclosure record can prepare its entries first.
func TestContractRecipientNeedsAck(t *testing.T) {
	f := newMandateFixture(t)
	contract := core.Address{0x34}
	intent, p := f.propose(t, "turn-contract", contract, 1)
	review := f.review(t, "rev-contract", map[core.Address]bool{contract: true}, []store.Draft{intent}, []chain.Payment{p})
	h := f.h
	h.api.actionBridge = stubActionBridge{}
	risk := review.RiskHash()
	req := ApprovePaymentRequest{ID: review.ID, RiskHash: hex.EncodeToString(risk[:])}

	if _, err := h.api.ApprovePayment(t.Context(), req); apiCode(err) != "contract_ack_required" {
		t.Fatalf("approval without the contract acknowledgment: %v", err)
	}
	if n := len(h.prompter.confirmReqs); n != 0 {
		t.Fatalf("the wallet dialog opened %d times without the acknowledgment", n)
	}

	h.prompter.confirmAllow = false
	req.AcknowledgeContracts = true
	if _, err := h.api.ApprovePayment(t.Context(), req); apiCode(err) != "approval_declined" {
		t.Fatalf("acknowledged approval did not reach the dialog: %v", err)
	}
	if !strings.Contains(h.prompter.lastConfirm().Message, contract.Checksum()) {
		t.Fatalf("dialog does not name the contract: %q", h.prompter.lastConfirm().Message)
	}
}

// A failed check before the dialog maps to a fixed code that the page answers with a
// fresh simulation, or with a new draft when the name moved.
func TestRecheckFailuresMapToFixedCodes(t *testing.T) {
	for cause, code := range map[error]string{
		execution.ErrReviewExpired: "review_expired",
		execution.ErrReviewChanged: "review_changed",
		execution.ErrNonceChanged:  "nonce_changed",
		execution.ErrNameChanged:   "name_changed",
	} {
		var apiErr *APIError
		if err := paymentError(fmt.Errorf("recheck: %w", cause)); !errors.As(err, &apiErr) || apiErr.Code != code || apiErr.Message == "" {
			t.Fatalf("paymentError(%v) = %v, want %s", cause, err, code)
		}
	}
}

func TestRequotePaymentPreparesTheSameProposals(t *testing.T) {
	h := newTestHarness(t)
	seedModelConnection(t, h)
	node, hits := providerNode(t)
	activateProvider(t, h, node)
	conv := newConversation(t, h)
	row := seedProposal(t, h, conv, "turn-requote", 1)
	review := execution.Review{
		ID:        "rev-requote",
		Members:   []execution.Member{{IntentID: row.ID, Evidence: row.Evidence, Record: record.Snapshot{Identity: record.Identity{ID: row.ID, PlanID: row.ID, ThreadID: conv, TurnID: row.ID}}}},
		CreatedAt: h.api.clock(),
	}
	if err := h.api.executionStore.SaveExecutionReview(t.Context(), review); err != nil {
		t.Fatal(err)
	}

	if _, err := h.api.RequotePayment(t.Context(), PaymentIDRequest{ID: "no-such-review"}); apiCode(err) != "review_changed" {
		t.Fatalf("requote of an unknown review: %v", err)
	}
	// A current proposal goes to a fresh review, which first checks the wallet.
	if _, err := h.api.RequotePayment(t.Context(), PaymentIDRequest{ID: review.ID}); apiCode(err) != "wallet_required" {
		t.Fatalf("requote of a current proposal: %v", err)
	}
	if err := h.store.ChangeDraft(t.Context(), row, proposalBlob(t, row.ID, 2), false); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.RequotePayment(t.Context(), PaymentIDRequest{ID: review.ID}); apiCode(err) != "review_changed" {
		t.Fatalf("requote after the proposal changed: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("a refused requote reached the provider %d times", hits.Load())
	}
}

// RequotePayment hands every member of the old review to the fresh review: eleven
// current members reach the batch bound, which a requote of only some would not.
func TestRequotePaymentKeepsEveryMember(t *testing.T) {
	h := newTestHarness(t)
	seedModelConnection(t, h)
	node, hits := providerNode(t)
	activateProvider(t, h, node)
	conv := newConversation(t, h)
	review := execution.Review{ID: "rev-requote-all", CreatedAt: h.api.clock()}
	for i := range 11 {
		turn := fmt.Sprintf("turn-requote-%d", i)
		row := seedProposal(t, h, conv, turn, uint64(i+1))
		review.Members = append(review.Members, execution.Member{IntentID: row.ID, Evidence: row.Evidence,
			Record: record.Snapshot{Identity: record.Identity{ID: row.ID, PlanID: row.ID, ThreadID: conv, TurnID: row.ID}}})
	}
	if err := h.api.executionStore.SaveExecutionReview(t.Context(), review); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.RequotePayment(t.Context(), PaymentIDRequest{ID: review.ID}); apiCode(err) != "invalid_params" {
		t.Fatalf("requote of eleven members: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("a refused requote reached the provider %d times", hits.Load())
	}
}
