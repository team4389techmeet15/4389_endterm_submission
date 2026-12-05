package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/permission"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/record"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// A raw address: 0x and exactly 40 hex digits that are not part of a longer hex run.
var rawAddressInText = regexp.MustCompile(`0x[0-9a-fA-F]{40}([^0-9a-fA-F]|$)`)

// openingBridge stands in for the wallet bridge: it persists each operation through its
// BeforeOpen hook, as the real bridge does, and opens nothing.
type openingBridge struct {
	mu       sync.Mutex
	ops      []walletbridge.Operation
	signs    []walletbridge.SignTxRequest
	calls    []walletbridge.SignCallRequest
	disables []walletbridge.DisableGrantRequest
	batches  []walletbridge.SendBatchRequest
}

func (b *openingBridge) open(ctx context.Context, kind walletbridge.OperationKind, chainID core.ChainID, before func(context.Context, walletbridge.Operation) error) (walletbridge.Operation, error) {
	b.mu.Lock()
	op := walletbridge.Operation{
		OperationID: strings.Repeat("0", 31) + string(rune('a'+len(b.ops))), Kind: kind, MatchingCode: "1234",
		TargetChainID: chainID, ExpiresAt: time.UnixMilli(1760000000000).Add(10 * time.Minute),
	}
	b.mu.Unlock()
	if before != nil {
		if err := before(ctx, op); err != nil {
			return walletbridge.Operation{}, err
		}
	}
	b.mu.Lock()
	b.ops = append(b.ops, op)
	b.mu.Unlock()
	return op, nil
}

func (b *openingBridge) StartSignTx(ctx context.Context, _ string, req walletbridge.SignTxRequest) (walletbridge.Operation, error) {
	b.mu.Lock()
	b.signs = append(b.signs, req)
	b.mu.Unlock()
	return b.open(ctx, walletbridge.KindSignTx, req.ChainID, req.BeforeOpen)
}
func (b *openingBridge) StartSendBatch(ctx context.Context, _ string, req walletbridge.SendBatchRequest) (walletbridge.Operation, error) {
	b.mu.Lock()
	b.batches = append(b.batches, req)
	b.mu.Unlock()
	return b.open(ctx, walletbridge.KindSendBatch, req.ChainID, req.BeforeOpen)
}
func (b *openingBridge) StartRequestGrant(ctx context.Context, _ string, req walletbridge.RequestGrantRequest) (walletbridge.Operation, error) {
	return b.open(ctx, walletbridge.KindRequestGrant, req.ChainID, req.BeforeOpen)
}
func (b *openingBridge) StartSignCall(ctx context.Context, _ string, req walletbridge.SignCallRequest) (walletbridge.Operation, error) {
	b.mu.Lock()
	b.calls = append(b.calls, req)
	b.mu.Unlock()
	return b.open(ctx, walletbridge.KindSignCall, req.ChainID, req.BeforeOpen)
}
func (b *openingBridge) StartDisableGrant(ctx context.Context, _ string, req walletbridge.DisableGrantRequest) (walletbridge.Operation, error) {
	b.mu.Lock()
	b.disables = append(b.disables, req)
	b.mu.Unlock()
	return b.open(ctx, walletbridge.KindDisableGrant, req.ChainID, req.BeforeOpen)
}

// availableBridge reports the loopback wallet bridge as bound.
type availableBridge struct{ unavailableBridge }

func (availableBridge) Available() bool { return true }

// mandateFixture is one conversation with a connected bridge wallet and an active fixture
// RPC, whose proposals name recipients the conversation's vault holds.
type mandateFixture struct {
	h      *testHarness
	rp     store.RPCProfile
	conv   string
	sender core.Address
	seq    int
	bridge *openingBridge
	// handle is the recipient handle the screening gave each proposal turn.
	handle map[string]string
	// bound marks the chats whose first turn bound the model connection.
	bound map[string]bool
}

func newMandateFixture(t *testing.T) *mandateFixture {
	t.Helper()
	h := newTestHarness(t)
	return newMandateFixtureAt(t, h, activateFixtureRPC(t, h, fixtureNode(t)), core.Address{0x11})
}

