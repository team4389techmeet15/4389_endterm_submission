package app

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/grants"
	"accesslayer/internal/model"
	"accesslayer/internal/model/openai"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
	"accesslayer/internal/x402"
)

type x402Fixture struct {
	h        *testHarness
	reg      registry.Registry
	usdc     registry.Token
	ownerKey *ecdsa.PrivateKey
	owner    core.Address
	fac      core.Address
	payTo    core.Address
}

// newX402Fixture is a Sepolia wallet with a verified 5 USDC per day x402 budget.
func newX402Fixture(t *testing.T) x402Fixture {
	t.Helper()
	ctx := context.Background()
	h := newTestHarness(t)
	h.useRPC(t, core.Sepolia, "http://127.0.0.1:1")
	h.api.grantStates = func(_ context.Context, _ grantScope, vg []grants.VerifiedGrant) ([]grants.OnchainState, error) {
		return []grants.OnchainState{{
			Head:         read.Head{Number: 10, TimeUnix: uint64(h.clock().Unix())},
			SmartAccount: true, NonceMatches: true, HasAvailable: true, Available: vg[0].Grant.PeriodAmount,
		}}, nil
	}
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	usdc, _ := reg.BySymbol("USDC")
	ownerKey, _ := crypto.GenerateKey()
	owner := core.Address(crypto.PubkeyToAddress(ownerKey.PublicKey))
	reported := uint64(core.Sepolia)
	if err := h.store.SetWalletState(ctx, store.WalletState{Source: store.WalletSourceBridge, Address: owner, ReportedChainID: &reported, UpdatedAtMs: 100}); err != nil {
		t.Fatal(err)
	}
	keys, err := h.api.grantKeys()
	if err != nil {
		t.Fatal(err)
	}
	sess, err := h.api.executionStore.EnsureSessionDelegate(ctx, keys, core.Sepolia, owner)
	if err != nil {
		t.Fatal(err)
	}
	nonce, salt := core.ZeroUnits(), core.UnitsFromUint64(1)
	start := uint64(h.clock().Unix()) - 60
	g := build.Grant{Owner: owner, Session: sess, Token: usdc.Address, PeriodAmount: core.UnitsFromUint64(5_000_000),
		PeriodSeconds: 86400, Start: start, Expiry: start + 30*86400, Nonce: &nonce, Salt: &salt, X402: true}
	d, err := g.Delegation()
	if err != nil {
		t.Fatal(err)
	}
	digest := d.SigningHash(core.Sepolia)
	sig, _ := crypto.Sign(digest[:], ownerKey)
	sig[64] += 27
	d.Signature = sig
	pc, _ := build.PermissionContext(d)
	vg := grants.VerifiedGrant{ID: "grant-x402", ChainID: core.Sepolia, Asset: "USDC", Decimals: 6, Grant: g, Delegation: d,
		DelegationHash: d.Hash(), PermissionContext: pc, OwnerSmartAccount: true}
	if err := h.api.executionStore.SaveVerifiedGrant(ctx, executionstore.StoredGrant{Grant: vg, RiskHash: sha256.Sum256([]byte("x"))}); err != nil {
		t.Fatal(err)
	}
	return x402Fixture{h: h, reg: reg, usdc: usdc, ownerKey: ownerKey, owner: owner, fac: core.Address{0xfa, 0xc1}, payTo: core.Address{0x50, 0x02}}
}

