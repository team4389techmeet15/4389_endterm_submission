package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/permission"
	"accesslayer/internal/record"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// seedDispatch stores one confirmed, dispatched ETH payment whose record
// belongs to conversation convID, and returns its review ID. With intent, the member is
// that draft's call, filed under the draft's turn.
func seedDispatch(t *testing.T, h *testHarness, id, convID string, intent ...store.Draft) execution.Dispatch {
	t.Helper()
	return seedDispatchAt(t, h, id, convID, 7, intent...)
}

// seedDispatchAt is seedDispatch at the sender's nonce, so a test can hold several payments.
func seedDispatchAt(t *testing.T, h *testHarness, id, convID string, nonce uint64, intent ...store.Draft) execution.Dispatch {
	t.Helper()
	ctx := t.Context()
	now := h.api.clock()
	identity := record.Identity{ID: id, PlanID: id, ThreadID: convID, TurnID: id}
	if len(intent) > 0 {
		identity.TurnID = intent[0].TurnID
	}
	r, err := record.New(identity)
	if err != nil {
		t.Fatal(err)
	}
	p := chain.Payment{
		ChainID: core.Anvil, From: core.Address{0x12}, To: core.Address{0x34},
		Asset: "ETH", Amount: core.UnitsFromUint64(9), Decimals: 18,
	}
	payload, err := build.Transfer(p)
	if err != nil {
		t.Fatal(err)
	}
	if r, err = r.Ready(p, payload.Hash()); err != nil {
		t.Fatal(err)
	}
	member := execution.Member{Record: r.Snapshot(), Evidence: [32]byte{1}}
	if len(intent) > 0 {
		member.IntentID, member.Evidence = intent[0].ID, intent[0].Evidence
	} else {
		if _, err := h.store.GetConversation(ctx, convID); errors.Is(err, store.ErrNotFound) {
			if err := h.store.CreateConversation(ctx, store.Conversation{ID: convID, Name: convID, CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
				t.Fatal(err)
			}
		}
		turnID := "turn-" + id
		draftID := "draft-" + id
		if err := h.store.UpsertModelConnection(ctx, store.ModelConnection{
			ID: "m-seed", Label: "Local", Adapter: "openai", Preset: "llama-server",
			SafeOrigin: "http://127.0.0.1:8080", BaseURL: "http://127.0.0.1:8080/v1",
			ModelID: "m", AuthKind: store.AuthNone, CreatedAtMs: 1, UpdatedAtMs: 1,
		}, false); err != nil {
			t.Fatal(err)
		}
		start := store.TurnStart{
			ConversationID: convID,
			User:           store.Message{Role: store.RoleUser, TurnID: turnID, Text: "pay", Status: store.StatusComplete, CreatedAtMs: 10, UpdatedAtMs: 10},
			Assistant:      store.Message{Role: store.RoleAssistant, TurnID: turnID, Status: store.StatusStreaming, CreatedAtMs: 10, UpdatedAtMs: 10},
			Turn:           &store.NewTurn{ConfigHash: "cfg", ScreenedUserText: "pay [ADDR_1]"},
		}
		if conv, err := h.store.GetConversation(ctx, convID); err == nil && conv.DestinationFingerprint == "" {
			start.Bind = &store.ConversationBinding{ConnectionID: "m-seed", Fingerprint: "fp", Label: "Local"}
		}
		if _, _, err := h.store.StartTurn(ctx, start); err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.SaveDraft(ctx, draftID, turnID, []byte(draftID), 15); err != nil {
			t.Fatal(err)
		}
		if err := h.store.FinishTurn(ctx, store.TurnFinish{
			TurnID: turnID, Status: store.StatusComplete, State: store.TurnProposed, Tainted: false, NowMs: 20,
		}); err != nil {
			t.Fatal(err)
		}
		drow, err := h.store.GetDraft(ctx, draftID)
		if err != nil {
			t.Fatal(err)
		}
		member.IntentID, member.Evidence = drow.ID, drow.Evidence
	}
	review := execution.Review{
		ID: id, Members: []execution.Member{member},
		Payload: payload, CreatedAt: now, Nonce: nonce,
		Quote:  attempt.FeeQuote{GasLimit: 21000, MaxFee: core.UnitsFromUint64(5), PriorityFee: core.UnitsFromUint64(1)},
		FeeCap: core.UnitsFromUint64(1_000_000),
	}
	decision := permission.Evaluate(permission.Input{
		Mode: permission.Manual, Payment: p, RecordID: id, Revision: 1,
		PayloadHash: payload.Hash(), RiskHash: review.RiskHash(), IntentMatched: true,
		SimulationPassed: true, RiskConfirmed: true, ContactUnchanged: true,
		Wallet: &permission.Wallet{Connected: true, Account: p.From, ChainID: p.ChainID}, Now: now,
	})
	a, err := attempt.New(id+"/"+id, r, decision, review.Quote, now)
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
	if err := h.api.executionStore.ConfirmExecutionReview(ctx, id, review.RiskHash(), now); err != nil {
		t.Fatal(err)
	}
	if err := h.api.executionStore.BeginExecution(ctx, d, now); err != nil {
		t.Fatal(err)
	}
	return d
}

// seedProposal stores one finished turn that saved a draft of an admitted ETH payment. The
// draft's id is the turn's id, as for a draft that migration 0024 copied.
func seedProposal(t *testing.T, h *testHarness, convID, turnID string, amount uint64) store.Draft {
	t.Helper()
	ctx := t.Context()
	if _, _, err := h.store.StartTurn(ctx, store.TurnStart{
		ConversationID: convID,
		User:           store.Message{Role: store.RoleUser, TurnID: turnID, Text: "send", Status: store.StatusComplete, CreatedAtMs: 100, UpdatedAtMs: 100},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: turnID, Status: store.StatusStreaming, CreatedAtMs: 100, UpdatedAtMs: 100},
		Turn:           &store.NewTurn{ConfigHash: "cfg", ScreenedUserText: "send"},
		Bind:           &store.ConversationBinding{ConnectionID: "m1", Fingerprint: "fp1", Label: "local"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SaveDraft(ctx, turnID, turnID, proposalBlob(t, turnID, amount), 100); err != nil {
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

// proposalBlob is the snapshot of a draft id of one admitted ETH payment.
func proposalBlob(t *testing.T, id string, amount uint64) []byte {
	t.Helper()
	p := chain.Payment{
		ChainID: core.Anvil, From: core.Address{0x12}, To: core.Address{0x34},
		Asset: "ETH", Amount: core.UnitsFromUint64(amount), Decimals: 18,
	}
	blob, err := encodeDraftCalls([]admittedPayment{{Proposal: paymentProposal{ID: id, Kind: "admit", Mode: "send"}, Payment: &p,
		ProfileID: "rpc", ProfileAt: 100}})
	if err != nil {
		t.Fatal(err)
	}
	return blob
}

func seedModelConnection(t *testing.T, h *testHarness) {
	t.Helper()
	if err := h.store.UpsertModelConnection(t.Context(), store.ModelConnection{
		ID: "m1", Label: "Local", Adapter: "openai", Preset: "llama-server", SafeOrigin: "http://127.0.0.1:8080",
		BaseURL: "http://127.0.0.1:8080/v1", ModelID: "qwen", AuthKind: store.AuthNone, CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
}

func TestShutdownJoinsWorkers(t *testing.T) {
	h := newTestHarness(t)
	seedDispatch(t, h, "pay-shutdown", "conv-a")
	entered := make(chan struct{})
	storeErr := make(chan error, 1)
	h.api.paymentWork.pass = func(ctx context.Context, id string) (TrackPaymentResponse, error) {
		close(entered)
		<-ctx.Done()
		// A worker that outlives ShutdownAPI would read a closed database here.
		time.Sleep(50 * time.Millisecond)
		_, err := h.api.executionStore.GetExecution(context.Background(), id)
		storeErr <- err
		return TrackPaymentResponse{}, ctx.Err()
	}
	h.api.startPaymentTracker("pay-shutdown")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("tracker never ran its first pass")
	}
	ShutdownAPI(h.api)
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-storeErr:
		if err != nil {
			t.Fatalf("worker store call after shutdown: %v", err)
		}
	default:
		t.Fatal("ShutdownAPI returned while the tracker was still running")
	}
	h.api.startPaymentTracker("pay-shutdown")
	h.api.paymentWork.mu.Lock()
	running := len(h.api.paymentWork.track)
	h.api.paymentWork.mu.Unlock()
	if running != 0 {
		t.Fatalf("a tracker started after shutdown: %d running", running)
	}
}

func TestTrackerNoticeNamesConversation(t *testing.T) {
	h := newTestHarness(t)
	d := seedDispatch(t, h, "pay-notice", "conv-a")
	passes := 0
	h.api.paymentWork.pass = func(context.Context, string) (TrackPaymentResponse, error) {
		passes++
		if passes == 1 {
			return TrackPaymentResponse{State: attempt.Submitted, Pending: &pendingPaymentView{ReviewID: "pay-notice", State: "submitted", TxHash: "0xab"}}, nil
		}
		return TrackPaymentResponse{State: attempt.Final, Receipt: &receiptView{ReviewID: "pay-notice", TxHash: "0xab", Status: "succeeded", ChainID: d.Review.Payload.ChainID}}, nil
	}
	h.api.startPaymentTracker("pay-notice")
	got := waitNotice(t, h.notifier, func(n Notice) bool { return n.Kind == "payment.receipt" })
	notice, ok := got.Payload.(paymentTrackingNotice)
	if !ok || notice.ReviewID != "pay-notice" || len(notice.ConversationIDs) != 1 || notice.ConversationIDs[0] != "conv-a" ||
		notice.State != attempt.Final || notice.Receipt == nil || notice.Receipt.Status != "succeeded" {
		t.Fatalf("receipt notice = %#v", got.Payload)
	}
	submitted := waitNotice(t, h.notifier, func(n Notice) bool { return n.Kind == "payment.status_updated" })
	if n, ok := submitted.Payload.(paymentTrackingNotice); !ok || n.State != attempt.Submitted || n.ConversationIDs[0] != "conv-a" {
		t.Fatalf("status notice = %#v", submitted.Payload)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.api.paymentWork.mu.Lock()
		running := h.api.paymentWork.track["pay-notice"]
		h.api.paymentWork.mu.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("tracker kept running after the payment became final")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRejectionNoticeNamesConversation(t *testing.T) {
	h := newTestHarness(t)
	d := seedDispatch(t, h, "pay-rejected", "conv-a")
	if err := h.api.executionStore.BindExecutionOperation(t.Context(), d.Review.ID, "op-rejected"); err != nil {
		t.Fatal(err)
	}
	passes := make(chan string, 8)
	// The tracker's passes fail, so only the wallet result itself can say "not sent" at once.
	h.api.paymentWork.pass = func(_ context.Context, id string) (TrackPaymentResponse, error) {
		passes <- id
		return TrackPaymentResponse{}, errors.New("chain unreachable")
	}
	handled, err := RecordWalletAction(t.Context(), h.api, walletbridge.Result{
		OperationID: "op-rejected", Kind: walletbridge.KindSignTx, Status: walletbridge.StatusRejected,
	})
	if !handled || err != nil {
		t.Fatalf("RecordWalletAction = %v, %v", handled, err)
	}
	got := waitNotice(t, h.notifier, func(n Notice) bool { return n.Kind == "payment.status_updated" })
	notice, ok := got.Payload.(paymentTrackingNotice)
	if !ok || notice.ReviewID != d.Review.ID || notice.State != attempt.NotSent || len(notice.ConversationIDs) != 1 || notice.ConversationIDs[0] != "conv-a" {
		t.Fatalf("not-sent notice = %#v", got.Payload)
	}
	wallet := waitNotice(t, h.notifier, func(n Notice) bool { return n.Kind == "wallet.result" })
	if w, ok := wallet.Payload.(WalletResultNotice); !ok || w.Status != "rejected" {
		t.Fatalf("wallet notice = %#v", wallet.Payload)
	}
	select {
	case id := <-passes:
		if id != d.Review.ID {
			t.Fatalf("tracker followed %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no tracker watches the nonce of the rejected payment")
	}
}

func TestStartTrackingResumesWatchedPayments(t *testing.T) {
	h := newTestHarness(t)
	seedDispatch(t, h, "pay-watched", "conv-b")
	if err := h.api.executionStore.BindExecutionOperation(t.Context(), "pay-watched", "op-watched"); err != nil {
		t.Fatal(err)
	}
	if _, err := RecordWalletAction(t.Context(), h.api, walletbridge.Result{
		OperationID: "op-watched", Kind: walletbridge.KindSignTx, Status: walletbridge.StatusRejected,
	}); err != nil {
		t.Fatal(err)
	}
	// The rejected payment left the nonce index, so the next one takes the same nonce.
	active := seedDispatch(t, h, "pay-active", "conv-a")
	ShutdownAPI(h.api)
	restarted := New(Dependencies{Store: h.store, Notifier: h.notifier, Clock: h.clock})
	t.Cleanup(func() { ShutdownAPI(restarted) })
	seen := make(chan string, 8)
	restarted.paymentWork.pass = func(_ context.Context, id string) (TrackPaymentResponse, error) {
		seen <- id
		state := attempt.Final
		if id == "pay-watched" {
			state = attempt.NotSent
		}
		return TrackPaymentResponse{State: state}, nil
	}
	StartExecutionTracking(restarted)
	got := map[string]bool{}
	for len(got) < 2 {
		select {
		case id := <-seen:
			got[id] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("resumed trackers for %v, want %s and %s", got, active.Review.ID, "pay-watched")
		}
	}
}