// newMandateFixtureAt builds the fixture on an active RPC profile and a sender.
func newMandateFixtureAt(t *testing.T, h *testHarness, rp store.RPCProfile, sender core.Address) *mandateFixture {
	t.Helper()
	f := &mandateFixture{h: h, rp: rp, sender: sender, bridge: &openingBridge{}, handle: map[string]string{}, bound: map[string]bool{}}
	chainID := uint64(core.Anvil)
	if err := h.store.SetWalletState(t.Context(), store.WalletState{Source: store.WalletSourceBridge, Address: f.sender, ReportedChainID: &chainID, UpdatedAtMs: 100}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertModelConnection(t.Context(), store.ModelConnection{
		ID: "m1", Label: "Local", Adapter: "openai", Preset: "llama-server", SafeOrigin: "http://127.0.0.1:8080",
		BaseURL: "http://127.0.0.1:8080/v1", ModelID: "qwen", AuthKind: store.AuthNone, CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	f.newChat(t)
	h.api.actionBridge = f.bridge
	return f
}

// newChat makes the next proposals land in a new conversation.
func (f *mandateFixture) newChat(t *testing.T) {
	t.Helper()
	f.conv = newConversation(t, f.h)
}

// propose stores a finished proposal turn "send <amount wei> ETH to <to>" whose screened
// text and recipient handle come from the conversation's real screening.
func (f *mandateFixture) propose(t *testing.T, turnID string, to core.Address, amount uint64) (store.Draft, chain.Payment) {
	t.Helper()
	ctx := t.Context()
	f.seq++
	privacy, err := thread.Open(ctx, f.h.store, f.conv, thread.Config{Clock: f.h.clock})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := privacy.BindWallet(ctx, f.sender, f.seq); err != nil {
		t.Fatal(err)
	}
	screened, err := privacy.ScreenNewUserTurn(ctx, f.seq, "send it to "+to.Checksum(), thread.UserTurn{})
	if err != nil {
		t.Fatal(err)
	}
	handle := regexp.MustCompile(`\[ADDR_[0-9]+\]`).FindString(screened.Text)
	if handle == "" {
		t.Fatalf("screened text %q has no address handle", screened.Text)
	}
	f.handle[turnID] = handle
	start := store.TurnStart{
		ConversationID: f.conv,
		User:           store.Message{Role: store.RoleUser, TurnID: turnID, Text: "send it to " + to.Checksum(), Status: store.StatusComplete, CreatedAtMs: 100 + int64(f.seq), UpdatedAtMs: 100},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: turnID, Status: store.StatusStreaming, CreatedAtMs: 100, UpdatedAtMs: 100},
		Turn:           &store.NewTurn{ConfigHash: "cfg", ScreenedUserText: screened.Text},
	}
	if !f.bound[f.conv] {
		start.Bind = &store.ConversationBinding{ConnectionID: "m1", Fingerprint: "fp1", Label: "local"}
		f.bound[f.conv] = true
	}
	if _, _, err := f.h.store.StartTurn(ctx, start); err != nil {
		t.Fatal(err)
	}
	p := chain.Payment{ChainID: core.Anvil, From: f.sender, To: to, Asset: "ETH", Amount: core.UnitsFromUint64(amount), Decimals: 18}
	blob, err := json.Marshal(admittedPayment{
		Proposal: paymentProposal{ID: turnID, Kind: "admit", Mode: "send", Tier: "reviewed", Asset: "ETH", Amount: p.Amount.FormatDecimals(18), Recipient: to.Checksum()},
		Payment:  &p, Recipient: handle, ProfileID: f.rp.ID, ProfileAt: f.rp.UpdatedAtMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.store.SaveDraft(ctx, turnID, turnID, blob, 100); err != nil {
		t.Fatal(err)
	}
	if err := f.h.store.FinishTurn(ctx, store.TurnFinish{TurnID: turnID, Status: store.StatusComplete, State: store.TurnProposed, NowMs: 101}); err != nil {
		t.Fatal(err)
	}
	row, err := f.h.store.GetDraft(ctx, turnID)
	if err != nil {
		t.Fatal(err)
	}
	return row, p
}

// review saves a review of the proposals, ready for approval.
func (f *mandateFixture) review(t *testing.T, id string, contract map[core.Address]bool, intents []store.Draft, payments []chain.Payment) execution.Review {
	t.Helper()
	var members []execution.Member
	var legs []chain.Payload
	for i, intent := range intents {
		r, err := record.New(record.Identity{ID: intent.ID, PlanID: intent.ID, ThreadID: intent.ConversationID, TurnID: intent.ID})
		if err != nil {
			t.Fatal(err)
		}
		leg, err := build.Transfer(payments[i])
		if err != nil {
			t.Fatal(err)
		}
		legs = append(legs, leg)
		if r, err = r.Ready(payments[i], leg.Hash()); err != nil {
			t.Fatal(err)
		}
		members = append(members, execution.Member{Record: r.Snapshot(), Evidence: intent.Evidence, IntentID: intent.ID})
	}
	payload := legs[0]
	if len(legs) > 1 {
		var err error
		if payload, err = build.Batch(core.Anvil, f.sender, legs); err != nil {
			t.Fatal(err)
		}
	}
	if contract == nil {
		contract = map[core.Address]bool{}
	}
	rev := execution.Review{
		ID: id, Members: members, Payload: payload, CreatedAt: f.h.clock(), Recipients: contract,
		Quote: attempt.FeeQuote{GasLimit: 21000, MaxFee: core.UnitsFromUint64(5)}, FeeCap: core.UnitsFromUint64(1_000_000),
	}
	if err := f.h.api.executionStore.SaveExecutionReview(t.Context(), rev); err != nil {
		t.Fatal(err)
	}
	return rev
}

// approve runs ApprovePayment. The fixture chain cannot finish a dispatch, so after an
// approval the call fails past the dialog.
func (f *mandateFixture) approve(t *testing.T, rev execution.Review, allow bool) error {
	t.Helper()
	f.h.prompter.mu.Lock()
	f.h.prompter.confirmAllow = allow
	f.h.prompter.mu.Unlock()
	risk := rev.RiskHash()
	// The review card's tick for a contract recipient: ApprovePayment ignores it when the
	// review pays no contract.
	_, err := f.h.api.ApprovePayment(t.Context(), ApprovePaymentRequest{ID: rev.ID, RiskHash: hex.EncodeToString(risk[:]), AcknowledgeContracts: true})
	return err
}

// dispatch starts the dispatch of an approved review and binds it to a wallet operation,
// as ApprovePayment does on a chain that can simulate.
func (f *mandateFixture) dispatch(t *testing.T, rev execution.Review, operationID string) {
	t.Helper()
	ctx := t.Context()
	now := f.h.clock()
	mode, batchID := permission.Manual, ""
	if len(rev.Members) > 1 {
		mode, batchID = permission.ManualBatch, rev.ID
	}
	var batch []permission.BatchMember
	for _, m := range rev.Members {
		batch = append(batch, permission.BatchMember{RecordID: m.Record.ID, Revision: m.Record.Revision, Payment: m.Record.Payment,
			PayloadHash: m.Record.PayloadHash, RiskHash: rev.RiskHash(), IntentMatched: true, RiskConfirmed: true, ContactUnchanged: true, ManualOnly: true})
	}
	d := execution.Dispatch{Review: rev, Version: 1, StartedAt: now}
	for _, m := range rev.Members {
		r, err := record.Restore(m.Record)
		if err != nil {
			t.Fatal(err)
		}
		input := permission.Input{
			Mode: mode, BatchID: batchID, Payment: m.Record.Payment, RecordID: m.Record.ID, Revision: m.Record.Revision,
			PayloadHash: rev.Payload.Hash(), RiskHash: rev.RiskHash(), IntentMatched: true, SimulationPassed: true,
			RiskConfirmed: true, ContactUnchanged: true, BatchMembers: batch, Now: now,
			Wallet: &permission.Wallet{Connected: true, Account: f.sender, ChainID: core.Anvil},
		}
		a, err := attempt.New(rev.ID+"/"+m.Record.ID, r, permission.Evaluate(input), rev.Quote, now)
		if err != nil {
			t.Fatal(err)
		}
		if a, err = a.BeginWallet(); err != nil {
			t.Fatal(err)
		}
		if r, err = r.MarkDispatchStarted(); err != nil {
			t.Fatal(err)
		}
		d.Attempts = append(d.Attempts, a.Snapshot())
		d.Records = append(d.Records, r.Snapshot())
	}
	if err := f.h.api.executionStore.ConfirmExecutionReview(ctx, rev.ID, rev.RiskHash(), now); err != nil {
		t.Fatal(err)
	}
	if err := f.h.api.executionStore.BeginExecution(ctx, d, now); err != nil {
		t.Fatal(err)
	}
	if err := f.h.api.executionStore.BindExecutionOperation(ctx, rev.ID, operationID); err != nil {
		t.Fatal(err)
	}
}

func signResult(operationID string, tx [32]byte, from core.Address) walletbridge.Result {
	return walletbridge.Result{
		OperationID: operationID, Kind: walletbridge.KindSignTx, Status: walletbridge.StatusOK, TargetChainID: core.Anvil,
		SignTx: &walletbridge.SignTxResult{TxHash: tx, From: from, ChainID: core.Anvil},
	}
}

func mandateRows(t *testing.T, st *store.Store) []store.MandateEntry {
	t.Helper()
	rows, err := store.ExecutionDB(st).QueryContext(context.Background(),
		`SELECT seq, COALESCE(turn_id, ''), COALESCE(grant_operation_id, ''), kind, action_id, body FROM mandate_entries ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []store.MandateEntry
	for rows.Next() {
		var e store.MandateEntry
		var kind string
		if err := rows.Scan(&e.Seq, &e.TurnID, &e.GrantOperationID, &kind, &e.ActionID, &e.Body); err != nil {
			t.Fatal(err)
		}
		e.Kind = store.MandateKind(kind)
		out = append(out, e)
	}
	return out
}

// requireNoRawValues fails if a stored entry, of a turn, a grant or a call action, holds a
// raw address.
func requireNoRawValues(t *testing.T, st *store.Store) {
	t.Helper()
	for _, e := range mandateRows(t, st) {
		if rawAddressInText.MatchString(e.Body) {
			t.Fatalf("%s entry holds a raw address: %s", e.Kind, e.Body)
		}
	}
	callMandateRows(t, st)
}

func onlyMandate(t *testing.T, rec ActionRecord) MandateRecord {
	t.Helper()
	if len(rec.Mandates) != 1 {
		t.Fatalf("mandates = %+v", rec.Mandates)
	}
	return rec.Mandates[0]
}

func TestDeclinedPaymentRecordsTheRequestAndTheDecision(t *testing.T) {
	f := newMandateFixture(t)
	to := core.Address{0x22}
	intent, p := f.propose(t, "turn_one", to, 7)
	rev := f.review(t, "rev-one", nil, []store.Draft{intent}, []chain.Payment{p})
	if err := f.approve(t, rev, false); errCode(err) != "approval_declined" {
		t.Fatalf("ApprovePayment = %v", err)
	}
	requireNoRawValues(t, f.h.store)
	rec, err := f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_one"})
	if err != nil {
		t.Fatal(err)
	}
	m := onlyMandate(t, rec)
	if !m.Linked || len(m.Problems) != 0 || m.Subject != mandatePayment || m.Action != "rev-one" || len(m.Signed) != 0 || m.Approved == nil {
		t.Fatalf("mandate = %+v", m)
	}
	if len(m.Asked) != 1 || !m.Asked[0].Intact || !m.Asked[0].Current {
		t.Fatalf("asked = %+v", m.Asked)
	}
	asked := m.Asked[0].Entry
	turn := turnsOf(t, f.h.store, f.conv)[0]
	if asked.Turn != "turn_one" || asked.Message != turn.UserMessageID || asked.Text != turn.ScreenedUserText ||
		asked.Intent != hex.EncodeToString(intent.Evidence[:]) || asked.AtMs != turn.CreatedAtMs {
		t.Fatalf("asked entry = %+v, turn %+v", asked, turn)
	}
	c := asked.Constraints
	h1 := f.handle["turn_one"]
	if !slices.Equal(c.Recipients, []string{h1}) || !strings.Contains(asked.Text, h1) || c.Amount != p.Amount.FormatDecimals(18) || c.Asset != "ETH" || c.Chain != core.Anvil || c.Mode != "send" {
		t.Fatalf("constraints = %+v", c)
	}
	ap := m.Approved.Entry
	if ap.Decision != decisionDeclined || ap.Action != "rev-one" || !slices.Equal(ap.Binds, []string{m.Asked[0].Hash}) || !m.Approved.Intact {
		t.Fatalf("approval = %+v", ap)
	}
	shown := f.h.prompter.lastConfirm()
	if ap.Dialog.Title != shown.Title || ap.Dialog.Confirm != shown.ConfirmLabel || ap.Dialog.Cancel != shown.CancelLabel ||
		ap.Dialog.Message[0].Text != p.Amount.FormatDecimals(18)+" ETH to "+h1 || ap.Dialog.Message[0].Turn != "turn_one" ||
		ap.Dialog.Detail[0].Text != "Network "+core.Anvil.Name()+" from [MY_WALLET]." {
		t.Fatalf("dialog = %+v, shown %+v", ap.Dialog, shown)
	}
	risk := rev.RiskHash()
	if ap.RiskHash != hex.EncodeToString(risk[:]) {
		t.Fatalf("approval risk hash %s", ap.RiskHash)
	}
	// The legend resolves each handle of the record in its conversation.
	want := []HandleValue{{Handle: h1, Value: to.Checksum(), Turn: "turn_one"}, {Handle: "[MY_WALLET]", Value: f.sender.Checksum(), Turn: "turn_one"}}
	if !slices.Equal(rec.Handles, want) {
		t.Fatalf("handles = %+v", rec.Handles)
	}
	if !slices.Contains(rec.StoredLocally, storedMandateText) {
		t.Fatalf("stored locally = %q", rec.StoredLocally)
	}
}

func TestApprovedPaymentLinksRequestApprovalAndWalletResult(t *testing.T) {
	f := newMandateFixture(t)
	to := core.Address{0x22}
	intent, p := f.propose(t, "turn_one", to, 7)
	rev := f.review(t, "rev-one", nil, []store.Draft{intent}, []chain.Payment{p})
	// The fixture chain stops ApprovePayment after the dialog.
	if err := f.approve(t, rev, true); err == nil {
		t.Fatal("the fixture chain dispatched")
	}
	f.dispatch(t, rev, "op-one")
	tx := [32]byte{0xaa, 0xbb}
	if handled, err := RecordWalletAction(t.Context(), f.h.api, signResult("op-one", tx, f.sender)); !handled || err != nil {
		t.Fatalf("RecordWalletAction = %v, %v", handled, err)
	}
	requireNoRawValues(t, f.h.store)
	rec, err := f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_one"})
	if err != nil {
		t.Fatal(err)
	}
	m := onlyMandate(t, rec)
	if !m.Linked || len(m.Problems) != 0 || m.Approved.Entry.Decision != decisionApproved || len(m.Signed) != 1 {
		t.Fatalf("mandate = %+v", m)
	}
	s := m.Signed[0]
	payloadHash := rev.Payload.Hash()
	if !s.Intact || !slices.Equal(s.Entry.Binds, []string{m.Approved.Hash}) || s.Entry.PayloadHash != hex.EncodeToString(payloadHash[:]) ||
		s.Entry.Wallet.Status != "ok" || s.Entry.Wallet.TxHash != hex.EncodeToString(tx[:]) || s.Entry.Wallet.Chain != core.Anvil || s.Entry.Action != "rev-one" {
		t.Fatalf("signed = %+v", s)
	}
	if len(s.Entry.Calls) != 1 {
		t.Fatalf("calls = %+v", s.Entry.Calls)
	}
	call := s.Entry.Calls[0]
	h1 := f.handle["turn_one"]
	if call.Turn != "turn_one" || call.Target != h1 || call.ValueWei != "7" || call.DataHash != "" ||
		call.Decoded != (mandateDecoded{Kind: "eth_transfer", Recipient: h1, Amount: p.Amount.FormatDecimals(18), Asset: "ETH"}) {
		t.Fatalf("call = %+v", call)
	}
	if !m.Compared || len(m.Differences) != 0 {
		t.Fatalf("comparison = %v %v", m.Compared, m.Differences)
	}
}

func TestWalletRejectionIsRecordedAsTheSigningResult(t *testing.T) {
	f := newMandateFixture(t)
	intent, p := f.propose(t, "turn_one", core.Address{0x22}, 7)
	rev := f.review(t, "rev-one", nil, []store.Draft{intent}, []chain.Payment{p})
	_ = f.approve(t, rev, true)
	f.dispatch(t, rev, "op-one")
	rejected := walletbridge.Result{OperationID: "op-one", Kind: walletbridge.KindSignTx, Status: walletbridge.StatusRejected, ErrorCode: "4001", TargetChainID: core.Anvil}
	if _, err := RecordWalletAction(t.Context(), f.h.api, rejected); err != nil {
		t.Fatal(err)
	}
	rec, err := f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_one"})
	if err != nil {
		t.Fatal(err)
	}
	m := onlyMandate(t, rec)
	if !m.Linked || len(m.Signed) != 1 || m.Signed[0].Entry.Wallet.Status != "rejected" || m.Signed[0].Entry.Wallet.ErrorCode != "4001" ||
		m.Signed[0].Entry.Wallet.TxHash != "" || m.Compared {
		t.Fatalf("mandate = %+v", m)
	}
}

func TestBatchApprovalBindsEveryRequestAndIsFiledUnderEachTurn(t *testing.T) {
	f := newMandateFixture(t)
	a, pa := f.propose(t, "turn_a", core.Address{0x22}, 7)
	b, pb := f.propose(t, "turn_b", core.Address{0x33}, 9)
	// The second recipient is a contract: the dialog warns about it by address.
	rev := f.review(t, "rev-batch", map[core.Address]bool{pb.To: true}, []store.Draft{a, b}, []chain.Payment{pa, pb})
	if err := f.approve(t, rev, false); errCode(err) != "approval_declined" {
		t.Fatalf("ApprovePayment = %v", err)
	}
	requireNoRawValues(t, f.h.store)
	shown := f.h.prompter.lastConfirm()
	if !strings.Contains(shown.Message, pb.To.Checksum()) {
		t.Fatalf("the contract warning is missing from the dialog: %q", shown.Message)
	}
	var askedA, askedB string
	for _, scope := range []string{"turn_a", "turn_b"} {
		rec, err := f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: scope})
		if err != nil {
			t.Fatal(err)
		}
		m := onlyMandate(t, rec)
		if !m.Linked || len(m.Problems) != 0 || len(m.Asked) != 2 {
			t.Fatalf("%s mandate = %+v", scope, m)
		}
		if m.Asked[0].Entry.Turn != "turn_a" || m.Asked[1].Entry.Turn != "turn_b" || m.Asked[0].Current != (scope == "turn_a") || m.Asked[1].Current != (scope == "turn_b") {
			t.Fatalf("%s asked = %+v", scope, m.Asked)
		}
		if !slices.Equal(m.Approved.Entry.Binds, []string{m.Asked[0].Hash, m.Asked[1].Hash}) {
			t.Fatalf("%s binds = %v", scope, m.Approved.Entry.Binds)
		}
		askedA, askedB = m.Asked[0].Hash, m.Asked[1].Hash
		lines := m.Approved.Entry.Dialog.Message
		var joined []string
		for _, l := range lines {
			joined = append(joined, l.Text)
		}
		ha, hb := f.handle["turn_a"], f.handle["turn_b"]
		if ha == hb || lines[0].Text != pa.Amount.FormatDecimals(18)+" ETH to "+ha || lines[0].Turn != "turn_a" ||
			lines[1].Text != pb.Amount.FormatDecimals(18)+" ETH to "+hb || lines[1].Turn != "turn_b" ||
			!slices.Contains(joined, "Recipient contract "+hb+" has on-chain bytecode. Confirm you intend to send funds to a smart contract.") {
			t.Fatalf("%s dialog lines = %+v", scope, lines)
		}
	}
	if askedA == askedB {
		t.Fatal("two requests share one entry hash")
	}
	// One approval body, filed under each member turn.
	approvals := 0
	for _, e := range mandateRows(t, f.h.store) {
		if e.Kind == store.MandateApproved {
			approvals++
		}
	}
	if approvals != 2 {
		t.Fatalf("%d approval rows, want one per member turn", approvals)
	}
}

func TestChangedEntriesBreakTheLinksInTheRecord(t *testing.T) {
	f := newMandateFixture(t)
	intent, p := f.propose(t, "turn_one", core.Address{0x22}, 7)
	rev := f.review(t, "rev-one", nil, []store.Draft{intent}, []chain.Payment{p})
	_ = f.approve(t, rev, true)
	f.dispatch(t, rev, "op-one")
	if _, err := RecordWalletAction(t.Context(), f.h.api, signResult("op-one", [32]byte{0xaa}, f.sender)); err != nil {
		t.Fatal(err)
	}
	db := store.ExecutionDB(f.h.store)
	record := func() MandateRecord {
		rec, err := f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_one"})
		if err != nil {
			t.Fatal(err)
		}
		return onlyMandate(t, rec)
	}
	rewrite := func(kind store.MandateKind, edit func(string) string, rehash bool) {
		t.Helper()
		var seq int64
		var body string
		if err := db.QueryRowContext(t.Context(), `SELECT seq, body FROM mandate_entries WHERE kind = ?`, string(kind)).Scan(&seq, &body); err != nil {
			t.Fatal(err)
		}
		changed := edit(body)
		if changed == body {
			t.Fatalf("edit of the %s entry changed nothing", kind)
		}
		if rehash {
			h := store.MandateHash(changed)
			_, err := db.ExecContext(t.Context(), `UPDATE mandate_entries SET body = ?, hash = ? WHERE seq = ?`, changed, h[:], seq)
			if err != nil {
				t.Fatal(err)
			}
			return
		}
		if _, err := db.ExecContext(t.Context(), `UPDATE mandate_entries SET body = ? WHERE seq = ?`, changed, seq); err != nil {
			t.Fatal(err)
		}
	}
	if m := record(); !m.Linked || !m.Compared || len(m.Differences) != 0 {
		t.Fatalf("intact mandate = %+v", m)
	}
	amount := `"amount":"` + p.Amount.FormatDecimals(18) + `"`

	// A changed signed entry with a fresh hash still links, but no longer matches the request.
	rewrite(store.MandateSigned, func(b string) string { return strings.Replace(b, amount, `"amount":"5"`, 1) }, true)
	if m := record(); !m.Linked || !m.Compared || !slices.Equal(m.Differences, []string{"amount"}) {
		t.Fatalf("mandate after the signed amount changed = %+v", m)
	}

	// A changed approval with a fresh hash breaks the signed entry's link.
	rewrite(store.MandateApproved, func(b string) string { return strings.Replace(b, `"decision":"approved"`, `"decision":"declined"`, 1) }, true)
	if m := record(); m.Linked || !slices.Contains(m.Problems, problemSignedUnlinked) {
		t.Fatalf("mandate after the approval changed = %+v", m)
	}

	// A changed request without a fresh hash no longer matches its own hash, and the
	// approval cannot link to it.
	rewrite(store.MandateAsked, func(b string) string { return strings.Replace(b, amount, `"amount":"5"`, 1) }, false)
	m := record()
	if m.Linked || m.Asked[0].Intact || !slices.Contains(m.Problems, problemAskedChanged) {
		t.Fatalf("mandate after the request changed = %+v", m)
	}
}

func TestApprovalIsNotAskedForAPaymentThatChangedAfterItsReview(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, f *mandateFixture, intent store.Draft)
	}{
		{"discarded", func(t *testing.T, f *mandateFixture, _ store.Draft) {
			if _, err := f.h.api.DiscardPayment(t.Context(), PaymentIDRequest{ID: "turn_one"}); err != nil {
				t.Fatal(err)
			}
		}},
		{"snapshot changed", func(t *testing.T, f *mandateFixture, intent store.Draft) {
			var action admittedPayment
			if err := json.Unmarshal(intent.Snapshot, &action); err != nil {
				t.Fatal(err)
			}
			action.Proposal.Mode = "prepare"
			blob, _ := json.Marshal(action)
			if err := f.h.store.ChangeDraft(t.Context(), intent, blob, false); err != nil {
				t.Fatal(err)
			}
		}},
		// The member's record pays another amount than the request it names.
		{"review names another payment", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMandateFixture(t)
			intent, p := f.propose(t, "turn_one", core.Address{0x22}, 7)
			if tc.change == nil {
				p.Amount = core.UnitsFromUint64(8)
			}
			rev := f.review(t, "rev-one", nil, []store.Draft{intent}, []chain.Payment{p})
			if tc.change != nil {
				tc.change(t, f, intent)
			}
			f.h.prompter.confirmReqs = nil
			if err := f.approve(t, rev, true); errCode(err) != "review_changed" {
				t.Fatalf("ApprovePayment = %v", err)
			}
			if len(f.h.prompter.confirmReqs) != 0 || len(mandateRows(t, f.h.store)) != 0 {
				t.Fatalf("dialogs %d, entries %d", len(f.h.prompter.confirmReqs), len(mandateRows(t, f.h.store)))
			}
		})
	}
}

func TestStoredDialogRebuildsTheShownTextExactly(t *testing.T) {
	sender, to, other := core.Address{0x11}, core.Address{0x22}, core.Address{0x33}
	books := map[string]handleBook{
		"turn_a": {turn: "turn_a", handles: map[core.Address][]string{sender: {"[MY_WALLET]"}, to: {"[ADDR_1]", "[CONTACT_1]"}}},
		"turn_b": {turn: "turn_b", handles: map[core.Address][]string{sender: {"[MY_WALLET]"}, other: {"[ADDR_4]"}}},
	}
	resolve := func(addr core.Address) (string, string, bool) {
		switch addr {
		case to:
			h, ok := books["turn_a"].handleFor(addr, "[CONTACT_1]")
			return h, "turn_a", ok
		case other:
			h, ok := books["turn_b"].handleFor(addr, "")
			return h, "turn_b", ok
		case sender:
			h, ok := books["turn_a"].handleFor(addr, "[MY_WALLET]")
			return h, "turn_a", ok
		}
		return "", "", false
	}
	shown := ConfirmRequest{
		Title: "Open wallet approval?", ConfirmLabel: "Open wallet", CancelLabel: "Cancel",
		Message: "1 ETH to " + to.Checksum() + "\n2 ETH to " + strings.ToLower(other.Checksum()) + "\nQuoted maximum network fee 0.1 ETH.",
		Detail:  "Network Anvil from " + sender.Checksum() + ".",
	}
	stored, err := recordDialog(shown, resolve)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Message[0] != (mandateLine{Text: "1 ETH to [CONTACT_1]", Turn: "turn_a"}) || stored.Message[1] != (mandateLine{Text: "2 ETH to [ADDR_4]", Turn: "turn_b"}) ||
		stored.Message[2] != (mandateLine{Text: "Quoted maximum network fee 0.1 ETH."}) || stored.Detail[0] != (mandateLine{Text: "Network Anvil from [MY_WALLET].", Turn: "turn_a"}) {
		t.Fatalf("stored dialog = %+v", stored)
	}
	// Putting the addresses back gives the shown text, with each address in checksum form.
	var lines []string
	for _, l := range stored.Message {
		lines = append(lines, books[l.Turn].rebuild(l.Text))
	}
	if strings.Join(lines, "\n") != strings.Replace(shown.Message, strings.ToLower(other.Checksum()), other.Checksum(), 1) ||
		books[stored.Detail[0].Turn].rebuild(stored.Detail[0].Text) != shown.Detail {
		t.Fatalf("rebuilt %q", lines)
	}
	// A longer hex run is not an address, and an address no book holds stops the record.
	long := ConfirmRequest{Title: "t", Message: "data 0x" + strings.Repeat("ab", 21)}
	if got, err := recordDialog(long, resolve); err != nil || got.Message[0].Text != long.Message {
		t.Fatalf("long hex = %+v, %v", got, err)
	}
	if _, err := recordDialog(ConfirmRequest{Title: "t", Message: "to " + (core.Address{0x99}).Checksum()}, resolve); err == nil {
		t.Fatal("an address without a handle was recorded")
	}
}

func TestGrantRequestRecordsAskedApprovedAndSigned(t *testing.T) {
	f := newMandateFixture(t)
	f.h.api.walletBridge = availableBridge{}
	ctx := t.Context()
	recipient := core.Address{0x44}
	expires := uint64(f.h.clock().Add(48 * time.Hour).Unix())
	resp, err := f.h.api.RequestGrant(ctx, RequestGrantRequest{Asset: "ETH", Recipient: recipient.Checksum(), Amount: "0.5", PeriodSeconds: 3600, ExpiresAt: expires})
	if err != nil || resp.Operation == nil {
		t.Fatalf("RequestGrant = %+v, %v", resp, err)
	}
	op := resp.Operation.OperationID
	if _, err := RecordWalletAction(ctx, f.h.api, walletbridge.Result{
		OperationID: op, Kind: walletbridge.KindRequestGrant, Status: walletbridge.StatusOK, TargetChainID: core.Anvil,
		RequestGrant: &walletbridge.RequestGrantResult{RawGrantJSON: json.RawMessage(`{"context":"0x01"}`), From: f.sender, ChainID: core.Anvil},
	}); err != nil {
		t.Fatal(err)
	}
	requireNoRawValues(t, f.h.store)
	for _, e := range mandateRows(t, f.h.store) {
		if e.GrantOperationID != op || e.TurnID != "" || e.ActionID != op {
			t.Fatalf("grant entry filed as %+v", e)
		}
	}
	rec, err := f.h.api.GetActionRecord(ctx, GetActionRecordRequest{Scope: op})
	if err != nil {
		t.Fatal(err)
	}
	m := onlyMandate(t, rec)
	if !m.Linked || len(m.Problems) != 0 || m.Subject != mandateGrant || m.Action != op || len(m.Asked) != 1 || m.Approved == nil || len(m.Signed) != 1 {
		t.Fatalf("grant mandate = %+v", m)
	}
	c := m.Asked[0].Entry.Constraints
	if !slices.Equal(c.Recipients, []string{"[RECIPIENT_1]"}) || c.Amount != "0.5" || c.Asset != "ETH" || c.PeriodSeconds != 3600 ||
		c.ExpiresAt != expires || c.Chain != core.Anvil || len(c.Terms) != 64 || m.Asked[0].Entry.Operation != op {
		t.Fatalf("grant constraints = %+v", c)
	}
	shown := f.h.prompter.lastConfirm()
	var detail []string
	for _, l := range m.Approved.Entry.Dialog.Detail {
		detail = append(detail, l.Text)
	}
	wantDetail := strings.ReplaceAll(strings.ReplaceAll(shown.Detail, f.sender.Checksum(), "[OWNER]"), recipient.Checksum(), "[RECIPIENT_1]")
	if strings.Join(detail, "\n") != wantDetail || m.Approved.Entry.Decision != decisionApproved {
		t.Fatalf("grant dialog detail = %q, want %q", detail, wantDetail)
	}
	w := m.Signed[0].Entry.Wallet
	if w.Status != "ok" || w.Chain != core.Anvil || len(w.Returned) != 64 {
		t.Fatalf("grant wallet result = %+v", w)
	}
	want := []HandleValue{{Handle: "[OWNER]", Value: f.sender.Checksum()}, {Handle: "[RECIPIENT_1]", Value: recipient.Checksum()}}
	if !slices.Equal(rec.Handles, want) {
		t.Fatalf("grant handles = %+v", rec.Handles)
	}
}

// TestApprovalThatLeavesOutThisTurnsRequestIsFlagged rewrites the copy of a batch approval
// filed under the second turn so that it names only the first request, with a fresh hash.
func TestApprovalThatLeavesOutThisTurnsRequestIsFlagged(t *testing.T) {
	f := newMandateFixture(t)
	a, pa := f.propose(t, "turn_a", core.Address{0x22}, 7)
	b, pb := f.propose(t, "turn_b", core.Address{0x33}, 9)
	rev := f.review(t, "rev-batch", nil, []store.Draft{a, b}, []chain.Payment{pa, pb})
	_ = f.approve(t, rev, false)
	db := store.ExecutionDB(f.h.store)
	var seq int64
	var body string
	if err := db.QueryRowContext(t.Context(), `SELECT seq, body FROM mandate_entries WHERE kind = 'approved' AND turn_id = 'turn_b'`).Scan(&seq, &body); err != nil {
		t.Fatal(err)
	}
	var ap mandateApproved
	if err := json.Unmarshal([]byte(body), &ap); err != nil || len(ap.Binds) != 2 {
		t.Fatalf("approval = %+v, %v", ap, err)
	}
	ap.Binds = ap.Binds[:1]
	changed, _ := json.Marshal(ap)
	h := store.MandateHash(string(changed))
	if _, err := db.ExecContext(t.Context(), `UPDATE mandate_entries SET body = ?, hash = ? WHERE seq = ?`, string(changed), h[:], seq); err != nil {
		t.Fatal(err)
	}
	rec, err := f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_b"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Mandates) != 2 {
		t.Fatalf("mandates = %+v", rec.Mandates)
	}
	if m := rec.Mandates[0]; m.Linked || !slices.Equal(m.Problems, []string{problemAskedNotBound}) || len(m.Asked) != 1 || m.Asked[0].Current {
		t.Fatalf("approval = %+v", m)
	}
	if m := rec.Mandates[1]; m.Linked || m.Approved != nil || !slices.Equal(m.Problems, []string{problemApprovalMissing}) || !m.Asked[0].Current {
		t.Fatalf("unlinked request = %+v", m)
	}
}

// TestMissingEntriesAreFlagged deletes entries: a request entry that a batch approval
// names, then the approval of a signed payment.
func TestMissingEntriesAreFlagged(t *testing.T) {
	f := newMandateFixture(t)
	a, pa := f.propose(t, "turn_a", core.Address{0x22}, 7)
	b, pb := f.propose(t, "turn_b", core.Address{0x33}, 9)
	_ = f.approve(t, f.review(t, "rev-batch", nil, []store.Draft{a, b}, []chain.Payment{pa, pb}), false)
	db := store.ExecutionDB(f.h.store)
	if _, err := db.ExecContext(t.Context(), `DELETE FROM mandate_entries WHERE kind = 'asked' AND turn_id = 'turn_a'`); err != nil {
		t.Fatal(err)
	}
	rec, err := f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_b"})
	if err != nil {
		t.Fatal(err)
	}
	if m := onlyMandate(t, rec); m.Linked || !slices.Equal(m.Problems, []string{problemAskedMissing}) || len(m.Asked) != 1 || !m.Asked[0].Current {
		t.Fatalf("batch approval without its first request = %+v", m)
	}

	c, pc := f.propose(t, "turn_c", core.Address{0x44}, 3)
	rev := f.review(t, "rev-c", nil, []store.Draft{c}, []chain.Payment{pc})
	_ = f.approve(t, rev, true)
	f.dispatch(t, rev, "op-c")
	if _, err := RecordWalletAction(t.Context(), f.h.api, signResult("op-c", [32]byte{0xcc}, f.sender)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `DELETE FROM mandate_entries WHERE kind = 'approved' AND turn_id = 'turn_c'`); err != nil {
		t.Fatal(err)
	}
	if rec, err = f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_c"}); err != nil {
		t.Fatal(err)
	}
	if len(rec.Mandates) != 2 {
		t.Fatalf("mandates = %+v", rec.Mandates)
	}
	signed, asked := rec.Mandates[0], rec.Mandates[1]
	if signed.Linked || len(signed.Signed) != 1 || signed.Approved != nil || !slices.Equal(signed.Problems, []string{problemSignedUnlinked}) {
		t.Fatalf("signed entry without its approval = %+v", signed)
	}
	if asked.Linked || len(asked.Asked) != 1 || !slices.Equal(asked.Problems, []string{problemApprovalMissing}) {
		t.Fatalf("request without its approval = %+v", asked)
	}
}

// TestApprovalThatCannotBeRecordedDoesNotOpenTheWallet makes the mandate table unwritable.
// The user approves, the entries cannot be stored, and nothing reaches the simulator or the
// wallet. Only the chain reads of the check before the dialog went out.
func TestApprovalThatCannotBeRecordedDoesNotOpenTheWallet(t *testing.T) {
	f := newMandateFixture(t)
	intent, p := f.propose(t, "turn_one", core.Address{0x22}, 7)
	rev := f.review(t, "rev-one", nil, []store.Draft{intent}, []chain.Payment{p})
	if _, err := store.ExecutionDB(f.h.store).ExecContext(t.Context(), `ALTER TABLE mandate_entries RENAME TO mandate_entries_gone`); err != nil {
		t.Fatal(err)
	}
	if err := f.approve(t, rev, true); errCode(err) != "record_failed" {
		t.Fatalf("ApprovePayment = %v", err)
	}
	rows := egressScopes(t, f.h.store)
	for _, row := range rows {
		if row[0] != "rpc" {
			t.Fatalf("requests %v", rows)
		}
	}
	if len(f.bridge.ops) != 0 {
		t.Fatalf("wallet operations %d", len(f.bridge.ops))
	}
}

// rebuild writes each handle of text that the book holds back as its address, to check
// that a stored dialog line gives back the shown line.
func (b handleBook) rebuild(text string) string {
	return mandateHandleRe.ReplaceAllStringFunc(text, func(h string) string {
		for addr, hs := range b.handles {
			if slices.Contains(hs, h) {
				return addr.Checksum()
			}
		}
		return h
	})
}
