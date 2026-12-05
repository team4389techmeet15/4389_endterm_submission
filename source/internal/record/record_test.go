package record

import (
	"errors"
	"fmt"
	"math"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
)

func testAddr(last byte) core.Address {
	var a core.Address
	a[19] = last
	return a
}

func testPayment(t *testing.T, chainID core.ChainID, from, to core.Address) chain.Payment {
	t.Helper()
	amt, err := core.ParseUnits("200000000000000000")
	if err != nil {
		t.Fatal(err)
	}
	return chain.Payment{
		ChainID:  chainID,
		From:     from,
		To:       to,
		Asset:    "ETH",
		Amount:   amt,
		Decimals: 18,
	}
}

func testERC20Payment(t *testing.T, chainID core.ChainID, from, to, token core.Address) chain.Payment {
	t.Helper()
	amt, err := core.ParseUnits("32500000")
	if err != nil {
		t.Fatal(err)
	}
	return chain.Payment{
		ChainID:  chainID,
		From:     from,
		To:       to,
		Asset:    "USDC",
		Token:    token,
		Amount:   amt,
		Decimals: 6,
	}
}

func testRecord(t *testing.T, id string) Record {
	t.Helper()
	rec, err := New(Identity{
		ID:       id,
		PlanID:   "plan_1",
		ThreadID: "thread_1",
		TurnID:   "turn_1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestIdentityAndPaymentValidation(t *testing.T) {
	badIdentities := []Identity{
		{},
		{ID: "rec_1", PlanID: "p", ThreadID: "t"},
		{ID: "rec_1", PlanID: "p", ThreadID: "t", TurnID: "u", DependsOn: "rec_1", StepIndex: 1},
		{ID: "rec_1", PlanID: "p", ThreadID: "t", TurnID: "u", DependsOn: "rec_0", StepIndex: 0},
	}
	for i, id := range badIdentities {
		if _, err := New(id); !errors.Is(err, ErrInvalidRecord) {
			t.Errorf("case %d: got %v, want ErrInvalidRecord", i, err)
		}
	}

	// Mainnet (chain 1) and self-transfer payments must be refused.
	rec := testRecord(t, "rec_mainnet")
	mainnetPay := testPayment(t, core.Mainnet, testAddr(1), testAddr(2))
	if _, err := rec.Propose(mainnetPay); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("mainnet payment accepted: %v", err)
	}
	selfPay := testPayment(t, core.Sepolia, testAddr(1), testAddr(1))
	if _, err := rec.Propose(selfPay); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("self transfer accepted: %v", err)
	}
	// ERC-20 without token address or ETH with token address must be refused.
	badToken := testERC20Payment(t, core.Sepolia, testAddr(1), testAddr(2), core.Address{})
	if _, err := rec.Propose(badToken); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("ERC-20 without token accepted: %v", err)
	}
	ethWithToken := testPayment(t, core.Sepolia, testAddr(1), testAddr(2))
	ethWithToken.Token = testAddr(9)
	if _, err := rec.Propose(ethWithToken); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("ETH with token accepted: %v", err)
	}
}

func TestChoiceRevisionMonotonicityAndOverflow(t *testing.T) {
	rec := testRecord(t, "rec_rev")
	waiting, err := rec.WaitFor(NeedsChoice)
	if err != nil {
		t.Fatal(err)
	}
	pay := testPayment(t, core.Sepolia, testAddr(1), testAddr(2))
	hash := [32]byte{1}
	if _, err := waiting.Ready(pay, hash); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("prepared while waiting for choice: %v", err)
	}
	revised, err := waiting.Revise()
	if err != nil {
		t.Fatal(err)
	}
	if revised.Snapshot().State != Created || revised.Snapshot().Revision != 2 || revised.Snapshot().PayloadHash != ([32]byte{}) {
		t.Fatalf("unexpected revised snapshot: %+v", revised.Snapshot())
	}
	if !Follows(waiting.Snapshot(), revised.Snapshot()) {
		t.Fatal("Follows rejected valid revision increment")
	}
	// Regression or skipping revisions must fail Follows.
	skipped := revised.Snapshot()
	skipped.Revision = 3
	if Follows(waiting.Snapshot(), skipped) {
		t.Fatal("Follows accepted skipped revision")
	}
	if Follows(revised.Snapshot(), waiting.Snapshot()) {
		t.Fatal("Follows accepted backward revision")
	}

	// Overflow at math.MaxUint64.
	maxSnap := rec.Snapshot()
	maxSnap.Revision = math.MaxUint64
	maxRec, err := Restore(maxSnap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := maxRec.Revise(); !errors.Is(err, ErrRevisionOverflow) {
		t.Fatalf("overflow err = %v, want ErrRevisionOverflow", err)
	}

	// Snapshot immutability check.
	prepared, err := revised.Ready(pay, hash)
	if err != nil {
		t.Fatal(err)
	}
	cp := prepared.Snapshot()
	cp.State = Cancelled
	if prepared.Snapshot().State != ReadyForReview {
		t.Fatal("editing snapshot copy mutated record")
	}
}