func (f x402Fixture) required(t *testing.T, amount uint64, resource string) string {
	t.Helper()
	req, err := x402.Requirement(core.Sepolia, f.usdc.Address, f.payTo, []core.Address{f.fac}, core.UnitsFromUint64(amount), 60)
	if err != nil {
		t.Fatal(err)
	}
	h, err := x402.EncodeRequired(x402.PaymentRequired{Version: x402.Version, Resource: &x402.Resource{URL: resource}, Accepts: []json402{req}})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestX402PayerSignsABoundRedelegationAndRecordsIt(t *testing.T) {
	f := newX402Fixture(t)
	ctx := context.Background()
	payer := f.h.api.newX402Payer(store.X402KindFetch, "", false)
	header, err := payer.Pay(ctx, "https://api.example.com/data", f.required(t, 250_000, "https://api.example.com/data"))
	if err != nil {
		t.Fatal(err)
	}
	if c := f.h.prompter.confirms(); len(c) != 1 || !strings.Contains(c[0].Detail, "Pay to "+f.payTo.Checksum()) {
		t.Fatalf("the first payment to a site must ask once: %+v", c)
	}
	p, err := x402.DecodePayment(header, core.Sepolia, f.reg)
	if err != nil {
		t.Fatal(err)
	}
	v, err := x402.VerifyPayment(p)
	if err != nil {
		t.Fatal(err)
	}
	if p.Delegator != f.owner || v.Leaf.Delegate != build.AnyDelegate || !slices.Equal(p.Offer.Facilitators, []core.Address{f.fac}) || v.Expiry != uint64(f.h.clock().Unix())+60 {
		t.Fatalf("payment %+v verified %+v", p, v)
	}
	rows, _ := f.h.store.ListX402Payments(ctx, 10)
	if len(rows) != 1 || rows[0].Status != store.X402Signed || rows[0].Amount != "250000" || rows[0].ResourceOrigin != "https://api.example.com" ||
		!rows[0].Confirmed || rows[0].RedelegationHash != "0x"+hexOf(v.Leaf.Hash()) {
		t.Fatalf("rows = %+v", rows)
	}
	tx := "0x" + strings.Repeat("cd", 32)
	settle, _ := x402.EncodeSettlement(x402.Settlement{Success: true, Transaction: tx, Network: "eip155:11155111"})
	payer.Settled(ctx, "https://api.example.com/data", settle, true)
	rows, _ = f.h.store.ListX402Payments(ctx, 10)
	if rows[0].Status != store.X402Signed || rows[0].MerchantStatus != "reported" || rows[0].SettlementTx != tx {
		t.Fatalf("settled row = %+v", rows[0])
	}
	view, err := f.h.api.ListX402Payments(ctx, ListX402PaymentsRequest{})
	if err != nil || len(view.Payments) != 1 || view.Payments[0].Amount != "0.25" || view.Payments[0].Asset != "USDC" {
		t.Fatalf("view = %+v, %v", view, err)
	}
	// A one-time approval does not authorize future payments.
	if _, err := f.h.api.newX402Payer(store.X402KindFetch, "", false).Pay(ctx, "https://api.example.com/data", f.required(t, 250_000, "https://api.example.com/data")); err != nil {
		t.Fatal(err)
	}
	if n := len(f.h.prompter.confirms()); n != 2 {
		t.Fatalf("one-time approval did not prompt again (%d prompts)", n)
	}
}

func TestX402PayerAsksAboveTheLimitsAndHonoursDecline(t *testing.T) {
	f := newX402Fixture(t)
	ctx := context.Background()
	url := "https://api.example.com/data"
	// 0.75 USDC is above the 0.50 per-payment limit.
	f.h.prompter.confirmAllow = false
	if _, err := f.h.api.newX402Payer(store.X402KindFetch, "", false).Pay(ctx, url, f.required(t, 750_000, url)); !errors.Is(err, errX402Declined) {
		t.Fatalf("declined: err = %v", err)
	}
	if rows, _ := f.h.store.ListX402Payments(ctx, 10); len(rows) != 0 {
		t.Fatalf("declined payment recorded: %+v", rows)
	}
	// A declined site is refused without asking again for a while.
	f.h.prompter.confirmAllow = true
	asked := len(f.h.prompter.confirms())
	if _, err := f.h.api.newX402Payer(store.X402KindFetch, "", false).Pay(ctx, url, f.required(t, 250_000, url)); !errors.Is(err, errX402Declined) {
		t.Fatalf("declined site: err = %v", err)
	}
	if len(f.h.prompter.confirms()) != asked {
		t.Fatal("a declined site asked again")
	}
	// A new recipient or facilitator does not lift the decline.
	rotated := f
	rotated.payTo, rotated.fac = core.Address{0x77, 0x01}, core.Address{0x77, 0x02}
	if _, err := f.h.api.newX402Payer(store.X402KindFetch, "", false).Pay(ctx, url, rotated.required(t, 250_000, url)); !errors.Is(err, errX402Declined) {
		t.Fatalf("declined site with a new recipient: err = %v", err)
	}
	if len(f.h.prompter.confirms()) != asked {
		t.Fatal("a declined site asked again with a new recipient")
	}
	f.h.advance(11 * time.Minute)
	if _, err := f.h.api.newX402Payer(store.X402KindFetch, "", false).Pay(ctx, url, f.required(t, 750_000, url)); err != nil {
		t.Fatal(err)
	}
	last := f.h.prompter.lastConfirm()
	if !strings.Contains(last.Message, "0.75 USDC") || !strings.Contains(last.Detail, f.owner.Checksum()) {
		t.Fatalf("confirm = %+v", last)
	}

}

func TestX402PayerRefusals(t *testing.T) {
	f := newX402Fixture(t)
	ctx := context.Background()
	url := "https://api.example.com/data"
	cases := map[string]struct {
		url, header string
	}{
		"resource mismatch": {url, f.required(t, 1000, "https://other.example.com/data")},
		"over the budget":   {url, f.required(t, 5_000_001, url)},
		"garbage":           {url, "not-base64!"},
	}
	for name, c := range cases {
		if _, err := f.h.api.newX402Payer(store.X402KindFetch, "", false).Pay(ctx, c.url, c.header); err == nil {
			t.Fatalf("%s: paid", name)
		}
	}
	// An offer that lists the wallet itself as a facilitator is refused before any dialog.
	self := f
	self.fac = f.owner
	if _, err := f.h.api.newX402Payer(store.X402KindFetch, "", false).Pay(ctx, url, self.required(t, 1000, url)); !errors.Is(err, x402.ErrUnsupported) {
		t.Fatalf("self as facilitator: err = %v", err)
	}
	if len(f.h.prompter.confirms()) != 0 {
		t.Fatal("refused offers asked the user")
	}
	if rows, _ := f.h.store.ListX402Payments(ctx, 10); len(rows) != 0 {
		t.Fatalf("refused payments recorded: %+v", rows)
	}
}

type json402 = json.RawMessage

func (p *mockPrompter) confirms() []ConfirmRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]ConfirmRequest(nil), p.confirmReqs...)
}

func hexOf(h [32]byte) string { return hex.EncodeToString(h[:]) }

