package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/walletbridge"
)

// turnDraft returns the id of the draft that turn turnID saved.
func turnDraft(t *testing.T, h *testHarness, turnID string) string {
	t.Helper()
	id, err := h.store.DraftIDForTurn(t.Context(), turnID)
	if err != nil {
		t.Fatalf("draft of turn %s: %v", turnID, err)
	}
	return id
}

// oneTransfer is the argument of a simulate or draft transfer call with one transfer.
func oneTransfer(to, amount, asset, unit string) json.RawMessage {
	t := map[string]string{"recipient": to, "amount": amount, "asset": asset}
	if unit != "" {
		t["unit"] = unit
	}
	raw, _ := json.Marshal(map[string]any{"transfers": []map[string]string{t}})
	return raw
}

// savedDraftReview is the review that a draft tool saved for draft id.
func savedDraftReview(t *testing.T, h *testHarness, id string) execution.Review {
	t.Helper()
	link, err := h.store.PaymentLinkForRecord(t.Context(), id)
	if err != nil {
		t.Fatalf("review of draft %s: %v", id, err)
	}
	review, err := h.api.executionStore.GetExecutionReview(t.Context(), link.ReviewID)
	if err != nil {
		t.Fatal(err)
	}
	return review
}

// turnPayment loads the draft of one call that turn turnID saved, or store.ErrNotFound when
// the turn saved none.
func turnPayment(ctx context.Context, h *testHarness, turnID string) (store.Draft, admittedPayment, error) {
	id, err := h.store.DraftIDForTurn(ctx, turnID)
	if err != nil {
		return store.Draft{}, admittedPayment{}, err
	}
	return h.api.reloadPayment(ctx, id)
}

// recipientHandleRe matches a typed address or a typed ENS name.
var recipientHandleRe = regexp.MustCompile(`\[(?:ADDR|NAME)_[1-9][0-9]*\]`)

// draftSender is the bridge wallet of setupHarnessCleanupRuntime.
var draftSender = core.Address{0x12, 0x34}

// draftFixture is one conversation of a local model on Anvil with a bridge wallet, a
// loopback payment node, the fake simulator and a wallet bridge that opens nothing.
type draftFixture struct {
	h      *testHarness
	node   *paymentNode
	sim    *fakeSimulator
	bridge *openingBridge
	conv   string
	// envs holds the [Environment] block of each turn's first model step.
	envs []string
}

func newDraftFixture(t *testing.T) *draftFixture {
	t.Helper()
	h := newTestHarness(t)
	f := &draftFixture{h: h, node: newPaymentNode(t, h), sim: &fakeSimulator{}, bridge: &openingBridge{}}
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, f.node.srv.URL)
	// The tools reach the node and the fake simulator through the production chain path.
	h.api.paymentChain = h.api.openPaymentChain
	h.api.simOverride = f.sim
	h.api.actionBridge = f.bridge
	// A started payment's tracker would poll the node; these tests watch the approval only.
	h.api.paymentWork.pass = func(context.Context, string) (TrackPaymentResponse, error) {
		return TrackPaymentResponse{}, errors.New("no tracking in this test")
	}
	f.conv = newConversation(t, h)
	return f
}

// environment is the [Environment] block that the current turn sent with the user's text.
func environment(req model.Request) string {
	for i := len(req.History) - 1; i >= 0; i-- {
		if m := req.History[i]; m.Role == model.RoleUser {
			_, env, _ := strings.Cut(m.Text, "[Environment]")
			return env
		}
	}
	return ""
}

// envLine is one line of an environment block, by its label.
func envLine(env, label string) string {
	for _, line := range strings.Split(env, "\n") {
		if rest, ok := strings.CutPrefix(line, label+": "); ok {
			return rest
		}
	}
	return ""
}

// script makes the fixture's model run steps in order and records each turn's environment.
func (f *draftFixture) script(steps ...func(model.Request) (model.Outcome, error)) {
	first := true
	wrapped := make([]func(model.Request) (model.Outcome, error), len(steps))
	for i, step := range steps {
		wrapped[i] = func(req model.Request) (model.Outcome, error) {
			if first {
				first = false
				f.envs = append(f.envs, environment(req))
			}
			return step(req)
		}
	}
	f.h.api.modelAdapter = &scriptedModel{steps: wrapped}
}

// proposeStep drafts amount ETH to the last address handle of the user's typed text.
func proposeStep(amount string) func(model.Request) (model.Outcome, error) {
	return func(req model.Request) (model.Outcome, error) {
		text := ""
		for _, m := range req.History {
			if m.Role == model.RoleUser {
				text = m.Text
			}
		}
		// The environment block after the text names the handles of open drafts too.
		text, _, _ = strings.Cut(text, "[Environment]")
		handles := recipientHandleRe.FindAllString(text, -1)
		if len(handles) == 0 {
			return model.Outcome{}, fmt.Errorf("no address handle in %q", text)
		}
		args := oneTransfer(handles[len(handles)-1], amount, "ETH", "")
		return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: args}}}, nil
	}
}

// draft runs one turn that drafts amount ETH to the address the text names.
func (f *draftFixture) draft(t *testing.T, text, amount string) ChatDoneNotice {
	t.Helper()
	f.script(proposeStep(amount), replyStep("The draft waits for your review."))
	done := sendAndWait(t, f.h, f.conv, text, fmt.Sprintf("req-%d", len(f.envs)))
	if done.State != "proposed" {
		t.Fatalf("draft turn = %+v", done)
	}
	return done
}