func TestDiscardDT40(t *testing.T) {
	pay := testPayment(t, core.Sepolia, testAddr(1), testAddr(2))
	hash := [32]byte{0xaa}

	// 1. Waiting manual ready_for_review record can be discarded (clears batch ID).
	rec := testRecord(t, "rec_discard_ok")
	ready, err := rec.Ready(pay, hash)
	if err != nil {
		t.Fatal(err)
	}
	batched, err := ready.AttachBatch("batch_1")
	if err != nil {
		t.Fatal(err)
	}
	discarded, err := batched.Discard()
	if err != nil {
		t.Fatalf("Discard failed on waiting manual record: %v", err)
	}
	if discarded.Snapshot().State != Cancelled || discarded.Snapshot().BatchID != "" {
		t.Fatalf("unexpected discarded snapshot: %+v", discarded.Snapshot())
	}
	if !Follows(batched.Snapshot(), discarded.Snapshot()) {
		t.Fatal("Follows rejected Discard transition")
	}

	// 2. Grant-paid record must be refused with ErrNotWaiting.
	delegated, err := testRecord(t, "rec_grant").ReadyDelegated(pay, hash, "grant_123")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := delegated.Discard(); !errors.Is(err, ErrNotWaiting) {
		t.Fatalf("Discard(delegated) = %v, want ErrNotWaiting", err)
	}

	// 3. Record whose wallet dispatch already started must be refused with ErrNotWaiting.
	dispatched, err := ready.MarkDispatchStarted()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dispatched.Discard(); !errors.Is(err, ErrNotWaiting) {
		t.Fatalf("Discard(dispatched) = %v, want ErrNotWaiting", err)
	}
	// Already dispatched record also cannot be revised.
	if _, err := dispatched.Revise(); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Revise(dispatched) = %v, want ErrInvalidTransition", err)
	}

	// 4. Non-ready_for_review states refused with ErrNotWaiting.
	if _, err := rec.Discard(); !errors.Is(err, ErrNotWaiting) {
		t.Fatalf("Discard(created) = %v, want ErrNotWaiting", err)
	}
	proposed, _ := rec.Propose(pay)
	if _, err := proposed.Discard(); !errors.Is(err, ErrNotWaiting) {
		t.Fatalf("Discard(proposed) = %v, want ErrNotWaiting", err)
	}
	submitted, err := ready.Submit([32]byte{0xbb})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := submitted.Discard(); !errors.Is(err, ErrNotWaiting) {
		t.Fatalf("Discard(submitted) = %v, want ErrNotWaiting", err)
	}
	if _, err := discarded.Discard(); !errors.Is(err, ErrNotWaiting) {
		t.Fatalf("Discard(cancelled) = %v, want ErrNotWaiting", err)
	}
}