// TestSendChatPaysAnX402ModelProvider runs a turn against a loopback provider that
// charges one x402 payment per completion and checks the payment offline, as the
// demo gateway (testdata/x402demo) does before it settles.
func TestSendChatPaysAnX402ModelProvider(t *testing.T) {
	f := newX402Fixture(t)
	ctx := context.Background()
	var mu sync.Mutex
	var verified int
	f.h.api.prompter = x402ChoicePrompter{f.h.prompter, X402AllowFuture}
	var gwURL string
	llama := newFakeLlama(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		sig := r.Header.Get(egress.HeaderPaymentSignature)
		if sig == "" {
			w.Header().Set(egress.HeaderPaymentRequired, f.required(t, 10_000, gwURL+"/v1/chat/completions"))
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		p, err := x402.DecodePayment(sig, core.Sepolia, f.reg)
		if err == nil {
			_, err = x402.VerifyPayment(p)
		}
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		verified++
		mu.Unlock()
		writeSSE(w, `{"tool":"reply","args":{"text":"paid answer"}}`)
	})
	gwURL = llama.srv.URL
	activateLoopbackModel(t, f.h, llama.srv)
	conv := newConversation(t, f.h)
	resp, err := f.h.api.SendChat(ctx, SendChatRequest{ConversationID: conv, Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	done := waitNotice(t, f.h.notifier, func(n Notice) bool {
		d, ok := n.Payload.(ChatDoneNotice)
		return ok && d.TurnID == resp.TurnID
	}).Payload.(ChatDoneNotice)
	mu.Lock()
	count := verified
	mu.Unlock()
	if count != 1 || !strings.Contains(done.Text, "paid answer") || !strings.Contains(f.h.prompter.lastConfirm().Message, "a model reply") {
		t.Fatalf("verified %d, done %+v", count, done)
	}
	rows, _ := f.h.store.ListX402Payments(ctx, 10)
	if len(rows) != 1 || rows[0].Kind != store.X402KindModel || rows[0].Status != store.X402Signed || rows[0].Amount != "10000" {
		t.Fatalf("rows = %+v", rows)
	}
	if _, err := f.h.api.SetExplainOnly(ctx, SetExplainOnlyRequest{ConversationID: conv, On: true}); err != nil {
		t.Fatal(err)
	}
	before := len(f.h.prompter.confirms())
	f.h.advance(time.Millisecond)
	explain, err := f.h.api.SendChat(ctx, SendChatRequest{ConversationID: conv, Text: "Explain Ethereum fees"})
	if err != nil {
		t.Fatal(err)
	}
	done = waitNotice(t, f.h.notifier, func(n Notice) bool {
		d, ok := n.Payload.(ChatDoneNotice)
		return ok && d.TurnID == explain.TurnID
	}).Payload.(ChatDoneNotice)
	if done.State != string(store.TurnAnswered) || !strings.Contains(done.Text, "paid answer") {
		t.Fatalf("explain-only billing with a standing rule: %+v", done)
	}
	rows, _ = f.h.store.ListX402Payments(ctx, 10)
	if len(rows) != 2 || rows[0].Confirmed || len(f.h.prompter.confirms()) != before {
		t.Fatalf("explain-only model billing: %d payments, %d prompts", len(rows), len(f.h.prompter.confirms())-before)
	}
}

// A follow-up turn never pays under x402 (spec 8.2 and 11.5): a model provider that answers
// 402 gets no payment and opens no payment dialog, and the follow-up turn ends with the
// provider's error. A user turn on the same model still pays.
func TestFollowUpTurnNeverPaysAnX402ModelProvider(t *testing.T) {
	f := newX402Fixture(t)
	ctx := context.Background()
	var charge atomic.Bool
	var gwURL string
	llama := newFakeLlama(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		if charge.Load() && r.Header.Get(egress.HeaderPaymentSignature) == "" {
			w.Header().Set(egress.HeaderPaymentRequired, f.required(t, 10_000, gwURL+"/v1/chat/completions"))
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		writeSSE(w, `{"tool":"reply","args":{"text":"an answer"}}`)
	})
	gwURL = llama.srv.URL
	activateLoopbackModel(t, f.h, llama.srv)
	conv := newConversation(t, f.h)
	// The first turn pins the conversation to the model on this Mac, before it charges.
	if done := sendAndWait(t, f.h, conv, "hello", "free"); done.State != string(store.TurnAnswered) {
		t.Fatalf("first turn = %+v", done)
	}
	dialogs := len(f.h.prompter.confirms())
	charge.Store(true)
	f.h.api.recordEvent(ctx, appEvent{conversationID: conv, subject: "rev_1/tx", live: true,
		facts: eventFacts{kind: store.EventConfirmed, tx: "0x" + strings.Repeat("ab", 32)}})
	followUp := f.h.notifier.waitDone(t)
	if followUp.State != string(store.TurnFailed) || followUp.ErrorCode != "x402_payment_required" {
		t.Fatalf("follow-up turn = %+v", followUp)
	}
	events, err := f.h.store.ListEvents(ctx, conv)
	if err != nil || len(events) != 1 || events[0].FollowUpTurnID != followUp.TurnID {
		t.Fatalf("events = %+v, %v", events, err)
	}
	if rows, _ := f.h.store.ListX402Payments(ctx, 10); len(rows) != 0 || len(f.h.prompter.confirms()) != dialogs {
		t.Fatalf("the follow-up turn paid: rows %+v, dialogs %+v", rows, f.h.prompter.confirms()[dialogs:])
	}

	if done := sendAndWait(t, f.h, conv, "hello again", "paid"); done.State != string(store.TurnAnswered) || !strings.Contains(done.Text, "an answer") {
		t.Fatalf("user turn = %+v", done)
	}
	rows, _ := f.h.store.ListX402Payments(ctx, 10)
	if len(rows) != 1 || rows[0].Kind != store.X402KindModel || rows[0].Status != store.X402Signed ||
		len(f.h.prompter.confirms()) != dialogs+1 || !strings.Contains(f.h.prompter.lastConfirm().Message, "a model reply") {
		t.Fatalf("the user turn did not pay: rows %+v, dialogs %+v", rows, f.h.prompter.confirms()[dialogs:])
	}
}

type x402ChoicePrompter struct {
	*mockPrompter
	choice X402PaymentChoice
}

func (p x402ChoicePrompter) ConfirmX402Payment(ctx context.Context, req ConfirmRequest) (X402PaymentChoice, error) {
	_, err := p.Confirm(ctx, req)
	return p.choice, err
}

func TestX402StandingApprovalAppliesOnlyToTrustedDestination(t *testing.T) {
	f := newX402Fixture(t)
	ctx := t.Context()
	f.h.api.prompter = x402ChoicePrompter{f.h.prompter, X402AllowFuture}
	url := "https://api.example.com/data"
	pay := func(source string) {
		t.Helper()
		if _, err := f.h.api.newX402Payer(store.X402KindFetch, source, false).Pay(ctx, url, f.required(t, 250_000, url)); err != nil {
			t.Fatal(err)
		}
	}
	pay(url)
	pay(url)
	if n := len(f.h.prompter.confirms()); n != 1 {
		t.Fatalf("standing approval asked again: %d prompts", n)
	}
	pay("")
	if n := len(f.h.prompter.confirms()); n != 2 {
		t.Fatalf("external URL needed fresh approval: %d prompts", n)
	}
	list, err := f.h.api.ListX402Payments(ctx, ListX402PaymentsRequest{})
	if err != nil || len(list.Consents) != 1 {
		t.Fatalf("consents = %+v, %v", list.Consents, err)
	}
	if _, err := f.h.api.RemoveX402Consent(ctx, RemoveX402ConsentRequest{ID: list.Consents[0].ID}); err != nil {
		t.Fatal(err)
	}
	f.h.api.prompter = f.h.prompter
	pay(url)
	if n := len(f.h.prompter.confirms()); n != 3 {
		t.Fatalf("removed consent remained active: %d prompts", n)
	}
}

func TestX402ReservationsUseAvailableBudgetUntilExpiry(t *testing.T) {
	f := newX402Fixture(t)
	url := "https://api.example.com/data"
	payer := f.h.api.newX402Payer(store.X402KindFetch, "", false)
	if _, err := payer.Pay(t.Context(), url, f.required(t, 4_900_000, url)); err != nil {
		t.Fatal(err)
	}
	payer.Settled(t.Context(), url, "", false)
	pay := func() error {
		_, err := f.h.api.newX402Payer(store.X402KindFetch, "", false).Pay(t.Context(), url, f.required(t, 200_000, url))
		return err
	}
	if err := pay(); apiCode(err) != "x402_budget_exhausted" {
		t.Fatalf("reservation not enforced: %v", err)
	}
	f.h.advance(2 * time.Minute)
	if err := pay(); err != nil {
		t.Fatal(err)
	}
}

func TestX402RechecksGrantAfterNativeApproval(t *testing.T) {
	f := newX402Fixture(t)
	readGrant := f.h.api.grantStates
	f.h.prompter.onConfirm = func(ConfirmRequest) {
		f.h.api.grantStates = func(ctx context.Context, scope grantScope, vg []grants.VerifiedGrant) ([]grants.OnchainState, error) {
			states, err := readGrant(ctx, scope, vg)
			states[0].Disabled = true
			return states, err
		}
	}
	url := "https://api.example.com/data"
	header, err := f.h.api.newX402Payer(store.X402KindFetch, "", false).Pay(t.Context(), url, f.required(t, 250_000, url))
	if header != "" || apiCode(err) != "x402_budget_inactive" {
		t.Fatalf("inactive grant authorization: header %t, err %v", header != "", err)
	}
	rows, err := f.h.store.ListX402Payments(t.Context(), 10)
	if err != nil || len(rows) != 0 {
		t.Fatalf("inactive grant payment recorded: %d, %v", len(rows), err)
	}
}

func TestX402RechecksDeclineAfterNativeApproval(t *testing.T) {
	f := newX402Fixture(t)
	url := "https://api.example.com/data"
	other := f
	other.payTo, other.fac = core.Address{0x77, 0x01}, core.Address{0x77, 0x02}
	f.h.prompter.onConfirm = func(ConfirmRequest) {
		f.h.prompter.mu.Lock()
		f.h.prompter.onConfirm = nil
		f.h.prompter.confirmAllow = false
		f.h.prompter.mu.Unlock()
		payer := f.h.api.newX402Payer(store.X402KindFetch, "", false)
		if header, err := payer.Pay(t.Context(), url, other.required(t, 250_000, url)); header != "" || !errors.Is(err, errX402Declined) {
			t.Fatalf("second dialog decline: header %t, err %v", header != "", err)
		}
	}
	payer := f.h.api.newX402Payer(store.X402KindFetch, "", false)
	if header, err := payer.Pay(t.Context(), url, f.required(t, 250_000, url)); header != "" || !errors.Is(err, errX402Declined) {
		t.Fatalf("first dialog after decline: header %t, err %v", header != "", err)
	}
	if rows, err := f.h.store.ListX402Payments(t.Context(), 10); err != nil || len(rows) != 0 {
		t.Fatalf("payment after decline: %d rows, %v", len(rows), err)
	}
}

// activateScriptedModel stores an active loopback model connection for SendChat; the
// scripted adapter answers in its place.
func activateScriptedModel(t *testing.T, h *testHarness, m *scriptedModel) {
	t.Helper()
	conn := store.ModelConnection{
		ID: "model", Label: "Local", Adapter: "openai", Preset: "llama-server",
		SafeOrigin: "http://127.0.0.1:8080", BaseURL: "http://127.0.0.1:8080/v1",
		ModelID: "qwen", AuthKind: store.AuthNone, CreatedAtMs: 100, UpdatedAtMs: 100,
	}
	if err := h.store.UpsertModelConnection(t.Context(), conn, true); err != nil {
		t.Fatal(err)
	}
	h.api.modelAdapter = m
}

// x402SearchServer is a loopback SearXNG endpoint that answers 402 until it receives a
// payment header that verifies offline for the exact offer, then returns results and a
// settlement header.
func x402SearchServer(t *testing.T, f x402Fixture, amount uint64) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var paid atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sig := r.Header.Get(egress.HeaderPaymentSignature)
		if sig == "" {
			w.Header().Set(egress.HeaderPaymentRequired, f.required(t, amount, srv.URL+r.URL.EscapedPath()))
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		p, err := x402.DecodePayment(sig, core.Sepolia, f.reg)
		if err == nil {
			_, err = x402.VerifyPayment(p)
		}
		if err != nil || p.Offer.Amount.Cmp(core.UnitsFromUint64(amount)) != 0 || p.Offer.PayTo != f.payTo || p.Delegator != f.owner {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		paid.Add(1)
		settle, _ := x402.EncodeSettlement(x402.Settlement{Success: true, Transaction: "0x" + strings.Repeat("ab", 32), Network: x402.Network(core.Sepolia)})
		w.Header().Set(egress.HeaderPaymentResponse, settle)
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]string{{
			"title": "Paid result", "url": "https://docs.example.com/paid", "content": "Paid search content",
		}}})
	}))
	t.Cleanup(srv.Close)
	return srv, &paid
}

