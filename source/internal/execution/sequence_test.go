package execution_test

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/chain/track"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

const swapDeadline = 1_760_000_600

// fakeBatchSimulator passes every call at the pinned head with one quote per call, and
// reverts the calls that revert names.
type fakeBatchSimulator struct {
	mu       sync.Mutex
	quote    sim.FeeQuote
	revert   func(chain.Payload) bool
	requests []sim.CallsRequest
}

func newFakeBatchSimulator() *fakeBatchSimulator {
	return &fakeBatchSimulator{quote: sim.FeeQuote{
		GasLimit: 120_000, MaxFee: big.NewInt(2_000_000_000), PriorityFee: big.NewInt(1_000_000_000),
		MaxTotalFeeWei: new(big.Int).Mul(big.NewInt(2_000_000_000), big.NewInt(120_000)),
	}}
}

func (f *fakeBatchSimulator) SimulateCalls(_ context.Context, req sim.CallsRequest) (sim.CallsResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	res := sim.CallsResult{Mode: sim.ModeAnvilFork, BlockNumber: req.Head.Number, BlockHash: req.Head.Hash, Batches: []int{len(req.Calls)}}
	for range req.Allowances {
		res.AllowancesAfter = append(res.AllowancesAfter, new(big.Int))
	}
	for i, p := range req.Calls {
		if f.revert != nil && f.revert(p) {
			return sim.CallsResult{}, &sim.CallRevertError{Index: i}
		}
		res.Fees = append(res.Fees, f.quote)
		res.GasLimits = append(res.GasLimits, f.quote.GasLimit)
	}
	return res, nil
}

func (f *fakeBatchSimulator) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// fakeBatchBridge records the send_calls requests it opens and binds each operation first.
type fakeBatchBridge struct {
	requests []walletbridge.SendCallsRequest
}

func (b *fakeBatchBridge) StartSendCalls(ctx context.Context, _ string, req walletbridge.SendCallsRequest) (walletbridge.Operation, error) {
	b.requests = append(b.requests, req)
	op := walletbridge.Operation{OperationID: "op-batch-" + string(rune('0'+len(b.requests))), Kind: walletbridge.KindSendCalls}
	if err := req.BeforeOpen(ctx, op); err != nil {
		return walletbridge.Operation{}, err
	}
	return op, nil
}

// spendUSDC is what the user expects of the test batches: they may spend up to 1000 USDC.
func (l *lifecycle) spendUSDC(t *testing.T) *execution.ExpectedEffects {
	t.Helper()
	return &execution.ExpectedEffects{Debits: []execution.TokenDebit{{Token: l.usdc(t).Address, Amount: big.NewInt(1000)}}}
}

func newSequenceLifecycle(t *testing.T) (*lifecycle, *fakeBatchSimulator) {
	t.Helper()
	l := newLifecycle(t)
	f := newFakeBatchSimulator()
	l.coord.CallSimulator = f
	return l, f
}

// approvePair is approve(router, amount) on USDC followed by an exact-input swap of that
// amount of USDC for WETH, both from the sender.
func (l *lifecycle) approvePair(t *testing.T, approved, spent uint64) []chain.Payload {
	t.Helper()
	usdc, router := l.usdc(t).Address, l.coord.Protocols.UniswapV3.Router02
	weth, ok := l.reg.BySymbol("WETH")
	if !ok {
		t.Fatal("no WETH on the Anvil list")
	}
	approve, err := build.Approve(core.Anvil, lifeSender, usdc, router, core.UnitsFromUint64(approved))
	if err != nil {
		t.Fatal(err)
	}
	swap, err := build.UniswapExactInputSingle(core.Anvil, lifeSender, router, usdc, weth.Address, 500, swapDeadline,
		core.UnitsFromUint64(spent), core.UnitsFromUint64(1))
	if err != nil {
		t.Fatal(err)
	}
	return []chain.Payload{approve, swap}
}

// exactOutputPair is approve(router, maxIn) on USDC followed by an exact-output swap
// that spends at most maxIn.
func (l *lifecycle) exactOutputPair(t *testing.T, maxIn uint64) []chain.Payload {
	t.Helper()
	usdc, router := l.usdc(t).Address, l.coord.Protocols.UniswapV3.Router02
	weth, _ := l.reg.BySymbol("WETH")
	approve, err := build.Approve(core.Anvil, lifeSender, usdc, router, core.UnitsFromUint64(maxIn))
	if err != nil {
		t.Fatal(err)
	}
	swap, err := build.UniswapExactOutputSingle(core.Anvil, lifeSender, router, usdc, weth.Address, 500, swapDeadline,
		core.UnitsFromUint64(1_000), core.UnitsFromUint64(maxIn))
	if err != nil {
		t.Fatal(err)
	}
	return []chain.Payload{approve, swap}
}

// repayPair is approve(pool, amount) on USDC followed by an Aave repay of that amount,
// which takes the smaller of the amount and the debt.
func (l *lifecycle) repayPair(t *testing.T, amount uint64) []chain.Payload {
	t.Helper()
	usdc, pool := l.usdc(t).Address, l.coord.Protocols.Aave.Pool
	approve, err := build.Approve(core.Anvil, lifeSender, usdc, pool, core.UnitsFromUint64(amount))
	if err != nil {
		t.Fatal(err)
	}
	repay, err := build.AaveRepay(core.Anvil, lifeSender, pool, usdc, core.UnitsFromUint64(amount), false)
	if err != nil {
		t.Fatal(err)
	}
	return []chain.Payload{approve, repay}
}

