package app

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/chain/ens"
	"accesslayer/internal/chain/query"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
)

// ensRecord is one name of the fake Universal Resolver: its address, the primary name that
// the address's reverse record gives, and whether resolve needs an outside gateway.
type ensRecord struct {
	addr     core.Address
	primary  string
	offchain bool
}

func ensWord(b []byte) string { return strings.Repeat("0", 64-2*len(b)) + hex.EncodeToString(b) }

// ensAnswer answers resolve(bytes,bytes) and reverse(bytes,uint256) for the world's names.
func (w *accountWorld) ensAnswer(data string) (any, map[string]any) {
	data = strings.ToLower(data)
	resolver := ensWord(make([]byte, 20))
	switch data[:10] {
	case "0x9061b923":
		for name, rec := range w.ens {
			if !strings.Contains(data, hex.EncodeToString(ens.DNSEncode(name))) {
				continue
			}
			if rec.offchain {
				return nil, map[string]any{"code": 3, "message": "execution reverted", "data": "0x556f1830" + resolver}
			}
			return "0x" + ensWord([]byte{0x40}) + resolver + ensWord([]byte{32}) + ensWord(rec.addr[:]), nil
		}
		// ResolverNotFound(bytes)
		return nil, map[string]any{"code": 3, "message": "execution reverted", "data": "0x77209fe8"}
	default:
		for _, rec := range w.ens {
			if !strings.Contains(data, hex.EncodeToString(rec.addr[:])) {
				continue
			}
			padded := make([]byte, (len(rec.primary)+31)/32*32)
			copy(padded, rec.primary)
			return "0x" + ensWord([]byte{0x60}) + resolver + resolver + ensWord([]byte{byte(len(rec.primary))}) + hex.EncodeToString(padded), nil
		}
		return "0x" + ensWord([]byte{0x60}) + resolver + resolver + ensWord(nil), nil
	}
}

var aliceENS = core.Address{0xa1, 0x1c, 0xe5, 19: 0x01}

// newENSFixture serves w on Anvil with a model that proposes 1 USDC to the first [NAME_N]
// handle of the user's message, or answers in words when there is none. A hosted model
// copies the user's amount reference, as it must (DA-38, Proposed).
func newENSFixture(t *testing.T, w *accountWorld, hosted bool, reply func(user string) string) (*testHarness, *fakeLlama, string) {
	t.Helper()
	h := newTestHarness(t)
	if w.head == nil {
		w.head = makeFreshTestHeaderJSON(t, 9_000, uint64(h.clock().Unix())-5)
	}
	serveAccountWorld(t, h, w)
	llama := newFakeLlama(t, func(rw http.ResponseWriter, _ *http.Request, body string) {
		msgs := chatMessages(t, body)
		user := msgs[len(msgs)-1]
		if strings.Contains(body, "ens_offchain_lookup") || strings.Contains(body, "name_not_found") {
			writeSSE(rw, `{"tool":"reply","args":{"text":"That name cannot be paid."}}`)
			return
		}
		if reply != nil {
			if strings.Contains(body, `"response_format"`) {
				writeSSE(rw, `{"tool":"reply","args":{"text":`+string(must(json.Marshal(reply(user))))+`}}`)
			} else {
				writeSSE(rw, reply(user))
			}
			return
		}
		handle := cmp.Or(vault.NameHandleRe.FindString(user), vault.TrustedAddressHandleRe.FindString(user))
		if handle == "" || strings.HasPrefix(user, toolResultPrefix) {
			writeSSE(rw, `{"tool":"reply","args":{"text":"OK"}}`)
			return
		}
		amount := cmp.Or(regexp.MustCompile(`\[AMT_[1-9][0-9]*\]`).FindString(user), "1")
		args := oneTransfer(handle, amount, "USDC", "")
		writeSSE(rw, `{"tool":"`+draftTransferTool+`","args":`+string(args)+`}`)
	})
	if hosted {
		h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{"Alice": vault.KindPerson}}
		streamOn := true
		h.api.jsonWire = true
		activateDraft(t, h, ModelDraftRequest{Preset: "llama-server", BaseURL: llama.srv.URL + "/v1", ModelID: "qwen-test", StreamEnabled: &streamOn, SetDefault: true, ForwardsRemote: true})
	} else {
		activateLoopbackModel(t, h, llama.srv)
	}
	return h, llama, newConversation(t, h)
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