// ask runs one turn that answers in words and returns its environment block.
func (f *draftFixture) ask(t *testing.T, text string) string {
	t.Helper()
	f.script(replyStep("OK."))
	if done := sendAndWait(t, f.h, f.conv, text, fmt.Sprintf("req-%d", len(f.envs))); done.State != "answered" {
		t.Fatalf("question turn = %+v", done)
	}
	return f.envs[len(f.envs)-1]
}

// proposals lists the open drafts of the fixture's conversation, as the page does.
func (f *draftFixture) proposals(t *testing.T) []paymentProposal {
	t.Helper()
	out, err := f.h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: f.conv})
	if err != nil {
		t.Fatal(err)
	}
	var open []paymentProposal
	for _, p := range out.Proposals {
		if p.Kind != "closed" {
			open = append(open, p)
		}
	}
	return open
}

func (f *draftFixture) prepare(t *testing.T, ids ...string) paymentReviewView {
	t.Helper()
	out, err := f.h.api.PreparePayment(t.Context(), PreparePaymentRequest{IDs: ids})
	if err != nil {
		t.Fatalf("PreparePayment(%v): %v", ids, err)
	}
	return out.Review
}

func (f *draftFixture) approve(t *testing.T, review paymentReviewView) (ApprovePaymentResponse, error) {
	t.Helper()
	return f.h.api.ApprovePayment(t.Context(), ApprovePaymentRequest{ID: review.ID, RiskHash: review.RiskHash})
}

// payee is the nth of a set of addresses that are no lookalikes of each other.
func payee(n byte) string { return core.Address{n, 0x5a, 0x5a, 17: 0x77, 18: n, 19: n}.Checksum() }

// A conversation holds several open drafts, each with its own id and reference: a second
// request no longer meets a single open dialog. The environment block lists each open draft
// with its reference and state, a discarded draft leaves it, and the page reviews two
// drafts together as one batch, whose record each turn finds through its draft.
func TestSeveralOpenDraftsInOneConversation(t *testing.T) {
	f := newDraftFixture(t)
	var turns, ids []string
	for i := byte(1); i <= 3; i++ {
		done := f.draft(t, "Send 0.01 ETH to "+payee(i), "0.01")
		turns, ids = append(turns, done.TurnID), append(ids, turnDraft(t, f.h, done.TurnID))
	}
	listed := f.proposals(t)
	if len(listed) != 3 {
		t.Fatalf("open drafts = %+v", listed)
	}

	for i, p := range listed {
		// The page lists the newest first.
		want := 2 - i
		if p.ID != ids[want] || p.ID == turns[want] || p.Ref != draftRef(want+1) || len(p.Calls) != 1 ||
			p.Calls[0].Recipient != payee(byte(want+1)) || p.Recipient != payee(byte(want+1)) {
			t.Fatalf("draft %d = %+v", i, p)
		}
	}
	// Each draft tool simulated its draft once and saved the review.
	if n := f.sim.count(); n != 3 {
		t.Fatalf("%d simulations for three drafts", n)
	}
	drafts := envLine(f.ask(t, "Which drafts are open?"), "drafts")
	for _, ref := range []string{"D1", "D2", "D3"} {
		if !regexp.MustCompile(`\b` + ref + ` \(reviewed\): transfer 0\.01 ETH to \[ADDR_[1-9][0-9]*\] on Anvil\b`).MatchString(drafts) {
			t.Fatalf("drafts line %q lacks %s", drafts, ref)
		}
	}
	// Opening a draft shows its saved review without a second simulation.
	if review := f.prepare(t, ids[0]); len(review.Legs) != 1 || f.sim.count() != 3 {
		t.Fatalf("opened review %+v after %d simulations", review, f.sim.count())
	}

	// Old reviews show as expired, a fresh review of D1 shows as reviewed, and a discard of
	// D2 takes it off the list.
	f.h.advance(attempt.StaleAfter)
	f.prepare(t, ids[0])
	if _, err := f.h.api.DiscardPayment(t.Context(), PaymentIDRequest{ID: ids[1]}); err != nil {
		t.Fatal(err)
	}
	drafts = envLine(f.ask(t, "And now?"), "drafts")
	if !strings.Contains(drafts, "D1 (reviewed): ") || strings.Contains(drafts, "D2") || !strings.Contains(drafts, "D3 (review expired): ") {
		t.Fatalf("drafts line after a refresh and a discard = %q", drafts)
	}

	// D1 and D3 go to the wallet together, and each turn records its own request.
	batch := f.prepare(t, ids[0], ids[2])
	if len(batch.Legs) != 2 || batch.Legs[0].Draft != ids[0] || batch.Legs[1].Draft != ids[2] || batch.Legs[0].ID != ids[0] {
		t.Fatalf("batch legs = %+v", batch.Legs)
	}
	if _, err := f.approve(t, batch); err != nil {
		t.Fatalf("ApprovePayment(batch): %v", err)
	}
	if left := f.proposals(t); len(left) != 0 {
		t.Fatalf("drafts left open after the wallet opened = %+v", left)
	}
	for _, i := range []int{0, 2} {
		rec, err := f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: turns[i]})
		if err != nil {
			t.Fatal(err)
		}
		m := onlyMandate(t, rec)
		if m.Action != batch.ID || len(m.Asked) != 2 || m.Approved == nil || !slices.Contains(rec.StoredLocally, storedPaymentText) {
			t.Fatalf("record of turn %d = %+v", i, rec)
		}
	}
	for _, e := range mandateRows(t, f.h.store) {
		if e.TurnID != turns[0] && e.TurnID != turns[2] {
			t.Fatalf("mandate entry filed under %q, not a turn that saved a draft", e.TurnID)
		}
	}
	// Requests are filed under turns, never under a draft's id.
	for _, row := range egressScopes(t, f.h.store) {
		if strings.HasPrefix(row[1], "draft_") {
			t.Fatalf("a %s request was filed under the draft %q", row[0], row[1])
		}
	}
}

