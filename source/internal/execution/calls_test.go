package execution_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/grants"
	"accesslayer/internal/secrets"
	"accesslayer/internal/session"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/common"
)

// fakeCallSimulator passes every call sequence at the pinned head with the quote it
// holds and the approval events it is told to report.
type fakeCallSimulator struct {
	mu        sync.Mutex
	quote     sim.FeeQuote
	approvals []sim.ApprovalEvent
	moves     []sim.TokenMove
	requests  []sim.CallsRequest
	// delta, native and values are the balance changes and value moves to report.
	delta  map[core.Address]map[core.Address]*big.Int
	native map[core.Address]*big.Int
	values []sim.ValueMove
	// viewsAfter answers the request's views after the calls.
	viewsAfter [][]byte
}

func (f *fakeCallSimulator) setQuote(gas uint64, maxFee, tip int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.quote = sim.FeeQuote{
		GasLimit: gas, MaxFee: big.NewInt(maxFee), PriorityFee: big.NewInt(tip),
		MaxTotalFeeWei: new(big.Int).Mul(big.NewInt(maxFee), new(big.Int).SetUint64(gas)),
	}
}

func (f *fakeCallSimulator) SimulateCalls(_ context.Context, req sim.CallsRequest) (sim.CallsResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	return sim.CallsResult{
		Mode: sim.ModeAnvilFork, BlockNumber: req.Head.Number, BlockHash: req.Head.Hash,
		Batches: []int{1}, Fees: []sim.FeeQuote{f.quote}, GasLimits: []uint64{f.quote.GasLimit},
		Approvals: append([]sim.ApprovalEvent(nil), f.approvals...), TokenMoves: append([]sim.TokenMove(nil), f.moves...),
		TokenDelta: f.delta, NativeDelta: f.native, ValueMoves: append([]sim.ValueMove(nil), f.values...),
		ViewsAfter: append([][]byte(nil), f.viewsAfter...),
	}, nil
}

// fakeCallBridge records the requests it opens and binds each operation first. fail
// refuses before the bind, and failAfterBind fails after it, as a browser that cannot
// open does.
type fakeCallBridge struct {
	signCalls     []walletbridge.SignCallRequest
	disables      []walletbridge.DisableGrantRequest
	opened        int
	fail          error
	failAfterBind error
}

func (b *fakeCallBridge) open(ctx context.Context, kind walletbridge.OperationKind, before func(context.Context, walletbridge.Operation) error) (walletbridge.Operation, error) {
	if b.fail != nil {
		return walletbridge.Operation{}, b.fail
	}
	b.opened++
	op := walletbridge.Operation{OperationID: "op-call-" + string(rune('0'+b.opened)), Kind: kind}
	if err := before(ctx, op); err != nil {
		return walletbridge.Operation{}, err
	}
	if b.failAfterBind != nil {
		return walletbridge.Operation{}, b.failAfterBind
	}
	return op, nil
}

func (b *fakeCallBridge) StartSignCall(ctx context.Context, _ string, req walletbridge.SignCallRequest) (walletbridge.Operation, error) {
	b.signCalls = append(b.signCalls, req)
	return b.open(ctx, walletbridge.KindSignCall, req.BeforeOpen)
}

func (b *fakeCallBridge) StartDisableGrant(ctx context.Context, _ string, req walletbridge.DisableGrantRequest) (walletbridge.Operation, error) {
	b.disables = append(b.disables, req)
	return b.open(ctx, walletbridge.KindDisableGrant, req.BeforeOpen)
}

// brief prints the tracking fields of a call action, without its snapshot.
func brief(a execution.CallAction) string {
	return fmt.Sprintf("state=%s active=%v watch=%d tx=%x op=%q", a.State, a.Active, a.WatchUntilMs, a.TxHash[:4], a.OperationID)
}

func (l *lifecycle) usdc(t *testing.T) registry.Token {
	t.Helper()
	tok, ok := l.reg.BySymbol("USDC")
	if !ok {
		t.Fatal("no USDC on the Anvil list")
	}
	return tok
}

// revoke builds approve(spender, 0) on USDC from the sender, and tells the simulator
// to report the matching approval event.
func (l *lifecycle) revoke(t *testing.T, spender core.Address) chain.Payload {
	t.Helper()
	usdc := l.usdc(t)
	p, err := build.Approve(core.Anvil, lifeSender, usdc.Address, spender, core.ZeroUnits())
	if err != nil {
		t.Fatal(err)
	}
	l.calls.approvals = []sim.ApprovalEvent{{Token: usdc.Address, Owner: lifeSender, Spender: spender, Amount: big.NewInt(0)}}
	return p
}