// End to end through chat: the model calls web_search, the search endpoint answers 402,
// the app asks once (first payment to this origin), signs a bound redelegation from the
// x402 budget, the server verifies it, the results reach the model, and the payment is
// recorded as settled with its transaction and listed for the Grants view.
func TestChatSearchPaysAnX402EndpointEndToEnd(t *testing.T) {
	f := newX402Fixture(t)
	srv, paid := x402SearchServer(t, f, 100_000)
	setSearchURL(t, f.h, srv.URL)
	var resultText string
	activateScriptedModel(t, f.h, &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Calls: []model.Call{{Name: webSearchTool, Args: json.RawMessage(`{"query":"ethereum fees"}`)}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			resultText = string(req.History[len(req.History)-1].Result)
			return model.Outcome{Text: "Here is the paid result."}, nil
		},
	}})
	conv := newConversation(t, f.h)
	done := sendAndWait(t, f.h, conv, "Search the web for ethereum fees", "x402-search")
	if done.State != "answered" || paid.Load() != 1 || !strings.Contains(resultText, "Paid search content") {
		t.Fatalf("done %+v, paid %d, result %s", done, paid.Load(), resultText)
	}
	var asked bool
	for _, c := range f.h.prompter.confirms() {
		if c.Title == "Pay with x402?" && strings.Contains(c.Message, "a web search") && strings.Contains(c.Detail, "The site and its facilitator learn your account") {
			asked = true
		}
	}
	if !asked {
		t.Fatalf("no first-payment dialog: %+v", f.h.prompter.confirms())
	}
	view, err := f.h.api.ListX402Payments(t.Context(), ListX402PaymentsRequest{})
	if err != nil || len(view.Payments) != 1 || view.Payments[0].Amount != "0.1" || view.Payments[0].Asset != "USDC" {
		t.Fatalf("view %+v, %v", view, err)
	}
	rows, _ := f.h.store.ListX402Payments(t.Context(), 10)
	if rows[0].Kind != store.X402KindSearch || rows[0].Status != store.X402Signed || rows[0].MerchantStatus != "reported" || rows[0].SettlementTx != "0x"+strings.Repeat("ab", 32) {
		t.Fatalf("row %+v", rows[0])
	}

	// A second paid search to the same origin still needs payment approval.
	before := len(f.h.prompter.confirms())
	activateScriptedModel(t, f.h, &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Calls: []model.Call{{Name: webSearchTool, Args: json.RawMessage(`{"query":"gas prices"}`)}}}, nil
		},
		func(model.Request) (model.Outcome, error) { return model.Outcome{Text: "Done."}, nil },
	}})
	if done := sendAndWait(t, f.h, conv, "Search the web for gas prices", "x402-search-2"); done.State != "answered" || paid.Load() != 2 {
		t.Fatalf("second search %+v, paid %d", done, paid.Load())
	}
	for _, c := range f.h.prompter.confirms()[before:] {
		if c.Title == "Pay with x402?" {
			return
		}
	}
	t.Fatal("a second one-time search skipped payment approval")
}

