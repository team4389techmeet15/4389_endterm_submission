package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

const (
	testRailgunHash  = "0x1111111111111111111111111111111111111111111111111111111111111111"
	testRailgunHash2 = "0x2222222222222222222222222222222222222222222222222222222222222222"
	testRailgunOwner = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
)

var railgunT0 = time.UnixMilli(1_700_000_000_000)

// progressAPI is an API with a store and a clock that the test moves.
func progressAPI(t *testing.T) (*API, *time.Time) {
	t.Helper()
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	clock := railgunT0
	return &API{store: st, now: func() time.Time { return clock }}, &clock
}

func startOp(t *testing.T, a *API, kind walletbridge.RailgunAction, asset, amount string) string {
	t.Helper()
	id, err := a.startRailgunOperation(t.Context(), testRailgunOwner, kind, asset, amount, a.clock())
	if err != nil || id == "" {
		t.Fatalf("start = %q, %v", id, err)
	}
	return id
}

// newest returns the panel's newest operation at now.
func newest(t *testing.T, a *API, now time.Time) *RailgunOperationView {
	t.Helper()
	ops := a.railgunOperations(t.Context(), testRailgunOwner, now)
	if len(ops) == 0 {
		return nil
	}
	return &ops[0]
}

// fakeRailgunWatch answers receipts and history checks from scripted lists and moves a
// fake clock forward on each wait.
type fakeRailgunWatch struct {
	now      time.Time
	receipts []fakeReceipt // one per receipt call; the last repeats
	checks   []bool        // one per history check; the last repeats
	busy     []bool        // one per busy check; the last repeats; empty is never busy
	rCalls   int
	cCalls   int
	bCalls   int
}

type fakeReceipt struct {
	mined, success bool
	block          uint64
	err            error
}

func (f *fakeRailgunWatch) watch() railgunWatch {
	return railgunWatch{
		receipt: func(context.Context, string) (bool, bool, uint64, error) {
			r := f.receipts[min(f.rCalls, len(f.receipts)-1)]
			f.rCalls++
			return r.mined, r.success, r.block, r.err
		},
		checked: func(context.Context, string) (bool, error) {
			c := f.checks[min(f.cCalls, len(f.checks)-1)]
			f.cCalls++
			return c, nil
		},
		now:  func() time.Time { return f.now },
		wait: func(_ context.Context, d time.Duration) bool { f.now = f.now.Add(d); return true },
		// An engine sync finishes every 10 minutes.
		waitSync: func(context.Context, time.Time) bool { f.now = f.now.Add(10 * time.Minute); return true },
		busy: func(context.Context) bool {
			if len(f.busy) == 0 {
				return false
			}
			b := f.busy[min(f.bCalls, len(f.busy)-1)]
			f.bCalls++
			return b
		},
	}
}

// sentOp starts an operation whose wallet sent hash under wallet request opID.
func sentOp(t *testing.T, a *API, kind walletbridge.RailgunAction, opID, hash string) {
	t.Helper()
	id := startOp(t, a, kind, "WETH", "0.01")
	a.finishRailgunBuild(t.Context(), id, opID, 0, nil, a.clock())
	a.railgunWalletResult(walletbridge.Result{OperationID: opID, Kind: walletbridge.KindRailgun, Status: walletbridge.StatusOK,
		Railgun: &walletbridge.RailgunResult{Action: kind, TxHash: hash}})
	if _, ok := a.railgunFollowing(t.Context(), hash); !ok {
		t.Fatalf("the sent hash %s is not followed", hash)
	}
}

func TestRailgunProgressWaitsForWalletThenFollowsTheHash(t *testing.T) {
	a, _ := progressAPI(t)
	id := startOp(t, a, walletbridge.RailgunShield, "WETH", "0.01")
	a.finishRailgunBuild(t.Context(), id, "op-1", 0, nil, a.clock())
	if v := newest(t, a, railgunT0); v.State != railgunStateWaitingWallet {
		t.Fatalf("view = %+v, want waiting_wallet", v)
	}
	sentOpResult := walletbridge.Result{OperationID: "op-1", Status: walletbridge.StatusOK, Railgun: &walletbridge.RailgunResult{TxHash: testRailgunHash}}
	a.railgunWalletResult(sentOpResult)
	v := newest(t, a, railgunT0)
	if v.State != railgunStateSent || v.TxHash != testRailgunHash || v.EndedAtMs != 0 {
		t.Fatalf("view = %+v, want sent with the hash and still followed", v)
	}
}

