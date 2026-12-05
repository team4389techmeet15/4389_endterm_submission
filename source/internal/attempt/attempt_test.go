package attempt

import (
	"errors"
	"testing"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
	"accesslayer/internal/permission"
	"accesslayer/internal/record"
)

func testAddr(last byte) core.Address {
	var a core.Address
	a[19] = last
	return a
}

func testUnits(t *testing.T, v string) core.Units {
	t.Helper()
	u, err := core.ParseUnits(v)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func testQuote(t *testing.T) FeeQuote {
	t.Helper()
	return FeeQuote{
		GasLimit:    21000,
		MaxFee:      testUnits(t, "30000000000"),
		PriorityFee: testUnits(t, "1000000000"),
	}
}

func preparedManual(t *testing.T) (record.Record, permission.Decision) {
	t.Helper()
	rec, err := record.New(record.Identity{
		ID: "rec_1", PlanID: "plan_1", ThreadID: "thread_1", TurnID: "turn_1",
	})
	if err != nil {
		t.Fatal(err)
	}
	pay := chain.Payment{
		ChainID: core.Sepolia, From: testAddr(1), To: testAddr(2),
		Asset: "ETH", Amount: testUnits(t, "100000000000000000"), Decimals: 18,
	}
	rec, err = rec.Ready(pay, [32]byte{0x11})
	if err != nil {
		t.Fatal(err)
	}
	dec := permission.Decision{
		Outcome: permission.NeedsWalletApproval,
		Binding: permission.Binding{
			RecordID:    "rec_1",
			Revision:    1,
			PayloadHash: [32]byte{0x11},
			RiskHash:    [32]byte{0x22},
			Mode:        permission.Manual,
			Payment:     pay,
		},
	}
	return rec, dec
}

func TestAttemptBindingsAndNullableBatchID(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	rec, dec := preparedManual(t)

	att, err := New("att_1", rec, dec, testQuote(t), now)
	if err != nil {
		t.Fatalf("New manual: %v", err)
	}
	if att.Snapshot().BatchID != nil {
		t.Fatalf("single manual attempt must have nil BatchID, got %v", *att.Snapshot().BatchID)
	}

	// Mutating revision, payload hash, risk hash, outcome, or adding batch ID must fail.
	badRev := dec
	badRev.Binding.Revision++
	if _, err := New("att_bad", rec, badRev, testQuote(t), now); !errors.Is(err, ErrInvalidAttempt) {
		t.Fatalf("changed revision accepted: %v", err)
	}
	badRisk := dec
	badRisk.Binding.RiskHash = [32]byte{}
	if _, err := New("att_bad", rec, badRisk, testQuote(t), now); !errors.Is(err, ErrInvalidAttempt) {
		t.Fatalf("zero risk hash accepted: %v", err)
	}
	denied := dec
	denied.Outcome = permission.Denied
	denied.Reason = permission.RiskUnconfirmed
	if _, err := New("att_bad", rec, denied, testQuote(t), now); !errors.Is(err, ErrInvalidAttempt) {
		t.Fatalf("denied decision accepted: %v", err)
	}

	// ManualBatch attempt holds non-nil BatchID and deep-copies it in Snapshot().
	batchedRec, err := rec.AttachBatch("batch_77")
	if err != nil {
		t.Fatal(err)
	}
	batchDec := permission.Decision{
		Outcome: permission.NeedsBatchApproval,
		Binding: permission.Binding{
			RecordID:    "rec_1",
			Revision:    1,
			PayloadHash: [32]byte{0x99}, // batch payload hash
			RiskHash:    [32]byte{0x88},
			Mode:        permission.ManualBatch,
			BatchID:     "batch_77",
			Payment:     rec.Snapshot().Payment,
		},
	}
	bAtt, err := New("att_batch_1", batchedRec, batchDec, testQuote(t), now)
	if err != nil {
		t.Fatalf("New manual batch: %v", err)
	}
	snap := bAtt.Snapshot()
	if snap.BatchID == nil || *snap.BatchID != "batch_77" {
		t.Fatalf("BatchID = %v, want batch_77", snap.BatchID)
	}
	*snap.BatchID = "tampered"
	if *bAtt.Snapshot().BatchID != "batch_77" {
		t.Fatal("mutating Snapshot().BatchID mutated Attempt")
	}

	// Delegated attempt requires delegated record and BeginBroadcast (not BeginWallet).
	delRecBase, _ := record.New(record.Identity{
		ID: "rec_del", PlanID: "plan_1", ThreadID: "thread_1", TurnID: "turn_1",
	})
	delRec, err := delRecBase.ReadyDelegated(rec.Snapshot().Payment, [32]byte{0x33}, "grant_1")
	if err != nil {
		t.Fatal(err)
	}
	delDec := permission.Decision{
		Outcome: permission.GrantEligible,
		Binding: permission.Binding{
			RecordID:    "rec_del",
			Revision:    1,
			PayloadHash: [32]byte{0x33},
			RiskHash:    [32]byte{0x44},
			Mode:        permission.Delegated,
			Payment:     rec.Snapshot().Payment,
		},
	}
	dAtt, err := New("att_del", delRec, delDec, testQuote(t), now)
	if err != nil {
		t.Fatalf("New delegated: %v", err)
	}
	if _, err := dAtt.BeginWallet(); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Delegated allowed BeginWallet: %v", err)
	}
	if _, err := dAtt.BeginBroadcast([32]byte{0xaa}); err != nil {
		t.Fatalf("Delegated BeginBroadcast failed: %v", err)
	}
}