// toolSteps returns the outcome code and result of each tool step of a turn.
func toolSteps(t *testing.T, h *testHarness, turnID string) (codes, results []string) {
	t.Helper()
	steps, err := h.store.ListTurnSteps(t.Context(), turnID)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range steps {
		if st.Kind == "tool" {
			codes = append(codes, st.Code)
			results = append(results, st.ResultJSON)
		}
	}
	return codes, results
}

// A typed name stays its [NAME_N] handle for the model, and the proposal tool resolves it
// when it runs (spec 10.3).
func TestENSNameResolvedWhenTheToolRuns(t *testing.T) {
	w := &accountWorld{ens: map[string]ensRecord{"alice.eth": {addr: aliceENS, primary: "alice.eth"}}}
	h, llama, conv := newENSFixture(t, w, true, nil)
	done := sendAndWait(t, h, conv, "send 1 USDC to Alice.eth", "ens")
	if done.State != "proposed" || len(llama.requests()) != 2 {
		t.Fatalf("turn = %+v, model calls = %d", done, len(llama.requests()))
	}
	_, action, err := h.api.reloadPayment(t.Context(), turnDraft(t, h, done.TurnID))
	if err != nil || action.Payment == nil || action.Payment.To != aliceENS || action.Proposal.Name != "alice.eth" ||
		action.ENSName != "alice.eth" || slices.Contains(action.Proposal.Warnings, warnENSNotReverse) || action.Proposal.Tier == "exact" {
		t.Fatalf("proposal = %+v, payment = %+v, %v", action.Proposal, action.Payment, err)
	}
	turns, err := h.store.ListTurns(t.Context(), conv)
	if err != nil || len(turns) != 1 || !regexp.MustCompile(`^send \[AMT_[1-9][0-9]*\] USDC to \[NAME_1\]$`).MatchString(turns[0].ScreenedUserText) {
		t.Fatalf("screened turn = %+v, %v", turns, err)
	}
	// The turn records the name, so the screen can show it in place of its handle.
	if want := (store.AliasBinding{Alias: "[NAME_1]", Surface: "alice.eth"}); !slices.Contains(turns[0].AliasBindings, want) {
		t.Fatalf("turn records = %+v, want %+v", turns[0].AliasBindings, want)
	}
	lookups, err := h.store.ListENSLookups(t.Context(), conv)
	if err != nil || len(lookups) != 1 || lookups[0].Name != "alice.eth" || lookups[0].Address != aliceENS ||
		lookups[0].ChainID != uint64(core.Anvil) || !lookups[0].PointsBack || lookups[0].TurnSeq != turns[0].TurnSeq {
		t.Fatalf("lookups = %+v, %v", lookups, err)
	}

	// A follow-up request reaches the model with the name's handle, never the name or its address.
	sendAndWait(t, h, conv, "could you please send Alice.eth 1 USDC for lunch?", "ens2")
	reqs := llama.requests()
	if len(reqs) < 3 || !strings.Contains(turnMessages(t, reqs[len(reqs)-1]), "[NAME_1]") {
		t.Fatalf("model calls = %d", len(reqs))
	}
	for i, body := range reqs {
		if lower := strings.ToLower(body); strings.Contains(lower, "alice") || strings.Contains(lower, strings.ToLower(aliceENS.Checksum()[2:])) {
			t.Fatalf("hosted request %d holds the name or its address: %s", i, body)
		}
	}
}

