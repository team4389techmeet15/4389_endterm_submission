package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/disclose"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/permission"
	"accesslayer/internal/record"
	"accesslayer/internal/session"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
)

// requireAllScoped fails unless at least one egress row exists and every row is filed
// under scope.
func requireAllScoped(t *testing.T, st *store.Store, scope string) {
	t.Helper()
	rows := egressScopes(t, st)
	if len(rows) == 0 {
		t.Fatal("no request was sent")
	}
	for _, row := range rows {
		if row[1] != scope {
			t.Fatalf("egress rows = %v, want every one under %s", rows, scope)
		}
	}
}

// proposedPayment stores a finished proposal turn, the first of a new conversation, with
// an admitted payment snapshot, and returns its intent request.
func proposedPayment(t *testing.T, h *testHarness, turnID string, rp store.RPCProfile, p chain.Payment) store.Draft {
	t.Helper()
	ctx := t.Context()
	if err := h.store.UpsertModelConnection(ctx, store.ModelConnection{
		ID: "m1", Label: "Local", Adapter: "openai", Preset: "llama-server", SafeOrigin: "http://127.0.0.1:8080",
		BaseURL: "http://127.0.0.1:8080/v1", ModelID: "qwen", AuthKind: store.AuthNone, CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.store.StartTurn(ctx, store.TurnStart{
		ConversationID: newConversation(t, h),
		User:           store.Message{Role: store.RoleUser, TurnID: turnID, Text: "send", Status: store.StatusComplete, CreatedAtMs: 100, UpdatedAtMs: 100},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: turnID, Status: store.StatusStreaming, CreatedAtMs: 100, UpdatedAtMs: 100},
		Turn:           &store.NewTurn{ConfigHash: "cfg", ScreenedUserText: "send 1 ETH to [ADDR_1]"},
		Bind:           &store.ConversationBinding{ConnectionID: "m1", Fingerprint: "fp1", Label: "local"},
	}); err != nil {
		t.Fatal(err)
	}
	blob, err := json.Marshal(admittedPayment{
		Proposal: paymentProposal{ID: turnID, Kind: "admit", Mode: "send", Tier: "reviewed", Asset: p.Asset, Amount: "1", Recipient: p.To.Checksum()},
		Payment:  &p, Recipient: "[ADDR_1]", ProfileID: rp.ID, ProfileAt: rp.UpdatedAtMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SaveDraft(ctx, turnID, turnID, blob, 100); err != nil {
		t.Fatal(err)
	}
	if err := h.store.FinishTurn(ctx, store.TurnFinish{TurnID: turnID, Status: store.StatusComplete, State: store.TurnProposed, NowMs: 101}); err != nil {
		t.Fatal(err)
	}
	row, err := h.store.GetDraft(ctx, turnID)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func TestPreparePaymentFilesItsRequestsUnderTheProposal(t *testing.T) {
	h := newTestHarness(t)
	rp := activateFixtureRPC(t, h, fixtureNode(t))
	p := chain.Payment{ChainID: core.Anvil, From: core.Address{0x11}, To: core.Address{0x22}, Asset: "ETH", Amount: core.UnitsFromUint64(1), Decimals: 18}
	proposedPayment(t, h, "turn_prepare", rp, p)
	// The review checks the wallet before any request, and with no own simulator it sends
	// requests only when the RPC fallback is on.
	setBridgeWallet(t, h, p.From, core.Anvil)
	allowRPCSimulationFallback(t, h)
	// The fixture chain cannot complete a review. Only the requests matter here.
	_, _ = h.api.PreparePayment(core.WithScope(t.Context(), "turn_caller"), PreparePaymentRequest{IDs: []string{"turn_prepare"}})
	requireAllScoped(t, h.store, "turn_prepare")
}

// scopedDispatch saves a confirmed review and a started dispatch for the payment of one
// proposal turn.
func scopedDispatch(t *testing.T, h *testHarness, intent store.Draft, p chain.Payment) execution.Dispatch {
	t.Helper()
	ctx := t.Context()
	now := h.clock()
	intentID := intent.ID
	r, err := record.New(record.Identity{ID: intentID, PlanID: intentID, ThreadID: "conv", TurnID: intentID})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := build.Transfer(p)
	if err != nil {
		t.Fatal(err)
	}
	if r, err = r.Ready(p, payload.Hash()); err != nil {
		t.Fatal(err)
	}
	review := execution.Review{
		ID: "rev-" + intentID, Members: []execution.Member{{Record: r.Snapshot(), Evidence: intent.Evidence, IntentID: intentID}},
		Payload: payload, CreatedAt: now,
		Quote:  attempt.FeeQuote{GasLimit: 21000, MaxFee: core.UnitsFromUint64(5)},
		FeeCap: core.UnitsFromUint64(1_000_000),
		Public: []disclose.Field{disclose.Sender, disclose.Recipient, disclose.Amount},
	}
	decision := permission.Evaluate(permission.Input{
		Mode: permission.Manual, Payment: p, RecordID: intentID, Revision: 1,
		PayloadHash: payload.Hash(), RiskHash: review.RiskHash(), IntentMatched: true,
		SimulationPassed: true, RiskConfirmed: true, ContactUnchanged: true,
		Wallet: &permission.Wallet{Connected: true, Account: p.From, ChainID: p.ChainID}, Now: now,
	})
	a, err := attempt.New(review.ID+"/"+intentID, r, decision, review.Quote, now)
	if err != nil {
		t.Fatal(err)
	}
	if a, err = a.BeginWallet(); err != nil {
		t.Fatal(err)
	}
	if r, err = r.MarkDispatchStarted(); err != nil {
		t.Fatal(err)
	}
	d := execution.Dispatch{Review: review, Attempts: []attempt.Snapshot{a.Snapshot()}, Records: []record.Snapshot{r.Snapshot()}, Version: 1, StartedAt: now}
	if err := h.api.executionStore.SaveExecutionReview(ctx, review); err != nil {
		t.Fatal(err)
	}
	if err := h.api.executionStore.ConfirmExecutionReview(ctx, review.ID, review.RiskHash(), now); err != nil {
		t.Fatal(err)
	}
	if err := h.api.executionStore.BeginExecution(ctx, d, now); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestTrackPaymentFilesItsRequestsUnderThePayment(t *testing.T) {
	h := newTestHarness(t)
	rp := activateFixtureRPC(t, h, fixtureNode(t))
	p := chain.Payment{ChainID: core.Anvil, From: core.Address{0x11}, To: core.Address{0x22}, Asset: "ETH", Amount: core.UnitsFromUint64(1), Decimals: 18}
	d := scopedDispatch(t, h, proposedPayment(t, h, "turn_track", rp, p), p)
	// The background tracker calls trackPayment on the app lifetime, outside any scope.
	_, _ = h.api.trackPayment(t.Context(), d.Review.ID)
	requireAllScoped(t, h.store, "turn_track")
}

// TestActionRecordOfASentPaymentListsWhatBecomesPublic covers a payment whose transaction
// went to the wallet: the record lists what the chain makes public and the private note.
func TestActionRecordOfASentPaymentListsWhatBecomesPublic(t *testing.T) {
	h := newTestHarness(t)
	rp := activateFixtureRPC(t, h, fixtureNode(t))
	p := chain.Payment{ChainID: core.Anvil, From: core.Address{0x11}, To: core.Address{0x22}, Asset: "ETH", Amount: core.UnitsFromUint64(1), Decimals: 18}
	scopedDispatch(t, h, proposedPayment(t, h, "turn_sent", rp, p), p)
	if err := h.api.executionStore.SetPrivateExecutionNote(t.Context(), "turn_sent", "notecanary rent"); err != nil {
		t.Fatal(err)
	}
	rec, err := h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_sent"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rec.Public, []string{"sender", "recipient", "amount"}) || !slices.Contains(rec.StoredLocally, storedPaymentText) ||
		!slices.Contains(rec.StoredLocally, storedNoteText) || rec.Proposed.Turn == nil {
		t.Fatalf("record = %+v", rec)
	}
	if out, _ := json.Marshal(rec); strings.Contains(string(out), "notecanary") {
		t.Fatalf("the record holds the private note: %s", out)
	}
}

func TestApprovePaymentFilesItsRequestsUnderThePayment(t *testing.T) {
	f := newMandateFixture(t)
	intent, p := f.propose(t, "turn_approve", core.Address{0x22}, 1)
	rev := f.review(t, "rev-approve", nil, []store.Draft{intent}, []chain.Payment{p})
	// With no own simulator, the dispatch sends requests only when the RPC fallback is on.
	allowRPCSimulationFallback(t, f.h)
	// The fixture chain cannot complete the dispatch. Only the requests matter here.
	_ = f.approve(t, rev, true)
	requireAllScoped(t, f.h.store, "turn_approve")
}

func TestTrackGrantFilesItsRequestsUnderTheGrantRequest(t *testing.T) {
	h := newTestHarness(t)
	ctx := t.Context()
	rp := activateFixtureRPC(t, h, fixtureNode(t))
	owner := core.Address{0x11}
	chainID := uint64(core.Anvil)
	if err := h.store.SetWalletState(ctx, store.WalletState{Source: store.WalletSourceBridge, Address: owner, ReportedChainID: &chainID, UpdatedAtMs: 100}); err != nil {
		t.Fatal(err)
	}
	keys, err := session.NewKeyManager(h.secrets)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := h.api.executionStore.EnsureSessionDelegate(ctx, keys, core.Anvil, owner)
	if err != nil {
		t.Fatal(err)
	}
	units := core.UnitsFromUint64(100)
	expiry := uint64(h.clock().Add(24 * time.Hour).Unix())
	terms := build.Grant{Owner: owner, Session: signer, Recipients: []core.Address{{3}}, Total: units, Start: 1, Expiry: expiry, Nonce: &units, Salt: &units}
	const opID = "00000000000000000000000000000002"
	if err := h.api.executionStore.BindGrantRequest(ctx, rp, executionstore.GrantRequest{
		OperationID: opID, ExpiresAtMs: h.clock().Add(time.Hour).UnixMilli(),
		Approval: executionstore.GrantApproval{Grant: terms, RiskHash: [32]byte{4}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.api.executionStore.RememberGrantResult(ctx, executionstore.GrantResult{
		OperationID: opID, Status: executionstore.GrantReturned, ChainID: core.Anvil, Owner: owner, Returned: json.RawMessage(`{"context":"0x00"}`),
	}, h.clock().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// The fixture chain cannot verify the grant. Only the requests matter here.
	_, _ = h.api.TrackGrant(ctx, TrackGrantRequest{OperationID: opID})
	requireAllScoped(t, h.store, opID)
}

// TestTurnSetupRequestsAreFiledUnderTheTurn pairs the real detector client with a loopback
// helper. Detection runs while the turn is set up, before the engine takes it, and its
// requests belong to the turn. The pairing handshake belongs to no turn.
func TestTurnSetupRequestsAreFiledUnderTheTurn(t *testing.T) {
	f := newAliasFixture(t)
	f.h.api.detectorOverride = nil
	helper := &protocolHelper{key: bytes.Repeat([]byte{5}, 32)}
	srv := httptest.NewServer(helper)
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	f.h.prompter.secretBytes = []byte(hex.EncodeToString(helper.key))
	// Pairing applies only to the user's own detector (design 8.2).
	setDetector(t, f.h, store.DetectorConfig{Mode: store.ModeOwn, Port: port})
	if _, err := f.h.api.PairPrivacyDetector(t.Context(), PairPrivacyDetectorRequest{Port: port}); err != nil {
		t.Fatal(err)
	}
	done := sendAndWait(t, f.h, f.conv, "Tell Alice hello", "detect")
	scoped, unscoped := 0, 0
	for _, row := range egressScopes(t, f.h.store) {
		if row[0] != "detect" {
			continue
		}
		switch row[1] {
		case done.TurnID:
			scoped++
		case "":
			unscoped++
		default:
			t.Fatalf("a detector request is filed under %q", row[1])
		}
	}
	if scoped == 0 || unscoped == 0 {
		t.Fatalf("detector requests: %d under the turn, %d under none", scoped, unscoped)
	}
	// The alias the detector proposed is a vault value first seen in this turn.
	_, entries, err := f.h.store.LoadVaultEntries(t.Context(), f.conv)
	if err != nil {
		t.Fatal(err)
	}
	seq := turnsOf(t, f.h.store, f.conv)[0].TurnSeq
	minted := 0
	for _, e := range entries {
		if e.TurnSeq == seq && e.CanonicalValue != "" {
			minted++
		}
	}
	rec, err := f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: done.TurnID})
	if err != nil {
		t.Fatal(err)
	}
	if minted == 0 || !slices.Contains(rec.StoredLocally, storedVaultText(minted)) {
		t.Fatalf("%d vault values minted, stored locally = %q", minted, rec.StoredLocally)
	}
}

// allowRPCSimulationFallback turns on the RPC simulation fallback, so a payment with no
// own simulator still reads the chain.
func allowRPCSimulationFallback(t *testing.T, h *testHarness) {
	t.Helper()
	if _, err := h.api.SetExecutionConfig(t.Context(), executionConfigView{ExecutionConfig: executionstore.ExecutionConfig{AllowRPCSimulationFallback: true}}); err != nil {
		t.Fatal(err)
	}
}

// TestWorkersFileTheirRequestsUnderTheirScope checks the scope each background worker
// gives the disclosure record: a payment tracker the turn that saved the draft of the
// payment's first member, a call tracker its call action, and a step of a sequence the
// sequence's batch call action, whose step IDs are not scope IDs.
func TestWorkersFileTheirRequestsUnderTheirScope(t *testing.T) {
	h := newTestHarness(t)
	scopes := make(chan string, 8)
	d := seedDispatch(t, h, "pay-scope", "conv-a")
	h.api.paymentWork.pass = func(ctx context.Context, _ string) (TrackPaymentResponse, error) {
		scopes <- "payment:" + core.ScopeFrom(ctx)
		return TrackPaymentResponse{State: attempt.Final}, nil
	}
	h.api.startPaymentTracker(d.Review.ID)
	seedCallAction(t, h, "call-scope", "op-call", 8)
	seedCallAction(t, h, "seq-scope.0", "op-step", 9)
	if _, err := store.ExecutionDB(h.store).ExecContext(t.Context(),
		`UPDATE call_actions SET kind = 'sequence_step', sequence_id = 'seq-scope', step_index = 0 WHERE id = 'seq-scope.0'`); err != nil {
		t.Fatal(err)
	}
	h.api.paymentWork.callPass = func(ctx context.Context, id string) (callActionView, error) {
		scopes <- "call:" + id + ":" + core.ScopeFrom(ctx)
		return callActionView{ID: id, State: string(attempt.Final)}, nil
	}
	h.api.startCallTracker("call-scope")
	h.api.startCallTracker("seq-scope.0")
	want := map[string]bool{
		"payment:pay-scope":          true,
		"call:call-scope:call-scope": true, "call:seq-scope.0:seq-scope": true,
	}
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

// TestCallTrackerFilesItsRequestsUnderTheCallAction runs the real call tracker against a
// fixture node: every request it sends is filed under the call action in the record.
func TestCallTrackerFilesItsRequestsUnderTheCallAction(t *testing.T) {
	h := newTestHarness(t)
	activateFixtureRPC(t, h, fixtureNode(t))
	seedCallAction(t, h, "call-tracked", "op-tracked", 8)
	h.api.startCallTracker("call-tracked")
	waitFor(t, "the call tracker's first request", func() bool { return len(egressScopes(t, h.store)) > 0 })
	h.api.paymentWork.close()
	requireAllScoped(t, h.store, "call-tracked")
}

// Listing grants finishes a grant request that the wallet returned but no tracking finished,
// such as one whose tracking an app restart cut (DA-151): the listing runs the same check as
// TrackGrant, so the request does not stay returned forever.
func TestListGrantsFinishesAReturnedRequest(t *testing.T) {
	h := newTestHarness(t)
	ctx := t.Context()
	rp := activateFixtureRPC(t, h, fixtureNode(t))
	owner := core.Address{0x11}
	chainID := uint64(core.Anvil)
	if err := h.store.SetWalletState(ctx, store.WalletState{Source: store.WalletSourceBridge, Address: owner, ReportedChainID: &chainID, UpdatedAtMs: 100}); err != nil {
		t.Fatal(err)
	}
	keys, err := session.NewKeyManager(h.secrets)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := h.api.executionStore.EnsureSessionDelegate(ctx, keys, core.Anvil, owner)
	if err != nil {
		t.Fatal(err)
	}
	units := core.UnitsFromUint64(100)
	expiry := uint64(h.clock().Add(24 * time.Hour).Unix())
	terms := build.Grant{Owner: owner, Session: signer, Recipients: []core.Address{{3}}, Total: units, Start: 1, Expiry: expiry, Nonce: &units, Salt: &units}
	const opID = "00000000000000000000000000000003"
	if err := h.api.executionStore.BindGrantRequest(ctx, rp, executionstore.GrantRequest{
		OperationID: opID, ExpiresAtMs: h.clock().Add(time.Hour).UnixMilli(),
		Approval: executionstore.GrantApproval{Grant: terms, RiskHash: [32]byte{4}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.api.executionStore.RememberGrantResult(ctx, executionstore.GrantResult{
		OperationID: opID, Status: executionstore.GrantReturned, ChainID: core.Anvil, Owner: owner, Returned: json.RawMessage(`{"context":"0x00"}`),
	}, h.clock().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	_, _ = h.api.ListGrants(ctx, ListGrantsRequest{})
	got, err := h.api.executionStore.GrantRequestByID(ctx, opID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status == executionstore.GrantReturned {
		t.Fatalf("listing grants left the returned request unchecked: %+v", got.Status)
	}
}