func TestBatchEligible(t *testing.T) {
	sender := testAddr(1)
	makeReady := func(i int, chainID core.ChainID, from, to core.Address) Record {
		t.Helper()
		rec := testRecord(t, fmt.Sprintf("rec_%d", i))
		pay := testPayment(t, chainID, from, to)
		var h [32]byte
		h[0] = byte(i + 1)
		ready, err := rec.Ready(pay, h)
		if err != nil {
			t.Fatal(err)
		}
		return ready
	}

	// Valid: 2 records and 10 records.
	two := []Record{
		makeReady(1, core.Sepolia, sender, testAddr(2)),
		makeReady(2, core.Sepolia, sender, testAddr(3)),
	}
	if err := BatchEligible(two); err != nil {
		t.Fatalf("BatchEligible(2): %v", err)
	}

	ten := make([]Record, 10)
	for i := range ten {
		ten[i] = makeReady(i+1, core.Anvil, sender, testAddr(byte(10+i)))
	}
	if err := BatchEligible(ten); err != nil {
		t.Fatalf("BatchEligible(10): %v", err)
	}

	// Invalid sizes: 0, 1, 11.
	if err := BatchEligible(nil); !errors.Is(err, ErrNotBatchEligible) {
		t.Fatalf("BatchEligible(0) = %v, want ErrNotBatchEligible", err)
	}
	if err := BatchEligible(two[:1]); !errors.Is(err, ErrNotBatchEligible) {
		t.Fatalf("BatchEligible(1) = %v, want ErrNotBatchEligible", err)
	}
	eleven := append(append([]Record(nil), ten...), makeReady(11, core.Anvil, sender, testAddr(30)))
	if err := BatchEligible(eleven); !errors.Is(err, ErrNotBatchEligible) {
		t.Fatalf("BatchEligible(11) = %v, want ErrNotBatchEligible", err)
	}

	// Duplicate IDs rejected.
	dup := []Record{two[0], two[0]}
	if err := BatchEligible(dup); !errors.Is(err, ErrNotBatchEligible) {
		t.Fatalf("BatchEligible(duplicate ID) = %v, want ErrNotBatchEligible", err)
	}

	// Mismatched sender rejected.
	diffSender := []Record{two[0], makeReady(3, core.Sepolia, testAddr(99), testAddr(4))}
	if err := BatchEligible(diffSender); !errors.Is(err, ErrNotBatchEligible) {
		t.Fatalf("BatchEligible(diff sender) = %v, want ErrNotBatchEligible", err)
	}

	// Mismatched chain rejected.
	diffChain := []Record{two[0], makeReady(3, core.Anvil, sender, testAddr(4))}
	if err := BatchEligible(diffChain); !errors.Is(err, ErrNotBatchEligible) {
		t.Fatalf("BatchEligible(diff chain) = %v, want ErrNotBatchEligible", err)
	}

	// Grant-paid record rejected.
	grantRec, err := testRecord(t, "rec_grant_batch").ReadyDelegated(
		testPayment(t, core.Sepolia, sender, testAddr(5)), [32]byte{5}, "grant_1",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := BatchEligible([]Record{two[0], grantRec}); !errors.Is(err, ErrNotBatchEligible) {
		t.Fatalf("BatchEligible(grant) = %v, want ErrNotBatchEligible", err)
	}

	// Dispatched record rejected.
	dispatched, _ := two[1].MarkDispatchStarted()
	if err := BatchEligible([]Record{two[0], dispatched}); !errors.Is(err, ErrNotBatchEligible) {
		t.Fatalf("BatchEligible(dispatched) = %v, want ErrNotBatchEligible", err)
	}

	// Non-ready_for_review record rejected.
	proposed, _ := testRecord(t, "rec_prop").Propose(testPayment(t, core.Sepolia, sender, testAddr(6)))
	if err := BatchEligible([]Record{two[0], proposed}); !errors.Is(err, ErrNotBatchEligible) {
		t.Fatalf("BatchEligible(proposed) = %v, want ErrNotBatchEligible", err)
	}
}

func TestExecutionAndSettlementStateMachine(t *testing.T) {
	pay := testPayment(t, core.Sepolia, testAddr(1), testAddr(2))
	payloadHash := [32]byte{0x11}
	tx1 := [32]byte{0x22}
	tx2 := [32]byte{0x33}

	rec := testRecord(t, "rec_exec")
	prop, err := rec.Propose(pay)
	if err != nil {
		t.Fatal(err)
	}
	ready, err := prop.Ready(pay, payloadHash)
	if err != nil {
		t.Fatal(err)
	}
	dispatched, err := ready.MarkDispatchStarted()
	if err != nil {
		t.Fatal(err)
	}
	if !Follows(ready.Snapshot(), dispatched.Snapshot()) {
		t.Fatal("Follows rejected MarkDispatchStarted")
	}

	submitted, err := dispatched.Submit(tx1)
	if err != nil {
		t.Fatal(err)
	}
	if !Follows(dispatched.Snapshot(), submitted.Snapshot()) {
		t.Fatal("Follows rejected Submit")
	}

	// Unbind (notTheApprovals) returns Submitted -> ReadyForReview with DispatchStarted=true.
	unbound, err := submitted.Unbind()
	if err != nil {
		t.Fatal(err)
	}
	if unbound.Snapshot().State != ReadyForReview || !unbound.Snapshot().DispatchStarted || unbound.Snapshot().TxHash != ([32]byte{}) {
		t.Fatalf("unexpected unbound state: %+v", unbound.Snapshot())
	}
	if !Follows(submitted.Snapshot(), unbound.Snapshot()) {
		t.Fatal("Follows rejected Unbind")
	}

	// Re-submit with genuine tx1, then speed-up rebind to tx2.
	submitted, err = unbound.Submit(tx1)
	if err != nil {
		t.Fatal(err)
	}
	spedUp, err := submitted.Track(Submitted, tx2)
	if err != nil {
		t.Fatal(err)
	}
	if spedUp.Snapshot().TxHash != tx2 || !Follows(submitted.Snapshot(), spedUp.Snapshot()) {
		t.Fatal("speed-up rebind failed")
	}

	// Include -> Confirm -> Reorg back to Submitted -> Include -> Confirm -> Final.
	included, err := spedUp.Track(Included, tx2)
	if err != nil {
		t.Fatal(err)
	}
	confirmed, err := included.Track(Confirmed, tx2)
	if err != nil {
		t.Fatal(err)
	}
	// Confirmed cannot regress directly to Included.
	if _, err := confirmed.Track(Included, tx2); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Confirmed -> Included accepted: %v", err)
	}
	// Verified reorg moves Confirmed -> Submitted (same tx hash).
	reorged, err := confirmed.Track(Submitted, tx2)
	if err != nil {
		t.Fatal(err)
	}
	if !Follows(confirmed.Snapshot(), reorged.Snapshot()) {
		t.Fatal("Follows rejected verified reorg")
	}
	finalRec, err := confirmed.Track(Final, tx2)
	if err != nil {
		t.Fatal(err)
	}
	if !Follows(confirmed.Snapshot(), finalRec.Snapshot()) {
		t.Fatal("Follows rejected Confirmed -> Final")
	}
	// Final is strictly terminal.
	if _, err := finalRec.Track(Submitted, tx2); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Final allowed transition: %v", err)
	}
	if _, err := finalRec.Revise(); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Final allowed Revise: %v", err)
	}

	// Dropped & Replaced revive paths (P-03b).
	dropped, err := submitted.Drop()
	if err != nil {
		t.Fatal(err)
	}
	revived, err := dropped.Revive(tx1)
	if err != nil {
		t.Fatal(err)
	}
	if revived.Snapshot().State != Submitted || !Follows(dropped.Snapshot(), revived.Snapshot()) {
		t.Fatal("Dropped revive failed")
	}
	replaced, err := submitted.Track(Replaced, tx2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := replaced.Revive(tx1); !errors.Is(err, ErrInvalidTransition) {
		t.Fatal("Replaced revived with wrong hash")
	}
	revivedRep, err := replaced.Revive(tx2)
	if err != nil || !Follows(replaced.Snapshot(), revivedRep.Snapshot()) {
		t.Fatalf("Replaced revive failed: %v", err)
	}

	// Reverted is terminal.
	reverted, err := included.Track(Reverted, tx2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reverted.Track(Final, tx2); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Reverted allowed transition: %v", err)
	}

	// Closed-tab drop directly from dispatched ReadyForReview (no hash yet).
	droppedNoHash, err := dispatched.Drop()
	if err != nil || droppedNoHash.Snapshot().TxHash != ([32]byte{}) {
		t.Fatalf("closed-tab drop failed: %+v, %v", droppedNoHash.Snapshot(), err)
	}
	if !Follows(dispatched.Snapshot(), droppedNoHash.Snapshot()) {
		t.Fatal("Follows rejected closed-tab drop")
	}
}

