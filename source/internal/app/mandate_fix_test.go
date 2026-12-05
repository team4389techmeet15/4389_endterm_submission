package app

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// lastWalletNotice returns the last wallet.result notice.
func lastWalletNotice(t *testing.T, n *recordingNotifier) WalletResultNotice {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	for i := len(n.notices) - 1; i >= 0; i-- {
		if v, ok := n.notices[i].Payload.(WalletResultNotice); ok && n.notices[i].Kind == "wallet.result" {
			return v
		}
	}
	t.Fatal("no wallet.result notice")
	return WalletResultNotice{}
}

// TestMandateWriteNeverChangesTheWalletResult covers a wallet answer whose signed entry
// cannot be stored: the chat was deleted while the wallet page was open, or the mandate
// table cannot be written. The wallet's status reaches the page unchanged and the
// payment keeps its transaction hash.
func TestMandateWriteNeverChangesTheWalletResult(t *testing.T) {
	for _, tc := range []struct {
		name string
		cut  func(t *testing.T, f *mandateFixture)
	}{
		{"chat deleted", func(t *testing.T, f *mandateFixture) {
			if _, err := f.h.api.DeleteConversation(t.Context(), DeleteConversationRequest{ConversationID: f.conv}); err != nil {
				t.Fatal(err)
			}
		}},
		{"table unwritable", func(t *testing.T, f *mandateFixture) {
			if _, err := store.ExecutionDB(f.h.store).ExecContext(t.Context(), `ALTER TABLE mandate_entries RENAME TO mandate_entries_gone`); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMandateFixture(t)
			intent, p := f.propose(t, "turn_one", core.Address{0x22}, 7)
			rev := f.review(t, "rev-one", nil, []store.Draft{intent}, []chain.Payment{p})
			_ = f.approve(t, rev, true)
			f.dispatch(t, rev, "op-one")
			tc.cut(t, f)
			tx := [32]byte{0xaa, 0xbb}
			handled, err := RecordWalletAction(t.Context(), f.h.api, signResult("op-one", tx, f.sender))
			if !handled || err != nil {
				t.Fatalf("RecordWalletAction = %v, %v", handled, err)
			}
			if n := lastWalletNotice(t, f.h.notifier); n.Status != "ok" || n.ErrorCode != "" {
				t.Fatalf("wallet notice = %+v", n)
			}
			d, err := f.h.api.executionStore.GetExecution(t.Context(), rev.ID)
			if err != nil || d.Attempts[0].TxHash != tx {
				t.Fatalf("dispatch = %+v, %v", d.Attempts, err)
			}
			if tc.name != "table unwritable" {
				return
			}
			// The record shows the entry that could not be stored.
			if _, err := store.ExecutionDB(f.h.store).ExecContext(t.Context(), `ALTER TABLE mandate_entries_gone RENAME TO mandate_entries`); err != nil {
				t.Fatal(err)
			}
			rec, err := f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_one"})
			if err != nil {
				t.Fatal(err)
			}
			if m := onlyMandate(t, rec); m.Linked || len(m.Signed) != 0 || !slices.Equal(m.Problems, []string{problemSignedMissing}) {
				t.Fatalf("mandate = %+v", m)
			}
		})
	}
}

// TestApprovedActionWithoutAnswerIsNotAProblem covers an approval whose wallet page has not
// answered yet: no signed entry and no transaction, so the entries still link.
func TestApprovedActionWithoutAnswerIsNotAProblem(t *testing.T) {
	f := newMandateFixture(t)
	intent, p := f.propose(t, "turn_one", core.Address{0x22}, 7)
	rev := f.review(t, "rev-one", nil, []store.Draft{intent}, []chain.Payment{p})
	_ = f.approve(t, rev, true)
	f.dispatch(t, rev, "op-one")
	rec, err := f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_one"})
	if err != nil {
		t.Fatal(err)
	}
	if m := onlyMandate(t, rec); !m.Linked || len(m.Signed) != 0 || m.Approved.Entry.Decision != decisionApproved {
		t.Fatalf("mandate = %+v", m)
	}
}

// TestGrantWithoutSignedEntryShowsTheMissingEntry loses the signed entry of a grant whose
// wallet answered.
func TestGrantWithoutSignedEntryShowsTheMissingEntry(t *testing.T) {
	f := newMandateFixture(t)
	f.h.api.walletBridge = availableBridge{}
	ctx := t.Context()
	resp, err := f.h.api.RequestGrant(ctx, RequestGrantRequest{Asset: "ETH", Recipient: core.Address{0x44}.Checksum(), Amount: "0.5", PeriodSeconds: 3600, ExpiresAt: uint64(f.h.clock().Add(48 * time.Hour).Unix())})
	if err != nil || resp.Operation == nil {
		t.Fatalf("RequestGrant = %+v, %v", resp, err)
	}
	db := store.ExecutionDB(f.h.store)
	if _, err := db.ExecContext(ctx, `ALTER TABLE mandate_entries RENAME TO mandate_entries_gone`); err != nil {
		t.Fatal(err)
	}
	if _, err := RecordWalletAction(ctx, f.h.api, walletbridge.Result{
		OperationID: resp.Operation.OperationID, Kind: walletbridge.KindRequestGrant, Status: walletbridge.StatusRejected, TargetChainID: core.Anvil,
	}); err != nil {
		t.Fatal(err)
	}
	if n := lastWalletNotice(t, f.h.notifier); n.Status != "rejected" {
		t.Fatalf("wallet notice = %+v", n)
	}
	if _, err := db.ExecContext(ctx, `ALTER TABLE mandate_entries_gone RENAME TO mandate_entries`); err != nil {
		t.Fatal(err)
	}
	rec, err := f.h.api.GetActionRecord(ctx, GetActionRecordRequest{Scope: resp.Operation.OperationID})
	if err != nil {
		t.Fatal(err)
	}
	if m := onlyMandate(t, rec); m.Linked || !slices.Equal(m.Problems, []string{problemSignedMissing}) {
		t.Fatalf("grant mandate = %+v", m)
	}
}