func TestRailgunProgressIgnoresOtherOperations(t *testing.T) {
	a, _ := progressAPI(t)
	id := startOp(t, a, walletbridge.RailgunTransfer, "WETH", "1")
	a.finishRailgunBuild(t.Context(), id, "op-1", 0, nil, a.clock())
	a.railgunWalletResult(walletbridge.Result{OperationID: "op-2", Status: walletbridge.StatusOK, Railgun: &walletbridge.RailgunResult{TxHash: testRailgunHash}})
	if v := newest(t, a, railgunT0); v.State != railgunStateWaitingWallet {
		t.Fatalf("state = %q, want waiting_wallet", v.State)
	}
}

func TestRailgunProgressWalletDeclined(t *testing.T) {
	a, _ := progressAPI(t)
	id := startOp(t, a, walletbridge.RailgunShield, "ETH", "0.1")
	a.finishRailgunBuild(t.Context(), id, "op-1", 0, nil, a.clock())
	a.railgunWalletResult(walletbridge.Result{OperationID: "op-1", Status: walletbridge.StatusRejected})
	v := newest(t, a, railgunT0)
	if v.State != railgunStateFailed || v.Code != "approval_declined" || v.EndedAtMs == 0 {
		t.Fatalf("view = %+v, want a declined, ended operation", v)
	}
}

func TestRailgunProgressBatchWithoutHashEnds(t *testing.T) {
	a, _ := progressAPI(t)
	id := startOp(t, a, walletbridge.RailgunShield, "USDC", "5")
	a.finishRailgunBuild(t.Context(), id, "op-1", 0, nil, a.clock())
	a.railgunWalletResult(walletbridge.Result{OperationID: "op-1", Status: walletbridge.StatusOK, Railgun: &walletbridge.RailgunResult{BatchCallID: "batch-1"}})
	if v := newest(t, a, railgunT0); v.State != railgunStateSent || v.EndedAtMs == 0 {
		t.Fatalf("view = %+v, want sent and no longer followed", v)
	}
}

func TestRailgunProgressBuildFailureKeepsCode(t *testing.T) {
	a, _ := progressAPI(t)
	id := startOp(t, a, walletbridge.RailgunTransfer, "WETH", "1")
	a.finishRailgunBuild(t.Context(), id, "", 0, NewError("railgun_proof_timeout", "took too long"), a.clock())
	if v := newest(t, a, railgunT0); v.State != railgunStateFailed || v.Code != "railgun_proof_timeout" {
		t.Fatalf("view = %+v, want failed with the API error code", v)
	}
	// A failed build no longer blocks the next one.
	startOp(t, a, walletbridge.RailgunTransfer, "WETH", "1")
}

// One proof and one wallet request at a time; a sent operation does not block the next.
func TestRailgunProgressBlocksOnlyWhileBuildingOrSigning(t *testing.T) {
	a, _ := progressAPI(t)
	ctx := t.Context()
	id := startOp(t, a, walletbridge.RailgunShield, "ETH", "0.1")
	if got, err := a.startRailgunOperation(ctx, testRailgunOwner, walletbridge.RailgunShield, "ETH", "0.1", a.clock()); got != "" || err != nil {
		t.Fatalf("start while building = %q, %v; want refused", got, err)
	}
	a.finishRailgunBuild(ctx, id, "op-1", 0, nil, a.clock())
	if got, _ := a.startRailgunOperation(ctx, testRailgunOwner, walletbridge.RailgunShield, "ETH", "0.1", a.clock()); got != "" {
		t.Fatal("a start while the wallet asks was accepted")
	}
	a.railgunWalletResult(walletbridge.Result{OperationID: "op-1", Status: walletbridge.StatusOK, Railgun: &walletbridge.RailgunResult{TxHash: testRailgunHash}})
	startOp(t, a, walletbridge.RailgunTransfer, "WETH", "1")
}