func TestRestoreRejectsCorruptSnapshots(t *testing.T) {
	pay := testPayment(t, core.Sepolia, testAddr(1), testAddr(2))
	base := testRecord(t, "rec_restore").Snapshot()

	corrupt := []Snapshot{
		func() Snapshot { s := base; s.Revision = 0; return s }(),
		func() Snapshot { s := base; s.State = State("bogus"); return s }(),
		func() Snapshot { s := base; s.State = Created; s.Payment = pay; return s }(),
		func() Snapshot {
			s := base
			s.State = ReadyForReview
			s.Payment = pay
			s.PayloadHash = [32]byte{1}
			return s
		}(), // missing Mode
		func() Snapshot {
			s := base
			s.State = ReadyForReview
			s.Mode = ModeSign
			s.GrantID = "grant_1"
			s.Payment = pay
			s.PayloadHash = [32]byte{1}
			return s
		}(), // sign mode with grant ID
		func() Snapshot {
			s := base
			s.State = ReadyForReview
			s.Mode = ModeDelegated
			s.Payment = pay
			s.PayloadHash = [32]byte{1}
			return s
		}(), // delegated mode without grant ID
		func() Snapshot {
			s := base
			s.State = Submitted
			s.Mode = ModeSign
			s.DispatchStarted = true
			s.Payment = pay
			s.PayloadHash = [32]byte{1}
			return s
		}(), // submitted without tx hash
		func() Snapshot {
			s := base
			s.State = Final
			s.Mode = ModeSign
			s.DispatchStarted = false
			s.Payment = pay
			s.PayloadHash = [32]byte{1}
			s.TxHash = [32]byte{2}
			return s
		}(), // final without dispatch started
	}
	for i, s := range corrupt {
		if _, err := Restore(s); !errors.Is(err, ErrInvalidRecord) {
			t.Errorf("corrupt snapshot %d accepted: %v", i, err)
		}
	}
}

