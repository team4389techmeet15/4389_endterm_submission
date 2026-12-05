package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync/atomic"
	"testing"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/model"
	"accesslayer/internal/morpho"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

func TestMorphoDraftKeepsAmountUnits(t *testing.T) {
	for _, tc := range []struct{ amount, code string }{
		{"$50 of WETH", "currency_unit_mismatch"},
		{"50 USDC", "reference_asset_mismatch"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			h, conv, _, _ := lighterFixture(t)
			ctx := t.Context()
			assets, err := allowedAssets()
			if err != nil {
				t.Fatal(err)
			}
			coord, err := thread.Open(ctx, h.store, conv, thread.Config{Mode: thread.ModeHostedStrict,
				TypedAmounts: func(s string) []screen.TypedAmount { return screen.TypedAmounts(s, assets) }})
			if err != nil {
				t.Fatal(err)
			}
			screened, err := coord.ScreenNewUserTurn(ctx, 1, "Put "+tc.amount+" into Morpho as collateral", thread.UserTurn{Wallet: accountOwner})
			if err != nil {
				t.Fatal(err)
			}
			refs := vault.AmountHandleRe.FindAllString(screened.Text, -1)
			if len(refs) != 1 {
				t.Fatalf("screened request has %d amount references", len(refs))
			}
			s := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeHostedStrict, coord, 1), seq: 1, wallet: accountOwner}
			raw := json.RawMessage(`{"action":"collateral_supply","target":"weth-usdc","amount":"` + refs[0] + `"}`)
			_, err = s.morphoActionTool(ctx, raw)
			var failure toolFailure
			if !errors.As(err, &failure) || failure.code != tc.code {
				t.Fatalf("Morpho collateral amount returned %v, want %s", err, tc.code)
			}
			if probes, err := h.store.ProbeCount(ctx, conv); err != nil || probes != 1 {
				t.Fatalf("Morpho amount probe count = %d, %v", probes, err)
			}
		})
	}
}

// morphoDraftChain exposes one synthetic vault position. The fixture keeps the real
// read pass, planner, turn, draft store and approval dispatch in the test.
type morphoDraftChain struct {
	lighterSepoliaChain
	vault     morpho.Vault
	available *atomic.Int64
}

func (c morphoDraftChain) Call(ctx context.Context, method string, params ...any) (json.RawMessage, error) {
	if method == "eth_call" {
		raw, _ := json.Marshal(params[0])
		var call struct{ To, Data string }
		if err := json.Unmarshal(raw, &call); err != nil {
			return nil, err
		}
		data, err := hexutil.Decode(call.Data)
		if err != nil || len(data) < 4 {
			return nil, fmt.Errorf("invalid fixture calldata")
		}
		switch {
		case strings.EqualFold(call.To, c.vault.Asset.Address.Checksum()) && bytes.Equal(data[:4], morpho.SelBalanceOf):
			return json.Marshal("0x" + hexWord(big.NewInt(7_000_000)))
		case strings.EqualFold(call.To, morpho.VaultV1Factory.Checksum()) && bytes.Equal(data[:4], morpho.SelIsMetaMorpho):
			return json.Marshal("0x" + hexWord(big.NewInt(1)))
		case strings.EqualFold(call.To, c.vault.Address.Checksum()):
			switch {
			case bytes.Equal(data[:4], morpho.SelAsset):
				return json.Marshal(hexutil.Encode(morpho.AddrWord(c.vault.Asset.Address)))
			case bytes.Equal(data[:4], morpho.SelMorpho):
				return json.Marshal(hexutil.Encode(morpho.AddrWord(morpho.Blue)))
			case bytes.Equal(data[:4], morpho.SelMaxWithdraw):
				return json.Marshal("0x" + hexWord(big.NewInt(c.available.Load())))
			}
		}
		return nil, fmt.Errorf("unexpected Morpho fixture read")
	}
	return c.lighterSepoliaChain.Call(ctx, method, params...)
}

type morphoDraftBridge struct {
	openingBridge
	store     *store.Store
	draftID   string
	available *atomic.Int64
	batches   []walletbridge.SendBatchRequest
}

func (b *morphoDraftBridge) StartSignTx(ctx context.Context, browser string, req walletbridge.SignTxRequest) (walletbridge.Operation, error) {
	rows, err := b.store.MandateEntriesForAction(ctx, b.draftID, store.MandateApproved)
	if err != nil || len(rows) != 1 {
		return walletbridge.Operation{}, fmt.Errorf("approval record at wallet open: %d, %w", len(rows), err)
	}
	var entry mandateApproved
	if err := json.Unmarshal([]byte(rows[0].Body), &entry); err != nil || entry.Decision != decisionApproved || entry.RiskHash == "" {
		return walletbridge.Operation{}, fmt.Errorf("invalid approval record at wallet open: %w", err)
	}
	return b.openingBridge.StartSignTx(ctx, browser, req)
}

