package permission

import (
	"fmt"
	"testing"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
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

func manualInput(t *testing.T) Input {
	t.Helper()
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	return Input{
		Mode: Manual,
		Payment: chain.Payment{
			ChainID:  core.Sepolia,
			From:     testAddr(1),
			To:       testAddr(2),
			Asset:    "ETH",
			Amount:   testUnits(t, "100000000000000000"),
			Decimals: 18,
		},
		RecordID:         "rec_1",
		Revision:         1,
		PayloadHash:      [32]byte{0x01},
		RiskHash:         [32]byte{0x02},
		IntentMatched:    true,
		SimulationPassed: true,
		RiskConfirmed:    true,
		ContactUnchanged: true,
		Now:              now,
		Wallet: &Wallet{
			Connected: true,
			Account:   testAddr(1),
			ChainID:   core.Sepolia,
		},
	}
}

func TestManualAndGuardsNoBypasses(t *testing.T) {
	in := manualInput(t)
	dec := Evaluate(in)
	if dec.Outcome != NeedsWalletApproval || dec.Reason != "" {
		t.Fatalf("manual decision = %+v", dec)
	}
	if !dec.Matches(in) {
		t.Fatalf("Matches rejected exact manual input: %+v", dec)
	}

	// Mandatory guards cannot be bypassed.
	cases := []struct {
		name   string
		mutate func(*Input)
		want   Reason
	}{
		{"missing_risk_hash", func(x *Input) { x.RiskHash = [32]byte{} }, InvalidPreparation},
		{"missing_payload_hash", func(x *Input) { x.PayloadHash = [32]byte{} }, InvalidPreparation},
		{"mainnet_refused", func(x *Input) { x.Payment.ChainID = core.Mainnet }, InvalidPreparation},
		{"intent_unmatched", func(x *Input) { x.IntentMatched = false }, IntentUnmatched},
		{"simulation_failed", func(x *Input) { x.SimulationPassed = false }, SimulationFailed},
		{"risk_unconfirmed", func(x *Input) { x.RiskConfirmed = false }, RiskUnconfirmed},
		{"contact_changed", func(x *Input) { x.ContactUnchanged = false }, ContactChanged},
		{"wallet_disconnected", func(x *Input) { x.Wallet.Connected = false }, ModeUnavailable},
		{"wallet_nil", func(x *Input) { x.Wallet = nil }, ModeUnavailable},
		{"account_mismatch", func(x *Input) { x.Wallet.Account = testAddr(9) }, AccountMismatch},
		{"chain_mismatch", func(x *Input) { x.Wallet.ChainID = core.Anvil }, ChainMismatch},
		{"batch_id_on_single", func(x *Input) { x.BatchID = "batch_1" }, BatchInvalid},
		{"unknown_mode", func(x *Input) { x.Mode = Mode("hot_wallet") }, ModeUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp := manualInput(t)
			tc.mutate(&cp)
			got := Evaluate(cp)
			if got.Outcome != Denied || got.Reason != tc.want {
				t.Fatalf("Evaluate(%s) = (%s, %s), want (denied, %s)", tc.name, got.Outcome, got.Reason, tc.want)
			}
			if got.Matches(cp) {
				t.Fatalf("denied decision matched input")
			}
		})
	}
}

func TestDecisionMatchesStrictBinding(t *testing.T) {
	in := manualInput(t)
	dec := Evaluate(in)
	if !dec.Matches(in) {
		t.Fatal("baseline Matches failed")
	}

	mutators := map[string]func(*Input){
		"record_id":         func(x *Input) { x.RecordID = "rec_other" },
		"revision":          func(x *Input) { x.Revision++ },
		"payload_hash":      func(x *Input) { x.PayloadHash[0] ^= 0xff },
		"risk_hash":         func(x *Input) { x.RiskHash[0] ^= 0xff },
		"mode":              func(x *Input) { x.Mode = Delegated },
		"batch_id":          func(x *Input) { x.BatchID = "batch_x" },
		"risk_unconfirmed":  func(x *Input) { x.RiskConfirmed = false },
		"contact_changed":   func(x *Input) { x.ContactUnchanged = false },
		"intent_unmatched":  func(x *Input) { x.IntentMatched = false },
		"simulation_failed": func(x *Input) { x.SimulationPassed = false },
		"payment_amount":    func(x *Input) { x.Payment.Amount = testUnits(t, "100000000000000001") },
	}
	for name, fn := range mutators {
		cp := in
		fn(&cp)
		if dec.Matches(cp) {
			t.Errorf("Decision.Matches accepted mutated %s", name)
		}
	}

	// Mutating Decision.Outcome or Decision.Reason must also fail Matches.
	badOutcome := dec
	badOutcome.Outcome = GrantEligible
	if badOutcome.Matches(in) {
		t.Fatal("Matches accepted cross-mode Outcome")
	}
	badReason := dec
	badReason.Reason = RiskUnconfirmed
	if badReason.Matches(in) {
		t.Fatal("Matches accepted non-empty Reason")
	}
}