// The environment block lists the newest open drafts up to maxEnvironmentDrafts and counts
// the rest.
func TestEnvironmentListsTheNewestDrafts(t *testing.T) {
	f := newDraftFixture(t)
	for i := byte(1); i <= maxEnvironmentDrafts+2; i++ {
		f.draft(t, "Send 0.01 ETH to "+payee(i), "0.01")
	}
	drafts := envLine(f.ask(t, "What is open?"), "drafts")
	refs := regexp.MustCompile(`\bD[0-9]+\b`).FindAllString(drafts, -1)
	if !slices.Equal(refs, []string{"D7", "D6", "D5", "D4", "D3"}) || !strings.HasSuffix(drafts, "; and 2 more") {
		t.Fatalf("drafts line = %q", drafts)
	}
	if n := len(f.proposals(t)); n != maxEnvironmentDrafts+2 {
		t.Fatalf("the page lists %d drafts", n)
	}
}

// seedDraft saves a draft of calls as the draft of a new finished turn of conv.
func seedDraft(t *testing.T, h *testHarness, conv, turnID, draftID string, calls []admittedPayment) store.Draft {
	t.Helper()
	ctx := t.Context()
	if _, _, err := h.store.StartTurn(ctx, store.TurnStart{
		ConversationID: conv,
		User:           store.Message{Role: store.RoleUser, TurnID: turnID, Text: "pay both", Status: store.StatusComplete, CreatedAtMs: 100, UpdatedAtMs: 100},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: turnID, Status: store.StatusStreaming, CreatedAtMs: 100, UpdatedAtMs: 100},
		Turn:           &store.NewTurn{ConfigHash: "cfg", ScreenedUserText: "pay both"},
	}); err != nil {
		t.Fatal(err)
	}
	for i := range calls {
		calls[i].Proposal.ID = draftID
	}
	snapshot, err := encodeDraftCalls(calls)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SaveDraft(ctx, draftID, turnID, snapshot, 100); err != nil {
		t.Fatal(err)
	}
	if err := h.store.FinishTurn(ctx, store.TurnFinish{TurnID: turnID, Status: store.StatusComplete, State: store.TurnProposed, NowMs: 101}); err != nil {
		t.Fatal(err)
	}
	d, err := h.store.GetDraft(ctx, draftID)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// transferCall is one admitted ETH transfer from draftSender to the address behind handle.
func transferCall(t *testing.T, h *testHarness, conv, handle string, wei uint64) admittedPayment {
	t.Helper()
	privacy, err := thread.Open(t.Context(), h.store, conv, thread.Config{Clock: h.clock})
	if err != nil {
		t.Fatal(err)
	}
	ref, ok := privacy.LookupTrustedHandle(handle)
	if !ok {
		t.Fatalf("no handle %s", handle)
	}
	entry, err := privacy.ResolveTrusted(ref)
	if err != nil {
		t.Fatal(err)
	}
	to, err := entry.Address()
	if err != nil {
		t.Fatal(err)
	}
	p := chain.Payment{ChainID: core.Anvil, From: draftSender, To: to, Asset: "ETH", Amount: core.UnitsFromUint64(wei), Decimals: 18}
	return admittedPayment{
		Proposal: paymentProposal{Kind: "admit", Mode: "send", Tier: "reviewed", Asset: "ETH", Amount: p.Amount.FormatDecimals(18), Recipient: to.Checksum()},
		Payment:  &p, Recipient: handle, ProfileID: "rpc", ProfileAt: 100,
	}
}

