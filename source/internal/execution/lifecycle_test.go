package execution_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/chain/track"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/permission"
	"accesslayer/internal/record"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

var (
	lifeSender = core.Address{0x51}
	lifePayee  = core.Address{0x52}
	lifeOther  = core.Address{0x53}
)

// fakeChain answers the reads of one preflight at block 7: the sender's next
// nonce, and code and decimals() for the listed tokens it holds.
type fakeChain struct {
	mu     sync.Mutex
	nonce  uint64
	tokens map[core.Address]uint8
}

func (f *fakeChain) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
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
	case "eth_getCode":
		if a, err := core.ParseAddress(args[0].(string)); err == nil {
			if _, ok := f.tokens[a]; ok {
				return json.RawMessage(`"0x6000"`), nil
			}
		}
		return json.RawMessage(`"0x"`), nil
	case "eth_call":
		call := args[0].(map[string]any)
		to, err := core.ParseAddress(call["to"].(string))
		decimals, ok := f.tokens[to]
		data, _ := call["data"].(string)
		switch {
		case err != nil || !ok:
		case data == "0x313ce567":
			return json.Marshal(fmt.Sprintf("0x%064x", decimals))
		case strings.HasPrefix(data, "0x70a08231"):
			// balanceOf: every holder has 10^24 base units.
			return json.Marshal(fmt.Sprintf("0x%064x", new(big.Int).Exp(big.NewInt(10), big.NewInt(24), nil)))
		}
		return nil, errors.New("unexpected eth_call")
	case "eth_getTransactionCount":
		return json.Marshal("0x" + big.NewInt(int64(f.nonce)).Text(16))
	case "eth_getBalance":
		return json.RawMessage(`"0xde0b6b3a7640000"`), nil
	}
	return nil, errors.New("unexpected RPC call: " + method)
}

// fakeSimulator passes every simulation at the pinned head with the quote it holds, and
// counts its simulations. With err set, each simulation also returns err.
type fakeSimulator struct {
	mu    sync.Mutex
	quote sim.FeeQuote
	runs  int
	err   error
}

func (f *fakeSimulator) setQuote(gas uint64, maxFee, tip int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.quote = sim.FeeQuote{
		GasLimit: gas, MaxFee: big.NewInt(maxFee), PriorityFee: big.NewInt(tip),
		MaxTotalFeeWei: new(big.Int).Mul(big.NewInt(maxFee), new(big.Int).SetUint64(gas)),
	}
}

func (f *fakeSimulator) result(head read.Head) sim.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs++
	return sim.Result{Mode: sim.ModeAnvilFork, BlockNumber: head.Number, BlockHash: head.Hash, Fees: f.quote}
}

func (f *fakeSimulator) Simulate(_ context.Context, req sim.Request) (sim.Result, error) {
	return f.result(req.Prepared.Head), f.failure()
}

func (f *fakeSimulator) SimulateBatch(_ context.Context, req sim.BatchRequest) (sim.Result, error) {
	return f.result(req.Prepared.Head), f.failure()
}

func (f *fakeSimulator) failure() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

func (f *fakeSimulator) SimulateRedemption(context.Context, sim.RedemptionRequest) (sim.Result, error) {
	return sim.Result{}, errors.New("unused")
}

// fakeObserver reports the transactions it holds by hash, and what the chain
// holds at the watched nonce: found, and replacement when its fields differ.
type fakeObserver struct {
	mu          sync.Mutex
	seen        map[[32]byte]observe.Observation
	found       [32]byte
	replacement *types.Transaction
	finds       int
}

func (f *fakeObserver) Observe(_ context.Context, _ track.Expected, hash [32]byte, _ *observe.FeeQuote) (observe.Observation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if obs, ok := f.seen[hash]; ok {
		return obs, nil
	}
	return observe.Observation{}, observe.ErrNotFound
}

func (f *fakeObserver) Find(context.Context, track.Expected, uint64, uint64) ([32]byte, *types.Transaction, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.finds++
	if f.found == ([32]byte{}) {
		return [32]byte{}, nil, 7, observe.ErrNotFound
	}
	return f.found, f.replacement, 8, nil
}

// pending is a mempool observation of the sender's transaction at nonce 3.
func pending(hash [32]byte) observe.Observation {
	return observe.Observation{Status: observe.Pending, TxHash: hash, Sender: lifeSender, Nonce: 3}
}

func unsignedTx(to core.Address, wei int64, data []byte) *types.Transaction {
	recipient := common.Address(to)
	return types.NewTx(&types.DynamicFeeTx{ChainID: big.NewInt(int64(core.Anvil)), Nonce: 3, To: &recipient, Value: big.NewInt(wei), Data: data, Gas: 21_000})
}

type lifecycle struct {
	raw      *store.Store
	store    *executionstore.Store
	chain    *fakeChain
	sim      *fakeSimulator
	calls    *fakeCallSimulator
	obs      *fakeObserver
	coord    *execution.Coordinator
	reg      registry.Registry
	now      time.Time
	draftSeq int
}