// A balance read on a name resolves when the tool runs, with no payment word in the message,
// and the result holds neither the name nor its address.
func TestENSBalanceReadResolvesWithoutAPaymentWord(t *testing.T) {
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	usdc, _ := reg.BySymbol("USDC")
	w := &accountWorld{
		ens:      map[string]ensRecord{"alice.eth": {addr: aliceENS, primary: "alice.eth"}},
		balances: map[core.Address]*big.Int{usdc.Address: unitsOf("7000000")},
	}
	h := newTestHarness(t)
	w.head = makeFreshTestHeaderJSON(t, 9_000, uint64(h.clock().Unix())-5)
	serveAccountWorld(t, h, w)
	llama := newFakeLlama(t, func(rw http.ResponseWriter, _ *http.Request, body string) {
		msgs := chatMessages(t, body)
		if strings.HasPrefix(msgs[len(msgs)-1], toolResultPrefix) {
			writeSSE(rw, `{"tool":"reply","args":{"text":"It holds some USDC."}}`)
			return
		}
		writeSSE(rw, `{"tool":"`+chainBalanceTool+`","args":{"account":"`+vault.NameHandleRe.FindString(msgs[len(msgs)-1])+`","assets":["USDC"]}}`)
	})
	activateLoopbackModel(t, h, llama.srv)
	conv := newConversation(t, h)
	done := sendAndWait(t, h, conv, "what does alice.eth hold?", "read")
	codes, results := toolSteps(t, h, done.TurnID)
	if done.State != "answered" || len(codes) != 1 || codes[0] != "" || !strings.Contains(results[0], `"balances":["7 USDC"]`) {
		t.Fatalf("turn = %+v, tool steps %q %q", done, codes, results)
	}
	if lower := strings.ToLower(results[0]); strings.Contains(lower, "alice") || strings.Contains(lower, strings.ToLower(aliceENS.Checksum()[2:])) {
		t.Fatalf("the read result names the name or its address: %s", results[0])
	}
	if lookups, err := h.store.ListENSLookups(t.Context(), conv); err != nil || len(lookups) != 1 || lookups[0].Address != aliceENS {
		t.Fatalf("lookups = %+v, %v", lookups, err)
	}
}

// An activity read names the name's address by the handle the model passed.
func TestENSActivityReadNamesTheAccountByItsHandle(t *testing.T) {
	w := &accountWorld{ens: map[string]ensRecord{"alice.eth": {addr: aliceENS, primary: "alice.eth"}}}
	scope, _ := accountReadScope(t, w, "show the activity of my friend")
	scope.names = map[string]string{"[NAME_1]": "alice.eth"}
	ctx := core.WithRef(t.Context(), "account-read")
	req, applied, err := scope.prepareRead(ctx, query.KindActivity, chainToolArgs{Account: "[NAME_1]"})
	if err != nil || req.Account != aliceENS || applied.names[aliceENS] != "[NAME_1]" {
		t.Fatalf("prepared read = %+v %+v, %v", req, applied, err)
	}
	raw, err := scope.screenRead(ctx, req, applied, query.Result{Transactions: []query.Transaction{
		{Hash: "0x" + strings.Repeat("cd", 32), Status: "confirmed", Asset: "USDC", Decimals: 6, Units: core.UnitsFromUint64(1_000_000), From: aliceENS, To: accountOwner},
	}})
	if err != nil || !strings.Contains(string(raw), "from [NAME_1] to [MY_WALLET]") || strings.Contains(strings.ToLower(string(raw)), strings.ToLower(aliceENS.Checksum()[2:])) {
		t.Fatalf("activity result = %s, %v", raw, err)
	}
}

func TestENSOffchainLookupRefusedInChat(t *testing.T) {
	w := &accountWorld{ens: map[string]ensRecord{"ccip.eth": {addr: aliceENS, offchain: true}}}
	h, llama, conv := newENSFixture(t, w, false, nil)
	done := sendAndWait(t, h, conv, "send 1 USDC to ccip.eth", "ccip")
	// The model gets the closed code and writes the answer; Go replaces no step.
	codes, results := toolSteps(t, h, done.TurnID)
	if done.State != "answered" || done.Text != "That name cannot be paid." || len(llama.requests()) != 2 ||
		len(codes) != 1 || codes[0] != "ens_offchain_lookup" || !strings.Contains(results[0], `"retry":"never"`) {
		t.Fatalf("turn = %+v, model calls = %d, tool steps %q %q", done, len(llama.requests()), codes, results)
	}
	calls := 0
	for _, m := range w.calls() {
		if m == "eth_call" {
			calls++
		}
	}
	if calls != 1 {
		t.Fatalf("eth_call count = %d, want only the resolve", calls)
	}
	if out, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv}); err != nil || len(out.Proposals) != 0 {
		t.Fatalf("proposals = %+v, %v", out, err)
	}
	if lookups, err := h.store.ListENSLookups(t.Context(), conv); err != nil || len(lookups) != 0 {
		t.Fatalf("lookups = %+v, %v", lookups, err)
	}
}