// A draft holds an ordered list of calls. It is one card, its calls are the legs of one
// review with a record each, each call counts toward the batch limit, and the wallet's
// answer names each call's recipient handle.
func TestDraftOfSeveralCallsIsOneBatch(t *testing.T) {
	f := newDraftFixture(t)
	f.ask(t, "Remember "+payee(1)+" and "+payee(2))
	var handles []string
	privacy, err := thread.Open(t.Context(), f.h.store, f.conv, thread.Config{Clock: f.h.clock})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range privacy.Snapshot().Entries {
		if addrHandleRe.MatchString(e.Handle) {
			handles = append(handles, e.Handle)
		}
	}
	if len(handles) != 2 {
		t.Fatalf("handles = %v", handles)
	}
	d := seedDraft(t, f.h, f.conv, "turn_multi", "draft_multi", []admittedPayment{
		transferCall(t, f.h, f.conv, handles[0], 1_000), transferCall(t, f.h, f.conv, handles[1], 2_000),
	})
	listed := f.proposals(t)
	if len(listed) != 1 || listed[0].ID != d.ID || listed[0].Ref != "D1" || len(listed[0].Calls) != 2 ||
		listed[0].Calls[1].Amount != "0.000000000000002" {
		t.Fatalf("card = %+v", listed)
	}
	review := f.prepare(t, d.ID)
	if len(review.Legs) != 2 || review.Legs[0].ID != "draft_multi" || review.Legs[1].ID != "draft_multi-1" ||
		review.Legs[1].Draft != "draft_multi" || f.sim.count() != 1 {
		t.Fatalf("review legs = %+v, simulations %d", review.Legs, f.sim.count())
	}
	approved, err := f.approve(t, review)
	if err != nil {
		t.Fatalf("ApprovePayment: %v", err)
	}
	if f.sim.count() != 1 {
		t.Fatalf("approval simulated again: %d simulations", f.sim.count())
	}
	if handled, err := RecordWalletAction(t.Context(), f.h.api, walletbridge.Result{
		OperationID: approved.Operation.OperationID, Kind: walletbridge.KindSendBatch, Status: walletbridge.StatusOK, TargetChainID: core.Anvil,
		SendBatch: &walletbridge.SendBatchResult{BatchCallID: "0x01", TxHash: [32]byte{0x0b}, From: draftSender, ChainID: core.Anvil},
	}); !handled || err != nil {
		t.Fatalf("RecordWalletAction = %v, %v", handled, err)
	}
	rec, err := f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_multi"})
	if err != nil {
		t.Fatal(err)
	}
	m := onlyMandate(t, rec)
	if len(m.Asked) != 2 || len(m.Signed) != 1 || len(m.Signed[0].Entry.Calls) != 2 {
		t.Fatalf("mandate = %+v", m)
	}
	for i, call := range m.Signed[0].Entry.Calls {
		if call.Turn != "turn_multi" || call.Decoded.Recipient != handles[i] {
			t.Fatalf("signed call %d = %+v, want recipient %s", i, call, handles[i])
		}
	}

	// Eleven transfers in two drafts are more than one batch holds.
	var six, five []admittedPayment
	for i := range 6 {
		six = append(six, transferCall(t, f.h, f.conv, handles[i%2], uint64(10+i)))
		if i < 5 {
			five = append(five, transferCall(t, f.h, f.conv, handles[i%2], uint64(20+i)))
		}
	}
	a := seedDraft(t, f.h, f.conv, "turn_six", "draft_six", six)
	b := seedDraft(t, f.h, f.conv, "turn_five", "draft_five", five)
	if _, err := f.h.api.PreparePayment(t.Context(), PreparePaymentRequest{IDs: []string{a.ID, b.ID}}); apiCode(err) != "invalid_params" {
		t.Fatalf("a review of eleven transfers: %v", err)
	}
}

// approvalFixture holds one fresh review of a draft to an ENS name on Anvil.
type approvalFixture struct {
	*draftFixture
	world  *accountWorld
	review paymentReviewView
}

func newApprovalFixture(t *testing.T) *approvalFixture {
	t.Helper()
	f := &approvalFixture{draftFixture: newDraftFixture(t),
		world: &accountWorld{ens: map[string]ensRecord{"alice.eth": {addr: aliceENS, primary: "alice.eth"}}}}
	worldNode := f.world.serve(t)
	t.Cleanup(worldNode.Close)
	f.node.forward = worldNode.URL
	f.node.nonce.Store(7)
	done := f.draft(t, "send 0.01 ETH to alice.eth", "0.01")
	_, action, err := f.h.api.reloadPayment(t.Context(), turnDraft(t, f.h, done.TurnID))
	if err != nil || action.ENSName != "alice.eth" || action.Payment.To != aliceENS {
		t.Fatalf("draft = %+v, %v", action, err)
	}
	f.review = f.prepare(t, turnDraft(t, f.h, done.TurnID))
	return f
}

// The check before the native dialog stops a stale review, a changed nonce and a moved ENS
// name before any dialog, with a fixed code. A fresh review opens the wallet with no second
// simulation, and "Refresh simulation" after a nonce change gives a review that opens it.
func TestApprovalRechecksBeforeTheDialog(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(f *approvalFixture)
		code   string
	}{
		{"fresh", func(*approvalFixture) {}, ""},
		{"stale review", func(f *approvalFixture) { f.h.advance(attempt.StaleAfter) }, "review_expired"},
		{"nonce changed", func(f *approvalFixture) { f.node.nonce.Add(1) }, "nonce_changed"},
		{"name moved", func(f *approvalFixture) {
			f.world.mu.Lock()
			f.world.ens["alice.eth"] = ensRecord{addr: core.Address{0x0e, 0x0e}, primary: "alice.eth"}
			f.world.mu.Unlock()
		}, "name_changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newApprovalFixture(t)
			if n := f.sim.count(); n != 1 {
				t.Fatalf("the review simulated %d times", n)
			}
			dialogs := confirmCount(f.h.prompter)
			tc.change(f)
			_, err := f.approve(t, f.review)
			if apiCode(err) != tc.code && (tc.code != "" || err != nil) {
				t.Fatalf("ApprovePayment = %v, want %q", err, tc.code)
			}
			if f.sim.count() != 1 {
				t.Fatalf("the approval simulated: %d simulations in all", f.sim.count())
			}
			if tc.code == "" {
				if confirmCount(f.h.prompter) != dialogs+1 || len(f.bridge.signs) != 1 {
					t.Fatalf("dialogs %d, wallet operations %d", confirmCount(f.h.prompter)-dialogs, len(f.bridge.signs))
				}
				return
			}
			if n := confirmCount(f.h.prompter) - dialogs; n != 0 || len(f.bridge.ops) != 0 {
				t.Fatalf("a failed check showed %d dialogs and opened %d wallet operations", n, len(f.bridge.ops))
			}
			if rows := mandateRows(t, f.h.store); len(rows) != 0 {
				t.Fatalf("a failed check recorded %d mandate entries", len(rows))
			}
			if tc.code != "nonce_changed" {
				return
			}
			fresh, err := f.h.api.RequotePayment(t.Context(), PaymentIDRequest{ID: f.review.ID})
			if err != nil {
				t.Fatalf("Refresh simulation: %v", err)
			}
			if _, err := f.approve(t, fresh.Review); err != nil || len(f.bridge.signs) != 1 || f.sim.count() != 2 {
				t.Fatalf("approval after a refresh = %v, wallet operations %d, simulations %d", err, len(f.bridge.signs), f.sim.count())
			}
		})
	}
}