func TestStalenessTwoMinuteWindow(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	rec, dec := preparedManual(t)
	att, err := New("att_stale", rec, dec, testQuote(t), now)
	if err != nil {
		t.Fatal(err)
	}

	if att.IsStale(now) {
		t.Fatal("fresh attempt reported stale")
	}
	if att.IsStale(now.Add(2 * time.Minute)) {
		t.Fatal("attempt at exact 2m boundary reported stale")
	}
	if !att.IsStale(now.Add(2*time.Minute + time.Second)) {
		t.Fatal("attempt at 2m+1s not reported stale")
	}
	if !att.IsStale(now.Add(-time.Second)) {
		t.Fatal("backward clock not reported stale")
	}
	if !att.IsStale(time.Time{}) {
		t.Fatal("zero clock not reported stale")
	}

	// Dispatching is still subject to staleness; Submitted and terminal states are not.
	disp, err := att.BeginWallet()
	if err != nil {
		t.Fatal(err)
	}
	if !disp.IsStale(now.Add(3 * time.Minute)) {
		t.Fatal("stale Dispatching attempt not reported stale")
	}
	sub, err := disp.MarkSubmitted([32]byte{0x55})
	if err != nil {
		t.Fatal(err)
	}
	if sub.IsStale(now.Add(10 * time.Minute)) {
		t.Fatal("Submitted attempt reported stale")
	}
	canc, err := att.Cancel()
	if err != nil {
		t.Fatal(err)
	}
	if canc.IsStale(now.Add(10 * time.Minute)) {
		t.Fatal("Cancelled attempt reported stale")
	}
}