func TestFollowRailgunMinedThenChecked(t *testing.T) {
	a, _ := progressAPI(t)
	sentOp(t, a, walletbridge.RailgunShield, "op-1", testRailgunHash)
	f := &fakeRailgunWatch{now: railgunT0,
		receipts: []fakeReceipt{{}, {err: errors.New("rpc down")}, {mined: true, success: true, block: 42}},
		checks:   []bool{false, false, true}}
	a.followRailgun(t.Context(), testRailgunHash, f.watch())
	v := newest(t, a, f.now)
	if v.State != railgunStateDone || v.BlockNumber != 42 || v.EndedAtMs == 0 {
		t.Fatalf("view = %+v, want done at block 42", v)
	}
	if f.rCalls != 3 || f.cCalls != 3 {
		t.Fatalf("receipt calls %d, history checks %d; want 3 and 3", f.rCalls, f.cCalls)
	}
}

// The Proof of Innocence check reads the history only after an engine sync, and never
// while the user's own operation needs the engine.
func TestFollowRailgunCheckWaitsForTheUsersOperation(t *testing.T) {
	a, _ := progressAPI(t)
	sentOp(t, a, walletbridge.RailgunShield, "op-1", testRailgunHash)
	f := &fakeRailgunWatch{now: railgunT0, receipts: []fakeReceipt{{mined: true, success: true, block: 5}},
		checks: []bool{true}, busy: []bool{true, true, false}}
	a.followRailgun(t.Context(), testRailgunHash, f.watch())
	if f.cCalls != 1 || f.bCalls != 3 {
		t.Fatalf("history checks %d after %d busy checks; want 1 after 3", f.cCalls, f.bCalls)
	}
	if v := newest(t, a, f.now); v.State != railgunStateDone {
		t.Fatalf("view = %+v, want done", v)
	}
}

func TestFollowRailgunReverted(t *testing.T) {
	a, _ := progressAPI(t)
	sentOp(t, a, walletbridge.RailgunTransfer, "op-1", testRailgunHash)
	f := &fakeRailgunWatch{now: railgunT0, receipts: []fakeReceipt{{mined: true, success: false, block: 7}}, checks: []bool{true}}
	a.followRailgun(t.Context(), testRailgunHash, f.watch())
	if v := newest(t, a, f.now); v.State != railgunStateReverted || v.Code != "railgun_reverted" {
		t.Fatalf("view = %+v, want reverted", v)
	}
	if f.cCalls != 0 {
		t.Fatalf("history checked %d times after a revert, want 0", f.cCalls)
	}
}

func TestFollowRailgunNeverMinedGivesUp(t *testing.T) {
	a, _ := progressAPI(t)
	sentOp(t, a, walletbridge.RailgunShield, "op-1", testRailgunHash)
	f := &fakeRailgunWatch{now: railgunT0, receipts: []fakeReceipt{{}}, checks: []bool{false}}
	a.followRailgun(t.Context(), testRailgunHash, f.watch())
	v := newest(t, a, f.now)
	if v.State != railgunStateUnknown || v.Code != "railgun_not_mined" {
		t.Fatalf("view = %+v, want unknown after the mine limit", v)
	}
	if f.now.Sub(railgunT0) < railgunMineLimit {
		t.Fatalf("gave up after %s, before the %s limit", f.now.Sub(railgunT0), railgunMineLimit)
	}
}

func TestFollowRailgunPOINeverSeenStaysMined(t *testing.T) {
	a, _ := progressAPI(t)
	sentOp(t, a, walletbridge.RailgunShield, "op-1", testRailgunHash)
	f := &fakeRailgunWatch{now: railgunT0, receipts: []fakeReceipt{{mined: true, success: true, block: 9}}, checks: []bool{false}}
	a.followRailgun(t.Context(), testRailgunHash, f.watch())
	v := newest(t, a, f.now)
	if v.State != railgunStateMined || v.EndedAtMs == 0 {
		t.Fatalf("view = %+v, want mined and no longer followed", v)
	}
}