// Dispatch resolves the name again after the dialog: a name that moves while the dialog is
// open is refused, and the wallet does not open.
func TestDispatchRefusesANameThatMovedDuringTheDialog(t *testing.T) {
	f := newApprovalFixture(t)
	f.h.prompter.mu.Lock()
	f.h.prompter.onConfirm = func(ConfirmRequest) {
		f.world.mu.Lock()
		f.world.ens["alice.eth"] = ensRecord{addr: core.Address{0x0e, 0x0e}, primary: "alice.eth"}
		f.world.mu.Unlock()
	}
	f.h.prompter.mu.Unlock()
	if _, err := f.approve(t, f.review); apiCode(err) != "name_changed" {
		t.Fatalf("ApprovePayment = %v, want name_changed", err)
	}
	if confirmCount(f.h.prompter) != 1 || len(f.bridge.ops) != 0 {
		t.Fatalf("dialogs %d, wallet operations %d", confirmCount(f.h.prompter), len(f.bridge.ops))
	}
	if _, err := f.h.api.executionStore.GetExecution(t.Context(), f.review.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a refused dispatch was stored: %v", err)
	}
}

// Nothing reviews or pays a draft after its turn: no review job and no allowance payment,
// even for an exact send that a verified allowance covers.
func TestNothingReviewsOrPaysADraftAfterItsTurn(t *testing.T) {
	f := newDraftFixture(t)
	payeeAddr := core.Address{0xab, 0x01}
	seedGrantOf(t, f.h, draftSender, "grant-covers", true, false, payeeAddr)
	// After the draft, the model's step makes it an exact send, as only local admission could.
	exact := func(model.Request) (model.Outcome, error) {
		db := store.ExecutionDB(f.h.store)
		var id string
		var snapshot []byte
		if err := db.QueryRowContext(context.Background(), `SELECT id, snapshot FROM drafts ORDER BY created_at_ms DESC LIMIT 1`).Scan(&id, &snapshot); err != nil {
			return model.Outcome{}, err
		}
		var calls []admittedPayment
		if err := json.Unmarshal(snapshot, &calls); err != nil {
			return model.Outcome{}, err
		}
		calls[0].Proposal.Tier, calls[0].LocalExact = "exact", true
		blob, err := encodeDraftCalls(calls)
		if err != nil {
			return model.Outcome{}, err
		}
		sum := sha256.Sum256(blob)
		if _, err := db.ExecContext(context.Background(), `UPDATE drafts SET snapshot = ?, evidence = ? WHERE id = ?`, blob, sum[:], id); err != nil {
			return model.Outcome{}, err
		}
		return model.Outcome{Text: "The draft waits for your review."}, nil
	}
	f.script(proposeStep("0.000000000000001"), exact)
	done := sendAndWait(t, f.h, f.conv, "Send it to "+payeeAddr.Checksum(), "req-exact")
	if done.State != "proposed" {
		t.Fatalf("draft turn = %+v", done)
	}
	if _, action, err := f.h.api.reloadPayment(t.Context(), turnDraft(t, f.h, done.TurnID)); err != nil || action.Proposal.Tier != "exact" {
		t.Fatalf("draft = %+v, %v", action.Proposal, err)
	}
	time.Sleep(300 * time.Millisecond)
	var reviews int
	if err := store.ExecutionDB(f.h.store).QueryRowContext(t.Context(), `SELECT count(*) FROM reviews`).Scan(&reviews); err != nil {
		t.Fatal(err)
	}
	// Only the draft tool's own simulation ran, and only its review is saved.
	if f.sim.count() != 1 || reviews != 1 || confirmCount(f.h.prompter) != 0 {
		t.Fatalf("after the turn: simulations %d, reviews %d, dialogs %d", f.sim.count(), reviews, confirmCount(f.h.prompter))
	}
	f.h.notifier.mu.Lock()
	defer f.h.notifier.mu.Unlock()
	for _, n := range f.h.notifier.notices {
		if strings.HasPrefix(n.Kind, "payment.") || n.Kind == "grant.payment" {
			t.Fatalf("notice %s after the turn: %+v", n.Kind, n.Payload)
		}
		if step, ok := n.Payload.(ChatStepNotice); ok && n.Kind == "chat.step" && strings.Contains(strings.ToLower(fmt.Sprint(step)), "allowance") {
			t.Fatalf("an allowance step ran: %+v", step)
		}
	}
}