func batchInput(t *testing.T, count int) Input {
	t.Helper()
	in := manualInput(t)
	in.Mode = ManualBatch
	in.BatchID = "batch_42"
	members := make([]BatchMember, count)
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("rec_%d", i+1)
		pay := chain.Payment{
			ChainID:  core.Sepolia,
			From:     testAddr(1),
			To:       testAddr(byte(10 + i)),
			Asset:    "ETH",
			Amount:   testUnits(t, "10000000000000000"),
			Decimals: 18,
		}
		members[i] = BatchMember{
			RecordID:         id,
			Revision:         1,
			Payment:          pay,
			PayloadHash:      [32]byte{byte(i + 10)},
			RiskHash:         [32]byte{byte(i + 20)},
			IntentMatched:    true,
			RiskConfirmed:    true,
			ContactUnchanged: true,
			ManualOnly:       true,
		}
	}
	in.RecordID = members[0].RecordID
	in.Revision = members[0].Revision
	in.Payment = members[0].Payment
	in.BatchMembers = members
	return in
}

func TestManualBatchPolicy(t *testing.T) {
	// 2 and 10 members succeed.
	for _, n := range []int{2, 10} {
		in := batchInput(t, n)
		dec := Evaluate(in)
		if dec.Outcome != NeedsBatchApproval || dec.Reason != "" {
			t.Fatalf("batch(%d) = %+v, want NeedsBatchApproval", n, dec)
		}
		if !dec.Matches(in) {
			t.Fatalf("batch(%d) Matches failed", n)
		}
	}

	// Invalid sizes: 1 and 11.
	for _, n := range []int{0, 1, 11} {
		in := batchInput(t, 2)
		if n == 0 {
			in.BatchMembers = nil
		} else if n == 1 {
			in.BatchMembers = in.BatchMembers[:1]
		} else {
			in = batchInput(t, 11)
		}
		if got := Evaluate(in); got.Outcome != Denied || got.Reason != BatchInvalid {
			t.Fatalf("batch(%d) = %+v, want BatchInvalid", n, got)
		}
	}

	// Member checks: non-manual, duplicate ID, risk unconfirmed, contact changed, sender/chain mismatch, missing self.
	cases := []struct {
		name   string
		mutate func(*Input)
		want   Reason
	}{
		{"missing_batch_id", func(x *Input) { x.BatchID = "" }, BatchInvalid},
		{"non_manual_member", func(x *Input) { x.BatchMembers[1].ManualOnly = false }, BatchInvalid},
		{"duplicate_record_id", func(x *Input) { x.BatchMembers[1].RecordID = x.BatchMembers[0].RecordID }, BatchInvalid},
		{"member_sender_mismatch", func(x *Input) { x.BatchMembers[1].Payment.From = testAddr(99) }, AccountMismatch},
		{"member_chain_mismatch", func(x *Input) { x.BatchMembers[1].Payment.ChainID = core.Anvil }, ChainMismatch},
		{"member_intent_unmatched", func(x *Input) { x.BatchMembers[1].IntentMatched = false }, IntentUnmatched},
		{"member_risk_unconfirmed", func(x *Input) { x.BatchMembers[1].RiskConfirmed = false }, RiskUnconfirmed},
		{"member_contact_changed", func(x *Input) { x.BatchMembers[1].ContactUnchanged = false }, ContactChanged},
		{"self_not_in_batch", func(x *Input) { x.RecordID = "rec_missing" }, BatchInvalid},
		{"self_revision_mismatch", func(x *Input) { x.BatchMembers[0].Revision = 2 }, BatchInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := batchInput(t, 3)
			tc.mutate(&in)
			if got := Evaluate(in); got.Outcome != Denied || got.Reason != tc.want {
				t.Fatalf("batch(%s) = %+v, want %s", tc.name, got, tc.want)
			}
		})
	}
}

func delegatedInput(t *testing.T) Input {
	t.Helper()
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	usdc := testAddr(0x55)
	session := testAddr(0x77)
	recipient := testAddr(0x22)
	return Input{
		Mode: Delegated,
		Payment: chain.Payment{
			ChainID:  core.Sepolia,
			From:     testAddr(1),
			To:       recipient,
			Asset:    "USDC",
			Token:    usdc,
			Amount:   testUnits(t, "10000000"), // 10 USDC
			Decimals: 6,
		},
		RecordID:           "rec_del_1",
		Revision:           1,
		PayloadHash:        [32]byte{0xaa},
		RiskHash:           [32]byte{0xbb},
		IntentMatched:      true,
		IntentExactTier:    true,
		SimulationPassed:   true,
		RiskConfirmed:      true,
		ContactUnchanged:   true,
		Now:                now,
		LocalSessionSigner: session,
		Grant: &Grant{
			ID:             "grant_1",
			Active:         true,
			Onchain:        true,
			Account:        testAddr(1),
			ChainID:        core.Sepolia,
			Asset:          "USDC",
			Token:          usdc,
			SessionSigner:  session,
			Recipients:     []core.Address{testAddr(0x21), recipient},
			PerPayment:     testUnits(t, "25000000"),
			PerTransaction: testUnits(t, "20000000"),
			Remaining:      testUnits(t, "10000000"),
			Start:          now.Add(-time.Hour),
			Expiry:         now.Add(time.Hour),
			CheckedAt:      now.Add(-15 * time.Second),
			BlockNumber:    100,
		},
	}
}