// Without an x402 budget that covers the price, the search is not paid, nothing is signed or recorded, and the
// turn still answers.
func TestChatSearchWithoutAnX402BudgetPaysNothing(t *testing.T) {
	f := newX402Fixture(t)
	// 6 USDC is above the fixture budget's 5 USDC period, so no budget covers it.
	srv, paid := x402SearchServer(t, f, 6_000_000)
	setSearchURL(t, f.h, srv.URL)
	var seen []byte
	activateScriptedModel(t, f.h, &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Calls: []model.Call{{Name: webSearchTool, Args: json.RawMessage(`{"query":"ethereum fees"}`)}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			seen, _ = json.Marshal(req)
			return model.Outcome{Text: "The search needs payment."}, nil
		},
	}})
	conv := newConversation(t, f.h)
	done := sendAndWait(t, f.h, conv, "Search the web for ethereum fees", "x402-none")
	rows, _ := f.h.store.ListX402Payments(t.Context(), 10)
	if done.State != "answered" || paid.Load() != 0 || len(rows) != 0 {
		t.Fatalf("done %+v, paid %d, rows %+v", done, paid.Load(), rows)
	}
	// The model learns why nothing was paid, not only that the search failed.
	if !strings.Contains(string(seen), "payment_not_made") || !strings.Contains(string(seen), "No x402 budget covers this payment") {
		t.Fatalf("the tool result does not say why nothing was paid: %s", seen)
	}
}