// With Explain only on, a draft, discard or save_contact call is denied explain_only and
// writes nothing, a read and a simulation still run, and the environment block says so.
func TestExplainOnlyDeniesDraftsAndKeepsReads(t *testing.T) {
	h := newTestHarness(t)
	rpcSrv, _ := newFakeBalanceRPC(t, core.Anvil)
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, rpcSrv.URL)
	conv := newConversation(t, h)
	out, err := h.api.SetExplainOnly(t.Context(), SetExplainOnlyRequest{ConversationID: conv, On: true})
	if err != nil || !out.Conversation.ExplainOnly {
		t.Fatalf("SetExplainOnly = %+v, %v", out, err)
	}
	if got, err := h.api.GetConversation(t.Context(), GetConversationRequest{ConversationID: conv}); err != nil || !got.Conversation.ExplainOnly {
		t.Fatalf("GetConversation = %+v, %v", got.Conversation, err)
	}
	var env string
	var denied, discarded, contact, simulated, read turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			env = environment(req)
			return proposeStep("0.01")(req)
		},
		keepResult(t, &denied, callStep(discardDraftTool, func([]string) json.RawMessage { return json.RawMessage(`{"draft":"D1"}`) })),
		keepResult(t, &discarded, callStep(saveContactTool, func(hs []string) json.RawMessage {
			return json.RawMessage(`{"label":"Bob","address":"` + hs[0] + `"}`)
		})),
		keepResult(t, &contact, callStep(simulateTransferTool, func(hs []string) json.RawMessage { return oneTransfer(hs[0], "0.01", "ETH", "") })),
		keepResult(t, &simulated, func(model.Request) (model.Outcome, error) {
			return model.Outcome{Calls: []model.Call{{Name: chainBalanceTool, Args: json.RawMessage(`{"account":"[MY_WALLET]","assets":["ETH"]}`)}}}, nil
		}),
		keepResult(t, &read, replyStep("Explain only is on, so I made no draft.")),
	}}
	done := sendAndWait(t, h, conv, "Send 0.01 ETH to "+payee(1), "req-explain")
	if done.State != "answered" || read.Status != turn.StatusOK || simulated.Status != turn.StatusOK {
		t.Fatalf("turn %+v, simulation %+v, read %+v", done, simulated, read)
	}
	for _, res := range []turn.Result{denied, discarded, contact} {
		if res.Status != turn.StatusDenied || res.Code != turn.CodeExplainOnly {
			t.Fatalf("a call with an effect ran under explain only: %+v", res)
		}
	}
	if n := tableRows(t, h.store, "contacts"); n != 0 || len(h.prompter.confirmReqs) != 0 {
		t.Fatalf("explain only: %d contacts, %d dialogs", n, len(h.prompter.confirmReqs))
	}
	if envLine(env, "explain only") != "on" {
		t.Fatalf("environment = %q", env)
	}
	if _, err := h.store.DraftIDForTurn(t.Context(), done.TurnID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("explain only saved a draft: %v", err)
	}
	if _, err := h.api.SetExplainOnly(t.Context(), SetExplainOnlyRequest{ConversationID: "missing", On: true}); apiCode(err) != "not_found" {
		t.Fatalf("SetExplainOnly of an unknown conversation: %v", err)
	}
}

// A turn reads Explain only when it starts: a change during the turn applies from the next
// turn, both ways.
func TestExplainOnlyAppliesFromTheNextTurn(t *testing.T) {
	f := newDraftFixture(t)
	set := func(on bool) {
		if _, err := f.h.api.SetExplainOnly(context.Background(), SetExplainOnlyRequest{ConversationID: f.conv, On: on}); err != nil {
			t.Error(err)
		}
	}
	draftWhile := func(change func()) func(model.Request) (model.Outcome, error) {
		return func(req model.Request) (model.Outcome, error) {
			change()
			return proposeStep("0.01")(req)
		}
	}
	var result turn.Result
	after := func(req model.Request) (model.Outcome, error) {
		result = lastToolResult(t, req)
		return model.Outcome{Text: "Done."}, nil
	}
	for i, tc := range []struct {
		change func()
		state  string
		status turn.Status
		env    string
	}{
		{func() { set(true) }, "proposed", turn.StatusOK, "off"},
		{func() { set(false) }, "answered", turn.StatusDenied, "on"},
		{func() {}, "proposed", turn.StatusOK, "off"},
	} {
		f.script(draftWhile(tc.change), after)
		done := sendAndWait(t, f.h, f.conv, "Send 0.01 ETH to "+payee(byte(i+1)), fmt.Sprintf("req-%d", i))
		if done.State != tc.state || result.Status != tc.status || envLine(f.envs[i], "explain only") != tc.env {
			t.Fatalf("turn %d = %+v, result %+v, explain only %q", i, done, result, envLine(f.envs[i], "explain only"))
		}
	}
	if n := len(f.proposals(t)); n != 2 {
		t.Fatalf("open drafts = %d", n)
	}
}

// A spoken amount typed over with another value closes the draft and saves a new draft with
// its own id and reference, the typed amount and no spoken warning (DA-58, spec 11.2). The
// page then reviews the new draft and the approval reaches the dialog and the wallet; the
// old draft can no longer be reviewed, and the new amount cannot change this way again.
func TestRevisedSpokenAmountIsANewDraft(t *testing.T) {
	f := newDraftFixture(t)
	ctx := t.Context()
	msg := "Send 0.01 ETH to " + payee(1)
	f.h.api.handleVoiceEvent(VoiceEvent{Type: "final", Engine: VoiceEngineAppleNew, Text: msg})
	done := f.draft(t, msg, "0.01")
	old := turnDraft(t, f.h, done.TurnID)
	if _, call, err := f.h.api.reloadPayment(ctx, old); err != nil || !slices.Contains(call.Proposal.Warnings, warnSpokenAmount) {
		t.Fatalf("spoken draft = %+v, %v", call.Proposal, err)
	}
	spoken := f.prepare(t, old)
	res, err := f.h.api.RevisePaymentAmount(ctx, RevisePaymentAmountRequest{ID: spoken.Legs[0].ID, Amount: "0.02"})
	if err != nil {
		t.Fatalf("RevisePaymentAmount: %v", err)
	}
	p := res.Proposal
	if p.ID == old || p.Ref != "D2" || p.Amount != "0.02" || slices.Contains(p.Warnings, warnSpokenAmount) || len(p.Calls) != 1 || p.Calls[0].ID != p.ID {
		t.Fatalf("new draft = %+v", p)
	}
	if d, err := f.h.store.GetDraft(ctx, old); err != nil || !d.Closed {
		t.Fatalf("old draft = %+v, %v", d, err)
	}
	if id := turnDraft(t, f.h, done.TurnID); id != p.ID {
		t.Fatalf("the turn's draft is %s, want the new draft %s", id, p.ID)
	}
	if _, err := f.h.api.PreparePayment(ctx, PreparePaymentRequest{IDs: []string{old}}); apiCode(err) != "review_changed" {
		t.Fatalf("review of the old draft: %v", err)
	}
	review := f.prepare(t, p.ID)
	if len(review.Legs) != 1 || review.Legs[0].Amount != "0.02" || review.Legs[0].Spoken || review.Legs[0].Draft != p.ID {
		t.Fatalf("review of the new draft = %+v", review.Legs)
	}
	dialogs := confirmCount(f.h.prompter)
	if _, err := f.approve(t, review); err != nil {
		t.Fatalf("ApprovePayment: %v", err)
	}
	f.bridge.mu.Lock()
	ops := len(f.bridge.ops)
	f.bridge.mu.Unlock()
	if confirmCount(f.h.prompter) != dialogs+1 || ops != 1 {
		t.Fatalf("%d dialogs and %d wallet operations after the approval", confirmCount(f.h.prompter)-dialogs, ops)
	}
	if _, err := f.h.api.RevisePaymentAmount(ctx, RevisePaymentAmountRequest{ID: review.Legs[0].ID, Amount: "0.03"}); apiCode(err) == "" {
		t.Fatal("a typed amount changed again")
	}
}