func newLifecycle(t *testing.T) *lifecycle {
	t.Helper()
	st, err := store.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertModelConnection(t.Context(), store.ModelConnection{
		ID: "m", Label: "Local", Adapter: "openai", Preset: "llama-server",
		SafeOrigin: "http://127.0.0.1:8080", BaseURL: "http://127.0.0.1:8080/v1",
		ModelID: "m", AuthKind: store.AuthNone, CreatedAtMs: 1, UpdatedAtMs: 1,
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateConversation(t.Context(), store.Conversation{
		ID: "conv", Name: "conv", CreatedAtMs: 1, UpdatedAtMs: 1,
	}); err != nil {
		t.Fatal(err)
	}
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	protocols, err := registry.LoadProtocols(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	tokens := map[core.Address]uint8{}
	for _, tok := range reg.Tokens() {
		if !tok.IsNative() {
			tokens[tok.Address] = tok.Decimals
		}
	}
	l := &lifecycle{raw: st, store: executionstore.New(st), chain: &fakeChain{nonce: 3, tokens: tokens}, sim: &fakeSimulator{},
		calls: &fakeCallSimulator{}, obs: &fakeObserver{}, reg: reg, now: time.UnixMilli(1_760_000_000_000)}
	l.sim.setQuote(21_000, 2_000_000_000, 1_000_000_000)
	l.calls.setQuote(46_000, 2_000_000_000, 1_000_000_000)
	reader, err := read.NewReader(l.chain, core.Anvil, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	l.coord = &execution.Coordinator{Store: l.store, Reader: reader, Registry: reg, Simulator: l.sim, Observer: l.obs,
		Calls: l.store, CallSimulator: l.calls, Protocols: protocols}
	return l
}

func (l *lifecycle) clock() time.Time { return l.now }

// seedMembers creates a clean proposed turn and draft row for each member with no IntentID so
// store-level fail-closed review validation sees a grounded draft.
func (l *lifecycle) seedMembers(t *testing.T, members []execution.Member) []execution.Member {
	t.Helper()
	ctx := t.Context()
	out := slices.Clone(members)
	for i := range out {
		if out[i].IntentID != "" {
			continue
		}
		l.draftSeq++
		turnID := fmt.Sprintf("turn-%d-%s", l.draftSeq, out[i].Record.ID)
		draftID := fmt.Sprintf("draft-%d-%s", l.draftSeq, out[i].Record.ID)
		start := store.TurnStart{
			ConversationID: "conv",
			User:           store.Message{Role: store.RoleUser, TurnID: turnID, Text: "pay", Status: store.StatusComplete, CreatedAtMs: 10, UpdatedAtMs: 10},
			Assistant:      store.Message{Role: store.RoleAssistant, TurnID: turnID, Status: store.StatusStreaming, CreatedAtMs: 10, UpdatedAtMs: 10},
			Turn:           &store.NewTurn{ConfigHash: "cfg", ScreenedUserText: "pay [ADDR_1]"},
		}
		if l.draftSeq == 1 {
			start.Bind = &store.ConversationBinding{ConnectionID: "m", Fingerprint: "fp", Label: "Local"}
		}
		if _, _, err := l.raw.StartTurn(ctx, start); err != nil {
			t.Fatal(err)
		}
		if _, err := l.raw.SaveDraft(ctx, draftID, turnID, []byte(draftID), 15); err != nil {
			t.Fatal(err)
		}
		if err := l.raw.FinishTurn(ctx, store.TurnFinish{
			TurnID: turnID, Status: store.StatusComplete, State: store.TurnProposed, Tainted: false, NowMs: 20,
		}); err != nil {
			t.Fatal(err)
		}
		draft, err := l.raw.GetDraft(ctx, draftID)
		if err != nil {
			t.Fatal(err)
		}
		out[i].IntentID = draft.ID
		out[i].Evidence = draft.Evidence
	}
	return out
}

func lifeMember(t *testing.T, id string, to core.Address, wei uint64) execution.Member {
	t.Helper()
	r, err := record.New(record.Identity{ID: id, PlanID: id, ThreadID: "conv", TurnID: id})
	if err != nil {
		t.Fatal(err)
	}
	r, err = r.Propose(chain.Payment{ChainID: core.Anvil, From: lifeSender, To: to, Asset: "ETH", Amount: core.UnitsFromUint64(wei), Decimals: 18})
	if err != nil {
		t.Fatal(err)
	}
	return execution.Member{Record: r.Snapshot(), Evidence: [32]byte{1}}
}

// dispatch reviews, confirms and dispatches members, and binds the wallet operation opID.
func (l *lifecycle) dispatch(t *testing.T, opID string, members ...execution.Member) execution.Dispatch {
	t.Helper()
	ctx := t.Context()
	members = l.seedMembers(t, members)
	review, err := l.coord.Prepare(ctx, members, core.Units{}, l.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.coord.ConfirmReview(ctx, review.ID, review.RiskHash(), l.now); err != nil {
		t.Fatal(err)
	}
	wallet := &permission.Wallet{Connected: true, Account: lifeSender, ChainID: core.Anvil}
	d, err := l.coord.BeginDispatch(ctx, review.ID, wallet, func(_ context.Context, m execution.Member) ([32]byte, error) { return m.Evidence, nil }, l.clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.store.BindExecutionOperation(ctx, review.ID, opID); err != nil {
		t.Fatal(err)
	}
	return d
}

func (l *lifecycle) reject(t *testing.T, kind walletbridge.OperationKind, opID string, status walletbridge.ResultStatus) {
	t.Helper()
	if err := l.coord.RememberBridgeResult(t.Context(), walletbridge.Result{Kind: kind, OperationID: opID, Status: status}, l.now); err != nil {
		t.Fatal(err)
	}
}

func (l *lifecycle) ids(t *testing.T, at time.Time) (active, watched []string) {
	t.Helper()
	active, err := l.store.ActiveExecutionIDs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	watched, err = l.store.WatchedExecutionIDs(t.Context(), at.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	return active, watched
}

func TestRejectionClosesAndWatchesNonce(t *testing.T) {
	for _, status := range []walletbridge.ResultStatus{walletbridge.StatusRejected, walletbridge.StatusError, walletbridge.StatusNoProvider} {
		t.Run(string(status), func(t *testing.T) {
			l := newLifecycle(t)
			d := l.dispatch(t, "op-1", lifeMember(t, "pay-1", lifePayee, 5))
			l.reject(t, walletbridge.KindSignTx, "op-1", status)
			got, err := l.store.GetExecution(t.Context(), d.Review.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Attempts[0].State != attempt.NotSent || got.Records[0].State != record.Cancelled {
				t.Fatalf("after %s: attempt %s, record %s", status, got.Attempts[0].State, got.Records[0].State)
			}
			active, watched := l.ids(t, l.now)
			if len(active) != 0 || len(watched) != 1 || watched[0] != d.Review.ID {
				t.Fatalf("active %v, watched %v", active, watched)
			}
			if _, watched := l.ids(t, l.now.Add(observe.DefaultReplayWindow)); len(watched) != 0 {
				t.Fatalf("the watch outlived the replay window: %v", watched)
			}
		})
	}
}

func TestAtomicUnsupportedClosesTheBatch(t *testing.T) {
	l := newLifecycle(t)
	d := l.dispatch(t, "op-batch", lifeMember(t, "pay-a", lifePayee, 5), lifeMember(t, "pay-b", lifeOther, 6))
	l.reject(t, walletbridge.KindSendBatch, "op-batch", walletbridge.StatusAtomicUnsupported)
	got, err := l.store.GetExecution(t.Context(), d.Review.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range got.Attempts {
		if got.Attempts[i].State != attempt.NotSent || got.Records[i].State != record.Cancelled {
			t.Fatalf("member %d: attempt %s, record %s", i, got.Attempts[i].State, got.Records[i].State)
		}
	}
	if active, watched := l.ids(t, l.now); len(active) != 0 || len(watched) != 1 {
		t.Fatalf("active %v, watched %v", active, watched)
	}
}

func TestRejectionDoesNotBlockNextPayment(t *testing.T) {
	l := newLifecycle(t)
	first := l.dispatch(t, "op-1", lifeMember(t, "pay-1", lifePayee, 5))
	l.reject(t, walletbridge.KindSignTx, "op-1", walletbridge.StatusRejected)
	next := l.dispatch(t, "op-2", lifeMember(t, "pay-2", lifeOther, 7))
	if next.Review.Nonce != first.Review.Nonce {
		t.Fatalf("nonces %d and %d, want one nonce", first.Review.Nonce, next.Review.Nonce)
	}
	if active, _ := l.ids(t, l.now); len(active) != 1 || active[0] != next.Review.ID {
		t.Fatalf("active %v", active)
	}
}

func TestRejectedPayloadLandingRevives(t *testing.T) {
	l := newLifecycle(t)
	d := l.dispatch(t, "op-1", lifeMember(t, "pay-1", lifePayee, 5))
	l.reject(t, walletbridge.KindSignTx, "op-1", walletbridge.StatusRejected)
	l.obs.found = [32]byte{0xaa}
	l.now = l.now.Add(time.Minute)
	if _, err := l.coord.Track(t.Context(), d.Review.ID, l.now); err != nil {
		t.Fatal(err)
	}
	got, err := l.store.GetExecution(t.Context(), d.Review.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Attempts[0].State != attempt.Submitted || got.Attempts[0].TxHash != l.obs.found ||
		got.Records[0].State != record.Submitted || got.Records[0].TxHash != l.obs.found {
		t.Fatalf("after landing: attempt %s %x, record %s", got.Attempts[0].State, got.Attempts[0].TxHash, got.Records[0].State)
	}
	if active, _ := l.ids(t, l.now); len(active) != 1 || active[0] != d.Review.ID {
		t.Fatalf("a revived payment is not tracked: active %v", active)
	}
}

func TestOtherTxEndsWatch(t *testing.T) {
	l := newLifecycle(t)
	d := l.dispatch(t, "op-1", lifeMember(t, "pay-1", lifePayee, 5))
	l.reject(t, walletbridge.KindSignTx, "op-1", walletbridge.StatusRejected)
	other := unsignedTx(lifeOther, 5, nil)
	l.obs.found, l.obs.replacement = [32]byte(other.Hash()), other
	if _, err := l.coord.Track(t.Context(), d.Review.ID, l.now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, err := l.store.GetExecution(t.Context(), d.Review.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Attempts[0].State != attempt.NotSent || got.Attempts[0].TxHash != ([32]byte{}) {
		t.Fatalf("another transaction revived the payment: %s %x", got.Attempts[0].State, got.Attempts[0].TxHash)
	}
	if active, watched := l.ids(t, l.now.Add(time.Minute)); len(active) != 0 || len(watched) != 0 {
		t.Fatalf("active %v, watched %v", active, watched)
	}
}

func TestWatchExpires(t *testing.T) {
	l := newLifecycle(t)
	d := l.dispatch(t, "op-1", lifeMember(t, "pay-1", lifePayee, 5))
	l.reject(t, walletbridge.KindSignTx, "op-1", walletbridge.StatusRejected)
	l.obs.found = [32]byte{0xaa}
	if _, err := l.coord.Track(t.Context(), d.Review.ID, l.now.Add(observe.DefaultReplayWindow)); err != nil {
		t.Fatal(err)
	}
	if l.obs.finds != 0 {
		t.Fatalf("an expired watch looked at the chain %d times", l.obs.finds)
	}
	got, err := l.store.GetExecution(t.Context(), d.Review.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Attempts[0].State != attempt.NotSent {
		t.Fatalf("an expired watch revived the payment: %s", got.Attempts[0].State)
	}
	// Track ended the watch in the store, so it is gone even at an earlier time.
	if _, watched := l.ids(t, l.now); len(watched) != 0 {
		t.Fatalf("watched %v", watched)
	}
}

func TestRejectionAfterChainEvidenceIsIgnored(t *testing.T) {
	l := newLifecycle(t)
	d := l.dispatch(t, "op-1", lifeMember(t, "pay-1", lifePayee, 5))
	if err := l.coord.RememberWalletHash(t.Context(), d.Review.ID, [32]byte{0xcc}); err != nil {
		t.Fatal(err)
	}
	l.reject(t, walletbridge.KindSignTx, "op-1", walletbridge.StatusRejected)
	got, err := l.store.GetExecution(t.Context(), d.Review.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Attempts[0].State != attempt.Unknown || got.Attempts[0].TxHash != ([32]byte{0xcc}) {
		t.Fatalf("a rejection replaced a wallet hash: %s", got.Attempts[0].State)
	}
	if active, _ := l.ids(t, l.now); len(active) != 1 {
		t.Fatalf("active %v", active)
	}
	if got.Records[0].State != record.ReadyForReview {
		t.Fatalf("record %s", got.Records[0].State)
	}
}

// confirm reviews and confirms members, and returns the review.
func (l *lifecycle) confirm(t *testing.T, cap core.Units, members ...execution.Member) execution.Review {
	t.Helper()
	members = l.seedMembers(t, members)
	review, err := l.coord.Prepare(t.Context(), members, cap, l.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.coord.ConfirmReview(t.Context(), review.ID, review.RiskHash(), l.now); err != nil {
		t.Fatal(err)
	}
	return review
}

func (l *lifecycle) begin(t *testing.T, id string) (execution.Dispatch, error) {
	t.Helper()
	wallet := &permission.Wallet{Connected: true, Account: lifeSender, ChainID: core.Anvil}
	return l.coord.BeginDispatch(t.Context(), id, wallet, func(_ context.Context, m execution.Member) ([32]byte, error) { return m.Evidence, nil }, l.clock)
}

func (f *fakeSimulator) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs
}

func (l *lifecycle) setNonce(n uint64) {
	l.chain.mu.Lock()
	l.chain.nonce = n
	l.chain.mu.Unlock()
}

// BeginDispatch does not simulate again (the dispatch decision of 2026-11-26): a fee rise
// after the review no longer stops it, because the wallet shows the final fee.
func TestDispatchRunsNoSecondSimulation(t *testing.T) {
	l := newLifecycle(t)
	review := l.confirm(t, core.Units{}, lifeMember(t, "pay-1", lifePayee, 5))
	if n := l.sim.count(); n != 1 {
		t.Fatalf("the review simulated %d times", n)
	}
	l.sim.setQuote(30_000, 3_000_000_000, 1_500_000_000)
	d, err := l.begin(t, review.ID)
	if err != nil {
		t.Fatalf("BeginDispatch: %v", err)
	}
	if n := l.sim.count(); n != 1 {
		t.Fatalf("BeginDispatch simulated: %d simulations in all", n)
	}
	if d.Review.Quote != review.Quote || len(d.Attempts) != 1 {
		t.Fatalf("dispatch = %+v", d)
	}
}

// BeginDispatch keeps its own checks: a stale review, changed evidence and a changed nonce
// each claim nothing.
func TestDispatchChecksAgeEvidenceAndNonce(t *testing.T) {
	for _, tc := range []struct {
		name        string
		change      func(l *lifecycle)
		badEvidence bool
		want        error
	}{
		{"stale review", func(l *lifecycle) { l.now = l.now.Add(attempt.StaleAfter) }, false, execution.ErrReviewExpired},
		{"changed evidence", func(*lifecycle) {}, true, execution.ErrReviewChanged},
		{"changed nonce", func(l *lifecycle) { l.setNonce(4) }, false, execution.ErrNonceChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLifecycle(t)
			review := l.confirm(t, core.Units{}, lifeMember(t, "pay-1", lifePayee, 5))
			tc.change(l)
			wallet := &permission.Wallet{Connected: true, Account: lifeSender, ChainID: core.Anvil}
			_, err := l.coord.BeginDispatch(t.Context(), review.ID, wallet, func(_ context.Context, m execution.Member) ([32]byte, error) {
				if tc.badEvidence {
					return [32]byte{2}, nil
				}
				return m.Evidence, nil
			}, l.clock)
			if !errors.Is(err, tc.want) {
				t.Fatalf("BeginDispatch = %v, want %v", err, tc.want)
			}
			if _, err := l.store.GetExecution(t.Context(), review.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("a refused dispatch wrote a dispatch: %v", err)
			}
		})
	}
}

// BeginDispatch refuses a stale review first: no evidence read, no name lookup and no
// nonce read run for it.
func TestDispatchRefusesAStaleReviewFirst(t *testing.T) {
	l := newLifecycle(t)
	m := lifeMember(t, "pay-1", lifePayee, 5)
	m.ENSName = "alice.eth"
	review := l.confirm(t, core.Units{}, m)
	l.now = l.now.Add(attempt.StaleAfter)
	var evidence, names int
	l.coord.ResolveName = func(context.Context, string) (core.Address, error) {
		names++
		return lifePayee, nil
	}
	wallet := &permission.Wallet{Connected: true, Account: lifeSender, ChainID: core.Anvil}
	_, err := l.coord.BeginDispatch(t.Context(), review.ID, wallet, func(_ context.Context, m execution.Member) ([32]byte, error) {
		evidence++
		return m.Evidence, nil
	}, l.clock)
	if !errors.Is(err, execution.ErrReviewExpired) || evidence != 0 || names != 0 {
		t.Fatalf("BeginDispatch = %v after %d evidence reads and %d name lookups", err, evidence, names)
	}
}

// Simulate runs the review's preflight and simulation and saves nothing.
func TestSimulateSavesNothing(t *testing.T) {
	l := newLifecycle(t)
	review, err := l.coord.Simulate(t.Context(), []execution.Member{lifeMember(t, "pay-1", lifePayee, 5)}, core.Units{}, l.now)
	if err != nil || review.ID == "" || l.sim.count() != 1 || review.Nonce != 3 {
		t.Fatalf("Simulate = %+v, %v, simulations %d", review, err, l.sim.count())
	}
	if _, err := l.store.GetExecutionReview(t.Context(), review.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Simulate saved its review: %v", err)
	}
}

// BeginDispatch resolves each ENS name again before it claims the nonce (spec 10.3): a
// moved name is refused and claims nothing, a name that still resolves dispatches.
func TestDispatchResolvesNamesAgain(t *testing.T) {
	for _, tc := range []struct {
		name    string
		resolve func(context.Context, string) (core.Address, error)
		want    error
	}{
		{"same address", func(context.Context, string) (core.Address, error) { return lifePayee, nil }, nil},
		{"name moved", func(context.Context, string) (core.Address, error) { return lifeOther, nil }, execution.ErrNameChanged},
		{"no resolver", nil, execution.ErrReviewChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLifecycle(t)
			m := lifeMember(t, "pay-1", lifePayee, 5)
			m.ENSName = "alice.eth"
			review := l.confirm(t, core.Units{}, m)
			l.coord.ResolveName = tc.resolve
			_, err := l.begin(t, review.ID)
			if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Fatalf("BeginDispatch = %v, want %v", err, tc.want)
			}
			if _, err := l.store.GetExecution(t.Context(), review.ID); (tc.want == nil) != (err == nil) {
				t.Fatalf("dispatch stored = %v after %v", err, tc.want)
			}
		})
	}
}

// Recheck stops a stale review, changed evidence, a changed nonce and a moved ENS name, runs
// no simulation and writes nothing; a fresh review passes.
func TestRecheckBeforeTheDialog(t *testing.T) {
	moved := func(context.Context, string) (core.Address, error) { return lifeOther, nil }
	same := func(context.Context, string) (core.Address, error) { return lifePayee, nil }
	for _, tc := range []struct {
		name        string
		change      func(l *lifecycle)
		badEvidence bool
		resolve     func(context.Context, string) (core.Address, error)
		want        error
	}{
		{"fresh", func(*lifecycle) {}, false, same, nil},
		{"stale review", func(l *lifecycle) { l.now = l.now.Add(attempt.StaleAfter) }, false, same, execution.ErrReviewExpired},
		{"changed evidence", func(*lifecycle) {}, true, same, execution.ErrReviewChanged},
		{"changed nonce", func(l *lifecycle) { l.setNonce(4) }, false, same, execution.ErrNonceChanged},
		{"name moved", func(*lifecycle) {}, false, moved, execution.ErrNameChanged},
		{"no resolver", func(*lifecycle) {}, false, nil, execution.ErrReviewChanged},
		{"resolution fails", func(*lifecycle) {}, false, func(context.Context, string) (core.Address, error) {
			return core.Address{}, context.DeadlineExceeded
		}, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLifecycle(t)
			m := lifeMember(t, "pay-1", lifePayee, 5)
			m.ENSName = "alice.eth"
			members := l.seedMembers(t, []execution.Member{m})
			review, err := l.coord.Prepare(t.Context(), members, core.Units{}, l.now)
			if err != nil {
				t.Fatal(err)
			}
			tc.change(l)
			var asked []string
			if tc.resolve != nil {
				l.coord.ResolveName = func(ctx context.Context, n string) (core.Address, error) {
					asked = append(asked, n)
					return tc.resolve(ctx, n)
				}
			}
			err = l.coord.Recheck(t.Context(), review, func(_ context.Context, m execution.Member) ([32]byte, error) {
				if tc.badEvidence {
					return [32]byte{3}, nil
				}
				return m.Evidence, nil
			}, l.now)
			if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Fatalf("Recheck = %v, want %v", err, tc.want)
			}
			if tc.want == nil && (len(asked) != 1 || asked[0] != "alice.eth") {
				t.Fatalf("resolved %v", asked)
			}
			if n := l.sim.count(); n != 1 {
				t.Fatalf("Recheck simulated: %d simulations in all", n)
			}
			// The review is still unconfirmed and undispatched.
			if err := l.store.ConfirmExecutionReview(t.Context(), review.ID, review.RiskHash(), review.CreatedAt); err != nil {
				t.Fatalf("Recheck wrote a confirmation: %v", err)
			}
			if _, err := l.store.GetExecution(t.Context(), review.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("Recheck wrote a dispatch: %v", err)
			}
		})
	}
}

// An explicit fee cap still refuses a review whose quote is above it.
func TestExplicitCapRefusesAQuoteAboveIt(t *testing.T) {
	l := newLifecycle(t)
	member := lifeMember(t, "pay-1", lifePayee, 5)
	// The user allowed at most 2.5 gwei per gas for 21000 gas.
	explicit := core.UnitsFromUint64(21_000 * 2_500_000_000)
	inside := l.confirm(t, explicit, member)
	if inside.FeeCap != explicit || !inside.ExplicitFeeCap {
		t.Fatalf("review cap %s, want %s", inside.FeeCap, explicit)
	}
	l.sim.setQuote(21_000, 3_000_000_000, 1_000_000_000)
	if _, err := l.coord.Prepare(t.Context(), []execution.Member{member}, explicit, l.now); !errors.Is(err, sim.ErrFeeCapExceeded) {
		t.Fatalf("a review above the explicit cap: %v", err)
	}
}

// With no fee cap from the user, a payment is still bounded by the default call fee cap: an
// absurd quoted fee is refused rather than compared with itself.
func TestDefaultCapRefusesAnAbsurdPaymentQuote(t *testing.T) {
	l := newLifecycle(t)
	member := lifeMember(t, "pay-1", lifePayee, 5)
	l.sim.setQuote(1_000_000, 2_000_000_000_000, 1_000_000_000) // 2 ETH of network fee
	if _, err := l.coord.Prepare(t.Context(), []execution.Member{member}, core.Units{}, l.now); !errors.Is(err, sim.ErrFeeCapExceeded) {
		t.Fatalf("a payment quote above the default cap: %v, want sim.ErrFeeCapExceeded", err)
	}
}

func TestTrackStoresReplacementKind(t *testing.T) {
	orig := [32]byte{0x0a}
	for _, tc := range []struct {
		name        string
		replacement *types.Transaction
		want        string
	}{
		{"cancel", unsignedTx(lifeSender, 0, nil), string(observe.CancelledInWallet)},
		{"other", unsignedTx(lifeOther, 5, nil), string(observe.ReplacedByOther)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLifecycle(t)
			d := l.dispatch(t, "op-1", lifeMember(t, "pay-1", lifePayee, 5))
			if err := l.coord.RememberWalletHash(t.Context(), d.Review.ID, orig); err != nil {
				t.Fatal(err)
			}
			l.obs.seen = map[[32]byte]observe.Observation{orig: pending(orig)}
			if _, err := l.coord.Track(t.Context(), d.Review.ID, l.now); err != nil {
				t.Fatal(err)
			}
			l.obs.seen = nil
			l.obs.found, l.obs.replacement = [32]byte(tc.replacement.Hash()), tc.replacement
			if _, err := l.coord.Track(t.Context(), d.Review.ID, l.now); err != nil {
				t.Fatal(err)
			}
			got, err := l.store.GetExecution(t.Context(), d.Review.ID)
			if err != nil {
				t.Fatal(err)
			}
			a := got.Attempts[0]
			if a.State != attempt.Replaced || a.Replacement == nil || a.Replacement.Kind != tc.want || a.Replacement.Hash != l.obs.found {
				t.Fatalf("attempt %s, replacement %+v", a.State, a.Replacement)
			}
			if got.Records[0].State != record.Replaced {
				t.Fatalf("record %s", got.Records[0].State)
			}
		})
	}

	t.Run("sped up", func(t *testing.T) {
		l := newLifecycle(t)
		d := l.dispatch(t, "op-1", lifeMember(t, "pay-1", lifePayee, 5))
		if err := l.coord.RememberWalletHash(t.Context(), d.Review.ID, orig); err != nil {
			t.Fatal(err)
		}
		l.obs.seen = map[[32]byte]observe.Observation{orig: pending(orig)}
		if _, err := l.coord.Track(t.Context(), d.Review.ID, l.now); err != nil {
			t.Fatal(err)
		}
		faster := [32]byte{0x0b}
		l.obs.seen = map[[32]byte]observe.Observation{faster: pending(faster)}
		l.obs.found = faster
		if _, err := l.coord.Track(t.Context(), d.Review.ID, l.now); err != nil {
			t.Fatal(err)
		}
		got, err := l.store.GetExecution(t.Context(), d.Review.ID)
		if err != nil {
			t.Fatal(err)
		}
		a := got.Attempts[0]
		if a.State != attempt.Submitted || a.TxHash != faster || a.Replacement == nil ||
			a.Replacement.Kind != string(observe.SpedUp) || a.Replacement.Hash != faster {
			t.Fatalf("attempt %s %x, replacement %+v", a.State, a.TxHash, a.Replacement)
		}
	})
}

func TestLateApplyCannotReopenClosedDispatch(t *testing.T) {
	l := newLifecycle(t)
	d := l.dispatch(t, "op-1", lifeMember(t, "pay-1", lifePayee, 5))
	stale, err := l.store.GetExecution(t.Context(), d.Review.ID)
	if err != nil {
		t.Fatal(err)
	}
	l.reject(t, walletbridge.KindSignTx, "op-1", walletbridge.StatusRejected)

	// A tracking pass that read the dispatch before the rejection writes after it.
	late := stale
	late.Version++
	late.Attempts = append([]attempt.Snapshot(nil), stale.Attempts...)
	late.Attempts[0].State, late.Attempts[0].TxHash = attempt.Unknown, [32]byte{0xcc}
	if err := l.store.ApplyExecution(t.Context(), stale, late, nil); !errors.Is(err, execution.ErrReviewChanged) {
		t.Fatalf("a late apply over the rejection: %v", err)
	}
	if err := l.coord.RememberWalletHash(t.Context(), d.Review.ID, [32]byte{0xcc}); err == nil {
		t.Fatal("a late wallet hash reopened the rejected payment")
	}
	active, watched := l.ids(t, l.now)
	if len(active) != 0 || len(watched) != 1 {
		t.Fatalf("after the late writes: active %v, watched %v", active, watched)
	}
}

// mined is a final receipt of the sender's transaction at nonce 3.
func mined(hash [32]byte) observe.Observation {
	o := pending(hash)
	o.Status, o.BlockNumber, o.BlockHash, o.LatestBlock, o.FinalizedBlock = observe.Succeeded, 9, common.Hash{0x09}, 9, 9
	return o
}

// The user rejects a payment in the wallet and asks for the same payment again: the
// same payload at the same nonce. The retry's transaction must not revive the rejected
// payment, which would claim the retry's transaction and stay pending for good.
func TestRetryOfARejectedPaymentDoesNotReviveIt(t *testing.T) {
	for _, settled := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry settled %v", settled), func(t *testing.T) {
			ctx := t.Context()
			l := newLifecycle(t)
			first := l.dispatch(t, "op-1", lifeMember(t, "pay-1", lifePayee, 5))
			l.reject(t, walletbridge.KindSignTx, "op-1", walletbridge.StatusRejected)
			retry := l.dispatch(t, "op-2", lifeMember(t, "pay-2", lifePayee, 5))
			if first.Review.Payload.Hash() != retry.Review.Payload.Hash() || first.Review.Nonce != retry.Review.Nonce {
				t.Fatal("the retry must sign the same payload at the same nonce")
			}
			sent := [32]byte{0xab}
			if err := l.coord.RememberWalletHash(ctx, retry.Review.ID, sent); err != nil {
				t.Fatal(err)
			}
			l.obs.found = sent
			l.now = l.now.Add(time.Minute)
			if settled {
				l.obs.seen = map[[32]byte]observe.Observation{sent: mined(sent)}
				if _, err := l.coord.Track(ctx, retry.Review.ID, l.now); err != nil {
					t.Fatal(err)
				}
				if got, err := l.store.GetExecution(ctx, retry.Review.ID); err != nil || got.Attempts[0].State != attempt.Final {
					t.Fatalf("retry = %+v, %v", got.Attempts, err)
				}
			}
			for range 3 {
				if _, err := l.coord.Track(ctx, first.Review.ID, l.now); err != nil {
					t.Fatalf("track of the rejected payment: %v", err)
				}
			}
			got, err := l.store.GetExecution(ctx, first.Review.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Attempts[0].State != attempt.NotSent || got.Attempts[0].TxHash != ([32]byte{}) || got.Records[0].State != record.Cancelled {
				t.Fatalf("the retry's transaction revived the rejected payment: %s %x, record %s",
					got.Attempts[0].State, got.Attempts[0].TxHash[:2], got.Records[0].State)
			}
			active, watched := l.ids(t, l.now)
			switch {
			case settled && (len(active) != 0 || len(watched) != 0):
				// The retry holds the transaction, so the watch ends.
				t.Fatalf("after the retry settled: active %v, watched %v", active, watched)
			case !settled && (len(active) != 1 || active[0] != retry.Review.ID || len(watched) != 1 || watched[0] != first.Review.ID):
				// The retry holds the nonce, so the watch waits.
				t.Fatalf("while the retry is pending: active %v, watched %v", active, watched)
			}
			if active, _ := l.ids(t, l.now.Add(24*time.Hour)); len(active) > 1 || (len(active) == 1 && active[0] != retry.Review.ID) {
				t.Fatalf("a day later: active %v", active)
			}
		})
	}
}

// failingWrites fails the write it is told to fail, counting ApplyExecution and
// CloseExecution calls from one.
type failingWrites struct {
	*executionstore.Store
	writes, failAt int
}

var errWriteFailed = errors.New("write failed")

func (f *failingWrites) write() error {
	f.writes++
	if f.writes == f.failAt {
		return errWriteFailed
	}
	return nil
}

func (f *failingWrites) ApplyExecution(ctx context.Context, before, after execution.Dispatch, r *execution.Receipt) error {
	if err := f.write(); err != nil {
		return err
	}
	return f.Store.ApplyExecution(ctx, before, after, r)
}

func (f *failingWrites) CloseExecution(ctx context.Context, before, after execution.Dispatch, untilMs int64) error {
	if err := f.write(); err != nil {
		return err
	}
	return f.Store.CloseExecution(ctx, before, after, untilMs)
}

// A rejection closes the payment and watches its nonce in one write: whichever write
// fails, the payment is never left closed and unwatched.
func TestRejectionClosesAndWatchesInOneWrite(t *testing.T) {
	for failAt := 1; failAt <= 3; failAt++ {
		t.Run(fmt.Sprintf("write %d fails", failAt), func(t *testing.T) {
			l := newLifecycle(t)
			d := l.dispatch(t, "op-1", lifeMember(t, "pay-1", lifePayee, 5))
			faulty := &failingWrites{Store: l.store, failAt: failAt}
			coord := *l.coord
			coord.Store = faulty
			err := coord.RememberBridgeResult(t.Context(), walletbridge.Result{Kind: walletbridge.KindSignTx, OperationID: "op-1", Status: walletbridge.StatusRejected}, l.now)
			got, getErr := l.store.GetExecution(t.Context(), d.Review.ID)
			if getErr != nil {
				t.Fatal(getErr)
			}
			active, watched := l.ids(t, l.now)
			switch got.Attempts[0].State {
			case attempt.Dispatching:
				if err == nil || len(active) != 1 {
					t.Fatalf("an unwritten close: err %v, active %v", err, active)
				}
			case attempt.NotSent:
				if len(active) != 0 || len(watched) != 1 {
					t.Fatalf("closed with err %v: active %v, watched %v", err, active, watched)
				}
			default:
				t.Fatalf("state %s after the rejection", got.Attempts[0].State)
			}
		})
	}
}

// A stETH payment's review says that the recipient can get up to 2 wei less, because the
// effect check allows that much for stETH. Other payments carry no such line.
func TestStETHPaymentReviewSaysItCanBeLess(t *testing.T) {
	l := newLifecycle(t)
	steth, ok := l.reg.BySymbol("stETH")
	if !ok {
		t.Fatal("no stETH on the Anvil list")
	}
	r, err := record.New(record.Identity{ID: "pay-steth", PlanID: "pay-steth", ThreadID: "conv", TurnID: "pay-steth"})
	if err != nil {
		t.Fatal(err)
	}
	r, err = r.Propose(chain.Payment{ChainID: core.Anvil, From: lifeSender, To: lifePayee, Asset: "stETH", Token: steth.Address,
		Amount: core.UnitsFromUint64(1_000), Decimals: steth.Decimals})
	if err != nil {
		t.Fatal(err)
	}
	review, err := l.coord.Prepare(t.Context(), []execution.Member{{Record: r.Snapshot(), Evidence: [32]byte{1}}}, core.Units{}, l.now)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(review.Warnings, func(w sim.Warning) bool {
		return w.Code == "steth_rounding" && w.Message == "The amount received can be up to 2 wei less."
	}) {
		t.Fatalf("stETH review warnings = %+v", review.Warnings)
	}
	eth, err := l.coord.Prepare(t.Context(), []execution.Member{lifeMember(t, "pay-eth", lifePayee, 5)}, core.Units{}, l.now)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(eth.Warnings, func(w sim.Warning) bool { return w.Code == "steth_rounding" }) {
		t.Fatalf("an ETH review says stETH: %+v", eth.Warnings)
	}
}

func TestBeginDispatchRequiresConfirmationAndEvidence(t *testing.T) {
	l := newLifecycle(t)
	members := l.seedMembers(t, []execution.Member{lifeMember(t, "pay-unconfirmed", lifePayee, 5)})
	review, err := l.coord.Prepare(t.Context(), members, core.Units{}, l.now)
	if err != nil {
		t.Fatal(err)
	}
	wallet := &permission.Wallet{Connected: true, Account: lifeSender, ChainID: core.Anvil}
	evidenceFn := func(_ context.Context, m execution.Member) ([32]byte, error) { return m.Evidence, nil }
	// Unconfirmed review must be refused by permission.Evaluate before reaching store claim.
	if _, err := l.coord.BeginDispatch(t.Context(), review.ID, wallet, evidenceFn, l.clock); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("BeginDispatch without confirmation = %v, want permission denied", err)
	}
	if err := l.coord.ConfirmReview(t.Context(), review.ID, review.RiskHash(), l.now); err != nil {
		t.Fatal(err)
	}
	// Nil evidence callback must fail closed.
	if _, err := l.coord.BeginDispatch(t.Context(), review.ID, wallet, nil, l.clock); !errors.Is(err, execution.ErrInvalidEvidence) {
		t.Fatalf("BeginDispatch with nil evidence = %v, want ErrInvalidEvidence", err)
	}
}

func TestDispatchWalletCallsRejectsPayloadMismatch(t *testing.T) {
	l := newLifecycle(t)
	d := l.dispatch(t, "op-mismatch", lifeMember(t, "pay-mismatch", lifePayee, 5))
	d.Records[0].Payment.Amount = core.UnitsFromUint64(999)
	if _, _, err := d.WalletCalls(); !errors.Is(err, execution.ErrReviewChanged) {
		t.Fatalf("WalletCalls with mutated single payment = %v, want ErrReviewChanged", err)
	}

	lBatch := newLifecycle(t)
	dBatch := lBatch.dispatch(t, "op-batch-mismatch",
		lifeMember(t, "pay-b1", lifePayee, 5),
		lifeMember(t, "pay-b2", lifeOther, 7),
	)
	dBatch.Records[1].Payment.Amount = core.UnitsFromUint64(999)
	if _, _, err := dBatch.WalletCalls(); !errors.Is(err, execution.ErrReviewChanged) {
		t.Fatalf("WalletCalls with mutated batch payment = %v, want ErrReviewChanged", err)
	}
}