// A declined first payment pays nothing, and the same origin is refused without a second
// dialog for ten minutes.
func TestChatSearchDeclinedX402PaymentIsRemembered(t *testing.T) {
	f := newX402Fixture(t)
	f.h.api.prompter = declineX402Prompter{f.h.prompter}
	srv, paid := x402SearchServer(t, f, 100_000)
	setSearchURL(t, f.h, srv.URL)
	for i, q := range []string{"ethereum fees", "gas prices"} {
		args, _ := json.Marshal(map[string]string{"query": q})
		activateScriptedModel(t, f.h, &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{Calls: []model.Call{{Name: webSearchTool, Args: args}}}, nil
			},
			func(model.Request) (model.Outcome, error) { return model.Outcome{Text: "Not paid."}, nil },
		}})
		conv := newConversation(t, f.h)
		if done := sendAndWait(t, f.h, conv, "Search the web for "+q, fmt.Sprintf("x402-decline-%d", i)); done.State != "answered" {
			t.Fatalf("turn %d = %+v", i, done)
		}
	}
	var dialogs int
	for _, c := range f.h.prompter.confirms() {
		if c.Title == "Pay with x402?" {
			dialogs++
		}
	}
	rows, _ := f.h.store.ListX402Payments(t.Context(), 10)
	if paid.Load() != 0 || len(rows) != 0 || dialogs != 1 {
		t.Fatalf("paid %d, rows %d, dialogs %d", paid.Load(), len(rows), dialogs)
	}
}

// declineX402Prompter declines every x402 payment dialog and answers the rest as the
// mock prompter does.
type declineX402Prompter struct{ *mockPrompter }

func (p declineX402Prompter) Confirm(ctx context.Context, req ConfirmRequest) (bool, error) {
	if req.Title == "Pay with x402?" {
		p.mockPrompter.mu.Lock()
		p.mockPrompter.confirmReqs = append(p.mockPrompter.confirmReqs, req)
		p.mockPrompter.mu.Unlock()
		return false, nil
	}
	return p.mockPrompter.Confirm(ctx, req)
}

// x402Reason gives a fixed sentence for every refusal of the payer and nothing for other
// errors, and the model provider's error carries it.
func TestX402ReasonNamesWhyNothingWasPaid(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{NewError("x402_no_budget", "Your balance is 193.1876 USDC."), "No x402 budget covers this payment"},
		{NewError("x402_future_error", "Your balance is 193.1876 USDC."), ""},
		{fmt.Errorf("web: search failed: payment required: %w", errX402Declined), "declined"},
		{x402.ErrUnsupported, "only USDC on the active network"},
		{NewError("wrong_chain", "select an RPC profile on the wallet's network"), "Make the wallet's network active"},
		{NewError("wallet_required", "connect a browser wallet to manage its grants"), "Connect a browser wallet"},
		{errGrantRevoking, "A revoke of this grant is on its way"},
		{errors.New("dial tcp: connection refused"), ""},
		{nil, ""},
	} {
		if got := x402Reason(c.err); (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("x402Reason(%v) = %q, want %q", c.err, got, c.want)
		}
	}
	got := mapModelAPIError(&openai.PaymentRequiredError{Reason: x402Reason(NewError("x402_no_budget", "No x402 budget covers this payment."))})
	if got.Code != "x402_payment_required" || !strings.Contains(got.Message, "No x402 budget covers this payment.") {
		t.Fatalf("model provider error = %+v", got)
	}
}

// On an L2 test network, an x402 budget can be requested and its request is stored
// (migration 0059), and every other grant kind is refused before the wallet opens.
func TestL2NetworksTakeOnlyX402Budgets(t *testing.T) {
	h := newTestHarness(t)
	f := newMandateFixtureAt(t, h, addProfile(t, h, "base", core.BaseSepolia, true), core.Address{0x11})
	f.h.api.walletBridge = availableBridge{}
	chainID := uint64(core.BaseSepolia)
	if err := h.store.SetWalletState(t.Context(), store.WalletState{Source: store.WalletSourceBridge, Address: f.sender, ReportedChainID: &chainID, UpdatedAtMs: 200}); err != nil {
		t.Fatal(err)
	}
	expires := uint64(h.clock().Add(48 * time.Hour).Unix())
	_, err := h.api.RequestGrant(t.Context(), RequestGrantRequest{Asset: "ETH", Recipient: core.Address{0x44}.Checksum(), Amount: "0.5", PeriodSeconds: 3600, ExpiresAt: expires})
	if apiCode(err) != "grant_l2_x402_only" {
		t.Fatalf("periodic grant on Base Sepolia: err = %v", err)
	}
	resp, err := h.api.RequestGrant(t.Context(), RequestGrantRequest{Kind: "x402", Asset: "USDC", Amount: "1", PeriodSeconds: 3600, ExpiresAt: expires})
	if err != nil || resp.Operation == nil {
		t.Fatalf("x402 budget on Base Sepolia = %+v, %v", resp, err)
	}
}

// A refused database constraint is reported as a local storage error, not as an RPC
// failure, and a plain unknown error keeps the RPC mapping.
func TestDatabaseErrorIsNotAnRPCError(t *testing.T) {
	h := newTestHarness(t)
	a := "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	err := h.store.AddX402Payment(t.Context(), store.X402Payment{ID: "x", Kind: "nope", ResourceOrigin: "o", ChainID: 1, Asset: a, AssetSymbol: "USDC",
		Amount: "1", PayTo: a, Facilitator: a, GrantID: "g", Delegator: a, Session: a, RedelegationHash: "0x" + strings.Repeat("ab", 32),
		Expiry: 1, Status: store.X402Signed, CreatedAtMs: 1, UpdatedAtMs: 1}, nil)
	if !store.IsDatabaseError(err) {
		t.Fatalf("CHECK failure = %v, not a database error", err)
	}
	if got := mapGrantError(fmt.Errorf("grant: %w", err)); got.Code != "local_storage_error" {
		t.Fatalf("mapped = %+v", got)
	}
	if got := mapChainAPIError(errors.New("something else")); got.Code != "rpc_error" {
		t.Fatalf("unknown error mapped = %+v", got)
	}
}