// A contact re-pointed after the review stops the approval before the dialog: the member's
// draft no longer matches what was reviewed.
func TestApprovalStopsWhenTheContactChanged(t *testing.T) {
	f := newDraftFixture(t)
	ctx := t.Context()
	if err := f.h.store.AddContact(ctx, store.Contact{ID: "c-al", Label: "Alice", LabelKey: "alice", Address: payee(1), ConfirmedAtMs: 1, CreatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	contactRe := regexp.MustCompile(`\[CONTACT_[1-9][0-9]*\]`)
	f.script(func(req model.Request) (model.Outcome, error) {
		text, _, _ := strings.Cut(lastUserText(req), "[Environment]")
		h := contactRe.FindString(text)
		if h == "" {
			return model.Outcome{}, fmt.Errorf("no contact handle in %q", text)
		}
		return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(h, "0.01", "ETH", "")}}}, nil
	}, replyStep("Drafted."))
	done := sendAndWait(t, f.h, f.conv, "send 0.01 ETH to Alice", "req-c")
	if done.State != "proposed" {
		t.Fatalf("turn = %+v", done)
	}
	review := f.prepare(t, turnDraft(t, f.h, done.TurnID))
	if err := f.h.store.DeleteContact(ctx, "c-al"); err != nil {
		t.Fatal(err)
	}
	if err := f.h.store.AddContact(ctx, store.Contact{ID: "c-al2", Label: "Alice", LabelKey: "alice", Address: payee(3), ConfirmedAtMs: 2, CreatedAtMs: 2}); err != nil {
		t.Fatal(err)
	}
	dialogs := confirmCount(f.h.prompter)
	if _, err := f.approve(t, review); apiCode(err) != "review_changed" {
		t.Fatalf("approval after the contact changed: %v", err)
	}
	f.bridge.mu.Lock()
	ops := len(f.bridge.ops)
	f.bridge.mu.Unlock()
	if confirmCount(f.h.prompter) != dialogs || ops != 0 {
		t.Fatalf("%d dialogs and %d wallet operations after a contact change", confirmCount(f.h.prompter)-dialogs, ops)
	}
}