func TestCancelDispatchAndRevive(t *testing.T) {
	r, err := New(Identity{ID: "rec_1", PlanID: "plan_1", ThreadID: "thread_1", TurnID: "turn_1"})
	if err != nil {
		t.Fatal(err)
	}
	pay := chain.Payment{ChainID: core.Sepolia, From: core.Address{1}, To: core.Address{2}, Asset: "ETH", Amount: core.UnitsFromUint64(5), Decimals: 18}
	if r, err = r.Ready(pay, [32]byte{0x11}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CancelDispatch(); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("cancelled a record whose dispatch never started: %v", err)
	}
	if _, err := r.Revive([32]byte{0xaa}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("revived a ready record: %v", err)
	}
	started, err := r.MarkDispatchStarted()
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := started.CancelDispatch()
	if err != nil {
		t.Fatal(err)
	}
	if s := cancelled.Snapshot(); s.State != Cancelled || !s.DispatchStarted || s.TxHash != ([32]byte{}) {
		t.Fatalf("cancelled = %+v", s)
	}
	if _, err := Restore(cancelled.Snapshot()); err != nil {
		t.Fatal(err)
	}
	if !Follows(started.Snapshot(), cancelled.Snapshot()) {
		t.Fatal("ready with a started dispatch to cancelled is not a permitted step")
	}
	if _, err := cancelled.Revive([32]byte{}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("revived without a hash: %v", err)
	}
	revived, err := cancelled.Revive([32]byte{0xaa})
	if err != nil {
		t.Fatal(err)
	}
	if s := revived.Snapshot(); s.State != Submitted || s.TxHash != ([32]byte{0xaa}) {
		t.Fatalf("revived = %+v", s)
	}
	if !Follows(cancelled.Snapshot(), revived.Snapshot()) {
		t.Fatal("cancelled to submitted is not a permitted step")
	}
	discarded, err := r.Discard()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := discarded.Revive([32]byte{0xaa}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("revived a record that was never dispatched: %v", err)
	}
}