// TestBatchSignedEntryIsKeptForTheChatThatRemains deletes one chat of a batch that spans two
// chats while the wallet page is open. The other chat's record still gets the signed entry.
func TestBatchSignedEntryIsKeptForTheChatThatRemains(t *testing.T) {
	f := newMandateFixture(t)
	a, pa := f.propose(t, "turn_a", core.Address{0x22}, 7)
	chatA := f.conv
	f.newChat(t)
	b, pb := f.propose(t, "turn_b", core.Address{0x33}, 9)
	rev := f.review(t, "rev-batch", nil, []store.Draft{a, b}, []chain.Payment{pa, pb})
	_ = f.approve(t, rev, true)
	f.dispatch(t, rev, "op-batch")
	if _, err := f.h.api.DeleteConversation(t.Context(), DeleteConversationRequest{ConversationID: chatA}); err != nil {
		t.Fatal(err)
	}
	tx := [32]byte{0xbb}
	if _, err := RecordWalletAction(t.Context(), f.h.api, walletbridge.Result{
		OperationID: "op-batch", Kind: walletbridge.KindSendBatch, Status: walletbridge.StatusOK, TargetChainID: core.Anvil,
		SendBatch: &walletbridge.SendBatchResult{BatchCallID: "batch-1", TxHash: tx, From: f.sender, ChainID: core.Anvil},
	}); err != nil {
		t.Fatal(err)
	}
	rec, err := f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_b"})
	if err != nil {
		t.Fatal(err)
	}
	m := onlyMandate(t, rec)
	if len(m.Signed) != 1 || !slices.Equal(m.Problems, []string{problemAskedMissing}) || !slices.Equal(m.Differences, []string{"calls"}) {
		t.Fatalf("mandate = %+v", m)
	}
	calls := m.Signed[0].Entry.Calls
	if len(calls) != 2 || calls[1].Turn != "turn_b" || calls[1].Decoded.Recipient != f.handle["turn_b"] {
		t.Fatalf("calls = %+v", calls)
	}
}

// TestRecordHandlesComeFromTheStoredReview switches the wallet and adds a turn, which
// rewrites [MY_WALLET] in the chat's vault. The old record still names the old sender:
// the legend reads the review the approval names, not the current vault.
func TestRecordHandlesComeFromTheStoredReview(t *testing.T) {
	f := newMandateFixture(t)
	oldSender, to := f.sender, core.Address{0x22}
	intent, p := f.propose(t, "turn_one", to, 7)
	rev := f.review(t, "rev-one", nil, []store.Draft{intent}, []chain.Payment{p})
	_ = f.approve(t, rev, false)
	f.sender = core.Address{0x55}
	f.propose(t, "turn_two", core.Address{0x66}, 3)
	rec, err := f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_one"})
	if err != nil {
		t.Fatal(err)
	}
	want := []HandleValue{{Handle: f.handle["turn_one"], Value: to.Checksum(), Turn: "turn_one"}, {Handle: "[MY_WALLET]", Value: oldSender.Checksum(), Turn: "turn_one"}}
	if m := onlyMandate(t, rec); !m.Linked || !slices.Equal(rec.Handles, want) {
		t.Fatalf("handles = %+v, linked %v", rec.Handles, m.Linked)
	}

	// A stored review that no longer matches the approval's risk hash resolves nothing.
	changed := rev
	changed.Payload.From = core.Address{0x77}
	blob, err := json.Marshal(changed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ExecutionDB(f.h.store).ExecContext(t.Context(), `UPDATE reviews SET snapshot = ? WHERE id = ?`, blob, rev.ID); err != nil {
		t.Fatal(err)
	}
	if rec, err = f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_one"}); err != nil || len(rec.Handles) != 0 {
		t.Fatalf("handles from a changed review = %+v, %v", rec.Handles, err)
	}
}

// TestRecordErrorsTellTheUserWhatToDo covers the two record errors: an approval that cannot
// be saved, and a record that cannot be read.
func TestRecordErrorsTellTheUserWhatToDo(t *testing.T) {
	f := newMandateFixture(t)
	intent, p := f.propose(t, "turn_one", core.Address{0x22}, 7)
	rev := f.review(t, "rev-one", nil, []store.Draft{intent}, []chain.Payment{p})
	if _, err := store.ExecutionDB(f.h.store).ExecContext(t.Context(), `ALTER TABLE mandate_entries RENAME TO mandate_entries_gone`); err != nil {
		t.Fatal(err)
	}
	err := f.approve(t, rev, true)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "record_failed" || apiErr.Message != "The record could not be saved. Try again. If it keeps failing, reopen the app." {
		t.Fatalf("ApprovePayment = %v", err)
	}
	_, err = f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_one"})
	if !errors.As(err, &apiErr) || apiErr.Code != "record_read_failed" {
		t.Fatalf("GetActionRecord = %v", err)
	}
}