// Opening a draft reuses the draft tool's saved review only while it holds exactly the
// draft's calls: once the draft changes, the page never gets the old review.
func TestSavedReviewMustHoldTheDraftAsItStands(t *testing.T) {
	f := newDraftFixture(t)
	ctx := t.Context()
	id := turnDraft(t, f.h, f.draft(t, "Send 0.01 ETH to "+payee(1), "0.01").TurnID)
	saved := f.prepare(t, id)
	if saved.Legs[0].Amount != "0.01" || f.sim.count() != 1 {
		t.Fatalf("the saved review was not reused: %+v after %d simulations", saved.Legs, f.sim.count())
	}
	d, err := f.h.api.loadDraft(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	calls := slices.Clone(d.Calls)
	payment := *calls[0].Payment
	payment.Amount = core.UnitsFromUint64(20_000_000_000_000_000)
	calls[0].Payment, calls[0].Proposal.Amount = &payment, "0.02"
	snapshot, err := encodeDraftCalls(calls)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.h.store.ChangeDraft(ctx, d.Draft, snapshot, false); err != nil {
		t.Fatal(err)
	}
	out, err := f.h.api.PreparePayment(ctx, PreparePaymentRequest{IDs: []string{id}})
	if err == nil && (out.Review.ID == saved.ID || out.Review.Legs[0].Amount != "0.02") {
		t.Fatalf("a changed draft got the old review: %+v", out.Review.Legs)
	}
	if f.sim.count() != 2 {
		t.Fatalf("a changed draft was not simulated again: %d simulations", f.sim.count())
	}
}

// A spoken swap amount gets the spoken warning, so the approval needs the typed amount. The
// swap cannot take another amount on the review, because it needs a new quote; typing its
// own amount confirms it.
func TestSpokenSwapAmountNeedsTyping(t *testing.T) {
	h := newTestHarness(t)
	rpcSrv, _ := newFakeBalanceRPC(t, core.Sepolia)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, rpcSrv.URL)
	ctx := t.Context()
	msg := "swap 0.01 ETH for USDC"
	h.api.handleVoiceEvent(VoiceEvent{Type: "final", Engine: VoiceEngineAppleNew, Text: msg})
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		callStep(draftSwapTool, func([]string) json.RawMessage {
			return json.RawMessage(`{"sell_asset":"ETH","buy_asset":"USDC","amount":"0.01"}`)
		}),
		replyStep("Drafted."),
	}}
	done := sendAndWait(t, h, newConversation(t, h), msg, "swap")
	id := turnDraft(t, h, done.TurnID)
	if _, call, err := h.api.reloadPayment(ctx, id); err != nil || !slices.Contains(call.Proposal.Warnings, warnSpokenAmount) {
		t.Fatalf("spoken swap draft = %+v, %v", call.Proposal, err)
	}
	out, err := h.api.PreparePayment(ctx, PreparePaymentRequest{IDs: []string{id}})
	if err != nil || len(out.Review.Legs) != 1 || !out.Review.Legs[0].Spoken || out.Review.Legs[0].Swap == "" {
		t.Fatalf("swap review = %+v, %v", out.Review.Legs, err)
	}
	review := out.Review
	h.api.actionBridge = stubActionBridge{}
	if _, err := h.api.RevisePaymentAmount(ctx, RevisePaymentAmountRequest{ID: review.Legs[0].ID, Amount: "0.02"}); apiCode(err) != "swap_amount_fixed" {
		t.Fatalf("revise of a swap amount: %v", err)
	}
	if d, err := h.store.GetDraft(ctx, id); err != nil || d.Closed {
		t.Fatalf("a refused revise changed the draft: %+v, %v", d, err)
	}
	dialogs := confirmCount(h.prompter)
	req := ApprovePaymentRequest{ID: review.ID, RiskHash: review.RiskHash}
	if _, err := h.api.ApprovePayment(ctx, req); apiCode(err) != "spoken_amount_unconfirmed" {
		t.Fatalf("approval without the typed amount: %v", err)
	}
	req.ConfirmSpokenAmounts = []string{"0.010"}
	if _, err := h.api.ApprovePayment(ctx, req); apiCode(err) == "spoken_amount_unconfirmed" {
		t.Fatal("the typed swap amount did not confirm it")
	}
	if confirmCount(h.prompter) != dialogs {
		t.Fatal("the wallet dialog opened for an unconfirmed spoken swap")
	}
	// Typing its own amount on the review confirms it as a new draft without the warning.
	res, err := h.api.RevisePaymentAmount(ctx, RevisePaymentAmountRequest{ID: review.Legs[0].ID, Amount: "0.01"})
	if err != nil || res.Proposal.Amount != "0.01" || res.Proposal.SwapFor != "USDC" || slices.Contains(res.Proposal.Warnings, warnSpokenAmount) {
		t.Fatalf("revise with the swap's own amount = %+v, %v", res.Proposal, err)
	}
}

// The save_contact dialog, shown after outside text, says that an address came from an ENS
// name the user typed.
func TestSaveContactDialogNamesTheENSOrigin(t *testing.T) {
	h, conv := newPaymentHarness(t)
	addr := mustAddress(t, payee(5))
	if err := h.store.SaveENSLookup(t.Context(), store.ENSLookup{ConversationID: conv, TurnSeq: 1, Name: "carol.eth", Address: addr,
		ChainID: uint64(core.Anvil), BlockNumber: 1, ResolvedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	coord, _, err := h.api.screenUserTurn(t.Context(), conv, 1, "Save carol.eth as Carol", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	scope := toolScope{api: h.api, privacy: coord, seq: 1}
	if origin, err := scope.addressOrigin(t.Context(), addr); err != nil || !strings.Contains(origin, "the address of the ENS name carol.eth that you typed in this chat") {
		t.Fatalf("origin = %q, %v", origin, err)
	}
}

// save_contact refuses a label that a saved contact already has, and a label with a control
// or format character, such as a direction override, before any dialog. The Settings path
// refuses a control character and a direction control, and keeps the other format
// characters, because names in some scripts need a joiner.
func TestSaveContactRefusesATakenOrHiddenLabel(t *testing.T) {
	h, conv := newPaymentHarness(t)
	if err := h.store.AddContact(t.Context(), store.Contact{ID: "c-bob", Label: "Bob", LabelKey: "bob", Address: payee(2), ConfirmedAtMs: 1, CreatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	for label, code := range map[string]string{"bob": "contact_label_exists", "Bob\u202eevil": "invalid_label", "Bo\u200bb": "invalid_label"} {
		res, _ := saveContactTurn(t, h, conv, "Save "+payee(3)+" as a contact", label, "")
		if res.Code != code || confirmCount(h.prompter) != 0 || tableRows(t, h.store, "contacts") != 1 {
			t.Fatalf("label %q: result %+v, %d dialogs, %d contacts", label, res, confirmCount(h.prompter), tableRows(t, h.store, "contacts"))
		}
	}
	if _, err := h.api.AddContact(t.Context(), AddContactRequest{Label: "Eve\u202e", Address: payee(4)}); apiCode(err) != "invalid_params" || confirmCount(h.prompter) != 0 {
		t.Fatalf("Settings with a direction override: %v", err)
	}
	for raw, ok := range map[string]bool{"Bob  Smith": true, "Bob\tSmith": true, "Bob\x00": false, "\u2066Bob": false, "Eve\u202e": false,
		"Ann\u00adMarie": true, "\u0646\u06cc\u0645\u200c\u0631\u0648\u0632": true, "Ann\u200e": true} {
		if _, _, got := contactLabel(raw); got != ok {
			t.Errorf("contactLabel(%q) ok = %v, want %v", raw, got, ok)
		}
	}
}
