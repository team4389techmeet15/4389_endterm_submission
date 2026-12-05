package app

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/grants"
	"accesslayer/internal/session"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/core/types"
)

var grantOwner = core.Address{0x12}

// grantChain answers the reads of one call review at block 7 with nonce 4.
type grantChain struct{}

func (grantChain) Call(_ context.Context, method string, _ ...any) (json.RawMessage, error) {
	switch method {
	case "eth_chainId":
		return json.RawMessage(`"0x7a69"`), nil
	case "eth_getBlockByNumber", "eth_getBlockByHash":
		h := types.Header{Number: big.NewInt(7), Difficulty: big.NewInt(0), Time: 1_700_000_000}
		raw, _ := json.Marshal(&h)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		obj["hash"] = h.Hash().Hex()
		return json.Marshal(obj)
	case "eth_getTransactionCount":
		return json.RawMessage(`"0x4"`), nil
	}
	return nil, errors.New("unexpected RPC call: " + method)
}

type grantCallSim struct{}

func (grantCallSim) SimulateCalls(_ context.Context, req sim.CallsRequest) (sim.CallsResult, error) {
	fee := sim.FeeQuote{GasLimit: 60_000, MaxFee: big.NewInt(2_000_000_000), PriorityFee: big.NewInt(1_000_000_000)}
	return sim.CallsResult{Mode: sim.ModeAnvilFork, BlockNumber: req.Head.Number, BlockHash: req.Head.Hash,
		Fees: []sim.FeeQuote{fee}, GasLimits: []uint64{60_000}}, nil
}

// grantBridge records disable_grant requests and binds each operation.
type grantBridge struct {
	stubActionBridge
	mu       sync.Mutex
	disables []walletbridge.DisableGrantRequest
}

func (b *grantBridge) StartDisableGrant(ctx context.Context, _ string, req walletbridge.DisableGrantRequest) (walletbridge.Operation, error) {
	b.mu.Lock()
	b.disables = append(b.disables, req)
	b.mu.Unlock()
	op := walletbridge.Operation{OperationID: "op-revoke", Kind: walletbridge.KindDisableGrant}
	return op, req.BeforeOpen(ctx, op)
}