func (l *lifecycle) poolRevokePayload(t *testing.T) chain.Payload {
	t.Helper()
	p, err := build.Approve(core.Anvil, lifeSender, l.usdc(t).Address, l.coord.Protocols.Aave.Pool, core.ZeroUnits())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (l *lifecycle) revokePayload(t *testing.T) chain.Payload {
	t.Helper()
	p, err := build.Approve(core.Anvil, lifeSender, l.usdc(t).Address, l.coord.Protocols.UniswapV3.Router02, core.ZeroUnits())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// offeredBatch prepares and opens an atomic batch, and answers it as a wallet without
// atomic batches does.
func (l *lifecycle) offeredBatch(t *testing.T, calls []chain.Payload) execution.CallBatchReview {
	t.Helper()
	batch, err := l.coord.PrepareCallBatch(t.Context(), calls, l.coord.Targets(), l.spendUSDC(t), l.now)
	if err != nil {
		t.Fatal(err)
	}
	op, err := l.coord.DispatchCallBatch(t.Context(), batch, &fakeBatchBridge{}, "browser", l.clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.coord.RememberCallResult(t.Context(), walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSendCalls,
		Status: walletbridge.StatusAtomicUnsupported}, l.now); err != nil {
		t.Fatal(err)
	}
	return batch
}

// sendStep opens the next step of a sequence through sign_call and gives its wallet hash.
func (l *lifecycle) sendStep(t *testing.T, bridge *fakeCallBridge, id string, hash [32]byte) execution.CallReview {
	t.Helper()
	review, err := l.coord.AdvanceSequence(t.Context(), id, l.now)
	if err != nil || review == nil {
		t.Fatalf("AdvanceSequence = %v, %v", review, err)
	}
	op, err := l.coord.DispatchCall(t.Context(), *review, bridge, "browser", l.clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.coord.RememberCallResult(t.Context(), walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignCall,
		Status: walletbridge.StatusOK, SignCall: &walletbridge.SignTxResult{TxHash: hash}}, l.now); err != nil {
		t.Fatal(err)
	}
	return *review
}

// observeStep makes the observer report hash at nonce as pending or mined, and tracks the step.
func (l *lifecycle) observeStep(t *testing.T, id string, hash [32]byte, nonce uint64, mined bool) execution.CallAction {
	t.Helper()
	obs := observe.Observation{Status: observe.Pending, TxHash: hash, Sender: lifeSender, Nonce: nonce}
	if mined {
		obs.Status, obs.BlockNumber, obs.BlockHash, obs.LatestBlock = observe.Succeeded, 9, common.Hash{0x09}, 9
	}
	l.obs.mu.Lock()
	if l.obs.seen == nil {
		l.obs.seen = map[[32]byte]observe.Observation{}
	}
	l.obs.seen[hash] = obs
	l.obs.mu.Unlock()
	if err := l.coord.TrackCall(t.Context(), id, l.now); err != nil {
		t.Fatal(err)
	}
	action, err := l.store.GetCallAction(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return action
}

func included(state string) bool {
	switch attempt.State(state) {
	case attempt.Included, attempt.Confirmed, attempt.Final:
		return true
	}
	return false
}

func TestPrepareCallBatchRefusesBadPair(t *testing.T) {
	l, f := newSequenceLifecycle(t)
	deposit, err := build.WETHDeposit(core.Anvil, lifeSender, l.coord.Protocols.WETH, core.UnitsFromUint64(5))
	if err != nil {
		t.Fatal(err)
	}
	pair := l.approvePair(t, 100, 100)
	for name, calls := range map[string][]chain.Payload{
		"lone approval":            {pair[0], deposit},
		"spend of n-1":             l.approvePair(t, 100, 99),
		"approval after its spend": {pair[1], pair[0]},
		"revoke inside a batch":    {l.revokePayload(t), pair[1]},
	} {
		if _, err := l.coord.PrepareCallBatch(t.Context(), calls, l.coord.Targets(), l.spendUSDC(t), l.now); !errors.Is(err, decode.ErrApprovalPair) {
			t.Errorf("%s: err = %v, want ErrApprovalPair", name, err)
		}
	}
	if f.calls() != 0 {
		t.Fatalf("a refused batch reached the simulator %d times", f.calls())
	}
	if _, err := l.coord.PrepareCallBatch(t.Context(), pair[:1], l.coord.Targets(), l.spendUSDC(t), l.now); !errors.Is(err, execution.ErrInvalidCall) {
		t.Fatalf("a batch of one call: %v", err)
	}
}

func TestPrepareCallBatchSimulatesOnce(t *testing.T) {
	l, f := newSequenceLifecycle(t)
	pair := l.approvePair(t, 100, 100)
	batch, err := l.coord.PrepareCallBatch(t.Context(), pair, l.coord.Targets(), l.spendUSDC(t), l.now)
	if err != nil {
		t.Fatal(err)
	}
	if f.calls() != 1 || len(f.requests[0].Calls) != 2 || f.requests[0].Nonce != 3 {
		t.Fatalf("simulation requests = %+v", f.requests)
	}
	want, err := build.Batch(core.Anvil, lifeSender, pair)
	if err != nil {
		t.Fatal(err)
	}
	if batch.ID == "" || batch.Nonce != 3 || batch.Payload.Hash() != want.Hash() || len(batch.Calls) != 2 || len(batch.Revokes) != 0 {
		t.Fatalf("batch = %+v", batch)
	}
	if batch.Quote.GasLimit != 240_000 || batch.Quote.MaxFee.String() != "2000000000" {
		t.Fatalf("batch quote = %+v", batch.Quote)
	}
	for i, c := range batch.Calls {
		if c.Payload.Hash() != pair[i].Hash() || c.Nonce != 3+uint64(i) || c.GasLimit != 120_000 || c.Decoded == nil || c.Kind != execution.CallSequenceStep {
			t.Fatalf("call %d = %+v", i, c)
		}
	}
	if batch.Calls[0].Decoded.Kind != decode.KindERC20Approve || batch.Calls[1].Decoded.Kind != decode.KindUniswapV3ExactIn {
		t.Fatalf("decoded kinds = %s, %s", batch.Calls[0].Decoded.Kind, batch.Calls[1].Decoded.Kind)
	}
}

// Lead ruling: an exact-output swap can leave part of its approval, so the batch gets
// approve(spender, 0) right after the swap, and the review shows it.
func TestPrepareCallBatchAppendsExactOutputRevoke(t *testing.T) {
	l, f := newSequenceLifecycle(t)
	batch, err := l.coord.PrepareCallBatch(t.Context(), l.exactOutputPair(t, 170), l.coord.Targets(), l.spendUSDC(t), l.now)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Calls) != 3 || !slices.Equal(batch.Revokes, []int{2}) {
		t.Fatalf("batch calls %d, revokes %v", len(batch.Calls), batch.Revokes)
	}
	revoke := batch.Calls[2]
	if revoke.Payload.Hash() != l.revokePayload(t).Hash() || revoke.Decoded.Kind != decode.KindERC20Approve || !revoke.Decoded.Amount.IsZero() {
		t.Fatalf("appended call = %+v", revoke.Decoded)
	}
	if len(f.requests) != 1 || len(f.requests[0].Calls) != 3 {
		t.Fatal("the appended revoke was not simulated with the batch")
	}
	// A batch that already ends its exact-output pair with the revoke gets no second one.
	with := append(l.exactOutputPair(t, 170), l.revokePayload(t))
	again, err := l.coord.PrepareCallBatch(t.Context(), with, l.coord.Targets(), l.spendUSDC(t), l.now)
	if err != nil || len(again.Calls) != 3 || len(again.Revokes) != 0 {
		t.Fatalf("batch with its revoke: %d calls, revokes %v, err %v", len(again.Calls), again.Revokes, err)
	}
	// The appended revoke counts toward the ten-call bound.
	var nine []chain.Payload
	for range 4 {
		nine = append(nine, l.approvePair(t, 100, 100)...)
	}
	nine = append(nine, l.exactOutputPair(t, 170)...)
	if _, err := l.coord.PrepareCallBatch(t.Context(), nine[:10], l.coord.Targets(), l.spendUSDC(t), l.now); !errors.Is(err, execution.ErrInvalidCall) {
		t.Fatalf("ten calls and an appended revoke: %v", err)
	}
}

// Lead ruling: an Aave repay takes the smaller of its amount and the debt, so it can leave
// part of its approval too, and the batch gets approve(pool, 0) right after the repay.
func TestPrepareCallBatchAppendsRepayRevoke(t *testing.T) {
	l, f := newSequenceLifecycle(t)
	batch, err := l.coord.PrepareCallBatch(t.Context(), l.repayPair(t, 250), l.coord.Targets(), l.spendUSDC(t), l.now)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Calls) != 3 || !slices.Equal(batch.Revokes, []int{2}) {
		t.Fatalf("batch calls %d, revokes %v", len(batch.Calls), batch.Revokes)
	}
	revoke := batch.Calls[2]
	if revoke.Payload.Hash() != l.poolRevokePayload(t).Hash() || revoke.Decoded.Kind != decode.KindERC20Approve || !revoke.Decoded.Amount.IsZero() {
		t.Fatalf("appended call = %+v", revoke.Decoded)
	}
	if len(f.requests) != 1 || len(f.requests[0].Calls) != 3 {
		t.Fatal("the appended revoke was not simulated with the batch")
	}
	with := append(l.repayPair(t, 250), l.poolRevokePayload(t))
	again, err := l.coord.PrepareCallBatch(t.Context(), with, l.coord.Targets(), l.spendUSDC(t), l.now)
	if err != nil || len(again.Calls) != 3 || len(again.Revokes) != 0 {
		t.Fatalf("batch with its revoke: %d calls, revokes %v, err %v", len(again.Calls), again.Revokes, err)
	}
}

func TestDispatchCallBatchOpensSendCalls(t *testing.T) {
	l, _ := newSequenceLifecycle(t)
	batch, err := l.coord.PrepareCallBatch(t.Context(), l.exactOutputPair(t, 170), l.coord.Targets(), l.spendUSDC(t), l.now)
	if err != nil {
		t.Fatal(err)
	}
	bridge := &fakeBatchBridge{}
	op, err := l.coord.DispatchCallBatch(t.Context(), batch, bridge, "browser", l.clock)
	if err != nil {
		t.Fatal(err)
	}
	if len(bridge.requests) != 1 {
		t.Fatalf("opened %d send_calls", len(bridge.requests))
	}
	req := bridge.requests[0]
	usdc := l.usdc(t)
	if req.From != lifeSender.Checksum() || req.ChainID != core.Anvil || len(req.Calls) != 3 || req.Targets == nil || req.Labels == nil {
		t.Fatalf("send_calls request = %+v", req)
	}
	for i, c := range req.Calls {
		if c.To != batch.Calls[i].Payload.To.Checksum() || c.Call != walletbridge.TypedCallView(*batch.Calls[i].Decoded) {
			t.Fatalf("call %d = %+v", i, c)
		}
		if err := req.CheckTargets(*batch.Calls[i].Decoded); err != nil {
			t.Fatalf("the registry check refuses call %d: %v", i, err)
		}
	}
	if req.Calls[2].Call.Amount != "0" || req.Calls[2].Call.Spender != l.coord.Protocols.UniswapV3.Router02.Checksum() {
		t.Fatalf("the wallet does not see the revoke: %+v", req.Calls[2].Call)
	}
	if req.TokenDecimals[usdc.Address] != usdc.Decimals || len(req.TokenDecimals) != 2 {
		t.Fatalf("token decimals = %v", req.TokenDecimals)
	}
	action, err := l.store.GetCallAction(t.Context(), batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if action.Kind != execution.CallDefi || action.Nonce != 3 || action.State != string(attempt.Dispatching) || !action.Active || action.OperationID != op.OperationID {
		t.Fatalf("batch call action = %s", brief(action))
	}
	var snap execution.CallSnapshot
	if err := json.Unmarshal(action.Snapshot, &snap); err != nil || snap.Batch == nil || snap.Batch.RiskHash() != batch.RiskHash() ||
		snap.Review.Payload.Hash() != batch.Payload.Hash() {
		t.Fatalf("batch snapshot = %+v, %v", snap.Batch, err)
	}

	// A fee rise before the wallet opens claims nothing.
	l2, f2 := newSequenceLifecycle(t)
	batch2, err := l2.coord.PrepareCallBatch(t.Context(), l2.approvePair(t, 100, 100), l2.coord.Targets(), l2.spendUSDC(t), l2.now)
	if err != nil {
		t.Fatal(err)
	}
	f2.quote.MaxFee = big.NewInt(3_000_000_000)
	if _, err := l2.coord.DispatchCallBatch(t.Context(), batch2, &fakeBatchBridge{}, "browser", l2.clock); !errors.Is(err, execution.ErrFeesRose) {
		t.Fatalf("a batch after a fee rise: %v", err)
	}
	if _, err := l2.store.GetCallAction(t.Context(), batch2.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a fee rise wrote a call action: %v", err)
	}
}

func TestAtomicUnsupportedClosesBatchAndOffersSequence(t *testing.T) {
	l, _ := newSequenceLifecycle(t)
	batch := l.offeredBatch(t, l.approvePair(t, 100, 100))
	action, err := l.store.GetCallAction(t.Context(), batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	var snap execution.CallSnapshot
	if err := json.Unmarshal(action.Snapshot, &snap); err != nil {
		t.Fatal(err)
	}
	// The page's claim is untrusted, so the closed batch keeps its nonce watched.
	if action.Active || action.State != string(attempt.NotSent) || action.WatchUntilMs != l.now.Add(observe.DefaultReplayWindow).UnixMilli() ||
		snap.Sequence == nil || !snap.Sequence.Offered || snap.Sequence.Started {
		t.Fatalf("batch after atomic_unsupported = %s, sequence %+v", brief(action), snap.Sequence)
	}
	if ids, err := l.store.ActiveCallActionIDs(t.Context(), l.now.UnixMilli()); err != nil || !slices.Equal(ids, []string{batch.ID}) {
		t.Fatalf("tracked call actions = %v, %v", ids, err)
	}

	// atomic_unsupported answers only an atomic batch. The single revoke uses the
	// simulator that reports its approval event.
	l.coord.CallSimulator = l.calls
	id, op := l.dispatchRevoke(t)
	if err := l.coord.RememberCallResult(t.Context(), walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignCall,
		Status: walletbridge.StatusAtomicUnsupported}, l.now); !errors.Is(err, execution.ErrReviewChanged) {
		t.Fatalf("atomic_unsupported on a sign_call: %v", err)
	}
	if action, _ := l.store.GetCallAction(t.Context(), id); action.State != string(attempt.Dispatching) {
		t.Fatalf("a sign_call answered atomic_unsupported changed: %s", brief(action))
	}
}

func TestStartSequenceNeedsTheOffer(t *testing.T) {
	l, _ := newSequenceLifecycle(t)
	batch, err := l.coord.PrepareCallBatch(t.Context(), l.approvePair(t, 100, 100), l.coord.Targets(), l.spendUSDC(t), l.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.coord.StartSequence(t.Context(), batch); err == nil {
		t.Fatal("a sequence started for a batch that never went to the wallet")
	}
	offered := l.offeredBatch(t, l.approvePair(t, 100, 100))
	changed := offered
	changed.Calls = slices.Clone(offered.Calls)
	changed.Calls[1].GasLimit++
	if _, err := l.coord.StartSequence(t.Context(), changed); !errors.Is(err, execution.ErrReviewChanged) {
		t.Fatalf("a sequence from a changed batch: %v", err)
	}
	seq, err := l.coord.StartSequence(t.Context(), offered)
	if err != nil {
		t.Fatal(err)
	}
	if seq.ID != offered.ID || len(seq.Steps) != 2 || seq.Next != 0 {
		t.Fatalf("sequence = %+v", seq)
	}
	if _, err := l.coord.StartSequence(t.Context(), offered); err == nil {
		t.Fatal("a sequence started twice")
	}
}

func TestSequenceNoncesConsecutive(t *testing.T) {
	l, _ := newSequenceLifecycle(t)
	batch := l.offeredBatch(t, l.approvePair(t, 100, 100))
	seq, err := l.coord.StartSequence(t.Context(), batch)
	if err != nil {
		t.Fatal(err)
	}
	for k, step := range seq.Steps {
		if step.Nonce != batch.Nonce+uint64(k) {
			t.Fatalf("planned step %d at nonce %d, want %d", k, step.Nonce, batch.Nonce+uint64(k))
		}
	}
	bridge := &fakeCallBridge{}
	first := l.sendStep(t, bridge, seq.ID, [32]byte{0xa1})
	if a := l.observeStep(t, first.ID, [32]byte{0xa1}, 3, true); !included(a.State) {
		t.Fatalf("first step after its receipt = %s", brief(a))
	}
	l.chain.nonce = 4
	second := l.sendStep(t, bridge, seq.ID, [32]byte{0xa2})
	for k, id := range []string{first.ID, second.ID} {
		a, err := l.store.GetCallAction(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if a.Kind != execution.CallSequenceStep || a.SequenceID != seq.ID || a.StepIndex != k || a.Nonce != 3+uint64(k) {
			t.Fatalf("step %d = kind %s seq %q index %d nonce %d", k, a.Kind, a.SequenceID, a.StepIndex, a.Nonce)
		}
	}
}

func TestSequenceOpensSpendOnlyAfterApprovalIncluded(t *testing.T) {
	l, _ := newSequenceLifecycle(t)
	batch := l.offeredBatch(t, l.approvePair(t, 100, 100))
	seq, err := l.coord.StartSequence(t.Context(), batch)
	if err != nil {
		t.Fatal(err)
	}
	bridge := &fakeCallBridge{}
	approval := l.sendStep(t, bridge, seq.ID, [32]byte{0xa1})
	if approval.Decoded.Kind != decode.KindERC20Approve || approval.Step != 0 {
		t.Fatalf("first step = %+v", approval.Decoded)
	}
	if a := l.observeStep(t, approval.ID, [32]byte{0xa1}, 3, false); a.State != string(attempt.Submitted) {
		t.Fatalf("approval in the mempool = %s", brief(a))
	}
	next, err := l.coord.AdvanceSequence(t.Context(), seq.ID, l.now)
	if err != nil || next != nil {
		t.Fatalf("with the approval submitted, AdvanceSequence = %+v, %v", next, err)
	}

	if a := l.observeStep(t, approval.ID, [32]byte{0xa1}, 3, true); !included(a.State) {
		t.Fatalf("approval after its receipt = %s", brief(a))
	}
	l.chain.nonce = 4
	next, err = l.coord.AdvanceSequence(t.Context(), seq.ID, l.now)
	if err != nil || next == nil || next.Decoded.Kind != decode.KindUniswapV3ExactIn || next.Step != 1 || next.Nonce != 4 {
		t.Fatalf("after the approval was included, AdvanceSequence = %+v, %v", next, err)
	}

	// A review held from then cannot open once the approval is back in the mempool, as
	// after a reorg: DispatchCall checks the step before it again.
	before, err := l.store.GetCallAction(t.Context(), approval.ID)
	if err != nil {
		t.Fatal(err)
	}
	after := before
	after.State = string(attempt.Submitted)
	if err := l.store.ApplyCallAction(t.Context(), before, after); err != nil {
		t.Fatal(err)
	}
	if _, err := l.coord.DispatchCall(t.Context(), *next, bridge, "browser", l.clock); !errors.Is(err, execution.ErrSequenceNotReady) {
		t.Fatalf("a spend opened while its approval was not included: %v", err)
	}
	if err := l.store.ApplyCallAction(t.Context(), after, before); err != nil {
		t.Fatal(err)
	}
	if _, err := l.coord.DispatchCall(t.Context(), *next, bridge, "browser", l.clock); err != nil {
		t.Fatalf("the spend after its approval was included again: %v", err)
	}
}

func TestSequenceResimulatesSpend(t *testing.T) {
	l, f := newSequenceLifecycle(t)
	batch := l.offeredBatch(t, l.approvePair(t, 100, 100))
	seq, err := l.coord.StartSequence(t.Context(), batch)
	if err != nil {
		t.Fatal(err)
	}
	approval := l.sendStep(t, &fakeCallBridge{}, seq.ID, [32]byte{0xa1})
	l.observeStep(t, approval.ID, [32]byte{0xa1}, 3, true)
	router := l.coord.Protocols.UniswapV3.Router02
	f.mu.Lock()
	f.revert = func(p chain.Payload) bool { return p.To == router }
	f.mu.Unlock()
	before := f.calls()
	next, err := l.coord.AdvanceSequence(t.Context(), seq.ID, l.now)
	if !errors.Is(err, sim.ErrReverted) || !errors.Is(err, execution.ErrSequenceStopped) || next != nil {
		t.Fatalf("a spend that reverts at the new head: %+v, %v", next, err)
	}
	if f.calls() != before+1 || len(f.requests[before].Calls) != 1 || f.requests[before].Calls[0].To != router {
		t.Fatal("the spend was not simulated again on its own at the new head")
	}
	f.mu.Lock()
	f.revert = nil
	f.mu.Unlock()
	if _, err := l.coord.AdvanceSequence(t.Context(), seq.ID, l.now); !errors.Is(err, execution.ErrSequenceStopped) {
		t.Fatalf("a stopped sequence went on: %v", err)
	}
	leftover, err := l.coord.LeftoverAllowance(t.Context(), seq.ID)
	if err != nil || leftover == nil || leftover.Spender != router || !leftover.Amount.IsZero() {
		t.Fatalf("leftover after a failed simulation = %+v, %v", leftover, err)
	}
}

func TestSequenceStopOffersRevoke(t *testing.T) {
	l, _ := newSequenceLifecycle(t)
	batch := l.offeredBatch(t, l.approvePair(t, 100, 100))
	seq, err := l.coord.StartSequence(t.Context(), batch)
	if err != nil {
		t.Fatal(err)
	}
	bridge := &fakeCallBridge{}
	approval := l.sendStep(t, bridge, seq.ID, [32]byte{0xa1})
	l.observeStep(t, approval.ID, [32]byte{0xa1}, 3, true)
	if leftover, err := l.coord.LeftoverAllowance(t.Context(), seq.ID); err != nil || leftover != nil {
		t.Fatalf("a running sequence offered a revoke: %+v, %v", leftover, err)
	}
	l.chain.nonce = 4
	spend, err := l.coord.AdvanceSequence(t.Context(), seq.ID, l.now)
	if err != nil || spend == nil {
		t.Fatal(err)
	}
	op, err := l.coord.DispatchCall(t.Context(), *spend, bridge, "browser", l.clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.coord.RememberCallResult(t.Context(), walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignCall,
		Status: walletbridge.StatusRejected}, l.now); err != nil {
		t.Fatal(err)
	}
	if _, err := l.coord.AdvanceSequence(t.Context(), seq.ID, l.now); !errors.Is(err, execution.ErrSequenceStopped) {
		t.Fatalf("a rejected spend did not stop the sequence: %v", err)
	}
	leftover, err := l.coord.LeftoverAllowance(t.Context(), seq.ID)
	if err != nil || leftover == nil {
		t.Fatalf("leftover = %+v, %v", leftover, err)
	}
	usdc, router := l.usdc(t).Address, l.coord.Protocols.UniswapV3.Router02
	if leftover.Kind != decode.KindERC20Approve || leftover.Token != usdc || leftover.Target != usdc || leftover.Spender != router || !leftover.Amount.IsZero() {
		t.Fatalf("leftover = %+v, want approve(router, 0) on USDC", leftover)
	}
}

// Lead ruling, fallback path: the revoke after an exact-output swap is its own step, and
// a stop before it leaves the allowance to revoke.
func TestSequenceRevokesAfterExactOutput(t *testing.T) {
	l, _ := newSequenceLifecycle(t)
	batch := l.offeredBatch(t, l.exactOutputPair(t, 170))
	seq, err := l.coord.StartSequence(t.Context(), batch)
	if err != nil {
		t.Fatal(err)
	}
	if len(seq.Steps) != 3 || seq.Steps[2].Decoded.Kind != decode.KindERC20Approve || !seq.Steps[2].Decoded.Amount.IsZero() {
		t.Fatalf("steps = %d, last %+v", len(seq.Steps), seq.Steps[len(seq.Steps)-1].Decoded)
	}
	bridge := &fakeCallBridge{}
	approval := l.sendStep(t, bridge, seq.ID, [32]byte{0xa1})
	l.observeStep(t, approval.ID, [32]byte{0xa1}, 3, true)
	l.chain.nonce = 4
	swap := l.sendStep(t, bridge, seq.ID, [32]byte{0xa2})
	l.observeStep(t, swap.ID, [32]byte{0xa2}, 4, true)
	l.chain.nonce = 5
	revoke, err := l.coord.AdvanceSequence(t.Context(), seq.ID, l.now)
	if err != nil || revoke == nil || revoke.Step != 2 || revoke.Payload.Hash() != l.revokePayload(t).Hash() {
		t.Fatalf("after the exact-output swap, AdvanceSequence = %+v, %v", revoke, err)
	}
	op, err := l.coord.DispatchCall(t.Context(), *revoke, bridge, "browser", l.clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.coord.RememberCallResult(t.Context(), walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignCall,
		Status: walletbridge.StatusRejected}, l.now); err != nil {
		t.Fatal(err)
	}
	leftover, err := l.coord.LeftoverAllowance(t.Context(), seq.ID)
	if err != nil || leftover == nil || leftover.Spender != l.coord.Protocols.UniswapV3.Router02 {
		t.Fatalf("leftover after a rejected revoke = %+v, %v", leftover, err)
	}
}

// Lead ruling, fallback path: the revoke after an Aave repay is its own step, and a stop
// before it leaves the allowance to revoke. A repay that landed with its revoke leaves
// nothing.
func TestSequenceRevokesAfterRepay(t *testing.T) {
	l, _ := newSequenceLifecycle(t)
	batch := l.offeredBatch(t, l.repayPair(t, 250))
	seq, err := l.coord.StartSequence(t.Context(), batch)
	if err != nil {
		t.Fatal(err)
	}
	if len(seq.Steps) != 3 || seq.Steps[1].Decoded.Kind != decode.KindAaveRepay ||
		seq.Steps[2].Payload.Hash() != l.poolRevokePayload(t).Hash() {
		t.Fatalf("steps = %d, last %+v", len(seq.Steps), seq.Steps[len(seq.Steps)-1].Decoded)
	}
	bridge := &fakeCallBridge{}
	approval := l.sendStep(t, bridge, seq.ID, [32]byte{0xb1})
	l.observeStep(t, approval.ID, [32]byte{0xb1}, 3, true)
	l.chain.nonce = 4
	repay := l.sendStep(t, bridge, seq.ID, [32]byte{0xb2})
	l.observeStep(t, repay.ID, [32]byte{0xb2}, 4, true)
	l.chain.nonce = 5
	revoke, err := l.coord.AdvanceSequence(t.Context(), seq.ID, l.now)
	if err != nil || revoke == nil || revoke.Step != 2 {
		t.Fatalf("after the repay, AdvanceSequence = %+v, %v", revoke, err)
	}
	op, err := l.coord.DispatchCall(t.Context(), *revoke, bridge, "browser", l.clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.coord.RememberCallResult(t.Context(), walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignCall,
		Status: walletbridge.StatusRejected}, l.now); err != nil {
		t.Fatal(err)
	}
	leftover, err := l.coord.LeftoverAllowance(t.Context(), seq.ID)
	if err != nil || leftover == nil || leftover.Spender != l.coord.Protocols.Aave.Pool || leftover.Token != l.usdc(t).Address || !leftover.Amount.IsZero() {
		t.Fatalf("leftover after a rejected revoke = %+v, %v", leftover, err)
	}
}

func TestSequenceEndsAfterTheLastStep(t *testing.T) {
	l, _ := newSequenceLifecycle(t)
	batch := l.offeredBatch(t, l.approvePair(t, 100, 100))
	seq, err := l.coord.StartSequence(t.Context(), batch)
	if err != nil {
		t.Fatal(err)
	}
	bridge := &fakeCallBridge{}
	approval := l.sendStep(t, bridge, seq.ID, [32]byte{0xa1})
	l.observeStep(t, approval.ID, [32]byte{0xa1}, 3, true)
	l.chain.nonce = 4
	spend := l.sendStep(t, bridge, seq.ID, [32]byte{0xa2})
	l.observeStep(t, spend.ID, [32]byte{0xa2}, 4, true)
	next, err := l.coord.AdvanceSequence(t.Context(), seq.ID, l.now)
	if err != nil || next != nil {
		t.Fatalf("after the last step, AdvanceSequence = %+v, %v", next, err)
	}
	if leftover, err := l.coord.LeftoverAllowance(t.Context(), seq.ID); err != nil || leftover != nil {
		t.Fatalf("a finished sequence offered a revoke: %+v, %v", leftover, err)
	}
}

func TestSequenceDue(t *testing.T) {
	l, _ := newSequenceLifecycle(t)
	batch := l.offeredBatch(t, l.approvePair(t, 100, 100))
	if due, err := l.coord.SequenceDue(t.Context(), batch.ID); err != nil || due {
		t.Fatalf("an offered sequence that was not started is due: %v, %v", due, err)
	}
	seq, err := l.coord.StartSequence(t.Context(), batch)
	if err != nil {
		t.Fatal(err)
	}
	if due, err := l.coord.SequenceDue(t.Context(), seq.ID); err != nil || !due {
		t.Fatalf("a started sequence without steps is not due: %v, %v", due, err)
	}
	bridge := &fakeCallBridge{}
	approval := l.sendStep(t, bridge, seq.ID, [32]byte{0xa1})
	if due, _ := l.coord.SequenceDue(t.Context(), seq.ID); due {
		t.Fatal("a sequence is due while its approval is not on chain")
	}
	l.observeStep(t, approval.ID, [32]byte{0xa1}, 3, true)
	if due, _ := l.coord.SequenceDue(t.Context(), seq.ID); !due {
		t.Fatal("a sequence is not due after its approval landed")
	}
	l.chain.nonce = 4
	spend := l.sendStep(t, bridge, seq.ID, [32]byte{0xa2})
	l.observeStep(t, spend.ID, [32]byte{0xa2}, 4, true)
	if due, _ := l.coord.SequenceDue(t.Context(), seq.ID); due {
		t.Fatal("a finished sequence is due")
	}
}

// expectingObserver records what each observation must match.
type expectingObserver struct {
	mu       sync.Mutex
	expected []track.Expected
}

func (o *expectingObserver) Observe(_ context.Context, e track.Expected, hash [32]byte, _ *observe.FeeQuote) (observe.Observation, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.expected = append(o.expected, e)
	return observe.Observation{Status: observe.Pending, TxHash: hash, Sender: lifeSender, Nonce: 3}, nil
}

func (o *expectingObserver) Find(context.Context, track.Expected, uint64, uint64) ([32]byte, *types.Transaction, uint64, error) {
	return [32]byte{}, nil, 7, observe.ErrNotFound
}

// A batch sent atomically is one ERC-7821 self-call, which the wallet may send with an
// EIP-7702 authorization. A single call may not carry one.
func TestBatchTrackingAllowsTheBatchAuthorization(t *testing.T) {
	l, _ := newSequenceLifecycle(t)
	batch, err := l.coord.PrepareCallBatch(t.Context(), l.approvePair(t, 100, 100), l.coord.Targets(), l.spendUSDC(t), l.now)
	if err != nil {
		t.Fatal(err)
	}
	op, err := l.coord.DispatchCallBatch(t.Context(), batch, &fakeBatchBridge{}, "browser", l.clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.coord.RememberCallResult(t.Context(), walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSendCalls,
		Status: walletbridge.StatusOK, SendCalls: &walletbridge.SendBatchResult{TxHash: [32]byte{0xb1}}}, l.now); err != nil {
		t.Fatal(err)
	}
	observer := &expectingObserver{}
	l.coord.Observer = observer
	if err := l.coord.TrackCall(t.Context(), batch.ID, l.now); err != nil {
		t.Fatal(err)
	}
	l2 := newLifecycle(t)
	id, single := l2.dispatchRevoke(t)
	if err := l2.coord.RememberCallResult(t.Context(), walletbridge.Result{OperationID: single.OperationID, Kind: walletbridge.KindSignCall,
		Status: walletbridge.StatusOK, SignCall: &walletbridge.SignTxResult{TxHash: [32]byte{0xb2}}}, l2.now); err != nil {
		t.Fatal(err)
	}
	l2.coord.Observer = observer
	if err := l2.coord.TrackCall(t.Context(), id, l2.now); err != nil {
		t.Fatal(err)
	}
	if len(observer.expected) != 2 || !observer.expected[0].AllowType4Batch || observer.expected[0].Payload.Hash() != batch.Payload.Hash() ||
		observer.expected[1].AllowType4Batch {
		t.Fatalf("expected = %+v", observer.expected)
	}
}

// The page's atomic_unsupported is untrusted. A page that reports it after the wallet sent
// the batch must not get the same calls signed again one at a time.
func TestAtomicUnsupportedAfterTheBatchWasSentSendsNothingTwice(t *testing.T) {
	for _, tc := range []struct {
		name string
		// seen says the batch watch observed the batch before the sequence advanced.
		seen bool
		// startFirst says the user agreed to the sequence before the batch landed.
		startFirst bool
	}{
		{"watch sees the batch before the offer is answered", true, false},
		{"batch lands after the user agreed, before the watch sees it", false, true},
		{"watch sees the batch after the user agreed", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			l, _ := newSequenceLifecycle(t)
			batch := l.offeredBatch(t, l.approvePair(t, 100, 100))
			if a, err := l.store.GetCallAction(ctx, batch.ID); err != nil || a.WatchUntilMs != l.now.Add(observe.DefaultReplayWindow).UnixMilli() {
				t.Fatalf("batch after atomic_unsupported = %s, %v: its nonce must stay watched", brief(a), err)
			}
			if tc.startFirst {
				if _, err := l.coord.StartSequence(ctx, batch); err != nil {
					t.Fatal(err)
				}
			}
			// The wallet sent the batch after all: its self-call is mined at the batch nonce.
			l.obs.mu.Lock()
			l.obs.found = [32]byte(batch.Payload.Hash())
			l.obs.mu.Unlock()
			l.chain.mu.Lock()
			l.chain.nonce = batch.Nonce + 1
			l.chain.mu.Unlock()
			if tc.seen {
				if err := l.coord.TrackCall(ctx, batch.ID, l.now); err != nil {
					t.Fatal(err)
				}
				if a, _ := l.store.GetCallAction(ctx, batch.ID); a.State == string(attempt.NotSent) {
					t.Fatalf("the watch did not see the batch: %s", brief(a))
				}
				// The sequence stops with the same write, so start-up never offers it again.
				if st, err := l.coord.SequenceStatus(ctx, batch.ID); err != nil || st == nil || !st.Stopped {
					t.Fatalf("sequence after the watch saw the batch = %+v, %v", st, err)
				}
			}
			if !tc.startFirst {
				if _, err := l.coord.StartSequence(ctx, batch); err == nil {
					t.Fatal("a sequence started after the wallet sent the batch")
				}
			}
			bridge := &fakeCallBridge{}
			review, err := l.coord.AdvanceSequence(ctx, batch.ID, l.now)
			if err == nil && review != nil {
				_, err = l.coord.DispatchCall(ctx, *review, bridge, "browser", l.clock)
			}
			if err == nil {
				t.Fatal("the sequence went on after the wallet sent the batch")
			}
			if bridge.opened != 0 || len(bridge.signCalls) != 0 {
				t.Fatalf("a call of the sent batch opened again: %d", len(bridge.signCalls))
			}
			if _, err := l.store.GetCallAction(ctx, batch.ID+".0"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("a step of the sent batch was claimed: %v", err)
			}
		})
	}
}

// Step 0 signs at the batch nonce or not at all: once another transaction used that
// nonce, neither a held step review nor a fresh one opens.
func TestSequenceStepZeroUsesTheBatchNonce(t *testing.T) {
	ctx := t.Context()
	l, _ := newSequenceLifecycle(t)
	batch := l.offeredBatch(t, l.approvePair(t, 100, 100))
	seq, err := l.coord.StartSequence(ctx, batch)
	if err != nil {
		t.Fatal(err)
	}
	review, err := l.coord.AdvanceSequence(ctx, seq.ID, l.now)
	if err != nil || review == nil || review.Nonce != batch.Nonce {
		t.Fatalf("step 0 = %+v, %v", review, err)
	}
	l.chain.mu.Lock()
	l.chain.nonce = batch.Nonce + 1
	l.chain.mu.Unlock()
	moved := *review
	moved.Nonce = batch.Nonce + 1
	bridge := &fakeCallBridge{}
	if _, err := l.coord.DispatchCall(ctx, moved, bridge, "browser", l.clock); err == nil || bridge.opened != 0 {
		t.Fatalf("step 0 after the batch nonce was used opened: %v", err)
	}
	if next, err := l.coord.AdvanceSequence(ctx, seq.ID, l.now); !errors.Is(err, execution.ErrSequenceStopped) || next != nil {
		t.Fatalf("a fresh step 0 after the batch nonce was used = %+v, %v", next, err)
	}
}

// Once the batch row leaves not_sent, no step opens, even from a review held before.
func TestSequenceRefusesOnceTheBatchLeftNotSent(t *testing.T) {
	ctx := t.Context()
	l, _ := newSequenceLifecycle(t)
	batch := l.offeredBatch(t, l.approvePair(t, 100, 100))
	seq, err := l.coord.StartSequence(ctx, batch)
	if err != nil {
		t.Fatal(err)
	}
	review, err := l.coord.AdvanceSequence(ctx, seq.ID, l.now)
	if err != nil || review == nil {
		t.Fatalf("step 0 = %+v, %v", review, err)
	}
	before, err := l.store.GetCallAction(ctx, batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	after := before
	after.State, after.TxHash, after.Active, after.WatchUntilMs = string(attempt.Submitted), [32]byte(batch.Payload.Hash()), true, 0
	if err := l.store.ApplyCallAction(ctx, before, after); err != nil {
		t.Fatal(err)
	}
	bridge := &fakeCallBridge{}
	if _, err := l.coord.DispatchCall(ctx, *review, bridge, "browser", l.clock); !errors.Is(err, execution.ErrSequenceNotReady) || bridge.opened != 0 {
		t.Fatalf("a held step review after the batch left not_sent: %v", err)
	}
	if next, err := l.coord.AdvanceSequence(ctx, seq.ID, l.now); !errors.Is(err, execution.ErrSequenceStopped) || next != nil {
		t.Fatalf("AdvanceSequence after the batch left not_sent = %+v, %v", next, err)
	}
}

// A network or simulator failure of a step's fresh review leaves the sequence to retry.
// Only a step that no longer simulates, or no longer fits, stops it.
func TestSequenceTransientFailureDoesNotStop(t *testing.T) {
	ctx := t.Context()
	l, f := newSequenceLifecycle(t)
	batch := l.offeredBatch(t, l.approvePair(t, 100, 100))
	seq, err := l.coord.StartSequence(ctx, batch)
	if err != nil {
		t.Fatal(err)
	}
	approval := l.sendStep(t, &fakeCallBridge{}, seq.ID, [32]byte{0xa1})
	l.observeStep(t, approval.ID, [32]byte{0xa1}, 3, true)
	l.chain.mu.Lock()
	l.chain.nonce = 4
	l.chain.mu.Unlock()
	failing := &failingCallSim{inner: f, err: sim.ErrUnavailable}
	l.coord.CallSimulator = failing
	if next, err := l.coord.AdvanceSequence(ctx, seq.ID, l.now); !errors.Is(err, sim.ErrUnavailable) || errors.Is(err, execution.ErrSequenceStopped) || next != nil {
		t.Fatalf("a step whose simulator is down = %+v, %v", next, err)
	}
	if st, err := l.coord.SequenceStatus(ctx, seq.ID); err != nil || st.Stopped {
		t.Fatalf("a transient failure stopped the sequence: %+v, %v", st, err)
	}
	failing.err = nil
	if next, err := l.coord.AdvanceSequence(ctx, seq.ID, l.now); err != nil || next == nil || next.Step != 1 {
		t.Fatalf("the step after the simulator came back = %+v, %v", next, err)
	}
}

// failingCallSim returns err, or what inner returns once err is nil.
type failingCallSim struct {
	inner sim.CallsSimulator
	err   error
}

func (f *failingCallSim) SimulateCalls(ctx context.Context, req sim.CallsRequest) (sim.CallsResult, error) {
	if f.err != nil {
		return sim.CallsResult{}, f.err
	}
	return f.inner.SimulateCalls(ctx, req)
}

// The user can cancel an offer or a sequence whose next step is due, but not while a step
// is in the wallet or on its way. A cancelled offer never starts.
func TestCancelSequence(t *testing.T) {
	ctx := t.Context()
	l, _ := newSequenceLifecycle(t)
	offered := l.offeredBatch(t, l.approvePair(t, 100, 100))
	if err := l.coord.CancelSequence(ctx, offered.ID, "declined", l.now); err != nil {
		t.Fatal(err)
	}
	if _, err := l.coord.StartSequence(ctx, offered); !errors.Is(err, execution.ErrSequenceStopped) {
		t.Fatalf("a declined offer started: %v", err)
	}
	if err := l.coord.CancelSequence(ctx, offered.ID, "again", l.now); !errors.Is(err, execution.ErrSequenceNotReady) {
		t.Fatalf("a second cancel = %v", err)
	}

	l2, _ := newSequenceLifecycle(t)
	batch := l2.offeredBatch(t, l2.approvePair(t, 100, 100))
	seq, err := l2.coord.StartSequence(ctx, batch)
	if err != nil {
		t.Fatal(err)
	}
	approval := l2.sendStep(t, &fakeCallBridge{}, seq.ID, [32]byte{0xa1})
	if err := l2.coord.CancelSequence(ctx, seq.ID, "cancelled", l2.now); !errors.Is(err, execution.ErrSequenceNotReady) {
		t.Fatalf("a cancel while the approval is in the wallet = %v", err)
	}
	l2.observeStep(t, approval.ID, [32]byte{0xa1}, 3, true)
	open, err := l2.coord.OpenAllowance(ctx, seq.ID)
	if err != nil || open == nil || open.Spender != l2.coord.Protocols.UniswapV3.Router02 || !open.Amount.IsZero() {
		t.Fatalf("the approval a running sequence holds open = %+v, %v", open, err)
	}
	if left, err := l2.coord.LeftoverAllowance(ctx, seq.ID); err != nil || left != nil {
		t.Fatalf("a running sequence has a leftover: %+v, %v", left, err)
	}
	next, err := l2.coord.NextSequenceStep(ctx, seq.ID)
	if err != nil || next == nil || next.Index != 1 || next.Count != 2 || next.Call.Kind != decode.KindUniswapV3ExactIn || !next.AfterOnChain {
		t.Fatalf("next step = %+v, %v", next, err)
	}
	if err := l2.coord.CancelSequence(ctx, seq.ID, "cancelled", l2.now); err != nil {
		t.Fatalf("a cancel with the next step due: %v", err)
	}
	if left, err := l2.coord.LeftoverAllowance(ctx, seq.ID); err != nil || left == nil || left.Spender != open.Spender {
		t.Fatalf("leftover after the cancel = %+v, %v", left, err)
	}
	if _, err := l2.coord.AdvanceSequence(ctx, seq.ID, l2.now); !errors.Is(err, execution.ErrSequenceStopped) {
		t.Fatalf("a cancelled sequence went on: %v", err)
	}
}

// outflowSim reports one extra token move of the sender over what inner shows.
type outflowSim struct {
	inner sim.CallsSimulator
	extra *sim.TokenMove
	after *big.Int
}

func (o outflowSim) SimulateCalls(ctx context.Context, req sim.CallsRequest) (sim.CallsResult, error) {
	res, err := o.inner.SimulateCalls(ctx, req)
	if o.extra != nil {
		res.TokenMoves = append(res.TokenMoves, *o.extra)
	}
	if o.after != nil && len(res.AllowancesAfter) > 0 {
		res.AllowancesAfter[0] = o.after
	}
	return res, err
}

// A batch is refused until the caller passes what the user expects. Its simulation then
// reads the allowance of each approval pair, which must end at zero, and no token may
// leave the sender beyond its debit.
func TestPrepareCallBatchChecksTheEffects(t *testing.T) {
	l, f := newSequenceLifecycle(t)
	pair := l.approvePair(t, 100, 100)
	if _, err := l.coord.PrepareCallBatch(t.Context(), pair, l.coord.Targets(), nil, l.now); !errors.Is(err, execution.ErrNoExpectedEffects) {
		t.Fatalf("a batch without the effects the user expects: %v", err)
	}
	want := &execution.ExpectedEffects{Debits: []execution.TokenDebit{{Token: l.usdc(t).Address, Amount: big.NewInt(100)}}}
	if _, err := l.coord.PrepareCallBatch(t.Context(), pair, l.coord.Targets(), want, l.now); err != nil {
		t.Fatal(err)
	}
	req := f.requests[len(f.requests)-1]
	if len(req.Allowances) != 1 || req.Allowances[0].Token != l.usdc(t).Address || req.Allowances[0].Spender != l.coord.Protocols.UniswapV3.Router02 {
		t.Fatalf("allowances read = %+v", req.Allowances)
	}
	usdc := l.usdc(t).Address
	for name, s := range map[string]outflowSim{
		"spend above the debit": {inner: f, extra: &sim.TokenMove{Token: usdc, From: lifeSender, To: l.coord.Protocols.UniswapV3.Router02, Amount: big.NewInt(101)}},
		"approval left open":    {inner: f, after: big.NewInt(1)},
	} {
		l.coord.CallSimulator = s
		if _, err := l.coord.PrepareCallBatch(t.Context(), pair, l.coord.Targets(), want, l.now); !errors.Is(err, sim.ErrEffects) {
			t.Errorf("%s: err = %v, want ErrEffects", name, err)
		}
	}
}

// Each step's wallet page says which step it is, and a call alone says nothing.
func TestSequenceStepTellsThePageItsPlace(t *testing.T) {
	l, _ := newSequenceLifecycle(t)
	batch := l.offeredBatch(t, l.approvePair(t, 100, 100))
	seq, err := l.coord.StartSequence(t.Context(), batch)
	if err != nil {
		t.Fatal(err)
	}
	bridge := &fakeCallBridge{}
	approval := l.sendStep(t, bridge, seq.ID, [32]byte{0xa1})
	l.observeStep(t, approval.ID, [32]byte{0xa1}, 3, true)
	l.chain.mu.Lock()
	l.chain.nonce = 4
	l.chain.mu.Unlock()
	l.sendStep(t, bridge, seq.ID, [32]byte{0xa2})
	var steps []walletbridge.SignCallStep
	for _, req := range bridge.signCalls {
		steps = append(steps, req.Step)
	}
	if !slices.Equal(steps, []walletbridge.SignCallStep{{Index: 1, Count: 2}, {Index: 2, Count: 2}}) {
		t.Fatalf("steps sent to the page = %+v", steps)
	}
	alone := &fakeCallBridge{}
	l2 := newLifecycle(t)
	if _, _ = l2.dispatchRevokeThrough(t, alone); alone.signCalls[0].Step != (walletbridge.SignCallStep{}) {
		t.Fatalf("a call alone carries step %+v", alone.signCalls[0].Step)
	}
}

// A batch whose row left not_sent cannot start its sequence, even when nothing stopped it.
func TestStartSequenceNeedsTheBatchNotSent(t *testing.T) {
	ctx := t.Context()
	l, _ := newSequenceLifecycle(t)
	batch := l.offeredBatch(t, l.approvePair(t, 100, 100))
	before, err := l.store.GetCallAction(ctx, batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	after := before
	after.State, after.TxHash, after.Active, after.WatchUntilMs = string(attempt.Submitted), [32]byte(batch.Payload.Hash()), true, 0
	if err := l.store.ApplyCallAction(ctx, before, after); err != nil {
		t.Fatal(err)
	}
	if _, err := l.coord.StartSequence(ctx, batch); !errors.Is(err, execution.ErrSequenceNotReady) {
		t.Fatalf("a sequence from a batch that left not_sent: %v", err)
	}
}

// A swap's deadline must lie after the review and at most MaxSwapDeadline after it: a far
// deadline keeps a signed swap valid at its limit for as long as someone holds it back.
func TestSwapDeadlineWindow(t *testing.T) {
	l, _ := newSequenceLifecycle(t)
	usdc, router := l.usdc(t).Address, l.coord.Protocols.UniswapV3.Router02
	weth, _ := l.reg.BySymbol("WETH")
	pair := func(deadline uint64) []chain.Payload {
		approve, err := build.Approve(core.Anvil, lifeSender, usdc, router, core.UnitsFromUint64(100))
		if err != nil {
			t.Fatal(err)
		}
		swap, err := build.UniswapExactInputSingle(core.Anvil, lifeSender, router, usdc, weth.Address, 500, deadline,
			core.UnitsFromUint64(100), core.UnitsFromUint64(1))
		if err != nil {
			t.Fatal(err)
		}
		return []chain.Payload{approve, swap}
	}
	now := uint64(l.now.Unix())
	for deadline, ok := range map[uint64]bool{
		now + 600: true, now + uint64(execution.MaxSwapDeadline/time.Second): true,
		now + uint64(execution.MaxSwapDeadline/time.Second) + 1: false, now: false, 1<<64 - 1: false,
	} {
		_, err := l.coord.PrepareCallBatch(t.Context(), pair(deadline), l.coord.Targets(), l.spendUSDC(t), l.now)
		if ok != (err == nil) || (!ok && !errors.Is(err, execution.ErrInvalidCall)) {
			t.Errorf("deadline %d at now %d: err = %v, want ok %v", deadline, now, err, ok)
		}
	}
}

// A swap step whose deadline passed before it could open stops the sequence: its fresh
// review checks the deadline at the new time.
func TestSequenceStepPastItsDeadlineStops(t *testing.T) {
	l, _ := newSequenceLifecycle(t)
	batch := l.offeredBatch(t, l.approvePair(t, 100, 100))
	seq, err := l.coord.StartSequence(t.Context(), batch)
	if err != nil {
		t.Fatal(err)
	}
	approval := l.sendStep(t, &fakeCallBridge{}, seq.ID, [32]byte{0xa1})
	l.observeStep(t, approval.ID, [32]byte{0xa1}, 3, true)
	l.chain.mu.Lock()
	l.chain.nonce = 4
	l.chain.mu.Unlock()
	l.now = time.Unix(swapDeadline+1, 0)
	if next, err := l.coord.AdvanceSequence(t.Context(), seq.ID, l.now); !errors.Is(err, execution.ErrSequenceStopped) || !errors.Is(err, execution.ErrInvalidCall) || next != nil {
		t.Fatalf("a swap step past its deadline = %+v, %v", next, err)
	}
}

// VHA-043: DispatchCallBatch re-simulates and checks deadlines against live clock()
// instead of stale batch.CreatedAt.
func TestDispatchCallBatchChecksDeadlineAgainstCurrentClock(t *testing.T) {
	l, _ := newSequenceLifecycle(t)
	usdc, router := l.usdc(t).Address, l.coord.Protocols.UniswapV3.Router02
	weth, _ := l.reg.BySymbol("WETH")
	deadline := uint64(l.now.Unix() + 30)
	approve, err := build.Approve(core.Anvil, lifeSender, usdc, router, core.UnitsFromUint64(100))
	if err != nil {
		t.Fatal(err)
	}
	swap, err := build.UniswapExactInputSingle(core.Anvil, lifeSender, router, usdc, weth.Address, 500, deadline,
		core.UnitsFromUint64(100), core.UnitsFromUint64(1))
	if err != nil {
		t.Fatal(err)
	}
	batch, err := l.coord.PrepareCallBatch(t.Context(), []chain.Payload{approve, swap}, l.coord.Targets(), l.spendUSDC(t), l.now)
	if err != nil {
		t.Fatal(err)
	}
	// Advance clock 45s: within the 2-minute review TTL, but past the swap deadline.
	l.now = l.now.Add(45 * time.Second)
	bridge := &fakeBatchBridge{}
	if _, err := l.coord.DispatchCallBatch(t.Context(), batch, bridge, "browser", l.clock); !errors.Is(err, execution.ErrInvalidCall) {
		t.Fatalf("DispatchCallBatch after swap deadline expired: err = %v, want ErrInvalidCall", err)
	}
	if len(bridge.requests) != 0 {
		t.Fatalf("bridge opened %d batches for expired swap", len(bridge.requests))
	}
}

func TestPrepareCallBatchEnforcesFeeCap(t *testing.T) {
	l, f := newSequenceLifecycle(t)
	l.coord.MaxCallFeeCap = core.UnitsFromUint64(100_000_000_000_000) // 0.0001 ETH
	// 2 calls * 46_000 gas * 2 gwei = 184_000_000_000_000 wei > 100_000_000_000_000 wei.
	if _, err := l.coord.PrepareCallBatch(t.Context(), l.approvePair(t, 100, 100), l.coord.Targets(), l.spendUSDC(t), l.now); !errors.Is(err, sim.ErrFeeCapExceeded) {
		t.Fatalf("PrepareCallBatch above MaxCallFeeCap = %v, want sim.ErrFeeCapExceeded", err)
	}
	// Default cap (1 ETH) rejects an absurd per-call/total fee.
	l.coord.MaxCallFeeCap = core.Units{}
	f.quote.GasLimit = 1_000_000
	f.quote.MaxFee = big.NewInt(2_000_000_000_000) // 2 ETH per call
	if _, err := l.coord.PrepareCallBatch(t.Context(), l.approvePair(t, 100, 100), l.coord.Targets(), l.spendUSDC(t), l.now); !errors.Is(err, sim.ErrFeeCapExceeded) {
		t.Fatalf("PrepareCallBatch above DefaultMaxCallFeeCap = %v, want sim.ErrFeeCapExceeded", err)
	}
}