func TestQuotedVsSignedFeesAndFeeEdited(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	rec, dec := preparedManual(t)
	quote := testQuote(t)
	att, _ := New("att_fee", rec, dec, quote, now)
	if _, err := att.RecordSignedFees(SignedFees{GasLimit: 21000}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("RecordSignedFees on Created accepted: %v", err)
	}

	disp, _ := att.BeginWallet()
	sub, _ := disp.MarkSubmitted([32]byte{0x77})

	// Exact match -> FeeEdited == false.
	exact, err := sub.RecordSignedFees(SignedFees{
		GasLimit:     quote.GasLimit,
		FeeCap:       quote.MaxFee,
		TipCap:       quote.PriorityFee,
		ActualFeeWei: testUnits(t, "420000000000000"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if exact.Snapshot().FeeEdited {
		t.Fatal("exact quoted fee marked FeeEdited=true")
	}
	if exact.Snapshot().ActualFeeWei != testUnits(t, "420000000000000") {
		t.Fatalf("ActualFeeWei = %s", exact.Snapshot().ActualFeeWei)
	}

	// User edits max fee higher in MetaMask -> FeeEdited == true and settles cleanly!
	edited, err := sub.RecordSignedFees(SignedFees{
		GasLimit:     25000,
		FeeCap:       testUnits(t, "60000000000"),
		TipCap:       testUnits(t, "2000000000"),
		ActualFeeWei: testUnits(t, "900000000000000"),
	})
	if err != nil {
		t.Fatal(err)
	}
	s := edited.Snapshot()
	if !s.FeeEdited || s.SignedGasLimit != 25000 || s.SignedFeeCap != testUnits(t, "60000000000") ||
		s.SignedTipCap != testUnits(t, "2000000000") || s.ActualFeeWei != testUnits(t, "900000000000000") {
		t.Fatalf("unexpected edited fee snapshot: %+v", s)
	}

	// Zero priority fee when quoted priority fee > 0 -> FeeEdited == true.
	zeroTip, err := sub.RecordSignedFees(SignedFees{
		GasLimit: quote.GasLimit,
		FeeCap:   quote.MaxFee,
		TipCap:   core.ZeroUnits(),
	})
	if err != nil || !zeroTip.Snapshot().FeeEdited {
		t.Fatalf("zero tip edit not detected: %+v, %v", zeroTip.Snapshot(), err)
	}
}

func TestStateMachineTransitionsRebindReviveAndFollows(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	rec, dec := preparedManual(t)
	tx1 := [32]byte{0x01}
	tx2 := [32]byte{0x02}

	created, _ := New("att_sm", rec, dec, testQuote(t), now)
	if _, err := created.MarkSubmitted(tx1); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("submitted before dispatch: %v", err)
	}

	// NotSent path.
	disp, _ := created.BeginWallet()
	notSent, err := disp.MarkNotSent()
	if err != nil || notSent.Snapshot().State != NotSent || !Follows(disp.Snapshot(), notSent.Snapshot()) {
		t.Fatalf("NotSent failed: %+v, %v", notSent.Snapshot(), err)
	}

	// Unknown -> RememberWalletHash -> Submitted -> Rebind (speed-up) -> Included -> Confirmed -> Final.
	unk, err := disp.RememberWalletHash(tx1)
	if err != nil || !Follows(disp.Snapshot(), unk.Snapshot()) {
		t.Fatalf("RememberWalletHash failed: %v", err)
	}
	sub, err := unk.MarkSubmitted(tx1)
	if err != nil || !Follows(unk.Snapshot(), sub.Snapshot()) {
		t.Fatalf("MarkSubmitted failed: %v", err)
	}
	rebound, err := sub.Rebind(tx2, 7)
	if err != nil || rebound.Snapshot().TxHash != tx2 || *rebound.Snapshot().Nonce != 7 {
		t.Fatalf("Rebind failed: %+v, %v", rebound.Snapshot(), err)
	}
	if !Follows(sub.Snapshot(), rebound.Snapshot()) {
		t.Fatal("Follows rejected Rebind")
	}
	// Rebind at a different nonce must fail.
	if _, err := rebound.Rebind([32]byte{0x03}, 8); !errors.Is(err, ErrInvalidAttempt) {
		t.Fatalf("Rebind at different nonce accepted: %v", err)
	}

	inc, err := rebound.Track(Included, tx2)
	if err != nil || !Follows(rebound.Snapshot(), inc.Snapshot()) {
		t.Fatalf("Track Included failed: %v", err)
	}
	conf, err := inc.Track(Confirmed, tx2)
	if err != nil || !Follows(inc.Snapshot(), conf.Snapshot()) {
		t.Fatalf("Track Confirmed failed: %v", err)
	}
	// Confirmed cannot regress to Included.
	if _, err := conf.Track(Included, tx2); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Confirmed regressed to Included: %v", err)
	}
	// Confirmed can reorg back to Submitted.
	reorged, err := conf.Track(Submitted, tx2)
	if err != nil || !Follows(conf.Snapshot(), reorged.Snapshot()) {
		t.Fatalf("Confirmed reorg to Submitted failed: %v", err)
	}
	fin, err := conf.Track(Final, tx2)
	if err != nil || !Follows(conf.Snapshot(), fin.Snapshot()) {
		t.Fatalf("Track Final failed: %v", err)
	}
	if fin.Tracking() {
		t.Fatal("Final reported Tracking() == true")
	}
	if _, err := fin.Track(Submitted, tx2); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Final allowed Track: %v", err)
	}

	// Dropped & Replaced revive paths.
	dropped, err := sub.Track(Dropped, tx1)
	if err != nil {
		t.Fatal(err)
	}
	revived, err := dropped.Revive(tx1)
	if err != nil || !Follows(dropped.Snapshot(), revived.Snapshot()) {
		t.Fatalf("Dropped Revive failed: %v", err)
	}
	replaced, err := sub.Track(Replaced, tx2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := replaced.Revive(tx1); !errors.Is(err, ErrInvalidTransition) {
		t.Fatal("Replaced revived wrong hash")
	}
	revivedRep, err := replaced.Revive(tx2)
	if err != nil || !Follows(replaced.Snapshot(), revivedRep.Snapshot()) {
		t.Fatalf("Replaced Revive failed: %v", err)
	}

	// Reverted is terminal.
	reverted, err := inc.Track(Reverted, tx2)
	if err != nil || reverted.Tracking() {
		t.Fatalf("Reverted failed: %+v, %v", reverted.Snapshot(), err)
	}
}

func TestRestoreRejectsInvalidSnapshots(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	bid := "batch_1"
	validBase := Snapshot{
		ID:          "att_1",
		RecordID:    "rec_1",
		Revision:    1,
		PayloadHash: [32]byte{1},
		RiskHash:    [32]byte{2},
		Mode:        permission.Manual,
		State:       Created,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if _, err := Restore(validBase); err != nil {
		t.Fatalf("Restore valid base: %v", err)
	}

	corrupt := []Snapshot{
		func() Snapshot { s := validBase; s.BatchID = &bid; return s }(),                // non-nil BatchID on Manual
		func() Snapshot { s := validBase; s.Mode = permission.ManualBatch; return s }(), // nil BatchID on ManualBatch
		func() Snapshot { s := validBase; s.State = Submitted; return s }(),             // missing TxHash
		func() Snapshot { s := validBase; s.State = Created; s.TxHash = [32]byte{1}; return s }(),
		func() Snapshot { s := validBase; s.State = Dispatching; s.TxHash = [32]byte{1}; return s }(),        // manual dispatching with hash
		func() Snapshot { s := validBase; s.Mode = permission.Delegated; s.State = Dispatching; return s }(), // delegated dispatching without hash
		func() Snapshot { s := validBase; s.Mode = permission.Delegated; s.State = NotSent; return s }(),
		func() Snapshot { s := validBase; s.UpdatedAt = now.Add(-time.Second); return s }(),
		func() Snapshot { s := validBase; s.CreatedAt = time.Time{}; return s }(),
	}
	for i, s := range corrupt {
		if _, err := Restore(s); !errors.Is(err, ErrInvalidAttempt) {
			t.Errorf("corrupt snapshot %d accepted: %v", i, err)
		}
	}
}

func TestNotSentRevivesOnlyWithAHash(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	rec, dec := preparedManual(t)
	att, err := New("att_1", rec, dec, testQuote(t), now)
	if err != nil {
		t.Fatal(err)
	}
	if att, err = att.BeginWallet(); err != nil {
		t.Fatal(err)
	}
	notSent, err := att.MarkNotSent()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := notSent.Revive([32]byte{}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("revive without a hash: %v", err)
	}
	revived, err := notSent.Revive([32]byte{0xaa})
	if err != nil {
		t.Fatal(err)
	}
	if s := revived.Snapshot(); s.State != Submitted || s.TxHash != ([32]byte{0xaa}) || !revived.Tracking() {
		t.Fatalf("revived = %+v", s)
	}
	if !Follows(notSent.Snapshot(), revived.Snapshot()) {
		t.Fatal("not_sent to submitted is not a permitted step")
	}
	if notSent.Tracking() {
		t.Fatal("a not_sent attempt must leave the active nonce index")
	}
	created, err := New("att_2", rec, dec, testQuote(t), now)
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := created.Cancel()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cancelled.Revive([32]byte{0xaa}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("an attempt cancelled before dispatch revived: %v", err)
	}
}

func TestReplacementIsCopiedAndChecked(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	rec, dec := preparedManual(t)
	att, err := New("att_1", rec, dec, testQuote(t), now)
	if err != nil {
		t.Fatal(err)
	}
	if att, err = att.BeginWallet(); err != nil {
		t.Fatal(err)
	}
	if att, err = att.MarkSubmitted([32]byte{0xaa}); err != nil {
		t.Fatal(err)
	}
	s := att.Snapshot()
	s.Replacement = &Replacement{Kind: "sped_up", Hash: [32]byte{0xaa}}
	restored, err := Restore(s)
	if err != nil {
		t.Fatal(err)
	}
	copied := restored.Snapshot()
	copied.Replacement.Kind = "changed"
	if got := restored.Snapshot().Replacement; got == nil || got.Kind != "sped_up" {
		t.Fatalf("a snapshot shares its replacement with the attempt: %+v", got)
	}
	included, err := restored.Track(Included, [32]byte{0xaa})
	if err != nil {
		t.Fatal(err)
	}
	if got := included.Snapshot().Replacement; got == nil || got.Kind != "sped_up" {
		t.Fatalf("a transition dropped the replacement: %+v", got)
	}
	for _, bad := range []Replacement{{Hash: [32]byte{0xaa}}, {Kind: "sped_up"}} {
		s.Replacement = &bad
		if _, err := Restore(s); !errors.Is(err, ErrInvalidAttempt) {
			t.Fatalf("restored a replacement %+v: %v", bad, err)
		}
	}
}