// VHA-041: X402KindFetch standing consent requires the actual URL's path and query to
// match the user-trusted URL; a same-origin redirect to a paywalled path must ask explicitly.
func TestX402FetchStandingConsentRequiresMatchingPathOnRedirect(t *testing.T) {
	f := newX402Fixture(t)
	ctx := context.Background()
	paidURL := "https://api.example.com/paid?v=1"
	freeURL := "https://api.example.com/free"

	// First payment on /paid establishes standing consent via X402AllowFuture.
	f.h.api.prompter = x402ChoicePrompter{f.h.prompter, X402AllowFuture}
	firstPayer := f.h.api.newX402Payer(store.X402KindFetch, paidURL, false)
	if _, err := firstPayer.Pay(ctx, paidURL, f.required(t, 100_000, paidURL)); err != nil {
		t.Fatalf("first standing pay failed: %v", err)
	}
	if got := len(f.h.prompter.confirms()); got != 1 {
		t.Fatalf("first standing pay opened %d dialogs, want 1", got)
	}

	// Exact same path/query as user-trusted URL autopays under standing consent with 0 dialogs.
	before := len(f.h.prompter.confirms())
	samePayer := f.h.api.newX402Payer(store.X402KindFetch, paidURL, false)
	if _, err := samePayer.Pay(ctx, paidURL, f.required(t, 100_000, paidURL)); err != nil {
		t.Fatalf("same-path standing pay failed: %v", err)
	}
	if got := len(f.h.prompter.confirms()) - before; got != 0 {
		t.Fatalf("same-path standing pay opened %d dialogs, want 0", got)
	}

	// Same-origin redirect from /free -> /paid MUST require explicit confirmation.
	before = len(f.h.prompter.confirms())
	redirPayer := f.h.api.newX402Payer(store.X402KindFetch, freeURL, false)
	if _, err := redirPayer.Pay(ctx, paidURL, f.required(t, 100_000, paidURL)); err != nil {
		t.Fatalf("redirected pay failed: %v", err)
	}
	if got := len(f.h.prompter.confirms()) - before; got != 1 {
		t.Fatalf("same-origin redirect to paywalled path opened %d dialogs, want 1", got)
	}

	// Direct user-typed fetch to a DIFFERENT path on the same origin MUST NOT reuse
	// standing consent granted on /paid.
	otherURL := "https://api.example.com/expensive"
	before = len(f.h.prompter.confirms())
	otherPayer := f.h.api.newX402Payer(store.X402KindFetch, otherURL, false)
	if _, err := otherPayer.Pay(ctx, otherURL, f.required(t, 100_000, otherURL)); err != nil {
		t.Fatalf("different-path pay failed: %v", err)
	}
	if got := len(f.h.prompter.confirms()) - before; got != 1 {
		t.Fatalf("different path on same origin reused standing consent: opened %d dialogs, want 1", got)
	}
}

// VHA-041: x402Payer.budget skips exhausted or inactive matching x402 grants and
// selects a funded active second grant instead of failing at the first match.
func TestX402BudgetSkipsExhaustedOrInactiveFirstGrant(t *testing.T) {
	f := newX402Fixture(t)
	ctx := context.Background()

	// Add a second valid verified x402 grant (distinct salt) for the same owner/token/chain.
	existing, err := f.h.api.executionStore.ListVerifiedGrants(ctx, core.Sepolia, f.owner)
	if err != nil || len(existing) != 1 {
		t.Fatalf("existing grants = %d, %v", len(existing), err)
	}
	g2 := existing[0].Grant.Grant
	salt2 := core.UnitsFromUint64(2)
	g2.Salt = &salt2
	d2, err := g2.Delegation()
	if err != nil {
		t.Fatal(err)
	}
	digest2 := d2.SigningHash(core.Sepolia)
	sig2, err := crypto.Sign(digest2[:], f.ownerKey)
	if err != nil {
		t.Fatal(err)
	}
	sig2[64] += 27
	d2.Signature = sig2
	pc2, _ := build.PermissionContext(d2)
	vg2 := grants.VerifiedGrant{
		ID: "grant-x402-second", ChainID: core.Sepolia, Asset: "USDC", Decimals: 6,
		Grant: g2, Delegation: d2, DelegationHash: d2.Hash(), PermissionContext: pc2, OwnerSmartAccount: true,
	}
	if err := f.h.api.executionStore.SaveVerifiedGrant(ctx, executionstore.StoredGrant{Grant: vg2, RiskHash: sha256.Sum256([]byte("x2"))}); err != nil {
		t.Fatal(err)
	}

	// Mark the first grant disabled/exhausted and the second grant active with 5 USDC available.
	f.h.api.grantStates = func(_ context.Context, _ grantScope, vgs []grants.VerifiedGrant) ([]grants.OnchainState, error) {
		out := make([]grants.OnchainState, len(vgs))
		for i, vg := range vgs {
			st := grants.OnchainState{
				Head:         read.Head{Number: 10, TimeUnix: uint64(f.h.clock().Unix())},
				SmartAccount: true, NonceMatches: true, HasAvailable: true,
			}
			if vg.ID == "grant-x402" {
				st.Available = core.ZeroUnits()
			} else {
				st.Available = vg.Grant.PeriodAmount
			}
			out[i] = st
		}
		return out, nil
	}

	url := "https://api.example.com/multi"
	payer := f.h.api.newX402Payer(store.X402KindFetch, url, false)
	if _, err := payer.Pay(ctx, url, f.required(t, 250_000, url)); err != nil {
		t.Fatalf("Pay with exhausted first grant and funded second grant failed: %v", err)
	}
	rows, err := f.h.store.ListX402Payments(ctx, 10)
	if err != nil || len(rows) != 1 || rows[0].GrantID != "grant-x402-second" {
		t.Fatalf("recorded payment = %+v, %v (want grant-x402-second)", rows, err)
	}
}