// grantFixture is a harness with a bridge wallet, an active Anvil profile and a chain
// for typed calls that answers from fakes.
func grantFixture(t *testing.T) *testHarness {
	t.Helper()
	h := newTestHarness(t)
	if err := h.store.UpsertRPCProfile(t.Context(), store.RPCProfile{
		ID: "rpc", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: "http://127.0.0.1:1",
		SecretRef: "00000000000000000000000000000001", CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	setBridgeWallet(t, h, grantOwner, core.Anvil)
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	protocols, err := registry.LoadProtocols(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := read.NewReader(grantChain{}, core.Anvil, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h.api.callChain = func(context.Context, core.ChainID, core.Address) (*execution.Coordinator, func(), error) {
		return &execution.Coordinator{Reader: reader, Registry: reg, Calls: h.api.executionStore,
			CallSimulator: grantCallSim{}, Protocols: protocols}, func() {}, nil
	}
	return h
}

// seedGrant stores one verified grant of the owner. A native grant may name several
// recipients, and a periodic USDC grant with no recipient is an x402 budget.
func seedGrant(t *testing.T, h *testHarness, id string, native bool, periodic bool, recipients ...core.Address) grants.VerifiedGrant {
	t.Helper()
	return seedGrantOf(t, h, grantOwner, id, native, periodic, recipients...)
}

// seedGrantOf is seedGrant for another owner.
func seedGrantOf(t *testing.T, h *testHarness, owner core.Address, id string, native bool, periodic bool, recipients ...core.Address) grants.VerifiedGrant {
	t.Helper()
	keys, err := session.NewKeyManager(h.secrets)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := h.api.executionStore.EnsureSessionDelegate(t.Context(), keys, core.Anvil, owner)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	asset, decimals, token := "ETH", uint8(18), core.Address{}
	if !native {
		usdc, _ := reg.BySymbol("USDC")
		asset, decimals, token = usdc.Symbol, usdc.Decimals, usdc.Address
	}
	salt := core.UnitsFromUint64(uint64(len(id)))
	now := uint64(h.api.clock().Unix())
	terms := build.Grant{Owner: owner, Session: signer, Token: token, Recipients: recipients,
		Start: now - 60, Expiry: now + 30*24*3600, Nonce: &salt, Salt: &salt,
		X402: !native && periodic && len(recipients) == 0}
	if periodic {
		terms.PeriodAmount, terms.PeriodSeconds = core.UnitsFromUint64(1_000_000), 86_400
	} else {
		terms.Total = core.UnitsFromUint64(5_000_000)
	}
	delegation, err := terms.Delegation()
	if err != nil {
		t.Fatal(err)
	}
	vg := grants.VerifiedGrant{ID: id, ChainID: core.Anvil, Asset: asset, Decimals: decimals, Grant: terms,
		Delegation: delegation, DelegationHash: delegation.Hash()}
	if err := h.api.executionStore.SaveVerifiedGrant(t.Context(), executionstore.StoredGrant{Grant: vg, RiskHash: [32]byte{4}}); err != nil {
		t.Fatal(err)
	}
	return vg
}

// seedRevoke stores a disable_grant call action for grantID in state.
func seedRevoke(t *testing.T, h *testHarness, id, grantID string, state attempt.State) {
	t.Helper()
	now := h.api.clock().UnixMilli()
	snapshot, err := json.Marshal(execution.CallSnapshot{Review: execution.CallReview{ID: id, Kind: execution.CallDisableGrant, GrantID: grantID}})
	if err != nil {
		t.Fatal(err)
	}
	action := execution.CallAction{ID: id, ChainID: core.Anvil, Sender: grantOwner, Nonce: 9, Kind: execution.CallDisableGrant,
		GrantID: grantID, State: string(attempt.Dispatching), Active: true, Snapshot: snapshot, CreatedAtMs: now, UpdatedAtMs: now}
	if err := h.api.executionStore.BeginCallAction(t.Context(), action); err != nil {
		t.Fatal(err)
	}
	if state != attempt.Dispatching {
		after := action
		after.State, after.TxHash = string(state), [32]byte{0xaa}
		after.Active = state == attempt.Submitted || state == attempt.Included || state == attempt.Confirmed
		if err := h.api.executionStore.ApplyCallAction(t.Context(), action, after); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRevokeGrantNeedsNativeDialog(t *testing.T) {
	h := grantFixture(t)
	payee := core.Address{0x34}
	vg := seedGrant(t, h, "grant-dialog", false, true, payee)
	bridge := &grantBridge{}
	h.api.actionBridge = bridge
	h.prompter.confirmAllow = false
	if _, err := h.api.RevokeGrant(t.Context(), RevokeGrantRequest{GrantID: vg.ID}); apiCode(err) != "approval_declined" {
		t.Fatalf("revoke with a declined dialog: %v", err)
	}
	if len(bridge.disables) != 0 {
		t.Fatal("a declined dialog opened the wallet")
	}
	if actions, err := h.api.executionStore.ListCallActions(t.Context()); err != nil || len(actions) != 0 {
		t.Fatalf("a declined dialog stored call actions: %d, %v", len(actions), err)
	}
	if msg := h.prompter.lastConfirm().Message; !strings.Contains(msg, payee.Checksum()) || !strings.Contains(msg, "USDC") {
		t.Fatalf("the dialog does not name the grant: %q", msg)
	}

	h.prompter.confirmAllow = true
	out, err := h.api.RevokeGrant(t.Context(), RevokeGrantRequest{GrantID: vg.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(bridge.disables) != 1 {
		t.Fatalf("opened %d disable_grant operations", len(bridge.disables))
	}
	req := bridge.disables[0]
	if req.Terms != (walletbridge.GrantTerms{Asset: "USDC", Amount: "1000000", Recipient: payee.Checksum(), Decimals: 6,
		PeriodSeconds: 86_400, ExpiresAt: vg.Grant.Expiry}) || req.GasLimit != 60_000 || req.From != grantOwner.Checksum() {
		t.Fatalf("disable_grant request = %+v", req)
	}
	action, err := h.api.executionStore.GetCallAction(t.Context(), out.ActionID)
	if err != nil || action.GrantID != vg.ID || action.Kind != execution.CallDisableGrant || action.OperationID != "op-revoke" ||
		out.Operation.OperationID != "op-revoke" {
		t.Fatalf("revoke = %+v, action %s %s, %v", out, action.State, action.OperationID, err)
	}
	if _, err := h.api.RevokeGrant(t.Context(), RevokeGrantRequest{GrantID: vg.ID}); apiCode(err) != "grant_revoking" {
		t.Fatalf("a second revoke while one is pending: %v", err)
	}
}

func TestRevokeGrantRefusesSeveralRecipients(t *testing.T) {
	h := grantFixture(t)
	vg := seedGrant(t, h, "grant-two", true, false, core.Address{0x34}, core.Address{0x35})
	h.api.actionBridge = &grantBridge{}
	_, err := h.api.RevokeGrant(t.Context(), RevokeGrantRequest{GrantID: vg.ID})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "revoke_unsupported" || !strings.Contains(apiErr.Message, "more than one recipient") {
		t.Fatalf("revoke of a grant with two recipients: %v", err)
	}
	if n := len(h.prompter.confirmReqs); n != 0 {
		t.Fatalf("the dialog opened %d times for a refused revoke", n)
	}
}

func TestRevokeX402BudgetRechecksPendingRevokeAfterConfirmation(t *testing.T) {
	h := grantFixture(t)
	vg := seedGrant(t, h, "grant-x402-revoking", false, true)
	bridge := &grantBridge{}
	h.api.actionBridge = bridge
	h.prompter.onConfirm = func(ConfirmRequest) {
		seedRevoke(t, h, "revoke-x402", vg.ID, attempt.Dispatching)
	}
	if _, err := h.api.RevokeGrant(t.Context(), RevokeGrantRequest{GrantID: vg.ID}); apiCode(err) != "grant_revoking" {
		t.Fatalf("revoke with another revoke pending after confirmation: %v", err)
	}
	if len(bridge.disables) != 0 {
		t.Fatal("a second revoke opened the wallet")
	}
}

func TestPayDueRefusesRevokingGrant(t *testing.T) {
	h := grantFixture(t)
	vg := seedGrant(t, h, "grant-due", false, true, core.Address{0x34})
	seedRevoke(t, h, "revoke-due", vg.ID, attempt.Dispatching)
	out, err := h.api.PayDue(t.Context(), PayDueRequest{FeeCapETH: "0.01"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Payments) != 1 || out.Payments[0].GrantID != vg.ID || out.Payments[0].Code != "grant_revoking" || out.Payments[0].Status != "refused" {
		t.Fatalf("PayDue with a revoking grant = %+v", out)
	}
	if n := len(h.prompter.confirmReqs); n != 0 {
		t.Fatalf("PayDue asked %d times to pay a revoking grant", n)
	}
}

func TestRevokedOnlyAfterChainSaysSo(t *testing.T) {
	h := grantFixture(t)
	vg := seedGrant(t, h, "grant-status", false, true, core.Address{0x34})
	seedRevoke(t, h, "revoke-status", vg.ID, attempt.Included)
	live := grants.OnchainState{SmartAccount: true, NonceMatches: true, HasAvailable: true}
	h.api.grantStates = func(context.Context, grantScope, []grants.VerifiedGrant) ([]grants.OnchainState, error) {
		return []grants.OnchainState{live}, nil
	}
	status := func() GrantView {
		t.Helper()
		out, err := h.api.ListGrants(t.Context(), ListGrantsRequest{})
		if err != nil || len(out.Grants) != 1 {
			t.Fatalf("ListGrants = %+v, %v", out, err)
		}
		return out.Grants[0]
	}
	if g := status(); g.Status != string(grants.StatusRevokePending) || g.RevokeActionID != "revoke-status" || g.Usage == nil {
		t.Fatalf("an included revoke with the grant enabled on chain = %q (%q)", g.Status, g.RevokeActionID)
	}
	live.Disabled = true
	if g := status(); g.Status != string(grants.StatusRevoked) {
		t.Fatalf("a grant disabled on chain = %q", g.Status)
	}
	h.api.grantStates = func(context.Context, grantScope, []grants.VerifiedGrant) ([]grants.OnchainState, error) {
		return nil, errors.New("chain unreachable")
	}
	if g := status(); g.Status != string(grants.StatusRevokePending) || g.Usage != nil {
		t.Fatalf("without the chain, a pending revoke reads %q", g.Status)
	}
}

// VHA-002: If a grant starts revoking while PayDue's confirmation dialog is open,
// runPayDue rechecks grantRevokes after acquiring openChain and refuses with grant_revoking.
func TestPayDueRefusesGrantRevokedDuringConfirm(t *testing.T) {
	f := newAllowanceFixture(t)
	ctx := t.Context()
	// Seed a valid periodic ETH grant backed by the live fake grantNode so PreviewDue succeeds.
	periodic := func(g *build.Grant) {
		g.Total = core.ZeroUnits()
		g.PeriodAmount = core.UnitsFromUint64(1_000_000)
		g.PeriodSeconds = 86_400
	}
	vg := f.allowance(t, "grant-due-race", periodic, f.payee)
	f.h.prompter.mu.Lock()
	f.h.prompter.onConfirm = func(ConfirmRequest) {
		seedRevoke(t, f.h, "revoke-mid-confirm", vg.ID, attempt.Dispatching)
	}
	f.h.prompter.mu.Unlock()
	out, err := f.h.api.PayDue(ctx, PayDueRequest{FeeCapETH: "0.01"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Payments) != 1 || out.Payments[0].GrantID != vg.ID || out.Payments[0].Code != "grant_revoking" || out.Payments[0].Status != "refused" {
		t.Fatalf("PayDue after mid-dialog revoke = %+v, want refused grant_revoking", out)
	}
	if got := f.node.sentCount(); got != 0 {
		t.Fatalf("broadcast %d txs despite mid-dialog revoke", got)
	}
}

type hookNotifier struct {
	base   Notifier
	onSend func(Notice)
}

func (n hookNotifier) Notify(notice Notice) {
	if n.onSend != nil {
		n.onSend(notice)
	}
	if n.base != nil {
		n.base.Notify(notice)
	}
}

// VHA-002: When one grant becomes pending-revoke after dueSchedules while another due grant
// executes and errors in the same autopaySchedules pass, notices match each grant by ID
// instead of misaligning slice indices between response.Payments and result.Paid.
func TestAutopaySchedulesConcurrentRevokeDoesNotMisalignNotices(t *testing.T) {
	f := newAllowanceFixture(t)
	ctx := t.Context()
	periodic := func(g *build.Grant) {
		g.Total = core.ZeroUnits()
		g.PeriodAmount = core.UnitsFromUint64(1_000_000)
		g.PeriodSeconds = 86_400
	}
	gRevoked := f.allowance(t, "grant-autopay-rev", periodic, f.payee)
	gFailed := f.allowance(t, "grant-autopay-fail-2", periodic, core.Address{0x44})
	f.node.mu.Lock()
	f.node.failSend = true
	f.node.mu.Unlock()

	var got []GrantPaymentNotice
	revokedOnce := false
	f.h.api.notifier = hookNotifier{
		base: f.h.notifier,
		onSend: func(n Notice) {
			if ap, ok := n.Payload.(AutopayNotice); ok && ap.Running && !revokedOnce {
				revokedOnce = true
				seedRevoke(t, f.h, "revoke-autopay-race", gRevoked.ID, attempt.Dispatching)
			}
			if gp, ok := n.Payload.(GrantPaymentNotice); ok {
				got = append(got, gp)
			}
		},
	}

	f.h.api.autopaySchedules(ctx)

	byGrant := map[string]GrantPaymentNotice{}
	for _, n := range got {
		byGrant[n.GrantID] = n
	}
	revNotice, okRev := byGrant[gRevoked.ID]
	failNotice, okFail := byGrant[gFailed.ID]
	if !okRev || !okFail {
		t.Fatalf("autopay notices = %+v, want entries for both %s and %s", got, gRevoked.ID, gFailed.ID)
	}
	if revNotice.Code != "grant_revoking" || revNotice.Message != errGrantRevoking.Message {
		t.Fatalf("revoked grant notice = %+v, want code=grant_revoking msg=%q", revNotice, errGrantRevoking.Message)
	}
	if failNotice.Code != "rpc_http_error" || failNotice.Message == "" || failNotice.Message == errGrantRevoking.Message {
		t.Fatalf("failed grant notice = %+v, want code=rpc_http_error with its own non-empty failure message", failNotice)
	}
}

// Multiple payment entries for the same grant carry independent error messages:
// an error on a second entry must not attach to a submitted first entry.
func TestAutopaySameGrantMultiplePaymentsIsolateErrorMessages(t *testing.T) {
	h := newTestHarness(t)
	var got []GrantPaymentNotice
	h.api.notifier = hookNotifier{
		base: h.notifier,
		onSend: func(n Notice) {
			if gp, ok := n.Payload.(GrantPaymentNotice); ok {
				got = append(got, gp)
			}
		},
	}
	h.api.autopayMu.Lock()
	h.api.ensureAutopayState()
	h.api.notifyAutopayPaymentsLocked([]GrantPaymentView{
		{GrantID: "grant-multi", Status: "submitted", TxHash: "0x" + strings.Repeat("ab", 32)},
		{GrantID: "grant-multi", Status: "refused", Code: "rpc_http_error", message: "Details: stopped at anvil_reset."},
	})
	h.api.autopayMu.Unlock()

	if len(got) != 2 {
		t.Fatalf("notices = %+v, want 2", got)
	}
	if got[0].Status != "submitted" || got[0].Message != "" || got[0].Code != "" {
		t.Fatalf("submitted payment notice tainted by later error: %+v", got[0])
	}
	if got[1].Status != "refused" || got[1].Code != "rpc_http_error" || got[1].Message != "Details: stopped at anvil_reset." {
		t.Fatalf("failed payment notice = %+v", got[1])
	}
}

// H-PART-02: PayDue simulates before prompting, displays simulated fee/mode in the confirm dialog,
// skips confirmation when nothing is due, and tracks broadcast payments in the background until settled.
func TestPayDueSimulatesBeforeConfirmAndTracksSettlement(t *testing.T) {
	f := newAllowanceFixture(t)
	ctx := t.Context()
	periodic := func(g *build.Grant) {
		g.Total = core.ZeroUnits()
		g.PeriodAmount = core.UnitsFromUint64(1_000_000)
		g.PeriodSeconds = 86_400
	}
	vg := f.allowance(t, "grant-paydue-sim", periodic, f.payee)

	// 1. Declining after pre-confirm simulation shows simulated fee/mode and broadcasts nothing.
	f.h.prompter.mu.Lock()
	f.h.prompter.confirmAllow = false
	f.h.prompter.mu.Unlock()
	declined, err := f.h.api.PayDue(ctx, PayDueRequest{FeeCapETH: "0.01"})
	if err != nil || !declined.Canceled || len(declined.Payments) != 0 {
		t.Fatalf("declined PayDue = %+v, %v", declined, err)
	}
	if f.node.sentCount() != 0 {
		t.Fatalf("declined PayDue broadcast %d txs", f.node.sentCount())
	}
	lastReq := f.h.prompter.lastConfirm()
	if !strings.Contains(lastReq.Detail, "Simulated max fee") || !strings.Contains(lastReq.Detail, "Simulation ") {
		t.Fatalf("PayDue confirm dialog missing simulation preview details:\n%s", lastReq.Detail)
	}

	// 2. Confirming broadcasts the due grant and tracks it in the background until confirmed.
	settled := make(chan GrantPaymentNotice, 4)
	f.h.api.notifier = hookNotifier{
		base: f.h.notifier,
		onSend: func(n Notice) {
			if gp, ok := n.Payload.(GrantPaymentNotice); ok && gp.GrantID == vg.ID && gp.Status == "confirmed" {
				settled <- gp
			}
		},
	}
	f.h.prompter.mu.Lock()
	f.h.prompter.confirmAllow = true
	f.h.prompter.mu.Unlock()
	paid, err := f.h.api.PayDue(ctx, PayDueRequest{FeeCapETH: "0.01"})
	if err != nil || len(paid.Payments) != 1 || paid.Payments[0].Status != "submitted" || paid.Payments[0].TxHash == "" {
		t.Fatalf("confirmed PayDue = %+v, %v", paid, err)
	}
	f.node.mine(types.ReceiptStatusSuccessful)
	select {
	case notice := <-settled:
		if notice.TxHash != paid.Payments[0].TxHash || notice.Status != "confirmed" {
			t.Fatalf("unexpected settlement notice: %+v", notice)
		}
	case <-ctx.Done():
		t.Fatal("context cancelled waiting for scheduled payment confirmation")
	}

	// 3. Re-running PayDue for the same already-paid period skips confirmation cleanly.
	beforeConfirms := len(f.h.prompter.confirms())
	again, err := f.h.api.PayDue(ctx, PayDueRequest{FeeCapETH: "0.01"})
	if err != nil || again.Canceled || again.SkippedCount != 1 || len(again.Payments) != 0 {
		t.Fatalf("second PayDue in same period = %+v, %v", again, err)
	}
	if len(f.h.prompter.confirms()) != beforeConfirms {
		t.Fatalf("PayDue popped a confirmation dialog despite 0 due schedules")
	}
}

func TestGrantUsageUsesVerifiedAvailability(t *testing.T) {
	g := grants.VerifiedGrant{Decimals: 6, Grant: build.Grant{Total: core.UnitsFromUint64(25000000)}}
	state := grants.OnchainState{HasAvailable: true, Available: core.UnitsFromUint64(18750000)}
	usage := grantUsageView(g, state)
	if usage == nil || usage.Spent != "6.25" || usage.Remaining != "18.75" || usage.Limit != "25" || usage.PeriodSeconds != 0 {
		t.Fatalf("allowance usage = %+v", usage)
	}
	g.Grant.Total, g.Grant.PeriodAmount, g.Grant.PeriodSeconds = core.Units{}, core.UnitsFromUint64(25000000), 3600
	usage = grantUsageView(g, state)
	if usage == nil || usage.PeriodSeconds != 3600 || usage.Spent != "6.25" {
		t.Fatalf("period usage = %+v", usage)
	}
	state.HasAvailable = false
	if grantUsageView(g, state) != nil {
		t.Fatal("unknown availability became spending data")
	}
	state.HasAvailable, state.Available = true, core.UnitsFromUint64(26000000)
	if grantUsageView(g, state) != nil {
		t.Fatal("availability above the period limit became negative spending")
	}
	state.Available = core.Units{}
	if usage := grantUsageView(g, state); usage == nil || usage.Spent != "25" || usage.Remaining != "0" {
		t.Fatalf("exhausted usage = %+v", usage)
	}
}

// A second grant's revoke while the first one's wallet request holds the nonce waits in the
// queue with no dialog, and opens with its own dialog once the first one ends.
func TestSecondRevokeWaitsForTheNonce(t *testing.T) {
	h := grantFixture(t)
	h.api.paymentWork.sequenceDelay = time.Millisecond
	first := seedGrant(t, h, "grant-first", false, true, core.Address{0x34})
	second := seedGrant(t, h, "grant-second", false, true, core.Address{0x35})
	bridge := &grantBridge{}
	h.api.actionBridge = bridge
	h.prompter.confirmAllow = true
	out, err := h.api.RevokeGrant(t.Context(), RevokeGrantRequest{GrantID: first.ID})
	if err != nil || out.Queued {
		t.Fatalf("first revoke = %+v, %v", out, err)
	}
	queued, err := h.api.RevokeGrant(t.Context(), RevokeGrantRequest{GrantID: second.ID})
	if err != nil || !queued.Queued || queued.Operation.OperationID != "" {
		t.Fatalf("second revoke = %+v, %v", queued, err)
	}
	if n := len(h.prompter.confirmReqs); n != 1 {
		t.Fatalf("the dialog opened %d times before the nonce was free", n)
	}
	// The first request ends without a transaction, which frees its nonce.
	action, err := h.api.executionStore.GetCallAction(t.Context(), out.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	ended := action
	ended.State, ended.Active = string(attempt.NotSent), false
	if err := h.api.executionStore.ApplyCallAction(t.Context(), action, ended); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		bridge.mu.Lock()
		n := len(bridge.disables)
		bridge.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the queued revoke opened %d wallet requests in all", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	bridge.mu.Lock()
	defer bridge.mu.Unlock()
	if got := bridge.disables[1].Terms.Recipient; got != (core.Address{0x35}).Checksum() {
		t.Fatalf("the queued revoke opened for %s", got)
	}
}