// A name with no address gives the model name_not_found to act on; no Go text replaces the
// model's step.
func TestENSNameWithoutAddressIsNameNotFound(t *testing.T) {
	h, llama, conv := newENSFixture(t, &accountWorld{ens: map[string]ensRecord{}}, false, nil)
	done := sendAndWait(t, h, conv, "send 1 USDC to vitalik.eth", "none")
	codes, results := toolSteps(t, h, done.TurnID)
	if done.State != "answered" || done.Text != "That name cannot be paid." || len(llama.requests()) != 2 ||
		len(codes) != 1 || codes[0] != "name_not_found" || !strings.Contains(results[0], `"retry":"fix_arguments"`) {
		t.Fatalf("turn = %+v, model calls = %d, tool steps %q %q", done, len(llama.requests()), codes, results)
	}
	for _, body := range llama.requests() {
		if strings.Contains(body, "vitalik") {
			t.Fatalf("a model request names the name: %s", body)
		}
	}
}

func TestENSNameOutsideAToolIsNotResolved(t *testing.T) {
	w := &accountWorld{ens: map[string]ensRecord{"alice.eth": {addr: aliceENS, primary: "alice.eth"}}}
	h, llama, conv := newENSFixture(t, w, false, func(string) string { return `{"tool":"reply","args":{"text":"OK"}}` })
	sendAndWait(t, h, conv, "who is alice.eth?", "who")
	for _, m := range w.calls() {
		if m == "eth_call" {
			t.Fatalf("a turn without a tool call looked the name up: %v", w.calls())
		}
	}
	if len(llama.requests()) != 1 || !strings.Contains(llama.requests()[0], "[NAME_1]") {
		t.Fatalf("model calls = %d", len(llama.requests()))
	}
}

func TestENSNotReverseNeedsTick(t *testing.T) {
	w := &accountWorld{ens: map[string]ensRecord{"alice.eth": {addr: aliceENS, primary: "mallory.eth"}}}
	h, _, conv := newENSFixture(t, w, false, nil)
	// The draft tool's simulation reads the nonce that the world's node serves.
	h.payments.nonce = 4
	done := sendAndWait(t, h, conv, "send 1 USDC to alice.eth", "ens")
	_, action, err := h.api.reloadPayment(t.Context(), turnDraft(t, h, done.TurnID))
	if err != nil || action.Payment == nil || action.Payment.To != aliceENS || !slices.Contains(action.Proposal.Warnings, warnENSNotReverse) {
		t.Fatalf("proposal = %+v, %v", action.Proposal, err)
	}
	profile, err := h.store.GetRPCProfile(t.Context(), "account-"+core.Anvil.Hex())
	if err != nil {
		t.Fatal(err)
	}
	member, _, err := h.api.paymentMember(t.Context(), profile, turnDraft(t, h, done.TurnID))
	if err != nil || member.ENSName != "alice.eth" || !slices.Contains(member.Warnings, warnENSNotReverse) {
		t.Fatalf("member = %+v, %v", member, err)
	}

	// The card's tick is required before the wallet dialog opens.
	// The draft tool simulated the draft and saved its review.
	review := savedDraftReview(t, h, member.IntentID)
	view := toReviewView(review)
	if !slices.Contains(view.WarningCodes, warnENSNotReverse) || view.Legs[0].Name != "alice.eth" {
		t.Fatalf("view = %+v", view)
	}
	setBridgeWallet(t, h, accountOwner, core.Anvil)
	h.api.actionBridge = stubActionBridge{}
	risk := review.RiskHash()
	req := ApprovePaymentRequest{ID: review.ID, RiskHash: hex.EncodeToString(risk[:])}
	dialogs := len(h.prompter.confirmReqs)
	if _, err := h.api.ApprovePayment(t.Context(), req); apiCode(err) != "ens_ack_required" {
		t.Fatalf("approval without the name tick: %v", err)
	}
	if n := len(h.prompter.confirmReqs) - dialogs; n != 0 {
		t.Fatalf("the wallet dialog opened %d times without the tick", n)
	}
	h.prompter.confirmAllow = false
	req.AcknowledgeNames = true
	if _, err := h.api.ApprovePayment(t.Context(), req); apiCode(err) != "approval_declined" {
		t.Fatalf("ticked approval did not reach the dialog: %v", err)
	}
	if msg := h.prompter.lastConfirm().Message; !strings.Contains(msg, "alice.eth ("+aliceENS.Checksum()+")") {
		t.Fatalf("dialog = %q", msg)
	}
	// The mandate entry stores the name's handle, never the name, and the record view
	// reveals it from this device's names.
	rows, err := store.ExecutionDB(h.store).QueryContext(t.Context(), `SELECT body FROM mandate_entries`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.ToLower(body), "alice") {
			t.Fatalf("a mandate entry stores the typed name: %s", body)
		}
	}
	rec, err := h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: done.TurnID})
	if err != nil || len(rec.Mandates) != 1 || rec.Mandates[0].Approved == nil {
		t.Fatalf("record = %+v, %v", rec, err)
	}
	if line := rec.Mandates[0].Approved.Entry.Dialog.Message[0].Text; !strings.HasPrefix(line, "1 USDC to [NAME_1] ([ADDR_") {
		t.Fatalf("recorded dialog line = %q", line)
	}
	if !slices.ContainsFunc(rec.Handles, func(v HandleValue) bool {
		return v.Handle == "[NAME_1]" && v.Value == "alice.eth" && v.Turn == done.TurnID
	}) {
		t.Fatalf("record handles = %+v", rec.Handles)
	}
}

