package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/core/types"
)

// seedCallAction stores one dispatching revoke at nonce, bound to opID.
func seedCallAction(t *testing.T, h *testHarness, id, opID string, nonce uint64) execution.CallAction {
	t.Helper()
	now := h.api.clock()
	review := execution.CallReview{
		ID: id, Kind: execution.CallRevokeAllowance, Nonce: nonce, CreatedAt: now,
		Payload: chain.Payload{ChainID: core.Anvil, From: core.Address{0x12}, To: core.Address{0x34}},
	}
	snapshot, err := json.Marshal(execution.CallSnapshot{Review: review})
	if err != nil {
		t.Fatal(err)
	}
	action := execution.CallAction{
		ID: id, ChainID: core.Anvil, Sender: core.Address{0x12}, Nonce: nonce, Kind: execution.CallRevokeAllowance,
		State: string(attempt.Dispatching), Active: true, OperationID: opID, Snapshot: snapshot,
		CreatedAtMs: now.UnixMilli(), UpdatedAtMs: now.UnixMilli(),
	}
	if err := h.api.executionStore.BeginCallAction(t.Context(), action); err != nil {
		t.Fatal(err)
	}
	return action
}

func TestCallResultRouting(t *testing.T) {
	h := newTestHarness(t)
	pay := seedDispatch(t, h, "pay-routing", "conv-a")
	if err := h.api.executionStore.BindExecutionOperation(t.Context(), pay.Review.ID, "op-pay"); err != nil {
		t.Fatal(err)
	}
	// The payment holds nonce 7, so the call takes nonce 8.
	seedCallAction(t, h, "call-routing", "op-call", 8)
	passes := make(chan string, 8)
	h.api.paymentWork.callPass = func(_ context.Context, id string) (callActionView, error) {
		passes <- id
		return callActionView{ID: id, State: string(attempt.Unknown), Active: true}, nil
	}
	h.api.paymentWork.pass = func(context.Context, string) (TrackPaymentResponse, error) {
		t.Error("a typed-call result started a payment tracker")
		return TrackPaymentResponse{}, nil
	}
	sent := [32]byte{0x5e}
	handled, err := RecordWalletAction(t.Context(), h.api, walletbridge.Result{
		OperationID: "op-call", Kind: walletbridge.KindSignCall, Status: walletbridge.StatusOK,
		SignCall: &walletbridge.SignTxResult{TxHash: sent},
	})
	if !handled || err != nil {
		t.Fatalf("RecordWalletAction = %v, %v", handled, err)
	}
	got, err := h.api.executionStore.GetCallAction(t.Context(), "call-routing")
	if err != nil || got.State != string(attempt.Unknown) || got.TxHash != sent {
		t.Fatalf("call action after its result = %s %x, %v", got.State, got.TxHash, err)
	}
	d, err := h.api.executionStore.GetExecution(t.Context(), pay.Review.ID)
	if err != nil || d.Attempts[0].State != attempt.Dispatching || d.Attempts[0].TxHash != ([32]byte{}) {
		t.Fatalf("the payment changed: %s %x, %v", d.Attempts[0].State, d.Attempts[0].TxHash, err)
	}
	select {
	case id := <-passes:
		if id != "call-routing" {
			t.Fatalf("call tracker followed %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no tracker follows the call")
	}
	notice := waitNotice(t, h.notifier, func(n Notice) bool { return n.Kind == "call.status_updated" })
	if v, ok := notice.Payload.(callActionView); !ok || v.ID != "call-routing" || v.Kind != string(execution.CallRevokeAllowance) {
		t.Fatalf("call notice = %#v", notice.Payload)
	}

	// A payment result for the call's operation does not touch the call.
	if _, err := RecordWalletAction(t.Context(), h.api, walletbridge.Result{
		OperationID: "op-call", Kind: walletbridge.KindSignTx, Status: walletbridge.StatusOK,
		SignTx: &walletbridge.SignTxResult{TxHash: [32]byte{0x77}},
	}); err == nil {
		t.Fatal("a payment result was applied through a call's operation")
	}
	if again, err := h.api.executionStore.GetCallAction(t.Context(), "call-routing"); err != nil || again.TxHash != sent {
		t.Fatalf("a payment result changed the call: %x, %v", again.TxHash, err)
	}
}

func TestCallRejectionNoticeAtOnce(t *testing.T) {
	h := newTestHarness(t)
	seedCallAction(t, h, "call-rejected", "op-call", 7)
	h.api.paymentWork.callPass = func(context.Context, string) (callActionView, error) {
		return callActionView{}, context.DeadlineExceeded
	}
	if _, err := RecordWalletAction(t.Context(), h.api, walletbridge.Result{
		OperationID: "op-call", Kind: walletbridge.KindDisableGrant, Status: walletbridge.StatusRejected,
	}); err != nil {
		t.Fatal(err)
	}
	notice := waitNotice(t, h.notifier, func(n Notice) bool { return n.Kind == "call.status_updated" })
	v, ok := notice.Payload.(callActionView)
	if !ok || v.State != string(attempt.NotSent) || v.Active || !v.Watching {
		t.Fatalf("call notice after a rejection = %#v", notice.Payload)
	}
}

func TestListCallActions(t *testing.T) {
	h := newTestHarness(t)
	seedCallAction(t, h, "call-listed", "op-call", 7)
	out, err := h.api.ListCallActions(t.Context(), ListCallActionsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Actions) != 1 || out.Actions[0].ID != "call-listed" || out.Actions[0].State != string(attempt.Dispatching) ||
		!out.Actions[0].Active || out.Actions[0].ChainID != core.Anvil {
		t.Fatalf("call actions = %+v", out.Actions)
	}
}

func TestWorkersCarryTheirScope(t *testing.T) {
	h := newTestHarness(t)
	scopes := make(chan string, 8)
	d := seedDispatch(t, h, "pay-scope", "conv-a")
	h.api.paymentWork.pass = func(ctx context.Context, _ string) (TrackPaymentResponse, error) {
		scopes <- "payment:" + string(core.RefOf(ctx))
		return TrackPaymentResponse{State: attempt.Final}, nil
	}
	h.api.startPaymentTracker(d.Review.ID)
	seedCallAction(t, h, "call-scope", "op-call", 8)
	h.api.paymentWork.callPass = func(ctx context.Context, id string) (callActionView, error) {
		scopes <- "call:" + string(core.RefOf(ctx))
		return callActionView{ID: id, State: string(attempt.Final)}, nil
	}
	h.api.startCallTracker("call-scope")
	// A payment's scope is the turn of its first member's draft, here the record's turn.
	want := map[string]bool{"payment:pay-scope": true, "call:call-scope": true}
	for len(want) > 0 {
		select {
		case got := <-scopes:
			if !want[got] {
				t.Fatalf("worker scope %q, want one of %v", got, want)
			}
			delete(want, got)
		case <-time.After(5 * time.Second):
			t.Fatalf("workers never ran with scopes %v", want)
		}
	}
}

// A payment tracker files under the proposal of its first member, not its review ID.
func TestPaymentWorkerFilesUnderItsFirstProposal(t *testing.T) {
	h := newTestHarness(t)
	seedModelConnection(t, h)
	conv := newConversation(t, h)
	d := seedDispatch(t, h, "pay-owned", conv, seedProposal(t, h, conv, "turn-owned", 2))
	scopes := make(chan string, 4)
	h.api.paymentWork.pass = func(ctx context.Context, _ string) (TrackPaymentResponse, error) {
		scopes <- string(core.RefOf(ctx)) + "|" + core.ScopeFrom(ctx)
		return TrackPaymentResponse{State: attempt.Final}, nil
	}
	h.api.startPaymentTracker(d.Review.ID)
	select {
	case got := <-scopes:
		if got != "turn-owned|turn-owned" {
			t.Fatalf("payment tracker ref and scope = %q, want the first proposal", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the payment tracker never ran")
	}
}

// seqChain answers the reads of call reviews at block 7: the owner's nonce, and code and
// decimals() for the listed tokens.
type seqChain struct {
	mu     sync.Mutex
	nonce  uint64
	tokens map[core.Address]uint8
}

func (c *seqChain) setNonce(n uint64) {
	c.mu.Lock()
	c.nonce = n
	c.mu.Unlock()
}

func (c *seqChain) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch method {
	case "eth_chainId":
		return json.RawMessage(`"0x7a69"`), nil
	case "eth_getBlockByNumber", "eth_getBlockByHash":
		h := types.Header{Number: big.NewInt(7), Difficulty: big.NewInt(0), Time: 1_700_000_000}
		raw, _ := json.Marshal(&h)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		obj["hash"] = h.Hash().Hex()
		return json.Marshal(obj)
	case "eth_getTransactionCount":
		return json.Marshal("0x" + new(big.Int).SetUint64(c.nonce).Text(16))
	case "eth_getCode":
		if a, err := core.ParseAddress(args[0].(string)); err == nil {
			if _, ok := c.tokens[a]; ok {
				return json.RawMessage(`"0x6000"`), nil
			}
		}
		return json.RawMessage(`"0x"`), nil
	case "eth_call":
		call := args[0].(map[string]any)
		to, err := core.ParseAddress(call["to"].(string))
		decimals, ok := c.tokens[to]
		if err != nil || !ok || call["data"] != "0x313ce567" {
			return nil, errors.New("unexpected eth_call")
		}
		return json.Marshal(fmt.Sprintf("0x%064x", decimals))
	}
	return nil, errors.New("unexpected RPC call: " + method)
}

// seqCallSim passes every call with one quote per call.
type seqCallSim struct{}

func (seqCallSim) SimulateCalls(_ context.Context, req sim.CallsRequest) (sim.CallsResult, error) {
	res := sim.CallsResult{Mode: sim.ModeAnvilFork, BlockNumber: req.Head.Number, BlockHash: req.Head.Hash}
	for range req.Allowances {
		res.AllowancesAfter = append(res.AllowancesAfter, new(big.Int))
	}
	for range req.Calls {
		res.Fees = append(res.Fees, sim.FeeQuote{GasLimit: 90_000, MaxFee: big.NewInt(2_000_000_000), PriorityFee: big.NewInt(1_000_000_000)})
		res.GasLimits = append(res.GasLimits, 90_000)
	}
	return res, nil
}

// seqBridge records the sign_call and send_calls requests it opens, and binds each one.
// A step counts as opened only after its bind wrote the call action, so a test that
// waits for it never reads a row that the worker is still writing.
type seqBridge struct {
	stubActionBridge
	mu        sync.Mutex
	started   int
	signCalls []walletbridge.SignCallRequest
	// fail refuses before the bind, as a closed bridge does, and failAfterBind fails after
	// it, as a browser that cannot open does.
	fail, failAfterBind error
}

func (b *seqBridge) StartSignCall(ctx context.Context, _ string, req walletbridge.SignCallRequest) (walletbridge.Operation, error) {
	b.mu.Lock()
	if b.fail != nil {
		b.mu.Unlock()
		return walletbridge.Operation{}, b.fail
	}
	b.started++
	op := walletbridge.Operation{OperationID: fmt.Sprintf("op-step-%d", b.started), Kind: walletbridge.KindSignCall}
	afterBind := b.failAfterBind
	b.mu.Unlock()
	if err := req.BeforeOpen(ctx, op); err != nil {
		return op, err
	}
	if afterBind != nil {
		return walletbridge.Operation{}, afterBind
	}
	b.mu.Lock()
	b.signCalls = append(b.signCalls, req)
	b.mu.Unlock()
	return op, nil
}

func (b *seqBridge) setFail(before, after error) {
	b.mu.Lock()
	b.fail, b.failAfterBind = before, after
	b.mu.Unlock()
}

func (b *seqBridge) StartSendCalls(ctx context.Context, _ string, req walletbridge.SendCallsRequest) (walletbridge.Operation, error) {
	op := walletbridge.Operation{OperationID: "op-batch", Kind: walletbridge.KindSendCalls}
	return op, req.BeforeOpen(ctx, op)
}

func (b *seqBridge) opened() []walletbridge.SignCallRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.signCalls)
}