// A new operation never hides one still in flight: the older one's wallet result and
// watcher still count, and the panel lists both.
func TestRailgunNewOperationKeepsTheOneInFlight(t *testing.T) {
	a, _ := progressAPI(t)
	sentOp(t, a, walletbridge.RailgunShield, "op-1", testRailgunHash)
	id := startOp(t, a, walletbridge.RailgunTransfer, "WETH", "1")
	a.finishRailgunBuild(t.Context(), id, "op-2", 0, nil, a.clock())
	f := &fakeRailgunWatch{now: railgunT0, receipts: []fakeReceipt{{mined: true, success: true, block: 3}}, checks: []bool{true}}
	a.followRailgun(t.Context(), testRailgunHash, f.watch())
	ops := a.railgunOperations(t.Context(), testRailgunOwner, f.now)
	if len(ops) != 2 || ops[0].Kind != "transfer" || ops[0].State != railgunStateWaitingWallet || ops[1].State != railgunStateDone {
		t.Fatalf("panel = %+v, want the new transfer waiting and the shield done", ops)
	}
	a.railgunWalletResult(walletbridge.Result{OperationID: "op-2", Status: walletbridge.StatusOK, Railgun: &walletbridge.RailgunResult{TxHash: testRailgunHash2}})
	if _, ok := a.railgunFollowing(t.Context(), testRailgunHash2); !ok {
		t.Fatal("the second operation's hash is not followed")
	}
}

// The progress survives a restart: sent and mined operations are followed again from
// their stored times, and a build or wallet request that the restart cut short ends.
func TestRailgunProgressSurvivesARestart(t *testing.T) {
	a, clock := progressAPI(t)
	ctx := t.Context()
	sentOp(t, a, walletbridge.RailgunShield, "op-1", testRailgunHash)
	sentOp(t, a, walletbridge.RailgunShield, "op-2", testRailgunHash2)
	a.railgunMined(ctx, testRailgunHash2, true, 8, a.clock())
	waiting := startOp(t, a, walletbridge.RailgunTransfer, "WETH", "1")
	a.finishRailgunBuild(ctx, waiting, "op-3", 0, nil, a.clock())

	*clock = clock.Add(time.Minute)
	b := &API{store: a.store, now: a.now} // the next run, on the same database
	b.resumeRailgunOperations(ctx)
	ops := b.railgunOperations(ctx, testRailgunOwner, b.clock())
	if len(ops) != 3 || ops[0].State != railgunStateFailed || ops[0].Code != "app_restarted" || ops[0].EndedAtMs == 0 {
		t.Fatalf("panel after restart = %+v, want the cut-short request ended", ops)
	}
	if ops[1].State != railgunStateMined || ops[2].State != railgunStateSent || ops[1].EndedAtMs != 0 || ops[2].EndedAtMs != 0 {
		t.Fatalf("panel after restart = %+v, want the mined and sent ones still followed", ops)
	}
	// The mine limit counts from when the wallet sent it, not from the restart.
	f := &fakeRailgunWatch{now: railgunT0.Add(railgunMineLimit + time.Second), receipts: []fakeReceipt{{}}, checks: []bool{false}}
	b.followRailgun(ctx, testRailgunHash, f.watch())
	if f.rCalls != 1 {
		t.Fatalf("receipt calls after the limit = %d, want 1", f.rCalls)
	}
	if op, _ := b.store.RailgunOperationByTx(ctx, testRailgunHash); op.State != railgunStateUnknown {
		t.Fatalf("state = %q, want unknown", op.State)
	}
}

// A start that the restart cut short no longer blocks a new one.
func TestRailgunRestartUnblocksANewOperation(t *testing.T) {
	a, _ := progressAPI(t)
	startOp(t, a, walletbridge.RailgunShield, "ETH", "0.1")
	b := &API{store: a.store, now: a.now}
	b.resumeRailgunOperations(t.Context())
	startOp(t, b, walletbridge.RailgunShield, "ETH", "0.1")
}

// A wallet request that expires (or is canceled) sends no result, so the panel must not
// show "Ready to sign" forever.
func TestRailgunWalletRequestExpiryEndsTheOperation(t *testing.T) {
	a, clock := progressAPI(t)
	id := startOp(t, a, walletbridge.RailgunTransfer, "USDC", "1")
	a.finishRailgunBuild(t.Context(), id, "op-1", railgunT0.Add(15*time.Minute).UnixMilli(), nil, a.clock())
	if v := newest(t, a, railgunT0.Add(14*time.Minute)); v.State != railgunStateWaitingWallet {
		t.Fatalf("state before expiry = %q, want waiting_wallet", v.State)
	}
	v := newest(t, a, railgunT0.Add(16*time.Minute))
	if v.State != railgunStateFailed || v.Code != "operation_expired" || v.EndedAtMs == 0 {
		t.Fatalf("view after expiry = %+v, want an expired, ended operation", v)
	}
	// A result that arrives after expiry no longer changes it.
	*clock = railgunT0.Add(17 * time.Minute)
	a.railgunWalletResult(walletbridge.Result{OperationID: "op-1", Status: walletbridge.StatusOK, Railgun: &walletbridge.RailgunResult{TxHash: testRailgunHash}})
	if _, ok := a.railgunFollowing(t.Context(), testRailgunHash); ok {
		t.Fatal("a result after expiry started a watcher")
	}
}