func (b *morphoDraftBridge) StartSendBatch(ctx context.Context, browser string, req walletbridge.SendBatchRequest) (walletbridge.Operation, error) {
	op, err := b.openingBridge.StartSendBatch(ctx, browser, req)
	if err == nil {
		b.batches = append(b.batches, req)
	}
	return op, err
}

func morphoDraftHarness(t *testing.T) (*testHarness, string, *morphoDraftBridge) {
	t.Helper()
	h := newTestHarness(t)
	rpcSrv, _ := newFakeBalanceRPC(t, core.Sepolia)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, rpcSrv.URL)
	setBridgeWallet(t, h, accountOwner, core.Sepolia)
	v, ok := morpho.VaultByKey("test-usdc")
	if !ok {
		t.Fatal("fixture vault is missing")
	}
	available := new(atomic.Int64)
	available.Store(1_730_065)
	reader, err := read.NewReader(morphoDraftChain{vault: v, available: available}, core.Sepolia, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	simulator := effectSim{fn: func(req sim.CallsRequest, res *sim.CallsResult) {
		if len(req.Views) != 3 || len(req.Calls) < 1 || req.Calls[len(req.Calls)-1].To != v.Address {
			t.Errorf("unexpected Morpho simulation request")
			return
		}
		state := func(balance, shares int64) [][]byte {
			return [][]byte{morpho.UintWord(big.NewInt(balance)), make([]byte, 32), morpho.UintWord(big.NewInt(shares))}
		}
		res.ViewsBefore = state(7_000_000, 3_000_000)
		if len(req.Calls) == 1 {
			res.ViewsAfter = state(8_000_000, 2_000_000)
		} else {
			res.ViewsAfter = state(6_000_000, 4_000_000)
		}
	}}
	h.api.callChain = func(context.Context, core.ChainID, core.Address) (*execution.Coordinator, func(), error) {
		return &execution.Coordinator{Reader: reader, CallSimulator: simulator}, func() {}, nil
	}
	bridge := &morphoDraftBridge{store: h.store, available: available}
	h.api.actionBridge = bridge
	return h, newConversation(t, h), bridge
}

func draftMorphoWithdrawal(t *testing.T, h *testHarness, conv string) paymentProposal {
	t.Helper()
	return draftMorphoVaultAction(t, h, conv, "vault_withdraw")
}

func draftMorphoVaultAction(t *testing.T, h *testHarness, conv, action string) paymentProposal {
	t.Helper()
	var res turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		callStep("morpho_action", func([]string) json.RawMessage {
			return json.RawMessage(`{"action":"` + action + `","target":"test-usdc","amount":"1"}`)
		}),
		keepResult(t, &res, replyStep("The draft is ready for review.")),
	}}
	done := sendAndWait(t, h, conv, "Review a 1 USDC action on the Morpho test vault", "morpho-draft")
	if done.State != "proposed" || res.Status != turn.StatusOK || len(h.prompter.confirmReqs) != 0 {
		t.Fatalf("Morpho chat returned %s, %s, %q, with %d dialogs", done.State, res.Status, res.Code, len(h.prompter.confirmReqs))
	}
	page, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv})
	if err != nil || len(page.Proposals) != 1 || page.Proposals[0].Call == nil {
		t.Fatalf("Morpho proposal: %+v, %v", page, err)
	}
	return page.Proposals[0]
}

func TestMorphoChatDraftsAndRecordsApprovalBeforeWalletOpen(t *testing.T) {
	h, conv, bridge := morphoDraftHarness(t)
	p := draftMorphoWithdrawal(t, h, conv)
	if len(bridge.ops) != 0 || p.Call.Action != "morpho_vault_withdraw" || len(p.Call.Receives) != 1 || p.Call.Receives[0] != "1 USDC" {
		t.Fatalf("Morpho draft: %+v, %d wallet operations", p.Call, len(bridge.ops))
	}
	bridge.draftID = p.ID
	h.prompter.confirmAllow = true
	approved, err := h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: p.ID})
	if err != nil || len(bridge.ops) != 1 || len(bridge.signs) != 1 {
		t.Fatalf("Morpho draft approval: %+v, %v, %d wallet operations", approved, err, len(bridge.ops))
	}
	sign := bridge.signs[0]
	if sign.ChainID != core.Sepolia || sign.To != p.Call.Target || sign.Summary.Kind != "morpho_vault_withdraw" {
		t.Fatalf("Morpho wallet request: %+v", sign)
	}
	if _, err := h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: p.ID}); apiCode(err) != "review_changed" {
		t.Fatalf("reopened Morpho draft: %v", err)
	}
	handled, err := RecordWalletAction(t.Context(), h.api, walletbridge.Result{
		Kind: walletbridge.KindSignTx, OperationID: approved.Operation.OperationID, Status: walletbridge.StatusRejected,
	})
	if !handled || err != nil {
		t.Fatalf("Morpho wallet result: %t, %v", handled, err)
	}
	rows, err := h.store.MandateEntriesForAction(t.Context(), p.ID, store.MandateSigned)
	if err != nil || len(rows) != 1 {
		t.Fatalf("Morpho wallet record: %d entries, %v", len(rows), err)
	}
}