func disablePayload(t *testing.T, delegator core.Address) chain.Payload {
	t.Helper()
	p, err := build.Disable(core.Anvil, build.Delegation{
		Delegate: core.Address{0x77}, Delegator: delegator, Authority: [32]byte{0xff},
		Salt: core.UnitsFromUint64(1), Signature: []byte{0x01, 0x02},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// seedGrant stores one verified USDC allowance from the sender to the payee.
func (l *lifecycle) seedGrant(t *testing.T) grants.VerifiedGrant {
	t.Helper()
	keys, err := session.NewKeyManager(secrets.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	signer, err := l.store.EnsureSessionDelegate(t.Context(), keys, core.Anvil, lifeSender)
	if err != nil {
		t.Fatal(err)
	}
	total, salt := core.UnitsFromUint64(5_000_000), core.UnitsFromUint64(1)
	terms := build.Grant{
		Owner: lifeSender, Session: signer, Token: l.usdc(t).Address, Recipients: []core.Address{lifePayee},
		Total: total, Start: 1, Expiry: 1_900_000_000, Nonce: &salt, Salt: &salt,
	}
	delegation, err := terms.Delegation()
	if err != nil {
		t.Fatal(err)
	}
	vg := grants.VerifiedGrant{ID: "grant-1", ChainID: core.Anvil, Asset: "USDC", Decimals: 6, Grant: terms,
		Delegation: delegation, DelegationHash: delegation.Hash()}
	if err := l.store.SaveVerifiedGrant(t.Context(), executionstore.StoredGrant{Grant: vg, RiskHash: [32]byte{4}}); err != nil {
		t.Fatal(err)
	}
	return vg
}

func grantTerms() *walletbridge.GrantTerms {
	return &walletbridge.GrantTerms{Asset: "USDC", Amount: "5000000", Recipient: lifePayee.Checksum(), Decimals: 6, ExpiresAt: 1_900_000_000}
}

func TestPrepareCallSimulatesAndQuotes(t *testing.T) {
	l := newLifecycle(t)
	spender := core.Address{0x99}
	p := l.revoke(t, spender)
	review, err := l.coord.PrepareCall(t.Context(), execution.CallRevokeAllowance, p, l.coord.Targets(), l.now)
	if err != nil {
		t.Fatal(err)
	}
	usdc := l.usdc(t)
	if review.ID == "" || review.Kind != execution.CallRevokeAllowance || review.Nonce != 3 || review.Head.Number != 7 {
		t.Fatalf("review = %+v", review)
	}
	if review.GasLimit != 46_000 || review.Quote.GasLimit != 46_000 || review.Quote.MaxFee.String() != "2000000000" || review.Quote.PriorityFee.String() != "1000000000" {
		t.Fatalf("quote %+v, gas %d", review.Quote, review.GasLimit)
	}
	if review.Decoded == nil || review.Decoded.Kind != decode.KindERC20Approve || review.Decoded.Spender != spender || !review.Decoded.Amount.IsZero() {
		t.Fatalf("decoded = %+v", review.Decoded)
	}
	if !maps.Equal(review.Decimals, map[core.Address]uint8{usdc.Address: usdc.Decimals}) {
		t.Fatalf("decimals = %v", review.Decimals)
	}
	if len(review.Effects.Approvals) != 1 || review.Effects.Approvals[0].Amount.Sign() != 0 || review.Effects.Approvals[0].Spender != spender {
		t.Fatalf("approval events = %+v", review.Effects.Approvals)
	}
	req := l.calls.requests[0]
	if len(req.Calls) != 1 || req.Calls[0].Hash() != p.Hash() || req.Head != review.Head || req.Nonce != 3 || req.From != lifeSender {
		t.Fatalf("simulation request = %+v", req)
	}

	// The stored review keeps its risk hash.
	data, err := json.Marshal(review)
	if err != nil {
		t.Fatal(err)
	}
	var stored execution.CallReview
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.RiskHash() != review.RiskHash() {
		t.Fatal("the risk hash of a stored call review differs")
	}
}

func TestPrepareCallChecksTheEffect(t *testing.T) {
	l := newLifecycle(t)
	spender := core.Address{0x99}
	p := l.revoke(t, spender)
	l.calls.approvals = nil
	if _, err := l.coord.PrepareCall(t.Context(), execution.CallRevokeAllowance, p, l.coord.Targets(), l.now); !errors.Is(err, sim.ErrEffects) {
		t.Fatalf("a revoke with no approval event to zero: %v", err)
	}
	l.revoke(t, spender)
	l.calls.moves = []sim.TokenMove{{Token: l.usdc(t).Address, From: lifeSender, To: spender, Amount: big.NewInt(1)}}
	if _, err := l.coord.PrepareCall(t.Context(), execution.CallRevokeAllowance, p, l.coord.Targets(), l.now); !errors.Is(err, sim.ErrEffects) {
		t.Fatalf("a revoke that moves tokens: %v", err)
	}
}

func TestPrepareCallRefusesTheWrongKind(t *testing.T) {
	l := newLifecycle(t)
	usdc := l.usdc(t)
	approve, err := build.Approve(core.Anvil, lifeSender, usdc.Address, l.coord.Protocols.UniswapV3.Router02, core.UnitsFromUint64(5))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.coord.PrepareCall(t.Context(), execution.CallRevokeAllowance, approve, l.coord.Targets(), l.now); !errors.Is(err, execution.ErrInvalidCall) {
		t.Fatalf("a revoke that approves 5: %v", err)
	}
	if _, err := l.coord.PrepareDefiCall(t.Context(), approve, l.coord.Targets(), execution.ExpectedEffects{}, l.now); !errors.Is(err, execution.ErrInvalidCall) {
		t.Fatalf("a lone approval as a DeFi call: %v", err)
	}
	foreign := disablePayload(t, lifeOther)
	foreign.From = lifeSender
	if _, err := l.coord.PrepareCall(t.Context(), execution.CallDisableGrant, foreign, l.coord.Targets(), l.now); !errors.Is(err, execution.ErrInvalidCall) {
		t.Fatalf("a disable for another delegator: %v", err)
	}
	if _, err := l.coord.PrepareCall(t.Context(), execution.CallSequenceStep, l.revoke(t, core.Address{0x99}), l.coord.Targets(), l.now); !errors.Is(err, execution.ErrInvalidCall) {
		t.Fatalf("a sequence step outside a sequence: %v", err)
	}
	if len(l.calls.requests) != 0 {
		t.Fatalf("a refused call reached the simulator %d times", len(l.calls.requests))
	}
}

func TestDispatchCallOpensSignCall(t *testing.T) {
	l := newLifecycle(t)
	spender := l.coord.Protocols.UniswapV3.Router02
	review, err := l.coord.PrepareCall(t.Context(), execution.CallRevokeAllowance, l.revoke(t, spender), l.coord.Targets(), l.now)
	if err != nil {
		t.Fatal(err)
	}
	bridge := &fakeCallBridge{}
	op, err := l.coord.DispatchCall(t.Context(), review, bridge, "browser", l.clock)
	if err != nil {
		t.Fatal(err)
	}
	if len(bridge.signCalls) != 1 || len(bridge.disables) != 0 {
		t.Fatalf("opened %d sign_call and %d disable_grant", len(bridge.signCalls), len(bridge.disables))
	}
	req := bridge.signCalls[0]
	usdc := l.usdc(t)
	if req.From != lifeSender.Checksum() || req.To != usdc.Address.Checksum() || req.ChainID != core.Anvil || req.GasLimit != review.GasLimit ||
		req.Call != walletbridge.TypedCallView(*review.Decoded) || !maps.Equal(req.TokenDecimals, review.Decimals) {
		t.Fatalf("sign_call request = %+v", req)
	}
	if err := req.CheckTargets(*review.Decoded); err != nil {
		t.Fatalf("the registry check refuses the reviewed call: %v", err)
	}
	if label, ok := req.Labels.Token(usdc.Address); !ok || label.Symbol != "USDC" || label.Decimals != usdc.Decimals {
		t.Fatalf("token label = %+v, %v", label, ok)
	}
	if name, ok := req.Labels.Protocol(spender); !ok || name == "" {
		t.Fatal("the swap router has no protocol label")
	}
	action, err := l.store.GetCallAction(t.Context(), review.ID)
	if err != nil {
		t.Fatal(err)
	}
	if action.OperationID != op.OperationID || action.State != string(attempt.Dispatching) || !action.Active ||
		action.Kind != execution.CallRevokeAllowance || action.Nonce != 3 || action.Sender != lifeSender {
		t.Fatalf("call action = %s", brief(action))
	}
}

func TestDispatchCallOpensDisableGrant(t *testing.T) {
	l := newLifecycle(t)
	vg := l.seedGrant(t)
	payload, err := grants.BuildDisablePayload(vg)
	if err != nil {
		t.Fatal(err)
	}
	review, err := l.coord.PrepareCall(t.Context(), execution.CallDisableGrant, payload, l.coord.Targets(), l.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.coord.DispatchCall(t.Context(), review, &fakeCallBridge{}, "browser", l.clock); !errors.Is(err, execution.ErrInvalidCall) {
		t.Fatalf("a revoke without its grant: %v", err)
	}
	review.GrantID, review.Terms = "grant-1", grantTerms()
	bridge := &fakeCallBridge{}
	if _, err := l.coord.DispatchCall(t.Context(), review, bridge, "browser", l.clock); err != nil {
		t.Fatal(err)
	}
	if len(bridge.disables) != 1 {
		t.Fatalf("opened %d disable_grant", len(bridge.disables))
	}
	req := bridge.disables[0]
	if req.To != registry.FrameworkAddress(registry.DelegationManager).Checksum() || !req.ValueWei.IsZero() ||
		req.GasLimit != review.GasLimit || req.Terms != *grantTerms() || req.From != lifeSender.Checksum() {
		t.Fatalf("disable_grant request = %+v", req)
	}
	action, err := l.store.GetCallAction(t.Context(), review.ID)
	if err != nil || action.GrantID != "grant-1" || action.Kind != execution.CallDisableGrant {
		t.Fatalf("call action = %s, %v", brief(action), err)
	}
}

func TestDispatchCallRefusesBusyNonce(t *testing.T) {
	l := newLifecycle(t)
	l.dispatch(t, "op-pay", lifeMember(t, "pay-1", lifePayee, 5))
	review, err := l.coord.PrepareCall(t.Context(), execution.CallRevokeAllowance, l.revoke(t, core.Address{0x99}), l.coord.Targets(), l.now)
	if err != nil {
		t.Fatal(err)
	}
	bridge := &fakeCallBridge{}
	if _, err := l.coord.DispatchCall(t.Context(), review, bridge, "browser", l.clock); !errors.Is(err, execution.ErrDispatchBusy) {
		t.Fatalf("a call at the nonce of an active payment: %v", err)
	}
	if bridge.opened != 0 {
		t.Fatal("the wallet opened for a busy nonce")
	}
	if _, err := l.store.GetCallAction(t.Context(), review.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a busy nonce wrote a call action: %v", err)
	}
}

func TestDispatchCallFeesRose(t *testing.T) {
	l := newLifecycle(t)
	review, err := l.coord.PrepareCall(t.Context(), execution.CallRevokeAllowance, l.revoke(t, core.Address{0x99}), l.coord.Targets(), l.now)
	if err != nil {
		t.Fatal(err)
	}
	l.calls.setQuote(46_000, 3_000_000_000, 1_000_000_000)
	bridge := &fakeCallBridge{}
	_, err = l.coord.DispatchCall(t.Context(), review, bridge, "browser", l.clock)
	var rose *execution.FeesRoseError
	if !errors.Is(err, execution.ErrFeesRose) || !errors.As(err, &rose) || rose.Old != review.Quote || rose.New.MaxFee.String() != "3000000000" {
		t.Fatalf("a call after a fee rise: %v", err)
	}
	if bridge.opened != 0 {
		t.Fatal("the wallet opened after a fee rise")
	}
	if _, err := l.store.GetCallAction(t.Context(), review.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a fee rise wrote a call action: %v", err)
	}
	l.calls.setQuote(46_000, 1_000_000_000, 500_000_000)
	if _, err := l.coord.DispatchCall(t.Context(), review, bridge, "browser", l.clock); err != nil {
		t.Fatalf("lower fees blocked the call: %v", err)
	}
	l.now = l.now.Add(attempt.StaleAfter)
	if _, err := l.coord.DispatchCall(t.Context(), review, bridge, "browser", l.clock); !errors.Is(err, execution.ErrReviewExpired) {
		t.Fatalf("an expired call review: %v", err)
	}
}

func TestDispatchCallClosesWhenTheWalletCannotOpen(t *testing.T) {
	l := newLifecycle(t)
	review, err := l.coord.PrepareCall(t.Context(), execution.CallRevokeAllowance, l.revoke(t, core.Address{0x99}), l.coord.Targets(), l.now)
	if err != nil {
		t.Fatal(err)
	}
	// A closed bridge publishes nothing, so no page can sign the call: it leaves no call
	// action, and the nonce is free for the next try of the same review.
	if _, err := l.coord.DispatchCall(t.Context(), review, &fakeCallBridge{fail: walletbridge.ErrBridgeUnavailable}, "browser", l.clock); !errors.Is(err, walletbridge.ErrBridgeUnavailable) {
		t.Fatalf("dispatch through a closed bridge: %v", err)
	}
	if action, err := l.store.GetCallAction(t.Context(), review.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("call action after the bridge refused before its bind = %s, %v", brief(action), err)
	}
	// A browser that fails after the bind may still have opened the page, so the call
	// closes as not sent and its nonce stays watched.
	if _, err := l.coord.DispatchCall(t.Context(), review, &fakeCallBridge{failAfterBind: errors.New("browser did not open")}, "browser", l.clock); err == nil {
		t.Fatal("a failed browser open dispatched")
	}
	action, err := l.store.GetCallAction(t.Context(), review.ID)
	if err != nil || action.Active || action.State != string(attempt.NotSent) || action.WatchUntilMs != l.now.Add(observe.DefaultReplayWindow).UnixMilli() {
		t.Fatalf("call action after a failed open = %s, %v", brief(action), err)
	}
}

// dispatchRevoke reviews and opens a revoke, and returns the call action ID and its operation.
func (l *lifecycle) dispatchRevoke(t *testing.T) (string, walletbridge.Operation) {
	t.Helper()
	return l.dispatchRevokeThrough(t, &fakeCallBridge{})
}

// dispatchRevokeThrough is dispatchRevoke through one bridge, which numbers its operations.
func (l *lifecycle) dispatchRevokeThrough(t *testing.T, bridge *fakeCallBridge) (string, walletbridge.Operation) {
	t.Helper()
	review, err := l.coord.PrepareCall(t.Context(), execution.CallRevokeAllowance, l.revoke(t, core.Address{0x99}), l.coord.Targets(), l.now)
	if err != nil {
		t.Fatal(err)
	}
	op, err := l.coord.DispatchCall(t.Context(), review, bridge, "browser", l.clock)
	if err != nil {
		t.Fatal(err)
	}
	return review.ID, op
}

func TestCallRejectionWatchesNonce(t *testing.T) {
	l := newLifecycle(t)
	id, op := l.dispatchRevoke(t)
	if err := l.coord.RememberCallResult(t.Context(), walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignCall, Status: walletbridge.StatusRejected}, l.now); err != nil {
		t.Fatal(err)
	}
	action, err := l.store.GetCallAction(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if action.Active || action.State != string(attempt.NotSent) || action.WatchUntilMs != l.now.Add(observe.DefaultReplayWindow).UnixMilli() {
		t.Fatalf("call action after a rejection = %s", brief(action))
	}
	if ids, err := l.store.ActiveCallActionIDs(t.Context(), l.now.UnixMilli()); err != nil || len(ids) != 1 {
		t.Fatalf("watched call actions = %v, %v", ids, err)
	}
	if ids, err := l.store.ActiveCallActionIDs(t.Context(), l.now.Add(observe.DefaultReplayWindow).UnixMilli()); err != nil || len(ids) != 0 {
		t.Fatalf("the watch outlived the replay window: %v, %v", ids, err)
	}
	// The payment and the call share one nonce space, and the closed call frees it.
	l.dispatch(t, "op-pay", lifeMember(t, "pay-1", lifePayee, 5))

	// The rejected payload lands while the payment is active at the nonce: the
	// payment's tracking decides first, so the call waits.
	l.obs.found = [32]byte{0xaa}
	if err := l.coord.TrackCall(t.Context(), id, l.now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	action, err = l.store.GetCallAction(t.Context(), id)
	if err != nil || action.State != string(attempt.NotSent) || action.Active || action.WatchUntilMs == 0 {
		t.Fatalf("call action while a payment holds the nonce = %s, %v", brief(action), err)
	}

	// Once the payment no longer holds the nonce, the landed payload revives the call.
	l.reject(t, walletbridge.KindSignTx, "op-pay", walletbridge.StatusRejected)
	if err := l.coord.TrackCall(t.Context(), id, l.now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	action, err = l.store.GetCallAction(t.Context(), id)
	if err != nil || action.State != string(attempt.Submitted) || action.TxHash != l.obs.found || action.WatchUntilMs != 0 {
		t.Fatalf("call action after its payload landed = %s, %v", brief(action), err)
	}
}

func TestCallWatchEndsOnAnotherTransaction(t *testing.T) {
	l := newLifecycle(t)
	id, op := l.dispatchRevoke(t)
	if err := l.coord.RememberCallResult(t.Context(), walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignCall, Status: walletbridge.StatusError}, l.now); err != nil {
		t.Fatal(err)
	}
	other := unsignedTx(lifeOther, 5, nil)
	l.obs.found, l.obs.replacement = [32]byte(other.Hash()), other
	if err := l.coord.TrackCall(t.Context(), id, l.now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	action, err := l.store.GetCallAction(t.Context(), id)
	if err != nil || action.State != string(attempt.NotSent) || action.WatchUntilMs != 0 || action.TxHash != ([32]byte{}) {
		t.Fatalf("call action after another transaction took the nonce = %s, %v", brief(action), err)
	}
}

func TestTrackCallSettlesAndNamesReplacement(t *testing.T) {
	l := newLifecycle(t)
	id, op := l.dispatchRevoke(t)
	sent := [32]byte{0x5e}
	if err := l.coord.RememberCallResult(t.Context(), walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignCall,
		Status: walletbridge.StatusOK, SignCall: &walletbridge.SignTxResult{TxHash: sent}}, l.now); err != nil {
		t.Fatal(err)
	}
	if action, err := l.store.GetCallAction(t.Context(), id); err != nil || action.State != string(attempt.Unknown) || action.TxHash != sent {
		t.Fatalf("call action after the wallet hash = %s, %v", brief(action), err)
	}
	mined := pending(sent)
	mined.Status, mined.BlockNumber, mined.BlockHash, mined.LatestBlock, mined.FinalizedBlock = observe.Succeeded, 9, common.Hash{0x09}, 9, 9
	l.obs.seen = map[[32]byte]observe.Observation{sent: mined}
	if err := l.coord.TrackCall(t.Context(), id, l.now); err != nil {
		t.Fatal(err)
	}
	action, err := l.store.GetCallAction(t.Context(), id)
	if err != nil || action.State != string(attempt.Final) || action.Active {
		t.Fatalf("call action after its receipt = %s, %v", brief(action), err)
	}

	l2 := newLifecycle(t)
	id2, op2 := l2.dispatchRevoke(t)
	if err := l2.coord.RememberCallResult(t.Context(), walletbridge.Result{OperationID: op2.OperationID, Kind: walletbridge.KindSignCall,
		Status: walletbridge.StatusOK, SignCall: &walletbridge.SignTxResult{TxHash: sent}}, l2.now); err != nil {
		t.Fatal(err)
	}
	l2.obs.seen = map[[32]byte]observe.Observation{sent: pending(sent)}
	if err := l2.coord.TrackCall(t.Context(), id2, l2.now); err != nil {
		t.Fatal(err)
	}
	cancel := unsignedTx(lifeSender, 0, nil)
	l2.obs.seen, l2.obs.found, l2.obs.replacement = nil, [32]byte(cancel.Hash()), cancel
	if err := l2.coord.TrackCall(t.Context(), id2, l2.now); err != nil {
		t.Fatal(err)
	}
	action, err = l2.store.GetCallAction(t.Context(), id2)
	if err != nil {
		t.Fatal(err)
	}
	var snap execution.CallSnapshot
	if err := json.Unmarshal(action.Snapshot, &snap); err != nil {
		t.Fatal(err)
	}
	if action.State != string(attempt.Replaced) || action.Active || snap.Replacement == nil ||
		snap.Replacement.Kind != string(observe.CancelledInWallet) || snap.Replacement.Hash != l2.obs.found {
		t.Fatalf("cancelled call action = %s, replacement %+v", brief(action), snap.Replacement)
	}
}

// The user rejects a revoke in the wallet and asks for the same revoke again. The
// retry's transaction must not revive the rejected call action: two call actions would
// then claim one transaction.
func TestRetryOfARejectedCallDoesNotReviveIt(t *testing.T) {
	for _, settled := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry settled %v", settled), func(t *testing.T) {
			ctx := t.Context()
			l := newLifecycle(t)
			bridge := &fakeCallBridge{}
			first, op := l.dispatchRevokeThrough(t, bridge)
			if err := l.coord.RememberCallResult(ctx, walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignCall, Status: walletbridge.StatusRejected}, l.now); err != nil {
				t.Fatal(err)
			}
			retry, retryOp := l.dispatchRevokeThrough(t, bridge)
			sent := [32]byte{0x5e}
			l.obs.found = sent
			l.now = l.now.Add(time.Minute)
			if !settled {
				// While the retry's wallet page is open, its payload lands at the nonce.
				if err := l.coord.TrackCall(ctx, first, l.now); err != nil {
					t.Fatalf("track of the rejected call while the retry is open: %v", err)
				}
				if a, err := l.store.GetCallAction(ctx, first); err != nil || a.State != string(attempt.NotSent) || a.Active || a.WatchUntilMs == 0 {
					t.Fatalf("while the retry holds the nonce, the rejected call = %s, %v", brief(a), err)
				}
			}
			if err := l.coord.RememberCallResult(ctx, walletbridge.Result{OperationID: retryOp.OperationID, Kind: walletbridge.KindSignCall,
				Status: walletbridge.StatusOK, SignCall: &walletbridge.SignTxResult{TxHash: sent}}, l.now); err != nil {
				t.Fatal(err)
			}
			if settled {
				l.obs.seen = map[[32]byte]observe.Observation{sent: mined(sent)}
				if err := l.coord.TrackCall(ctx, retry, l.now); err != nil {
					t.Fatal(err)
				}
			}
			for range 3 {
				if err := l.coord.TrackCall(ctx, first, l.now); err != nil {
					t.Fatalf("track of the rejected call: %v", err)
				}
			}
			a1, err := l.store.GetCallAction(ctx, first)
			if err != nil {
				t.Fatal(err)
			}
			a2, err := l.store.GetCallAction(ctx, retry)
			if err != nil {
				t.Fatal(err)
			}
			if a1.State != string(attempt.NotSent) || a1.Active || a1.WatchUntilMs != 0 || a1.TxHash != ([32]byte{}) {
				t.Fatalf("the rejected call after the retry took its transaction = %s, retry %s", brief(a1), brief(a2))
			}
			if a2.TxHash != sent {
				t.Fatalf("retry = %s", brief(a2))
			}
		})
	}
}

// wrap is a deposit of 5 wei of ETH into WETH from the sender, and what its simulation
// shows: the sender sends 5 wei to WETH and gains 5 WETH.
func (l *lifecycle) wrap(t *testing.T) (chain.Payload, core.Address) {
	t.Helper()
	weth, ok := l.reg.BySymbol("WETH")
	if !ok {
		t.Fatal("no WETH on the Anvil list")
	}
	p, err := build.WETHDeposit(core.Anvil, lifeSender, weth.Address, core.UnitsFromUint64(5))
	if err != nil {
		t.Fatal(err)
	}
	l.calls.approvals, l.calls.moves = nil, []sim.TokenMove{{Token: weth.Address, From: core.Address{}, To: lifeSender, Amount: big.NewInt(5)}}
	l.calls.delta = map[core.Address]map[core.Address]*big.Int{lifeSender: {weth.Address: big.NewInt(5)}}
	l.calls.native = map[core.Address]*big.Int{lifeSender: big.NewInt(-5)}
	l.calls.values = []sim.ValueMove{{From: lifeSender, To: weth.Address, Wei: big.NewInt(5)}}
	return p, weth.Address
}

// A DeFi call is refused until the caller passes what the user expects, and then its
// simulation must show exactly that: every credit, no debit above its bound, value only
// to the call's target, and no approval of the sender.
func TestPrepareDefiCallChecksTheEffects(t *testing.T) {
	l := newLifecycle(t)
	p, weth := l.wrap(t)
	if _, err := l.coord.PrepareCall(t.Context(), execution.CallDefi, p, l.coord.Targets(), l.now); !errors.Is(err, execution.ErrNoExpectedEffects) {
		t.Fatalf("a DeFi call without the effects the user expects: %v", err)
	}
	want := execution.ExpectedEffects{Credits: []sim.ExpectedCredit{{Token: weth, Amount: big.NewInt(5)}}, NativeDebit: big.NewInt(5)}
	review, err := l.coord.PrepareDefiCall(t.Context(), p, l.coord.Targets(), want, l.now)
	if err != nil {
		t.Fatalf("a wrap that shows what the user expects: %v", err)
	}
	if review.Expected == nil || review.Kind != execution.CallDefi {
		t.Fatalf("review = %+v", review)
	}
	req := l.calls.requests[len(l.calls.requests)-1]
	if len(req.Credits) != 1 || req.StETH != l.coord.Protocols.Lido.StETH || !slices.Contains(req.Tokens, weth) {
		t.Fatalf("simulation request credits %+v, stETH %s, tokens %v", req.Credits, req.StETH, req.Tokens)
	}
	usdc := l.usdc(t).Address
	for name, change := range map[string]func(){
		"credit short":       func() { l.calls.delta[lifeSender][weth] = big.NewInt(4) },
		"native debit above": func() { l.calls.native[lifeSender] = big.NewInt(-6) },
		"undeclared token out": func() {
			l.calls.moves = append(l.calls.moves, sim.TokenMove{Token: usdc, From: lifeSender, To: lifeOther, Amount: big.NewInt(1)})
		},
		"undeclared balance out": func() { l.calls.delta[lifeSender][usdc] = big.NewInt(-1) },
		"value to a third party": func() {
			l.calls.values = append(l.calls.values, sim.ValueMove{From: lifeSender, To: lifeOther, Wei: big.NewInt(1)})
		},
		"approval of the sender": func() {
			l.calls.approvals = []sim.ApprovalEvent{{Token: usdc, Owner: lifeSender, Spender: lifeOther, Amount: big.NewInt(1)}}
		},
	} {
		l.wrap(t)
		change()
		if _, err := l.coord.PrepareDefiCall(t.Context(), p, l.coord.Targets(), want, l.now); !errors.Is(err, sim.ErrEffects) {
			t.Errorf("%s: err = %v, want ErrEffects", name, err)
		}
	}
	// A reverted value move undid itself.
	l.wrap(t)
	l.calls.values = append(l.calls.values, sim.ValueMove{From: lifeSender, To: lifeOther, Wei: big.NewInt(1), Reverted: true})
	if _, err := l.coord.PrepareDefiCall(t.Context(), p, l.coord.Targets(), want, l.now); err != nil {
		t.Fatalf("a reverted value move: %v", err)
	}
	// DispatchCall prepares again with the same expectation, and refuses a review without one.
	l.wrap(t)
	bare := review
	bare.Expected = nil
	if _, err := l.coord.DispatchCall(t.Context(), bare, &fakeCallBridge{}, "browser", l.clock); !errors.Is(err, execution.ErrNoExpectedEffects) {
		t.Fatalf("dispatch of a DeFi review without its expectation: %v", err)
	}
	if _, err := l.coord.DispatchCall(t.Context(), review, &fakeCallBridge{}, "browser", l.clock); err != nil {
		t.Fatalf("dispatch of the DeFi call: %v", err)
	}
}

// A WETH withdrawal pays ether back: NativeCredit is the least ether the sender must gain,
// and a simulation that pays less is refused.
func TestPrepareDefiCallChecksTheNativeCredit(t *testing.T) {
	l := newLifecycle(t)
	weth, ok := l.reg.BySymbol("WETH")
	if !ok {
		t.Fatal("no WETH on the Anvil list")
	}
	p, err := build.WETHWithdraw(core.Anvil, lifeSender, weth.Address, core.UnitsFromUint64(5))
	if err != nil {
		t.Fatal(err)
	}
	want := execution.ExpectedEffects{Debits: []execution.TokenDebit{{Token: weth.Address, Amount: big.NewInt(5)}}, NativeCredit: big.NewInt(5)}
	for gain, ok := range map[int64]bool{5: true, 6: true, 4: false} {
		l.calls.approvals, l.calls.moves = nil, nil
		l.calls.delta = map[core.Address]map[core.Address]*big.Int{lifeSender: {weth.Address: big.NewInt(-5)}}
		l.calls.native = map[core.Address]*big.Int{lifeSender: big.NewInt(gain)}
		l.calls.values = []sim.ValueMove{{From: weth.Address, To: lifeSender, Wei: big.NewInt(gain)}}
		_, err := l.coord.PrepareDefiCall(t.Context(), p, l.coord.Targets(), want, l.now)
		if ok != (err == nil) || (!ok && !errors.Is(err, sim.ErrEffects)) {
			t.Errorf("ether gain %d for 5 expected: err = %v", gain, err)
		}
	}
	bad := want
	bad.NativeCredit = big.NewInt(0)
	if _, err := l.coord.PrepareDefiCall(t.Context(), p, l.coord.Targets(), bad, l.now); !errors.Is(err, execution.ErrInvalidCall) {
		t.Errorf("a zero native credit: %v", err)
	}
}

// An expected view must answer exactly after the calls, and the simulator receives it: a
// deployment proves its code by a view such as owner(), and a missing or other answer refuses.
func TestPrepareDefiCallChecksTheExpectedViews(t *testing.T) {
	l := newLifecycle(t)
	weth, _ := l.reg.BySymbol("WETH")
	p, err := build.WETHWithdraw(core.Anvil, lifeSender, weth.Address, core.UnitsFromUint64(5))
	if err != nil {
		t.Fatal(err)
	}
	owner := common.LeftPadBytes(lifeSender[:], 32)
	view := sim.ViewCall{To: weth.Address, Data: []byte{0x8d, 0xa5, 0xcb, 0x5b}}
	want := execution.ExpectedEffects{Debits: []execution.TokenDebit{{Token: weth.Address, Amount: big.NewInt(5)}},
		Views: []execution.ExpectedView{{Call: view, After: owner}}}
	for name, tc := range map[string]struct {
		after [][]byte
		ok    bool
	}{"answers": {[][]byte{owner}, true}, "other answer": {[][]byte{make([]byte, 32)}, false}, "no views read": {nil, false}} {
		l.calls.approvals, l.calls.moves, l.calls.values, l.calls.native = nil, nil, nil, nil
		l.calls.delta = map[core.Address]map[core.Address]*big.Int{lifeSender: {weth.Address: big.NewInt(-5)}}
		l.calls.viewsAfter = tc.after
		_, err := l.coord.PrepareDefiCall(t.Context(), p, l.coord.Targets(), want, l.now)
		if tc.ok != (err == nil) || (!tc.ok && !errors.Is(err, sim.ErrEffects)) {
			t.Errorf("%s: err = %v", name, err)
		}
		if reqs := l.calls.requests; len(reqs) == 0 || len(reqs[len(reqs)-1].Views) != 1 {
			t.Errorf("%s: the simulator was not asked for the view", name)
		}
	}
}

// The stETH bound is live where credits are passed: a stake into stETH may credit up to
// 2 wei less than expected, and not 3.
func TestPrepareDefiCallAllowsTheStETHShortfall(t *testing.T) {
	l := newLifecycle(t)
	steth := l.coord.Protocols.Lido.StETH
	p, err := build.LidoSubmit(core.Anvil, lifeSender, steth, core.UnitsFromUint64(1_000))
	if err != nil {
		t.Fatal(err)
	}
	want := execution.ExpectedEffects{Credits: []sim.ExpectedCredit{{Token: steth, Amount: big.NewInt(1_000)}}, NativeDebit: big.NewInt(1_000)}
	for gain, ok := range map[int64]bool{1_000: true, 999: true, 998: true, 997: false} {
		l.calls.approvals, l.calls.moves = nil, nil
		l.calls.delta = map[core.Address]map[core.Address]*big.Int{lifeSender: {steth: big.NewInt(gain)}}
		l.calls.native = map[core.Address]*big.Int{lifeSender: big.NewInt(-1_000)}
		l.calls.values = []sim.ValueMove{{From: lifeSender, To: steth, Wei: big.NewInt(1_000)}}
		_, err := l.coord.PrepareDefiCall(t.Context(), p, l.coord.Targets(), want, l.now)
		if ok != (err == nil) || (!ok && !errors.Is(err, sim.ErrEffects)) {
			t.Errorf("stETH gain %d for 1000 expected: err = %v", gain, err)
		}
	}
}

// DispatchCall refuses a review whose nonce moved since it was prepared.
func TestDispatchCallRefusesAMovedNonce(t *testing.T) {
	l := newLifecycle(t)
	review, err := l.coord.PrepareCall(t.Context(), execution.CallRevokeAllowance, l.revoke(t, core.Address{0x99}), l.coord.Targets(), l.now)
	if err != nil {
		t.Fatal(err)
	}
	l.chain.mu.Lock()
	l.chain.nonce = 4
	l.chain.mu.Unlock()
	bridge := &fakeCallBridge{}
	if _, err := l.coord.DispatchCall(t.Context(), review, bridge, "browser", l.clock); !errors.Is(err, execution.ErrReviewChanged) || bridge.opened != 0 {
		t.Fatalf("dispatch after the nonce moved = %v, opened %d", err, bridge.opened)
	}
}

// The watch of a rejected call ends at its window's end without a look at the chain, as
// TestWatchExpires checks for payments.
func TestCallWatchExpires(t *testing.T) {
	l := newLifecycle(t)
	id, op := l.dispatchRevoke(t)
	if err := l.coord.RememberCallResult(t.Context(), walletbridge.Result{OperationID: op.OperationID, Kind: walletbridge.KindSignCall, Status: walletbridge.StatusRejected}, l.now); err != nil {
		t.Fatal(err)
	}
	l.obs.found = [32]byte{0xaa}
	if err := l.coord.TrackCall(t.Context(), id, l.now.Add(observe.DefaultReplayWindow)); err != nil {
		t.Fatal(err)
	}
	if l.obs.finds != 0 {
		t.Fatalf("an expired watch looked at the chain %d times", l.obs.finds)
	}
	action, err := l.store.GetCallAction(t.Context(), id)
	if err != nil || action.State != string(attempt.NotSent) || action.WatchUntilMs != 0 || action.TxHash != ([32]byte{}) {
		t.Fatalf("call action after its watch ended = %s, %v", brief(action), err)
	}
}

// VHA-043: DispatchCall re-simulates and validates call deadlines against the live
// clock() rather than historical review.CreatedAt.
func TestDispatchCallChecksDeadlineAgainstCurrentClock(t *testing.T) {
	l := newLifecycle(t)
	usdc, router := l.usdc(t).Address, l.coord.Protocols.UniswapV3.Router02
	weth, ok := l.reg.BySymbol("WETH")
	if !ok {
		t.Fatal("no WETH on Anvil")
	}
	// Deadline is 30 seconds after review creation (well inside the 2-minute review TTL).
	deadline := uint64(l.now.Unix() + 30)
	swap, err := build.UniswapExactInputSingle(core.Anvil, lifeSender, router, usdc, weth.Address, 500, deadline,
		core.UnitsFromUint64(100), core.UnitsFromUint64(1))
	if err != nil {
		t.Fatal(err)
	}
	want := execution.ExpectedEffects{Debits: []execution.TokenDebit{{Token: usdc, Amount: big.NewInt(100)}}}
	l.calls.delta = map[core.Address]map[core.Address]*big.Int{lifeSender: {usdc: big.NewInt(-100)}}
	review, err := l.coord.PrepareDefiCall(t.Context(), swap, l.coord.Targets(), want, l.now)
	if err != nil {
		t.Fatal(err)
	}
	// Advance live clock 45s: still within the 2-minute review TTL, but past the swap deadline.
	l.now = l.now.Add(45 * time.Second)
	bridge := &fakeCallBridge{}
	if _, err := l.coord.DispatchCall(t.Context(), review, bridge, "browser", l.clock); !errors.Is(err, execution.ErrInvalidCall) {
		t.Fatalf("DispatchCall after swap deadline expired: err = %v, want ErrInvalidCall", err)
	}
	if bridge.opened != 0 {
		t.Fatalf("bridge opened %d times for expired call", bridge.opened)
	}
	if _, err := l.store.GetCallAction(t.Context(), review.ID); err == nil {
		t.Fatalf("BeginCallAction persisted row despite early deadline rejection")
	}
}

func TestPrepareCallEnforcesFeeCap(t *testing.T) {
	l := newLifecycle(t)
	l.coord.MaxCallFeeCap = core.UnitsFromUint64(50_000_000_000_000) // 0.00005 ETH
	// 46_000 gas * 2 gwei = 92_000_000_000_000 wei > 50_000_000_000_000 wei.
	if _, err := l.coord.PrepareCall(t.Context(), execution.CallRevokeAllowance, l.revoke(t, core.Address{0x99}), l.coord.Targets(), l.now); !errors.Is(err, sim.ErrFeeCapExceeded) {
		t.Fatalf("PrepareCall above MaxCallFeeCap = %v, want sim.ErrFeeCapExceeded", err)
	}
	// Default cap (1 ETH) rejects an absurd 2 ETH quoted fee even when simulator does not reject it.
	l2 := newLifecycle(t)
	l2.calls.setQuote(1_000_000, 2_000_000_000_000, 1_000_000_000) // 2 ETH
	if _, err := l2.coord.PrepareCall(t.Context(), execution.CallRevokeAllowance, l2.revoke(t, core.Address{0x99}), l2.coord.Targets(), l2.now); !errors.Is(err, sim.ErrFeeCapExceeded) {
		t.Fatalf("PrepareCall above DefaultMaxCallFeeCap = %v, want sim.ErrFeeCapExceeded", err)
	}
}