// sequenceFixture is a grant fixture whose typed-call chain prepares batches, with a
// bridge that records the steps it opens. Trackers do no chain work.
func sequenceFixture(t *testing.T) (*testHarness, *seqChain, *seqBridge) {
	t.Helper()
	h := grantFixture(t)
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	protocols, err := registry.LoadProtocols(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	chainFake := &seqChain{nonce: 4, tokens: map[core.Address]uint8{}}
	for _, tok := range reg.Tokens() {
		if !tok.IsNative() {
			chainFake.tokens[tok.Address] = tok.Decimals
		}
	}
	reader, err := read.NewReader(chainFake, core.Anvil, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h.api.callChain = func(context.Context, core.ChainID, core.Address) (*execution.Coordinator, func(), error) {
		return &execution.Coordinator{Reader: reader, Registry: reg, Calls: h.api.executionStore,
			CallSimulator: seqCallSim{}, Protocols: protocols}, func() {}, nil
	}
	bridge := &seqBridge{}
	h.api.actionBridge = bridge
	h.api.paymentWork.callPass = func(_ context.Context, id string) (callActionView, error) {
		return callActionView{ID: id}, nil
	}
	return h, chainFake, bridge
}

// sequenceBatch prepares an approve-and-swap batch of the owner, opens it, and leaves
// the batch call action waiting for its wallet result.
func sequenceBatch(t *testing.T, h *testHarness) execution.CallBatchReview {
	t.Helper()
	coord, done, err := h.api.callChain(t.Context(), core.Anvil, grantOwner)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	usdc, _ := coord.Registry.BySymbol("USDC")
	weth, _ := coord.Registry.BySymbol("WETH")
	router := coord.Protocols.UniswapV3.Router02
	approve, err := build.Approve(core.Anvil, grantOwner, usdc.Address, router, core.UnitsFromUint64(100))
	if err != nil {
		t.Fatal(err)
	}
	swap, err := build.UniswapExactInputSingle(core.Anvil, grantOwner, router, usdc.Address, weth.Address, 500,
		uint64(h.api.clock().Unix())+600, core.UnitsFromUint64(100), core.UnitsFromUint64(1))
	if err != nil {
		t.Fatal(err)
	}
	batch, err := coord.PrepareCallBatch(t.Context(), []chain.Payload{approve, swap}, coord.Targets(),
		&execution.ExpectedEffects{Debits: []execution.TokenDebit{{Token: usdc.Address, Amount: big.NewInt(100)}}}, h.api.clock())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord.DispatchCallBatch(t.Context(), batch, h.api.actionBridge.(*seqBridge), "com.google.Chrome", h.api.clock); err != nil {
		t.Fatal(err)
	}
	return batch
}

// startedSequence opens a batch, answers it as a wallet without atomic batches, and
// starts its sequence with the user's yes.
func startedSequence(t *testing.T, h *testHarness, bridge *seqBridge) execution.CallBatchReview {
	t.Helper()
	batch := sequenceBatch(t, h)
	if _, err := RecordWalletAction(t.Context(), h.api, walletbridge.Result{
		OperationID: "op-batch", Kind: walletbridge.KindSendCalls, Status: walletbridge.StatusAtomicUnsupported,
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first step to open", func() bool { return len(bridge.opened()) == 1 })
	return batch
}

// setStep moves a step call action to state.
func setStep(t *testing.T, h *testHarness, id string, state attempt.State) execution.CallAction {
	t.Helper()
	before, err := h.api.executionStore.GetCallAction(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	after := before
	after.State, after.Active = string(state), state != attempt.NotSent && state != attempt.Final
	if err := h.api.executionStore.ApplyCallAction(t.Context(), before, after); err != nil {
		t.Fatal(err)
	}
	return after
}

func TestAtomicUnsupportedOffersSequence(t *testing.T) {
	h, _, bridge := sequenceFixture(t)
	batch := startedSequence(t, h, bridge)

	h.prompter.mu.Lock()
	reqs := slices.Clone(h.prompter.confirmReqs)
	h.prompter.mu.Unlock()
	if len(reqs) != 1 || reqs[0].Message != "Your wallet cannot send these together. They will go one at a time. If one fails, the ones before it stay done." {
		t.Fatalf("confirm requests = %+v", reqs)
	}
	step := bridge.opened()[0]
	if step.Call.Kind != "erc20_approve" || step.From != grantOwner.Checksum() || step.GasLimit != 90_000 {
		t.Fatalf("first step = %+v", step)
	}
	action, err := h.api.executionStore.GetCallAction(t.Context(), batch.ID+".0")
	if err != nil || action.Kind != execution.CallSequenceStep || action.SequenceID != batch.ID || action.StepIndex != 0 || action.Nonce != 4 {
		t.Fatalf("first step call action = %+v, %v", action, err)
	}
}

// The sequence worker reviews and opens each step under the sequence's scope, so the
// record files its requests under the batch the user approved.
func TestSequenceWorkerFilesItsRequestsUnderTheSequence(t *testing.T) {
	h, _, bridge := sequenceFixture(t)
	batch := sequenceBatch(t, h)
	var mu sync.Mutex
	var scopes []string
	inner := h.api.callChain
	h.api.callChain = func(ctx context.Context, chainID core.ChainID, sender core.Address) (*execution.Coordinator, func(), error) {
		mu.Lock()
		scopes = append(scopes, core.ScopeFrom(ctx))
		mu.Unlock()
		return inner(ctx, chainID, sender)
	}
	if _, err := RecordWalletAction(t.Context(), h.api, walletbridge.Result{
		OperationID: "op-batch", Kind: walletbridge.KindSendCalls, Status: walletbridge.StatusAtomicUnsupported,
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first step to open", func() bool { return len(bridge.opened()) == 1 })
	mu.Lock()
	defer mu.Unlock()
	if len(scopes) == 0 || slices.ContainsFunc(scopes, func(s string) bool { return s != batch.ID }) {
		t.Fatalf("the sequence worker opened the chain under scopes %q, want each under %s", scopes, batch.ID)
	}
}

func TestDeclinedSequenceOpensNothing(t *testing.T) {
	h, _, bridge := sequenceFixture(t)
	h.prompter.mu.Lock()
	h.prompter.confirmAllow = false
	h.prompter.mu.Unlock()
	batch := sequenceBatch(t, h)
	if _, err := RecordWalletAction(t.Context(), h.api, walletbridge.Result{
		OperationID: "op-batch", Kind: walletbridge.KindSendCalls, Status: walletbridge.StatusAtomicUnsupported,
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the offer dialog", func() bool {
		h.prompter.mu.Lock()
		defer h.prompter.mu.Unlock()
		return len(h.prompter.confirmReqs) == 1
	})
	waitSequenceIdle(t, h, batch.ID)
	if len(bridge.opened()) != 0 {
		t.Fatal("a declined offer opened the wallet")
	}
	st, err := (&execution.Coordinator{Calls: h.api.executionStore}).SequenceStatus(t.Context(), batch.ID)
	if err != nil || st == nil || !st.Offered || st.Started || !st.Stopped {
		t.Fatalf("sequence after a decline = %+v, %v", st, err)
	}
	// A declined offer is an answer, so the next start does not ask again.
	h.api.resumeCallSequences(t.Context())
	waitSequenceIdle(t, h, batch.ID)
	if n := confirmCount(h.prompter); n != 1 {
		t.Fatalf("asked %d times after a decline and a restart", n)
	}
}

// waitSequenceIdle waits until no worker of the sequence runs: no question and no try
// to open a step.
func waitSequenceIdle(t *testing.T, h *testHarness, id string) {
	t.Helper()
	p := h.api.paymentWork
	waitFor(t, "the sequence workers to end", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return !p.track["sequence:"+id] && !p.track["ask:"+id]
	})
}

func TestSequenceAdvancesAfterAStepLands(t *testing.T) {
	h, chainFake, bridge := sequenceFixture(t)
	batch := startedSequence(t, h, bridge)
	first := setStep(t, h, batch.ID+".0", attempt.Submitted)
	h.api.afterStep(t.Context(), first)
	waitSequenceIdle(t, h, batch.ID)
	if len(bridge.opened()) != 1 {
		t.Fatal("the spend opened while the approval was submitted")
	}
	first = setStep(t, h, batch.ID+".0", attempt.Included)
	chainFake.setNonce(5)
	h.api.afterStep(t.Context(), first)
	waitFor(t, "the spend to open", func() bool { return len(bridge.opened()) == 2 })
	if opened := bridge.opened(); opened[1].Call.Kind != "uniswap_v3_exact_in" {
		t.Fatalf("after the approval landed, opened %+v", opened[1].Call)
	}
	second, err := h.api.executionStore.GetCallAction(t.Context(), batch.ID+".1")
	if err != nil || second.StepIndex != 1 || second.Nonce != 5 {
		t.Fatalf("second step = %+v, %v", second, err)
	}
	// Another pass of the landed approval opens nothing more.
	h.api.afterStep(t.Context(), first)
	waitSequenceIdle(t, h, batch.ID)
	if len(bridge.opened()) != 2 {
		t.Fatal("a second pass opened the spend again")
	}
}

// landFirstStep puts the approval of a started sequence on chain and waits for the spend
// to open.
func landFirstStep(t *testing.T, h *testHarness, chainFake *seqChain, bridge *seqBridge, id string) {
	t.Helper()
	first := setStep(t, h, id+".0", attempt.Included)
	chainFake.setNonce(5)
	h.api.afterStep(t.Context(), first)
	waitFor(t, "the spend to open", func() bool { return len(bridge.opened()) == 2 })
	waitSequenceIdle(t, h, id)
}

func TestSequenceStopShowsLeftoverAllowance(t *testing.T) {
	h, chainFake, bridge := sequenceFixture(t)
	batch := startedSequence(t, h, bridge)
	landFirstStep(t, h, chainFake, bridge, batch.ID)
	second := setStep(t, h, batch.ID+".1", attempt.NotSent)
	h.api.afterStep(t.Context(), second)
	notice := waitNotice(t, h.notifier, func(n Notice) bool { return n.Kind == "call.sequence_stopped" })
	v, ok := notice.Payload.(sequenceStoppedView)
	if !ok || v.SequenceID != batch.ID || v.Leftover == nil {
		t.Fatalf("stop notice = %#v", notice.Payload)
	}
	coord, done, _ := h.api.callChain(t.Context(), core.Anvil, grantOwner)
	defer done()
	usdc, _ := coord.Registry.BySymbol("USDC")
	if v.Leftover.Token != usdc.Address.Checksum() || v.Leftover.Spender != coord.Protocols.UniswapV3.Router02.Checksum() {
		t.Fatalf("leftover = %+v", v.Leftover)
	}
	// The stop is told once.
	h.api.afterStep(t.Context(), second)
	if n := countNotices(h.notifier, "call.sequence_stopped"); n != 1 {
		t.Fatalf("the stop was told %d times", n)
	}
}

// Lead ruling: the allowance a stopped sequence left open is shown with a Revoke button
// that uses the RevokeAllowance path, so the notice names it and RevokeAllowance accepts it
// without a list read first.
func TestStoppedSequenceLeftoverRevokes(t *testing.T) {
	h, chainFake, bridge := sequenceFixture(t)
	batch := startedSequence(t, h, bridge)
	landFirstStep(t, h, chainFake, bridge, batch.ID)
	second := setStep(t, h, batch.ID+".1", attempt.NotSent)
	h.api.afterStep(t.Context(), second)
	notice := waitNotice(t, h.notifier, func(n Notice) bool { return n.Kind == "call.sequence_stopped" })
	v, ok := notice.Payload.(sequenceStoppedView)
	if !ok || v.Leftover == nil {
		t.Fatalf("stop notice = %#v", notice.Payload)
	}
	coord, done, _ := h.api.callChain(t.Context(), core.Anvil, grantOwner)
	done()
	usdc, _ := coord.Registry.BySymbol("USDC")
	router := coord.Protocols.UniswapV3.Router02
	if v.Leftover.ChainID != core.Anvil || v.Leftover.TokenSymbol != "USDC" || v.Leftover.SpenderName != "Uniswap v3" {
		t.Fatalf("leftover = %+v, want the chain, the token symbol and the spender name", v.Leftover)
	}

	// The revoke goes through the RevokeAllowance path: its simulation emits the approval of
	// zero, and the wallet opens sign_call with approve(router, 0) on USDC.
	h.api.callChain = func(context.Context, core.ChainID, core.Address) (*execution.Coordinator, func(), error) {
		return &execution.Coordinator{Reader: coord.Reader, Registry: coord.Registry, Calls: h.api.executionStore,
			CallSimulator: revokeSim{token: usdc.Address, spender: router}, Protocols: coord.Protocols}, func() {}, nil
	}
	out, err := h.api.RevokeAllowance(t.Context(), RevokeAllowanceRequest{Token: v.Leftover.Token, Spender: v.Leftover.Spender})
	if err != nil {
		t.Fatalf("revoke of the leftover allowance: %v", err)
	}
	opened := bridge.opened()
	if len(opened) != 3 || opened[2].Call.Kind != "erc20_approve" || opened[2].Call.Amount != "0" ||
		opened[2].To != usdc.Address.Checksum() || opened[2].Call.Spender != router.Checksum() {
		t.Fatalf("opened %d steps, last %+v", len(opened), opened[len(opened)-1].Call)
	}
	action, err := h.api.executionStore.GetCallAction(t.Context(), out.ActionID)
	if err != nil || action.Kind != execution.CallRevokeAllowance {
		t.Fatalf("revoke call action = %+v, %v", action, err)
	}
	// Another spender of the same token was never shown, so it stays refused.
	if _, err := h.api.RevokeAllowance(t.Context(), RevokeAllowanceRequest{Token: v.Leftover.Token, Spender: coord.Protocols.Aave.Pool.Checksum()}); apiCode(err) != "allowance_not_listed" {
		t.Fatalf("revoke of a spender no list showed: %v", err)
	}
}

func countNotices(n *recordingNotifier, kind string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	count := 0
	for _, notice := range n.notices {
		if notice.Kind == kind {
			count++
		}
	}
	return count
}

// restart forgets what the user agreed to in this app process, as a new start does.
func restart(t *testing.T, h *testHarness, id string) {
	t.Helper()
	waitSequenceIdle(t, h, id)
	h.api.setConsent(id, "")
}

func TestResumeAsksBeforeTheNextStep(t *testing.T) {
	h, chainFake, bridge := sequenceFixture(t)
	batch := startedSequence(t, h, bridge)
	setStep(t, h, batch.ID+".0", attempt.Final)
	chainFake.setNonce(5)
	restart(t, h, batch.ID)
	h.api.resumeCallSequences(t.Context())
	waitFor(t, "the spend to open", func() bool { return len(bridge.opened()) == 2 })
	if asked := confirmCount(h.prompter); asked != 2 {
		t.Fatalf("resume asked %d times in all, want the offer and the resume", asked)
	}
	if last := h.prompter.lastConfirm(); last.Detail != "The call before it is on chain. Call 2 of 2 opens your wallet." {
		t.Fatalf("resume detail = %q", last.Detail)
	}
	if opened := bridge.opened(); opened[1].Call.Kind != "uniswap_v3_exact_in" {
		t.Fatalf("resume opened %+v", opened[1].Call)
	}
	// Nothing is due once the spend is open, so a second resume asks nothing.
	waitSequenceIdle(t, h, batch.ID)
	h.api.resumeCallSequences(t.Context())
	waitSequenceIdle(t, h, batch.ID)
	if confirmCount(h.prompter) != 2 {
		t.Fatal("a resume asked with no step due")
	}
}

// risingFeeSim quotes a higher fee on every other simulation, so a step's fresh review in
// AdvanceSequence and the prepare again in DispatchCall disagree on the fee.
type risingFeeSim struct {
	mu     sync.Mutex
	calls  int
	rising bool
}

func (r *risingFeeSim) setRising(on bool) {
	r.mu.Lock()
	r.rising = on
	r.mu.Unlock()
}

func (r *risingFeeSim) SimulateCalls(ctx context.Context, req sim.CallsRequest) (sim.CallsResult, error) {
	res, err := seqCallSim{}.SimulateCalls(ctx, req)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.rising && r.calls%2 == 0 {
		for i := range res.Fees {
			res.Fees[i].MaxFee = big.NewInt(3_000_000_000)
		}
	}
	return res, err
}

// withCallSim makes the typed-call chain of a sequence fixture simulate with s.
func withCallSim(h *testHarness, s sim.CallsSimulator) {
	inner := h.api.callChain
	h.api.callChain = func(ctx context.Context, chainID core.ChainID, sender core.Address) (*execution.Coordinator, func(), error) {
		coord, done, err := inner(ctx, chainID, sender)
		if err == nil {
			coord.CallSimulator = s
		}
		return coord, done, err
	}
}

func pausedNotice(t *testing.T, h *testHarness, reason string) sequencePausedView {
	t.Helper()
	notice := waitNotice(t, h.notifier, func(n Notice) bool {
		v, ok := n.Payload.(sequencePausedView)
		return n.Kind == "call.sequence_paused" && ok && v.Reason == reason
	})
	return notice.Payload.(sequencePausedView)
}

// A failure that can pass, such as a busy chain gate or a network error, is tried again
// with backoff, so the step still opens without the user.
func TestSequenceStepRetriesAfterATransientFailure(t *testing.T) {
	h, _, bridge := sequenceFixture(t)
	h.api.paymentWork.sequenceDelay = time.Millisecond
	batch := sequenceBatch(t, h)
	inner := h.api.callChain
	var mu sync.Mutex
	failures := 3
	h.api.callChain = func(ctx context.Context, chainID core.ChainID, sender core.Address) (*execution.Coordinator, func(), error) {
		mu.Lock()
		defer mu.Unlock()
		if failures > 0 {
			failures--
			return nil, nil, context.DeadlineExceeded
		}
		return inner(ctx, chainID, sender)
	}
	if _, err := RecordWalletAction(t.Context(), h.api, walletbridge.Result{
		OperationID: "op-batch", Kind: walletbridge.KindSendCalls, Status: walletbridge.StatusAtomicUnsupported,
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first step to open after the failures", func() bool { return len(bridge.opened()) == 1 })
	waitSequenceIdle(t, h, batch.ID)
	if n := countNotices(h.notifier, "call.sequence_paused"); n != 0 {
		t.Fatalf("a failure that passed paused the sequence %d times", n)
	}
}

// A fee rise between the step's fresh review and its dispatch pauses the sequence. The
// notice names the step and the allowance it holds open, and Review again opens the step
// after a fresh review.
func TestSequencePausesWhenFeesRise(t *testing.T) {
	h, chainFake, bridge := sequenceFixture(t)
	batch := startedSequence(t, h, bridge)
	fees := &risingFeeSim{rising: true}
	withCallSim(h, fees)
	first := setStep(t, h, batch.ID+".0", attempt.Included)
	chainFake.setNonce(5)
	h.api.afterStep(t.Context(), first)
	v := pausedNotice(t, h, "fees_rose")
	waitSequenceIdle(t, h, batch.ID)
	coord, done, _ := h.api.callChain(t.Context(), core.Anvil, grantOwner)
	done()
	usdc, _ := coord.Registry.BySymbol("USDC")
	if v.SequenceID != batch.ID || v.Step != 2 || v.Steps != 2 || v.StepKind != "uniswap_v3_exact_in" || v.Leftover == nil ||
		v.Leftover.Token != usdc.Address.Checksum() || v.Leftover.Spender != coord.Protocols.UniswapV3.Router02.Checksum() {
		t.Fatalf("paused notice = %+v, leftover %+v", v, v.Leftover)
	}
	if len(bridge.opened()) != 1 {
		t.Fatal("the spend opened after a fee rise")
	}
	// Another pass of the landed approval neither opens the step nor asks: the notice waits.
	asked := confirmCount(h.prompter)
	h.api.afterStep(t.Context(), first)
	waitSequenceIdle(t, h, batch.ID)
	if len(bridge.opened()) != 1 || confirmCount(h.prompter) != asked {
		t.Fatal("a paused sequence went on or asked again without the user")
	}
	// The leftover joins the allowances RevokeAllowance accepts.
	if !h.api.allowances.listed(allowanceKey{chain: core.Anvil, owner: grantOwner, token: usdc.Address, spender: coord.Protocols.UniswapV3.Router02}) {
		t.Fatal("the open allowance of a paused sequence cannot be revoked")
	}
	fees.setRising(false)
	if _, err := h.api.ContinueCallSequence(t.Context(), CallSequenceRequest{ID: batch.ID}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the spend to open after Review again", func() bool { return len(bridge.opened()) == 2 })
	if last := h.prompter.lastConfirm(); last.Detail != "The call before it is on chain. Call 2 of 2 opens your wallet." {
		t.Fatalf("Review again asked %+v", last)
	}
}

// A bridge that refuses the step before it binds an operation published nothing, so the
// step can open later: the sequence pauses. A browser that fails after the bind may have
// opened the page, so the step closes as not sent and the sequence stops at once.
func TestSequenceStepThatCannotOpen(t *testing.T) {
	t.Run("bridge refuses before the bind", func(t *testing.T) {
		h, chainFake, bridge := sequenceFixture(t)
		batch := startedSequence(t, h, bridge)
		bridge.setFail(walletbridge.ErrBridgeUnavailable, nil)
		first := setStep(t, h, batch.ID+".0", attempt.Included)
		chainFake.setNonce(5)
		h.api.afterStep(t.Context(), first)
		if v := pausedNotice(t, h, "bridge_unavailable"); v.Step != 2 || v.Leftover == nil {
			t.Fatalf("paused notice = %+v", v)
		}
		waitSequenceIdle(t, h, batch.ID)
		if _, err := h.api.executionStore.GetCallAction(t.Context(), batch.ID+".1"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a step the bridge refused before its bind left a call action: %v", err)
		}
		bridge.setFail(nil, nil)
		if _, err := h.api.ContinueCallSequence(t.Context(), CallSequenceRequest{ID: batch.ID}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the spend to open", func() bool { return len(bridge.opened()) == 2 })
	})
	t.Run("browser fails after the bind", func(t *testing.T) {
		h, chainFake, bridge := sequenceFixture(t)
		batch := startedSequence(t, h, bridge)
		bridge.setFail(nil, errors.New("browser did not open"))
		first := setStep(t, h, batch.ID+".0", attempt.Included)
		chainFake.setNonce(5)
		h.api.afterStep(t.Context(), first)
		notice := waitNotice(t, h.notifier, func(n Notice) bool { return n.Kind == "call.sequence_stopped" })
		if v, ok := notice.Payload.(sequenceStoppedView); !ok || v.Leftover == nil || v.Reason != "step 2 ended not_sent" {
			t.Fatalf("stop notice = %#v", notice.Payload)
		}
		step, err := h.api.executionStore.GetCallAction(t.Context(), batch.ID+".1")
		if err != nil || step.State != string(attempt.NotSent) || step.WatchUntilMs == 0 {
			t.Fatalf("step after a failed open = %+v, %v", step, err)
		}
	})
}

// After a restart, a tracker never opens the next step before the resume question, and
// Not now leaves a paused sequence the user can cancel.
func TestNotNowLeavesASequenceTheUserCanCancel(t *testing.T) {
	h, chainFake, bridge := sequenceFixture(t)
	batch := startedSequence(t, h, bridge)
	restart(t, h, batch.ID)
	h.prompter.mu.Lock()
	h.prompter.confirmAllow = false
	h.prompter.onConfirm = func(ConfirmRequest) {
		if len(bridge.opened()) != 1 {
			t.Error("the next step opened before the resume question")
		}
	}
	h.prompter.mu.Unlock()
	first := setStep(t, h, batch.ID+".0", attempt.Included)
	chainFake.setNonce(5)
	h.api.afterStep(t.Context(), first)
	v := pausedNotice(t, h, "not_now")
	waitSequenceIdle(t, h, batch.ID)
	if confirmCount(h.prompter) != 2 || len(bridge.opened()) != 1 || v.Leftover == nil {
		t.Fatalf("after Not now: asked %d, opened %d, notice %+v", confirmCount(h.prompter), len(bridge.opened()), v)
	}
	if last := h.prompter.lastConfirm(); last.CancelLabel != "Not now" {
		t.Fatalf("resume question = %+v", last)
	}
	if _, err := h.api.CancelCallSequence(t.Context(), CallSequenceRequest{ID: batch.ID}); err != nil {
		t.Fatal(err)
	}
	notice := waitNotice(t, h.notifier, func(n Notice) bool { return n.Kind == "call.sequence_stopped" })
	if s, ok := notice.Payload.(sequenceStoppedView); !ok || s.Reason != "cancelled" || s.Leftover == nil {
		t.Fatalf("stop notice = %#v", notice.Payload)
	}
	if _, err := h.api.ContinueCallSequence(t.Context(), CallSequenceRequest{ID: batch.ID}); apiCode(err) != "sequence_not_due" {
		t.Fatalf("Review again of a cancelled sequence: %v", err)
	}
}

// The user cannot cancel while a step is in the wallet, and Review again needs a step due.
func TestSequenceAnswersNeedTheirState(t *testing.T) {
	h, _, bridge := sequenceFixture(t)
	batch := startedSequence(t, h, bridge)
	waitSequenceIdle(t, h, batch.ID)
	if _, err := h.api.CancelCallSequence(t.Context(), CallSequenceRequest{ID: batch.ID}); apiCode(err) != "sequence_busy" {
		t.Fatalf("cancel while the approval is in the wallet: %v", err)
	}
	if _, err := h.api.ContinueCallSequence(t.Context(), CallSequenceRequest{ID: batch.ID}); apiCode(err) != "sequence_not_due" {
		t.Fatalf("Review again while the approval is in the wallet: %v", err)
	}
	if _, err := h.api.CancelCallSequence(t.Context(), CallSequenceRequest{ID: "nope"}); apiCode(err) != "sequence_not_found" {
		t.Fatalf("cancel of an unknown sequence: %v", err)
	}
}

// An offer that got no answer, because the app quit with the question open, is asked
// again at the next start.
func TestUnansweredOfferSurvivesARestart(t *testing.T) {
	h, _, bridge := sequenceFixture(t)
	h.prompter.mu.Lock()
	h.prompter.confirmErr = context.Canceled
	h.prompter.mu.Unlock()
	batch := sequenceBatch(t, h)
	if _, err := RecordWalletAction(t.Context(), h.api, walletbridge.Result{
		OperationID: "op-batch", Kind: walletbridge.KindSendCalls, Status: walletbridge.StatusAtomicUnsupported,
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the offer question", func() bool { return confirmCount(h.prompter) == 1 })
	waitSequenceIdle(t, h, batch.ID)
	st, err := (&execution.Coordinator{Calls: h.api.executionStore}).SequenceStatus(t.Context(), batch.ID)
	if err != nil || st == nil || !st.Offered || st.Started || st.Stopped || len(bridge.opened()) != 0 {
		t.Fatalf("an unanswered offer = %+v, %v", st, err)
	}
	h.prompter.mu.Lock()
	h.prompter.confirmErr = nil
	h.prompter.mu.Unlock()
	h.api.resumeCallSequences(t.Context())
	waitFor(t, "the first step to open after the restart", func() bool { return len(bridge.opened()) == 1 })
	if confirmCount(h.prompter) != 2 || h.prompter.lastConfirm().Title != "Send these calls one at a time?" {
		t.Fatalf("restart asked %+v", h.prompter.lastConfirm())
	}
}

// A step that lands while the sequence's worker is in a try that found nothing due still
// opens the next step: the worker runs once more instead of dropping the call.
func TestStepThatLandsDuringATryStillOpensTheNext(t *testing.T) {
	h, chainFake, bridge := sequenceFixture(t)
	batch := startedSequence(t, h, bridge)
	waitSequenceIdle(t, h, batch.ID)
	inner := h.api.callChain
	inDone, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.api.callChain = func(ctx context.Context, chainID core.ChainID, sender core.Address) (*execution.Coordinator, func(), error) {
		coord, done, err := inner(ctx, chainID, sender)
		if err != nil {
			return coord, done, err
		}
		return coord, func() {
			once.Do(func() {
				close(inDone)
				<-release
			})
			done()
		}, nil
	}
	// The approval is still in the wallet, so this try finds nothing due.
	h.api.continueCallSequence(batch.ID)
	<-inDone
	first := setStep(t, h, batch.ID+".0", attempt.Included)
	chainFake.setNonce(5)
	h.api.afterStep(t.Context(), first)
	close(release)
	waitFor(t, "the spend to open after the try", func() bool { return len(bridge.opened()) == 2 })
}