func TestX402BudgetRefusesInactiveExhaustedAndStateErrors(t *testing.T) {
	addSecondGrant := func(t *testing.T, f x402Fixture) {
		t.Helper()
		ctx := context.Background()
		existing, err := f.h.api.executionStore.ListVerifiedGrants(ctx, core.Sepolia, f.owner)
		if err != nil || len(existing) != 1 {
			t.Fatalf("existing grants = %d, %v", len(existing), err)
		}
		g2 := existing[0].Grant.Grant
		salt2 := core.UnitsFromUint64(2)
		g2.Salt = &salt2
		d2, err := g2.Delegation()
		if err != nil {
			t.Fatal(err)
		}
		digest2 := d2.SigningHash(core.Sepolia)
		sig2, err := crypto.Sign(digest2[:], f.ownerKey)
		if err != nil {
			t.Fatal(err)
		}
		sig2[64] += 27
		d2.Signature = sig2
		pc2, _ := build.PermissionContext(d2)
		vg2 := grants.VerifiedGrant{
			ID: "grant-x402-second", ChainID: core.Sepolia, Asset: "USDC", Decimals: 6,
			Grant: g2, Delegation: d2, DelegationHash: d2.Hash(), PermissionContext: pc2, OwnerSmartAccount: true,
		}
		if err := f.h.api.executionStore.SaveVerifiedGrant(ctx, executionstore.StoredGrant{Grant: vg2, RiskHash: sha256.Sum256([]byte("x2"))}); err != nil {
			t.Fatal(err)
		}
	}

	url := "https://api.example.com/multi"

	// 1. candidates[0] is disabled on chain and candidates[1] is active with too little room:
	// must refuse with x402_budget_exhausted (not fall back to disabled candidates[0] or ask).
	t.Run("inactive_first_exhausted_second", func(t *testing.T) {
		f := newX402Fixture(t)
		addSecondGrant(t, f)
		f.h.api.grantStates = func(_ context.Context, _ grantScope, vgs []grants.VerifiedGrant) ([]grants.OnchainState, error) {
			out := make([]grants.OnchainState, len(vgs))
			for i, vg := range vgs {
				st := grants.OnchainState{
					Head:         read.Head{Number: 10, TimeUnix: uint64(f.h.clock().Unix())},
					SmartAccount: true, NonceMatches: true, HasAvailable: true,
				}
				if vg.ID == "grant-x402" {
					st.Disabled = true
					st.Available = vg.Grant.PeriodAmount
				} else {
					st.Available = core.UnitsFromUint64(100_000) // < 250_000 offer
				}
				out[i] = st
			}
			return out, nil
		}
		_, err := f.h.api.newX402Payer(store.X402KindFetch, url, false).Pay(context.Background(), url, f.required(t, 250_000, url))
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "x402_budget_exhausted" {
			t.Fatalf("err = %v, want x402_budget_exhausted", err)
		}
		if len(f.h.prompter.confirms()) != 0 {
			t.Fatalf("exhausted budget opened %d dialogs", len(f.h.prompter.confirms()))
		}
	})

	// 2. All matching grants are inactive/disabled on chain: must refuse with x402_budget_inactive.
	t.Run("all_inactive", func(t *testing.T) {
		f := newX402Fixture(t)
		addSecondGrant(t, f)
		f.h.api.grantStates = func(_ context.Context, _ grantScope, vgs []grants.VerifiedGrant) ([]grants.OnchainState, error) {
			out := make([]grants.OnchainState, len(vgs))
			for i := range vgs {
				out[i] = grants.OnchainState{
					Head:         read.Head{Number: 10, TimeUnix: uint64(f.h.clock().Unix())},
					SmartAccount: true, NonceMatches: true, Disabled: true,
				}
			}
			return out, nil
		}
		_, err := f.h.api.newX402Payer(store.X402KindFetch, url, false).Pay(context.Background(), url, f.required(t, 250_000, url))
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "x402_budget_inactive" {
			t.Fatalf("err = %v, want x402_budget_inactive", err)
		}
		if len(f.h.prompter.confirms()) != 0 {
			t.Fatalf("inactive budget opened %d dialogs", len(f.h.prompter.confirms()))
		}
	})

	// 3. grantStates error must propagate instead of falling back to candidates[0].
	t.Run("state_read_error", func(t *testing.T) {
		f := newX402Fixture(t)
		addSecondGrant(t, f)
		f.h.api.grantStates = func(context.Context, grantScope, []grants.VerifiedGrant) ([]grants.OnchainState, error) {
			return nil, errors.New("rpc unavailable")
		}
		_, err := f.h.api.newX402Payer(store.X402KindFetch, url, false).Pay(context.Background(), url, f.required(t, 250_000, url))
		if err == nil {
			t.Fatal("expected grantStates error to fail Pay")
		}
		if len(f.h.prompter.confirms()) != 0 {
			t.Fatalf("grantStates error opened %d dialogs", len(f.h.prompter.confirms()))
		}
	})
}