func TestMorphoDraftHidesPrivateFailureAndChargesProbe(t *testing.T) {
	h, conv, bridge := morphoDraftHarness(t)
	ctx := t.Context()
	coord, err := thread.Open(ctx, h.store, conv, thread.Config{Mode: thread.ModeHostedStrict})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord.BindWallet(ctx, accountOwner, 1); err != nil {
		t.Fatal(err)
	}
	ref, err := coord.RegisterDerivedAmount(ctx, 1, "5 USDC", vault.AmountMeta{Asset: "USDC", Decimals: 6, BaseUnits: "5000000", Origin: "derived_arithmetic"})
	if err != nil {
		t.Fatal(err)
	}
	s := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeHostedStrict, coord, 1), seq: 1, wallet: accountOwner}
	raw, err := json.Marshal(map[string]string{"action": "vault_withdraw", "target": "test-usdc", "amount": ref.Handle()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.morphoActionTool(ctx, raw)
	var rec turn.RecoverableError
	if !errors.As(err, &rec) || rec.Code != "withdraw_exceeds_available" || rec.Result().Message != "Use a smaller withdrawal amount." || len(rec.Result().Data) != 0 {
		t.Fatalf("Morpho refusal: %+v, %v", rec, err)
	}
	if n, err := h.store.ProbeCount(ctx, conv); err != nil || n != 1 {
		t.Fatalf("withdrawal probe count = %d, %v", n, err)
	}
	if len(bridge.ops) != 0 || len(h.prompter.confirmReqs) != 0 {
		t.Fatal("a failed Morpho draft reached the wallet")
	}
}

func TestMorphoDraftRechecksAvailabilityAfterApproval(t *testing.T) {
	h, conv, bridge := morphoDraftHarness(t)
	p := draftMorphoWithdrawal(t, h, conv)
	bridge.draftID = p.ID
	h.prompter.confirmAllow = true
	h.prompter.onConfirm = func(ConfirmRequest) { bridge.available.Store(0) }
	_, err := h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: p.ID})
	if apiCode(err) != "withdraw_exceeds_available" || len(bridge.ops) != 0 {
		t.Fatalf("Morpho approval after a balance change: %v, %d wallets", err, len(bridge.ops))
	}
}

func TestMorphoDraftRefusesDiscardDuringApproval(t *testing.T) {
	h, conv, bridge := morphoDraftHarness(t)
	p := draftMorphoWithdrawal(t, h, conv)
	bridge.draftID = p.ID
	h.prompter.confirmAllow = true
	h.prompter.onConfirm = func(ConfirmRequest) {
		if _, err := h.api.DiscardPayment(t.Context(), PaymentIDRequest{ID: p.ID}); err != nil {
			t.Fatal(err)
		}
	}
	_, err := h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: p.ID})
	if apiCode(err) != "review_changed" || len(bridge.ops) != 0 {
		t.Fatalf("Morpho approval after discard: %v, %d wallets", err, len(bridge.ops))
	}
}

func TestMorphoDraftKeepsDepositAndApprovalAtomic(t *testing.T) {
	h, conv, bridge := morphoDraftHarness(t)
	p := draftMorphoVaultAction(t, h, conv, "vault_deposit")
	h.prompter.confirmAllow = true
	approved, err := h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: p.ID})
	if err != nil || len(bridge.batches) != 1 || len(bridge.signs) != 0 {
		t.Fatalf("Morpho batch approval: %+v, %v, %d batches, %d single calls", approved, err, len(bridge.batches), len(bridge.signs))
	}
	calls := bridge.batches[0].Calls
	if len(calls) != 2 || calls[0].Summary.Kind != "morpho_approve" || calls[0].Summary.Amount != "1000000" ||
		calls[0].Summary.Spender != calls[1].To || calls[1].Summary.Kind != "morpho_vault_deposit" {
		t.Fatalf("Morpho deposit batch: %+v", calls)
	}
	handled, err := RecordWalletAction(t.Context(), h.api, walletbridge.Result{Kind: walletbridge.KindSendBatch,
		OperationID: approved.Operation.OperationID, Status: walletbridge.StatusAtomicUnsupported})
	if !handled || err != nil {
		t.Fatalf("Morpho atomic refusal: %t, %v", handled, err)
	}
	action, err := h.api.executionStore.GetCallAction(t.Context(), p.ID)
	if err != nil || action.State != string(attempt.NotSent) || action.Active {
		t.Fatalf("Morpho batch after wallet refusal: %s, active %t, %v", action.State, action.Active, err)
	}
}