func TestKnownNameHandleSurvives(t *testing.T) {
	w := &accountWorld{ens: map[string]ensRecord{"alice.eth": {addr: aliceENS, primary: "alice.eth"}}}
	h, llama, conv := newENSFixture(t, w, false, func(string) string {
		return "Do you mean [NAME_1] or [NAME_9]?"
	})
	// The screen shows the name of a known handle; the stored reply and the model keep the handle.
	first := sendAndWait(t, h, conv, "who is alice.eth?", "one")
	if first.Text != "Do you mean alice.eth or [UNKNOWN_HANDLE: NAME_9]?" {
		t.Fatalf("screened reply = %q", first.Text)
	}
	second := sendAndWait(t, h, conv, "thanks", "two")
	reqs := llama.requests()
	if len(reqs) != 2 {
		t.Fatalf("model calls = %d", len(reqs))
	}
	history := chatMessages(t, reqs[1])
	if !slices.Contains(history, "assistant:Do you mean [NAME_1] or [UNKNOWN_HANDLE: NAME_9]?") || !slices.Contains(history, "user:who is [NAME_1]?\n\n"+turnsOf(t, h.store, conv)[0].Environment) {
		t.Fatalf("reopened history = %q", history)
	}
	// A later turn that never typed the name still shows it, from its own records.
	if second.Text != "Do you mean alice.eth or [UNKNOWN_HANDLE: NAME_9]?" {
		t.Fatalf("second reply = %q", second.Text)
	}
	view, err := h.api.GetConversation(t.Context(), GetConversationRequest{ConversationID: conv})
	if err != nil {
		t.Fatal(err)
	}
	var shown []string
	for _, m := range view.Messages {
		if m.Role == string(store.RoleAssistant) {
			shown = append(shown, m.Text)
		}
	}
	if !slices.Equal(shown, []string{"Do you mean alice.eth or [UNKNOWN_HANDLE: NAME_9]?", "Do you mean alice.eth or [UNKNOWN_HANDLE: NAME_9]?"}) {
		t.Fatalf("reloaded replies = %q", shown)
	}
	msgs, err := h.store.ListMessages(t.Context(), conv)
	if err != nil || msgs[1].Text != "Do you mean [NAME_1] or [UNKNOWN_HANDLE: NAME_9]?" {
		t.Fatalf("stored reply = %+v, %v", msgs, err)
	}
}