func TestDelegatedGrantPolicy(t *testing.T) {
	in := delegatedInput(t)
	dec := Evaluate(in)
	if dec.Outcome != GrantEligible || dec.Reason != "" {
		t.Fatalf("delegated decision = %+v", dec)
	}
	if !dec.Matches(in) {
		t.Fatal("delegated Matches failed")
	}

	// Exact boundary: Now == Start is active ([Start, Expiry)), Now == Expiry is expired!
	atStart := delegatedInput(t)
	atStart.Grant.Start = atStart.Now
	if got := Evaluate(atStart); got.Outcome != GrantEligible {
		t.Fatalf("Now == Start denied: %+v", got)
	}
	atExpiry := delegatedInput(t)
	atExpiry.Grant.Expiry = atExpiry.Now
	if got := Evaluate(atExpiry); got.Outcome != Denied || got.Reason != GrantExpired {
		t.Fatalf("Now == Expiry = %+v, want GrantExpired", got)
	}

	// Exact boundary: CheckedAt == Now - 30s passes, CheckedAt == Now - 31s is stale.
	at30 := delegatedInput(t)
	at30.Grant.CheckedAt = at30.Now.Add(-30 * time.Second)
	if got := Evaluate(at30); got.Outcome != GrantEligible {
		t.Fatalf("CheckedAt 30s ago denied: %+v", got)
	}

	cases := []struct {
		name   string
		mutate func(*Input)
		want   Reason
	}{
		{"intent_not_exact", func(x *Input) { x.IntentExactTier = false }, IntentNotExact},
		{"grant_missing", func(x *Input) { x.Grant = nil }, GrantMissing},
		{"grant_inactive", func(x *Input) { x.Grant.Active = false }, GrantInactive},
		{"grant_not_onchain", func(x *Input) { x.Grant.Onchain = false }, GrantNotOnchain},
		{"grant_zero_block", func(x *Input) { x.Grant.BlockNumber = 0 }, GrantInactive},
		{"signer_mismatch", func(x *Input) { x.LocalSessionSigner = testAddr(0x88) }, SignerMismatch},
		{"signer_zero", func(x *Input) { x.LocalSessionSigner = core.Address{} }, SignerMismatch},
		{"account_mismatch", func(x *Input) { x.Grant.Account = testAddr(0x99) }, AccountMismatch},
		{"chain_mismatch", func(x *Input) { x.Grant.ChainID = core.Anvil }, ChainMismatch},
		{"asset_mismatch", func(x *Input) { x.Grant.Asset = "DAI" }, AssetMismatch},
		{"token_mismatch", func(x *Input) { x.Grant.Token = testAddr(0x56) }, AssetMismatch},
		{"stale_31s", func(x *Input) { x.Grant.CheckedAt = x.Now.Add(-31 * time.Second) }, GrantStale},
		{"checked_in_future", func(x *Input) { x.Grant.CheckedAt = x.Now.Add(time.Second) }, GrantStale},
		{"not_started_yet", func(x *Input) { x.Grant.Start = x.Now.Add(time.Second) }, GrantNotStarted},
		{"expired", func(x *Input) { x.Grant.Expiry = x.Now.Add(-time.Second) }, GrantExpired},
		{"empty_recipient_allowlist", func(x *Input) { x.Grant.Recipients = nil }, RecipientRestricted},
		{"recipient_not_in_allowlist", func(x *Input) { x.Grant.Recipients = []core.Address{testAddr(0x21)} }, RecipientRestricted},
		{"per_tx_exceeds_per_payment", func(x *Input) { x.Grant.PerTransaction = testUnits(t, "25000001") }, GrantLimitExceeded},
		{"amount_exceeds_per_tx", func(x *Input) { x.Grant.PerTransaction = testUnits(t, "9999999") }, GrantLimitExceeded},
		{"amount_exceeds_remaining", func(x *Input) { x.Grant.Remaining = testUnits(t, "9999999") }, GrantLimitExceeded},
		{"zero_per_payment", func(x *Input) { x.Grant.PerPayment = core.ZeroUnits() }, GrantLimitExceeded},
		{"zero_per_transaction", func(x *Input) { x.Grant.PerTransaction = core.ZeroUnits() }, GrantLimitExceeded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp := delegatedInput(t)
			tc.mutate(&cp)
			if got := Evaluate(cp); got.Outcome != Denied || got.Reason != tc.want {
				t.Fatalf("delegated(%s) = %+v, want %s", tc.name, got, tc.want)
			}
		})
	}

	// Matches must fail if IntentExactTier becomes false on Delegated!
	cp := in
	cp.IntentExactTier = false
	if dec.Matches(cp) {
		t.Fatal("Delegated Decision.Matches accepted IntentExactTier=false")
	}
}