type failingMorphoSim struct{ err error }

func (s failingMorphoSim) SimulateCalls(context.Context, sim.CallsRequest) (sim.CallsResult, error) {
	return sim.CallsResult{}, s.err
}

// halfMorphoWithdrawal simulates a 1 USDC withdrawal that pays the wallet only 0.5 USDC.
var halfMorphoWithdrawal = effectSim{fn: func(_ sim.CallsRequest, res *sim.CallsResult) {
	state := func(balance, shares int64) [][]byte {
		return [][]byte{morpho.UintWord(big.NewInt(balance)), make([]byte, 32), morpho.UintWord(big.NewInt(shares))}
	}
	res.ViewsBefore, res.ViewsAfter = state(7_000_000, 3_000_000), state(7_500_000, 2_000_000)
}}

func useMorphoSimulator(h *testHarness, simulator sim.CallsSimulator) {
	chain := h.api.callChain
	h.api.callChain = func(ctx context.Context, id core.ChainID, from core.Address) (*execution.Coordinator, func(), error) {
		coord, done, err := chain(ctx, id, from)
		if err != nil {
			return nil, nil, err
		}
		return &execution.Coordinator{Reader: coord.Reader, CallSimulator: simulator}, done, nil
	}
}

// A refused simulation reaches the model with the call draft code, not as a network failure.
func TestMorphoDraftReportsSimulationRefusals(t *testing.T) {
	for _, tc := range []struct {
		name      string
		simulator sim.CallsSimulator
		code      string
	}{
		{"reverted", failingMorphoSim{&sim.CallRevertError{Index: 0}}, "reverted"},
		{"gas", failingMorphoSim{sim.ErrGasFunds}, "insufficient_gas"},
		{"effects", halfMorphoWithdrawal, "unexpected_effects"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, conv, bridge := morphoDraftHarness(t)
			useMorphoSimulator(h, tc.simulator)
			var res turn.Result
			h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
				callStep("morpho_action", func([]string) json.RawMessage {
					return json.RawMessage(`{"action":"vault_withdraw","target":"test-usdc","amount":"1"}`)
				}),
				keepResult(t, &res, replyStep("The action was refused.")),
			}}
			sendAndWait(t, h, conv, "Withdraw 1 USDC from the Morpho test vault", "morpho-refusal-"+tc.name)
			if res.Status != turn.StatusError || res.Code != tc.code || len(bridge.ops) != 0 {
				t.Fatalf("Morpho %s refusal: %s %q, %d wallets", tc.name, res.Status, res.Code, len(bridge.ops))
			}
		})
	}
}

func TestMorphoApprovalReportsChangedEffects(t *testing.T) {
	h, conv, bridge := morphoDraftHarness(t)
	p := draftMorphoWithdrawal(t, h, conv)
	useMorphoSimulator(h, halfMorphoWithdrawal)
	h.prompter.confirmAllow = true
	if _, err := h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: p.ID}); apiCode(err) != "simulation_effects" || len(bridge.ops) != 0 {
		t.Fatalf("Morpho approval with changed effects: %v, %d wallets", err, len(bridge.ops))
	}
}

func TestMorphoUnmetConditionIsAnAPIError(t *testing.T) {
	cond := &healthCond{Op: "gte", Limit: "2"}
	unmet := checkHealthCond(cond, "Morpho market weth-usdc", big.NewInt(1_500_000_000_000_000_000))
	err := morphoConditionError(fmt.Errorf("read pass: %w", unmet), cond)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "condition_not_met" || !strings.Contains(apiErr.Message, "is now 1.50, not at least 2") {
		t.Fatalf("unmet Morpho condition: %v", err)
	}
	other := errors.New("read failed")
	if morphoConditionError(other, cond) != other || morphoConditionError(unmet, nil) == nil {
		t.Fatal("morphoConditionError changed an unrelated error")
	}
}