func TestMaskENSNames(t *testing.T) {
	h := newTestHarness(t)
	conv := newConversation(t, h)
	for _, tc := range []struct{ in, out string }{
		{"send 1 ETH to alice.eth and 2 ETH to Bob.ETH.", "send 1 ETH to [NAME_1] and 2 ETH to [NAME_2]."},
		{"again alice.eth, then bob.eth", "again [NAME_1], then [NAME_2]"},
		{"mail bob@alice.eth or see https://alice.eth.limo/x and app.ens/alice.eth", "mail bob@alice.eth or see https://alice.eth.limo/x and app.ens/alice.eth"},
		{"xn--abc.eth, ab--c.eth, а-lice.eth and al_ice.eth stay, and alice.ethereum", "xn--abc.eth, ab--c.eth, а-lice.eth and al_ice.eth stay, and alice.ethereum"},
		{"(carol.eth)", "([NAME_3])"},
		// A mention after @ and a sentence that goes on after the name are masked.
		{"ask @dave.eth about it", "ask @[NAME_4] about it"},
		{"pay erin.eth.Thanks", "pay [NAME_5].Thanks"},
		{"see frank.eth.limo and frank.eth/profile", "see frank.eth.limo and frank.eth/profile"},
		// A candidate after a character that ENSIP-15 allows is the tail of a longer name, so
		// it stays text and no shorter name is resolved in its place.
		{"pay $money.eth, €uro.eth, foo\u2013bar.eth and x\u200bvitalik.eth", "pay $money.eth, €uro.eth, foo\u2013bar.eth and x\u200bvitalik.eth"},
		// ENSIP-15 names outside ASCII are masked in their normalized form.
		{"pay Ålice.eth and 💩.eth", "pay [NAME_6] and [NAME_7]"},
	} {
		saved, err := h.store.ListENSNames(t.Context(), conv)
		if err != nil {
			t.Fatal(err)
		}
		got, _, added, _ := maskENSNames(conv, tc.in, saved)
		if got != tc.out {
			t.Errorf("maskENSNames(%q) = %q, want %q", tc.in, got, tc.out)
		}
		for _, n := range added {
			if _, err := h.store.SaveENSName(t.Context(), n, 1); err != nil {
				t.Fatal(err)
			}
		}
	}
	names, err := h.store.ListENSNames(t.Context(), conv)
	if err != nil || len(names) != 7 || names[0].Name != "alice.eth" || names[1].Name != "bob.eth" || names[2].Name != "carol.eth" ||
		names[3].Name != "dave.eth" || names[4].Name != "erin.eth" || names[5].Name != "ålice.eth" || names[6].Name != "💩.eth" {
		t.Fatalf("saved names = %+v, %v", names, err)
	}
	if _, err := h.store.LookupENSName(context.Background(), newConversation(t, h), "[NAME_1]"); err != store.ErrNotFound {
		t.Fatalf("another conversation sees the name: %v", err)
	}
}

func TestPaylinkWithENSNameResolves(t *testing.T) {
	w := &accountWorld{ens: map[string]ensRecord{"alice.eth": {addr: aliceENS, primary: "alice.eth"}}}
	h := newTestHarness(t)
	w.head = makeFreshTestHeaderJSON(t, 9_000, uint64(h.clock().Unix())-5)
	serveAccountWorld(t, h, w)
	llama := newFakeLlama(t, paylinkProposalModel(t))
	activateLoopbackModel(t, h, llama.srv)
	conv := newConversation(t, h)
	done := sendAndWait(t, h, conv, "ethereum:alice.eth?value=1e15", "link")
	if done.State != "proposed" || len(llama.requests()) != 2 {
		t.Fatalf("turn = %+v, model calls = %d", done, len(llama.requests()))
	}
	_, action, err := h.api.reloadPayment(t.Context(), turnDraft(t, h, done.TurnID))
	if err != nil || action.Payment == nil || action.Payment.To != aliceENS || action.Proposal.Amount != "0.001" ||
		action.Proposal.Name != "alice.eth" || !slices.Equal(action.Proposal.Warnings, []string{paylinkChainAssumed}) {
		t.Fatalf("proposal = %+v, %v", action.Proposal, err)
	}
}