func TestRailgunOutcomeExpires(t *testing.T) {
	a, _ := progressAPI(t)
	id := startOp(t, a, walletbridge.RailgunShield, "ETH", "0.1")
	a.finishRailgunBuild(t.Context(), id, "", 0, errors.New("boom"), a.clock())
	if newest(t, a, railgunT0.Add(railgunOutcomeKeep-time.Minute)) == nil {
		t.Fatal("outcome gone before the keep window")
	}
	if newest(t, a, railgunT0.Add(railgunOutcomeKeep+time.Minute)) != nil {
		t.Fatal("outcome kept after the keep window")
	}
}

func TestRailgunHistoryChecked(t *testing.T) {
	h := RailgunHistoryView{Items: []RailgunHistoryItemView{
		{TxID: "0xaaaa", Amounts: []RailgunHistoryAmountView{{Kind: "receive", POIValid: false}}},
		{TxID: testRailgunHash, Amounts: []RailgunHistoryAmountView{{Kind: "send"}, {Kind: "change", POIValid: true}}},
	}}
	if !railgunHistoryChecked(h, "0x1111111111111111111111111111111111111111111111111111111111111111") {
		t.Fatal("checked = false for a listed send with valid change")
	}
	if railgunHistoryChecked(h, "0xAAAA") {
		t.Fatal("checked = true for a receive without a valid Proof of Innocence")
	}
	if railgunHistoryChecked(h, "0xbbbb") {
		t.Fatal("checked = true for a transaction not in the history")
	}
}

// The app stops between "sent" and "mined". The next run follows the stored hash, and the
// operation reaches "mined".
func TestRailgunSentOperationReachesMinedAfterARestart(t *testing.T) {
	a, _ := progressAPI(t)
	sentOp(t, a, walletbridge.RailgunShield, "op-1", testRailgunHash)
	b := &API{store: a.store, now: a.now} // the next run, on the same database
	b.resumeRailgunOperations(t.Context())
	f := &fakeRailgunWatch{now: railgunT0.Add(time.Minute), receipts: []fakeReceipt{{}, {mined: true, success: true, block: 77}}, checks: []bool{false}}
	b.followRailgun(t.Context(), testRailgunHash, f.watch())
	op, err := b.store.RailgunOperationByTx(t.Context(), testRailgunHash)
	if err != nil || op.State != railgunStateMined || op.BlockNumber != 77 || op.MinedAtMs == 0 {
		t.Fatalf("after the restart: %+v, %v; want mined at block 77", op, err)
	}
}

// Diagnostics log lines name Railgun operations by their ID and never write raw wallet
// addresses or transaction hashes (TOB-31).
func TestDiagnosticsLogOmitsAddressesAndTxHashes(t *testing.T) {
	dir := t.TempDir()
	diag.mu.Lock()
	prev := diag.path
	diag.mu.Unlock()
	SetDiagnosticsDir(dir)
	t.Cleanup(func() {
		diag.mu.Lock()
		diag.path = prev
		diag.mu.Unlock()
	})

	a, _ := progressAPI(t)
	sentOp(t, a, walletbridge.RailgunShield, "op-diag", testRailgunHash)
	op, err := a.store.RailgunOperationByTx(t.Context(), testRailgunHash)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeRailgunWatch{now: railgunT0.Add(time.Minute), receipts: []fakeReceipt{{mined: true, success: true, block: 88}}, checks: []bool{true}}
	a.followRailgun(t.Context(), testRailgunHash, f.watch())

	raw, err := os.ReadFile(filepath.Join(dir, "diagnostics.log"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, op.ID) {
		t.Fatalf("diagnostics.log did not name operation ID %q:\n%s", op.ID, text)
	}
	hexLit := regexp.MustCompile(`(?i)0x[0-9a-f]{40,64}`)
	if m := hexLit.FindString(text); m != "" {
		t.Fatalf("diagnostics.log leaked hex address/hash %q:\n%s", m, text)
	}
}
