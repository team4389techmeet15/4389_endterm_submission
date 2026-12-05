package app

import (
	"context"
	"strings"
	"testing"

	"accesslayer/internal/attempt"
	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// callMandateRows reads every stored entry of call actions.
func callMandateRows(t *testing.T, st *store.Store) []string {
	t.Helper()
	rows, err := store.ExecutionDB(st).QueryContext(context.Background(), `SELECT body FROM call_mandate_entries ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			t.Fatal(err)
		}
		if rawAddressInText.MatchString(body) {
			t.Fatalf("a call action entry holds a raw address: %s", body)
		}
		out = append(out, body)
	}
	return out
}

// requireCallMandate reads the record of a call action and returns its one linked mandate.
func requireCallMandate(t *testing.T, h *testHarness, scope, subject string) (MandateRecord, ActionRecord) {
	t.Helper()
	rec, err := h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	m := onlyMandate(t, rec)
	if m.Subject != subject || !m.Linked || len(m.Problems) != 0 || len(m.Asked) != 1 || m.Approved == nil {
		t.Fatalf("%s mandate = %+v", scope, m)
	}
	return m, rec
}

// quietCallTracker keeps the tracker of a sent call off the fake RPC, which serves only
// the reads of the allowance list.
func quietCallTracker(h *testHarness) {
	h.api.paymentWork.callPass = func(_ context.Context, id string) (callActionView, error) {
		return callActionView{ID: id, State: string(attempt.Unknown), Active: true}, nil
	}
}

func handleOf(rec ActionRecord, handle string) string {
	for _, h := range rec.Handles {
		if h.Handle == handle {
			return h.Value
		}
	}
	return ""
}

// The Revoke click, the native dialog and the wallet's answer of an allowance revoke are
// stored as linked entries of its call action, with placeholders for its addresses, and
// the call action's record shows them.
func TestRevokeAllowanceRecordsItsMandate(t *testing.T) {
	h, _, usdc := revokeFixture(t)
	quietCallTracker(h)
	listAllowances(t, h)
	out, err := h.api.RevokeAllowance(t.Context(), RevokeAllowanceRequest{Token: usdc.Address.Checksum(), Spender: allowanceStranger.Checksum()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RecordWalletAction(t.Context(), h.api, walletbridge.Result{OperationID: out.Operation.OperationID, Kind: walletbridge.KindSignCall,
		Status: walletbridge.StatusOK, SignCall: &walletbridge.SignTxResult{TxHash: [32]byte{0x7e}, ChainID: core.Anvil}}); err != nil {
		t.Fatal(err)
	}
	if n := len(callMandateRows(t, h.store)); n != 3 {
		t.Fatalf("stored %d call action entries, want asked, approved and signed", n)
	}
	m, rec := requireCallMandate(t, h, out.ActionID, "revoke_allowance")
	asked := m.Asked[0].Entry
	if !strings.Contains(asked.Text, "Revoke") || len(asked.Constraints.Recipients) != 1 || asked.Constraints.Recipients[0] != "[SPENDER]" ||
		asked.Constraints.Amount != "0" || asked.Constraints.Asset != "USDC" {
		t.Fatalf("asked = %+v", asked)
	}
	var dialog []string
	for _, l := range append(m.Approved.Entry.Dialog.Message, m.Approved.Entry.Dialog.Detail...) {
		dialog = append(dialog, l.Text)
	}
	text := strings.Join(dialog, "\n")
	if m.Approved.Entry.Decision != "approved" || m.Approved.Entry.Dialog.Title != "Revoke this allowance?" ||
		!strings.Contains(text, "Spender [SPENDER]") || !strings.Contains(text, "[OWNER]") || !strings.Contains(text, "Token contract [TOKEN]") {
		t.Fatalf("approved = %+v", m.Approved.Entry)
	}
	if len(m.Signed) != 1 || m.Signed[0].Entry.Wallet.Status != "ok" || len(m.Signed[0].Entry.Calls) != 1 ||
		m.Signed[0].Entry.Calls[0].Decoded.Kind != "erc20_approve" || m.Signed[0].Entry.Calls[0].Decoded.Recipient != "[SPENDER]" ||
		m.Signed[0].Entry.Calls[0].Decoded.Amount != "0" || m.Signed[0].Entry.Calls[0].Target != "token:USDC" {
		t.Fatalf("signed = %+v", m.Signed)
	}
	if handleOf(rec, "[SPENDER]") != allowanceStranger.Checksum() || handleOf(rec, "[OWNER]") != accountOwner.Checksum() ||
		handleOf(rec, "[TOKEN]") != usdc.Address.Checksum() {
		t.Fatalf("handles = %+v", rec.Handles)
	}
}

// A declined revoke dialog stores the click and the decision, and nothing goes to the wallet.
func TestDeclinedRevokeRecordsTheDecision(t *testing.T) {
	h, bridge, usdc := revokeFixture(t)
	listAllowances(t, h)
	h.prompter.mu.Lock()
	h.prompter.confirmAllow = false
	h.prompter.mu.Unlock()
	if _, err := h.api.RevokeAllowance(t.Context(), RevokeAllowanceRequest{Token: usdc.Address.Checksum(), Spender: allowanceStranger.Checksum()}); apiCode(err) != "approval_declined" {
		t.Fatalf("declined revoke: %v", err)
	}
	if len(bridge.signs) != 0 {
		t.Fatal("a declined revoke opened the wallet")
	}
	rows := callMandateRows(t, h.store)
	if len(rows) != 2 || !strings.Contains(rows[1], `"decision":"declined"`) {
		t.Fatalf("entries after a declined revoke = %v", rows)
	}
}

// A grant revoke stores its click, its dialog and the wallet's answer under its call action.
func TestRevokeGrantRecordsItsMandate(t *testing.T) {
	h := grantFixture(t)
	payee := core.Address{0x34}
	vg := seedGrant(t, h, "grant-mandate", false, true, payee)
	h.api.actionBridge = &grantBridge{}
	quietCallTracker(h)
	out, err := h.api.RevokeGrant(t.Context(), RevokeGrantRequest{GrantID: vg.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RecordWalletAction(t.Context(), h.api, walletbridge.Result{OperationID: out.Operation.OperationID, Kind: walletbridge.KindDisableGrant,
		Status: walletbridge.StatusOK, DisableGrant: &walletbridge.SignTxResult{TxHash: [32]byte{0x7f}, ChainID: core.Anvil}}); err != nil {
		t.Fatal(err)
	}
	callMandateRows(t, h.store)
	m, rec := requireCallMandate(t, h, out.ActionID, "disable_grant")
	if asked := m.Asked[0].Entry; len(asked.Constraints.Recipients) != 1 || asked.Constraints.Recipients[0] != "[RECIPIENT_1]" || asked.Constraints.Asset != "USDC" {
		t.Fatalf("asked = %+v", asked)
	}
	if len(m.Signed) != 1 || m.Signed[0].Entry.Calls[0].Decoded.Kind != "disable_delegation" || m.Signed[0].Entry.Wallet.Status != "ok" {
		t.Fatalf("signed = %+v", m.Signed)
	}
	if handleOf(rec, "[RECIPIENT_1]") != payee.Checksum() || handleOf(rec, "[OWNER]") != grantOwner.Checksum() {
		t.Fatalf("handles = %+v", rec.Handles)
	}
}

// The offer to send calls one at a time stores the wallet's refusal as the request, the offer
// dialog as the approval and each step's wallet answer, all under the batch call action.
func TestSequenceOfferRecordsItsMandate(t *testing.T) {
	h, _, bridge := sequenceFixture(t)
	batch := startedSequence(t, h, bridge)
	waitSequenceIdle(t, h, batch.ID)
	if _, err := RecordWalletAction(t.Context(), h.api, walletbridge.Result{OperationID: "op-step-1", Kind: walletbridge.KindSignCall,
		Status: walletbridge.StatusOK, SignCall: &walletbridge.SignTxResult{TxHash: [32]byte{0x51}, ChainID: core.Anvil}}); err != nil {
		t.Fatal(err)
	}
	setStep(t, h, batch.ID+".0", attempt.Submitted)
	callMandateRows(t, h.store)
	m, _ := requireCallMandate(t, h, batch.ID, "call_sequence")
	if m.Approved.Entry.Dialog.Title != "Send these calls one at a time?" || m.Approved.Entry.Decision != "approved" {
		t.Fatalf("approved = %+v", m.Approved.Entry)
	}
	if len(m.Signed) != 1 || len(m.Signed[0].Entry.Calls) != 1 || m.Signed[0].Entry.Calls[0].Decoded.Kind != "erc20_approve" {
		t.Fatalf("signed = %+v", m.Signed)
	}
}

// Review again on a paused sequence stores its question as another approval of the batch.
// The record of the batch shows one linked chain for each question.
func TestReviewAgainRecordsItsApproval(t *testing.T) {
	h, chainFake, bridge := sequenceFixture(t)
	batch := startedSequence(t, h, bridge)
	fees := &risingFeeSim{rising: true}
	withCallSim(h, fees)
	first := setStep(t, h, batch.ID+".0", attempt.Included)
	chainFake.setNonce(5)
	h.api.afterStep(t.Context(), first)
	pausedNotice(t, h, "fees_rose")
	waitSequenceIdle(t, h, batch.ID)
	before := len(callMandateRows(t, h.store))
	fees.setRising(false)
	if _, err := h.api.ContinueCallSequence(t.Context(), CallSequenceRequest{ID: batch.ID}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the spend to open after Review again", func() bool { return len(bridge.opened()) == 2 })
	rows := callMandateRows(t, h.store)
	if len(rows) != before+1 || !strings.Contains(rows[len(rows)-1], `"kind":"approved"`) || !strings.Contains(rows[len(rows)-1], "Call 2 of 2 opens your wallet.") {
		t.Fatalf("entries after Review again = %v", rows[before:])
	}
	rec, err := h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: batch.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Mandates) != 2 {
		t.Fatalf("mandates = %+v", rec.Mandates)
	}
	for i, m := range rec.Mandates {
		if m.Subject != "call_sequence" || !m.Linked || len(m.Problems) != 0 || len(m.Asked) != 1 || m.Approved == nil || m.Approved.Entry.Decision != "approved" {
			t.Fatalf("chain %d = %+v", i, m)
		}
	}
	if rec.Mandates[1].Asked[0].Hash != rec.Mandates[0].Asked[0].Hash || !strings.Contains(rec.Mandates[1].Approved.Entry.Dialog.Detail[0].Text, "Call 2 of 2") {
		t.Fatalf("the offer chain = %+v, the Review again chain = %+v", rec.Mandates[0], rec.Mandates[1])
	}
}