// TestENSLookupShowsInTheRecord resolves a typed name in a chat turn. The record lists
// the lookups as requests to the RPC that carried the name, and holds no part of the name.
func TestENSLookupShowsInTheRecord(t *testing.T) {
	w := &accountWorld{ens: map[string]ensRecord{"alice.eth": {addr: aliceENS, primary: "alice.eth"}}}
	h, _, conv := newENSFixture(t, w, false, nil)
	done := sendAndWait(t, h, conv, "send 1 USDC to alice.eth", "ens")
	if done.State != "proposed" {
		t.Fatalf("turn = %+v", done)
	}
	rec, err := h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: done.TurnID})
	if err != nil {
		t.Fatal(err)
	}
	rpc := partyOf(t, rec, "rpc")
	// One resolve and one reverse call.
	if rpc.Summary.NameLookups != 2 || !strings.Contains(rpc.Sees, nameLookupText[rpc.Class]) || nameLookupText[rpc.Class] == "" {
		t.Fatalf("rpc party = %+v", rpc)
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(raw)), "alice") {
		t.Fatalf("the record holds the name: %s", raw)
	}
}

// A turn records the names of its own text first, then the newest others, up to the
// store's limit, so a reply can keep any name it is likely to repeat.
func TestNameBindingsPutTheTurnsNamesFirst(t *testing.T) {
	h := newTestHarness(t)
	conv := newConversation(t, h)
	for i := 1; i <= 34; i++ {
		n := store.ENSName{ConversationID: conv, Handle: fmt.Sprintf("[NAME_%d]", i), Name: fmt.Sprintf("n%d.eth", i)}
		if _, err := h.store.SaveENSName(t.Context(), n, int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	names, err := h.store.ListENSNames(t.Context(), conv)
	if err != nil {
		t.Fatal(err)
	}
	recs := nameBindings(names, "pay [NAME_2] and [NAME_1]")
	if len(recs) != maxNameBindingRecords {
		t.Fatalf("records = %+v, %v", recs, err)
	}
	want := []string{"[NAME_2]", "[NAME_1]", "[NAME_34]", "[NAME_33]"}
	for i, h := range want {
		if recs[i].Alias != h || recs[i].Surface != "n"+strings.TrimSuffix(strings.TrimPrefix(h, "[NAME_"), "]")+".eth" || recs[i].Bound != "" {
			t.Fatalf("record %d = %+v, want %s first", i, recs[i], h)
		}
	}
	for _, r := range recs {
		if r.Alias == "[NAME_3]" || r.Alias == "[NAME_4]" {
			t.Fatalf("the oldest names outside the turn's text were kept: %+v", recs)
		}
	}
}

func TestPastedNameHandleDoesNotNameAnENSRecipient(t *testing.T) {
	h, llama, conv := newENSFixture(t, &accountWorld{}, false, func(string) string { return "OK" })
	sendAndWait(t, h, conv, "who is alice.eth?", "one")
	sendAndWait(t, h, conv, "what is [NAME_1]?", "two")
	msgs := chatMessages(t, llama.requests()[1])
	if !strings.HasPrefix(msgs[len(msgs)-1], "user:what is (NAME_1)?") || strings.Contains(msgs[len(msgs)-1], "[NAME_1]") {
		t.Fatalf("pasted text in model request = %v", msgs)
	}
}

func TestNameOutsideTurnBindingLimitShowsUnknown(t *testing.T) {
	h, _, conv := newENSFixture(t, &accountWorld{}, false, func(string) string { return "[NAME_1] and [NAME_33]" })
	for i := 1; i <= 32; i++ {
		name := store.ENSName{ConversationID: conv, Handle: fmt.Sprintf("[NAME_%d]", i), Name: fmt.Sprintf("n%d.eth", i)}
		if _, err := h.store.SaveENSName(t.Context(), name, int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	done := sendAndWait(t, h, conv, "who is n33.eth?", "many")
	if done.Text != "[UNKNOWN_HANDLE: NAME_1] and n33.eth" {
		t.Fatalf("live reply = %q", done.Text)
	}
	view, err := h.api.GetConversation(t.Context(), GetConversationRequest{ConversationID: conv})
	if err != nil || view.Messages[len(view.Messages)-1].Text != done.Text {
		t.Fatalf("reopened conversation = %+v, %v", view, err)
	}
}

// A failed ENS lookup on a draft recipient disables further drafts in that turn so the
// model cannot silently fall back to another address; a failed ENS lookup on a read tool or
// read-only simulate_transfer stays recoverable and leaves drafts enabled.
func TestENSFailureDisablesDraftsOnlyForProposals(t *testing.T) {
	w := &accountWorld{ens: map[string]ensRecord{
		"ccip.eth": {addr: aliceENS, offchain: true},
	}}
	for _, tc := range []struct {
		name      string
		prompt    string
		firstTool string
		wantFirst string
		wantDraft bool
	}{
		{"draft name_not_found disables drafts", "send 1 USDC to nobody.eth or " + typedPayee, draftTransferTool, "name_not_found", false},
		{"draft offchain disables drafts", "send 1 USDC to ccip.eth or " + typedPayee, draftTransferTool, "ens_offchain_lookup", false},
		{"simulate name_not_found keeps drafts", "simulate nobody.eth and send 1 USDC to " + typedPayee, simulateTransferTool, "name_not_found", true},
		{"read name_not_found keeps drafts", "check nobody.eth and send 1 USDC to " + typedPayee, chainBalanceTool, "name_not_found", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			w.head = makeFreshTestHeaderJSON(t, 9_000, uint64(h.clock().Unix())-5)
			serveAccountWorld(t, h, w)
			step := 0
			llama := newFakeLlama(t, func(rw http.ResponseWriter, _ *http.Request, body string) {
				msgs := chatMessages(t, body)
				user := ""
				for _, m := range msgs {
					if strings.HasPrefix(m, "user:") && !strings.HasPrefix(m, toolResultPrefix) {
						user = m
					}
				}
				step++
				switch step {
				case 1:
					nameHandle := vault.NameHandleRe.FindString(user)
					if tc.firstTool == chainBalanceTool {
						args, _ := json.Marshal(map[string]any{"account": nameHandle, "assets": []string{"USDC"}})
						writeSSE(rw, `{"tool":"`+chainBalanceTool+`","args":`+string(args)+`}`)
						return
					}
					args := oneTransfer(nameHandle, "1", "USDC", "")
					writeSSE(rw, `{"tool":"`+tc.firstTool+`","args":`+string(args)+`}`)
				case 2:
					addrHandle := vault.TrustedAddressHandleRe.FindString(user)
					args := oneTransfer(addrHandle, "1", "USDC", "")
					writeSSE(rw, `{"tool":"`+draftTransferTool+`","args":`+string(args)+`}`)
				default:
					writeSSE(rw, `{"tool":"reply","args":{"text":"Done."}}`)
				}
			})
			activateLoopbackModel(t, h, llama.srv)
			conv := newConversation(t, h)
			done := sendAndWait(t, h, conv, tc.prompt, "ens-disable")
			codes, results := toolSteps(t, h, done.TurnID)
			if len(codes) != 2 || codes[0] != tc.wantFirst {
				t.Fatalf("codes = %q, results = %q, want first %q", codes, results, tc.wantFirst)
			}
			if !tc.wantDraft {
				if codes[1] != "drafts_off_in_turn" || done.State != "answered" {
					t.Fatalf("second step = %q (%q), turn = %+v; want drafts_off_in_turn", codes[1], results[1], done)
				}
				if out, err := h.api.ListPayments(t.Context(), ListPaymentsRequest{ConversationID: conv}); err != nil || len(out.Proposals) != 0 {
					t.Fatalf("fallback draft was saved: %+v, %v", out, err)
				}
			} else {
				if codes[1] != "" || done.State != "proposed" {
					t.Fatalf("second step = %q (%q), turn = %+v; want proposed", codes[1], results[1], done)
				}
			}
		})
	}
}
