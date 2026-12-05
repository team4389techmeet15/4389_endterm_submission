package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/model"
	"accesslayer/internal/model/openai"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// callModel makes one tool call per turn, built from the turn's user message by next, and
// answers in words after the result. A zero call answers the turn in words.
type callModel struct {
	openai.Adapter
	mu   sync.Mutex
	next func(user string) model.Call
}

func (m *callModel) Step(_ context.Context, _ *egress.ModelEndpoint, _, _ string, _ model.Profile, req model.Request, _ func(string), _ *openai.Redactor) (model.Outcome, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	last := req.History[len(req.History)-1]
	if last.Role == model.RoleTool {
		return model.Outcome{Text: "Done."}, nil
	}
	call := m.next(last.Text)
	if call.Name == "" {
		return model.Outcome{Text: "OK."}, nil
	}
	return model.Outcome{Calls: []model.Call{call}}, nil
}

var (
	addrHandleRe = regexp.MustCompile(`\[ADDR_[1-9][0-9]*\]`)
	digitsRe     = regexp.MustCompile(`[0-9]+(?:\.[0-9]+)?`)
)

func proposeArgs(to, amount, token, unit string) json.RawMessage {
	return oneTransfer(to, amount, token, unit)
}

// amountTools are the tools that apply the currency rules and the probe budget to their
// amount.
var amountTools = []string{draftTransferTool, simulateTransferTool, draftSwapTool, simulateSwapTool}

// paymentCall is a call of tool that pays amount of asset to the address handle to, or, for
// a swap tool, sells amount of asset for the other of ETH and USDC.
func paymentCall(tool, to, amount, asset, unit string) model.Call {
	if tool != draftSwapTool && tool != simulateSwapTool {
		return model.Call{Name: tool, Args: proposeArgs(to, amount, asset, unit)}
	}
	args := map[string]string{"sell_asset": asset, "buy_asset": "USDC", "amount": amount}
	if strings.EqualFold(asset, "USDC") {
		args["buy_asset"] = "ETH"
	}
	if unit != "" {
		args["unit"] = unit
	}
	raw, _ := json.Marshal(args)
	return model.Call{Name: tool, Args: raw}
}

// checkPaymentOutcome checks the one call of tool in turn turnID. A refused call simulates
// nothing and saves nothing. A call that passes simulates amount of asset, and only a draft
// tool saves it as the turn's draft.
func checkPaymentOutcome(t *testing.T, h *testHarness, tool, turnID, code, amount, asset string) {
	t.Helper()
	_, action, err := turnPayment(t.Context(), h, turnID)
	paid := h.payments.sim.payments()
	if code != "" {
		if !errors.Is(err, store.ErrNotFound) || len(paid) != 0 {
			t.Fatalf("a refused call saved %+v (%v) and simulated %+v", action, err, paid)
		}
		return
	}
	if len(paid) != 1 || paid[0].Asset != asset || paid[0].Amount.FormatDecimals(paid[0].Decimals) != amount {
		t.Fatalf("simulated %+v, want %s %s", paid, amount, asset)
	}
	saves := tool == draftTransferTool || tool == draftSwapTool
	switch {
	case saves && (err != nil || action.Proposal.Amount != amount || action.Proposal.Asset != asset):
		t.Fatalf("draft = %+v, %v; want %s %s", action.Proposal, err, amount, asset)
	case !saves && !errors.Is(err, store.ErrNotFound):
		t.Fatalf("%s saved %+v, %v", tool, action.Proposal, err)
	}
}

// The currency outcomes of spec 7.2 rule 2, through the real chat path in a local mode and in
// hosted_strict, for each tool that takes an amount: the model copies the user's amount (a
// reference for a hosted model) and passes the asset and unit.
func TestCurrencyTagOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, text, token, unit string
		code, amount, asset     string
	}{
		{"$50 of ETH as ETH", "Send $50 of ETH to " + typedPayee, "ETH", "", "currency_unit_mismatch", "", ""},
		{"50 dollars of ETH as ETH", "Send 50 dollars of ETH to " + typedPayee, "ETH", "", "currency_unit_mismatch", "", ""},
		{"50 USD of ETH as ETH", "Send 50 USD of ETH to " + typedPayee, "ETH", "", "currency_unit_mismatch", "", ""},
		{"5$ worth of ETH as ETH", "Send 5$ worth of ETH to " + typedPayee, "ETH", "", "currency_unit_mismatch", "", ""},
		{"5$ of ETH as ETH", "Send 5$ of ETH to " + typedPayee, "ETH", "", "currency_unit_mismatch", "", ""},
		{"20€ of ETH as ETH", "Send 20€ of ETH to " + typedPayee, "ETH", "", "currency_unit_mismatch", "", ""},
		{"50 $ETH as ETH", "Send 50 $ETH to " + typedPayee, "ETH", "", "", "50", "ETH"},
		{"$50 of USDC in USD", "Send $50 of USDC to " + typedPayee, "USDC", "USD", "", "50", "USDC"},
		{"50 dollars of USDC in USD", "Send 50 dollars of USDC to " + typedPayee, "USDC", "USD", "", "50", "USDC"},
		{"$50 as ETH in USD", "Send $50 of ETH to " + typedPayee, "ETH", "USD", "price_unavailable", "", ""},
		{"50 USD as ETH in USD", "Send 50 USD of ETH to " + typedPayee, "ETH", "USD", "price_unavailable", "", ""},
		{"$50 alone as ETH", "Send $50 to " + typedPayee, "ETH", "", "currency_unit_mismatch", "", ""},
	} {
		for _, tool := range amountTools {
			for _, hosted := range []bool{false, true} {
				t.Run(tc.name+"/"+tool+"/"+string(testMode(hosted)), func(t *testing.T) {
					h := newTestHarness(t)
					setupHarnessCleanupRuntime(t, h, core.Sepolia, hosted, "")
					h.api.modelAdapter = &callModel{next: func(user string) model.Call {
						amount := amtRe.FindString(user)
						if !hosted {
							amount = digitsRe.FindString(user)
						}
						return paymentCall(tool, addrHandleRe.FindString(user), amount, tc.token, tc.unit)
					}}
					conv := newConversation(t, h)
					done := sendAndWait(t, h, conv, tc.text, "r")
					codes, results := toolSteps(t, h, done.TurnID)
					if len(codes) != 1 || codes[0] != tc.code {
						t.Fatalf("turn %+v, tool steps %q %q, want code %q", done, codes, results, tc.code)
					}
					// A local model sees exact amounts; a hosted one never sees the digits.
					if hosted && strings.Contains(results[0], "50") {
						t.Fatalf("the result names the digits: %s", results[0])
					}
					checkPaymentOutcome(t, h, tool, done.TurnID, tc.code, tc.amount, tc.asset)
				})
			}
		}
	}
}

// The probe budget of hosted_strict (spec 7.2 rule 3): passes and failures count alike, a
// currency conversion counts even at 1:1, the sixth counted call returns probe_limit and
// evaluates nothing, the count survives the new coordinator of every turn, and an amount the
// user typed in its own asset still works.
func TestProbeBudgetCountsAndStops(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, true, "")
	var mu sync.Mutex
	var next model.Call
	conv := newConversation(t, h)

	// The first turn types two amounts and the recipient; its call is the literal amount.
	var typedAmt, fiatAmt, to string
	h.api.modelAdapter = &callModel{next: func(user string) model.Call {
		mu.Lock()
		defer mu.Unlock()
		if typedAmt == "" {
			refs := amtRe.FindAllString(user, -1)
			typedAmt, fiatAmt, to = refs[0], refs[1], addrHandleRe.FindString(user)
			return model.Call{Name: draftTransferTool, Args: proposeArgs(to, typedAmt, "USDC", "")}
		}
		return next
	}}
	turnCall := func(text string, call model.Call) (ChatDoneNotice, string) {
		t.Helper()
		mu.Lock()
		next = call
		mu.Unlock()
		done := sendAndWait(t, h, conv, text, text)
		codes, results := toolSteps(t, h, done.TurnID)
		if len(codes) != 1 {
			t.Fatalf("%s: tool steps %q %q", text, codes, results)
		}
		if row, action, err := turnPayment(ctx, h, done.TurnID); err == nil && action.Payment != nil {
			if _, err := h.api.DiscardPayment(ctx, PaymentIDRequest{ID: row.ID}); err != nil {
				t.Fatal(err)
			}
		}
		return done, codes[0]
	}
	done, code := turnCall("Send 5 USDC to "+typedPayee+", or $50 of USDC", model.Call{})
	if code != "" || done.State != "proposed" {
		t.Fatalf("literal amount: %+v, code %q", done, code)
	}

	coord, err := thread.Open(ctx, h.store, conv, thread.Config{})
	if err != nil {
		t.Fatal(err)
	}
	chain, err := coord.RegisterAmounts(ctx, 1, []string{"5 USDC"})
	if err != nil {
		t.Fatal(err)
	}
	propose := func(amount, token, unit string) model.Call {
		return model.Call{Name: draftTransferTool, Args: proposeArgs(to, amount, token, unit)}
	}
	for i, tc := range []struct {
		call model.Call
		code string
	}{
		{propose(typedAmt, "ETH", ""), ""}, // a typed amount with another asset passes and counts
		{propose("[AMT_99]", "USDC", ""), "amount_unknown"},
		{propose("5", "USDC", ""), "amount_not_typed"}, // a plain invented amount
		{propose(chain[0], "USDC", ""), "amount_not_typed"},
		{propose(fiatAmt, "USDC", "USD"), ""}, // a typed $50 converted 1:1 passes and counts
		{propose(typedAmt, "USDC", "USD"), "probe_limit"},
		{propose("[AMT_98]", "USDC", ""), "probe_limit"},
		{propose("[AMT_99]", "USDC", ""), "amount_unknown"}, // a repeat of a paid try is free (IP6)
	} {
		done, code := turnCall("try "+string(rune('a'+i)), tc.call)
		if code != tc.code {
			t.Fatalf("call %d: code %q, want %q (%+v)", i+1, code, tc.code, done)
		}
		if tc.code == "probe_limit" {
			if _, action, err := turnPayment(ctx, h, done.TurnID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("a call over the budget saved %+v, %v", action, err)
			}
		}
	}
	// The literal amount in its own asset still works after the cap.
	if done, code := turnCall("send it as typed", propose(typedAmt, "USDC", "")); code != "" || done.State != "proposed" {
		t.Fatalf("literal amount after the cap: %+v, code %q", done, code)
	}
	if ok, err := h.store.ChargeProbe(ctx, conv, probeLimit); err != nil || ok {
		t.Fatalf("stored budget after the cap = %v, %v", ok, err)
	}
}

// local_standard never counts probes; local_strict and hosted_strict enforce the same cap.
func TestProbeBudgetIsStrictOnly(t *testing.T) {
	for _, mode := range allModes {
		t.Run(string(mode), func(t *testing.T) {
			ctx := t.Context()
			h := newTestHarness(t)
			setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
			conv := newConversation(t, h)
			coord, err := thread.Open(ctx, h.store, conv, thread.Config{Mode: mode})
			if err != nil {
				t.Fatal(err)
			}
			b := newResultBuilder(mode, coord, 1)
			if !mode.MasksAmounts() {
				for range probeLimit + 3 {
					for _, amount := range []string{"5", "[AMT_99]"} {
						if err := b.chargeProbe(ctx, h.store, amount, "ETH", "USD"); err != nil {
							t.Fatalf("%s counted %s: %v", mode, amount, err)
						}
					}
				}
				var rows int
				if err := store.ExecutionDB(h.store).QueryRowContext(ctx, `SELECT count(*) FROM probe_budget`).Scan(&rows); err != nil || rows != 0 {
					t.Fatalf("probe rows = %d, %v", rows, err)
				}
				return
			}
			for i := range probeLimit {
				if err := b.chargeProbe(ctx, h.store, "[AMT_99]", "ETH", ""); err != nil {
					t.Fatalf("%s call %d failed before cap: %v", mode, i+1, err)
				}
			}
			if err := b.chargeProbe(ctx, h.store, "[AMT_99]", "ETH", ""); err == nil || !strings.Contains(err.Error(), "probe_limit") {
				t.Fatalf("%s call after cap = %v, want probe_limit", mode, err)
			}
		})
	}
}

// The lookalike check fails closed: a store that cannot list the saved contacts refuses the
// proposal with a retry hint of later, and nothing is saved (spec 8.2).
func TestLookalikeCheckFailsClosed(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	conv := newConversation(t, h)
	coord, err := thread.Open(ctx, h.store, conv, thread.Config{Mode: thread.ModeLocalStandard})
	if err != nil {
		t.Fatal(err)
	}
	res, err := coord.ScreenNewUserTurn(ctx, 1, "pay "+typedPayee, thread.UserTurn{Wallet: core.Address{0x12, 0x34}})
	if err != nil {
		t.Fatal(err)
	}
	startTestTurn(t, h, conv, "turn-lookalike", res.Text)
	scope := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), turnID: "turn-lookalike", seq: 1}
	if _, err := store.ExecutionDB(h.store).ExecContext(ctx, `ALTER TABLE global_entities RENAME TO global_entities_gone`); err != nil {
		t.Fatal(err)
	}
	_, err = scope.draftTransfer(ctx, proposeArgs(addrHandleRe.FindString(res.Text), "1", "ETH", ""))
	got, rerr := toolResult(ctx, h.api, draftTransferTool, err)
	if rerr != nil || got.Code != "contacts_unavailable" || got.Retry != "later" || got.Message != failContactsUnavailable.message {
		t.Fatalf("proposal with a failing contact store = %+v, %v (%v)", got, rerr, err)
	}
	if _, err := h.store.DraftIDForTurn(ctx, "turn-lookalike"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a refused proposal was saved: %v", err)
	}
}

// The swap tool charges the same probe budget before it evaluates anything.
func TestSwapChargesTheProbeBudget(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, true, "")
	// Each swap tries a new amount: a repeat of a paid try would be free (IP6).
	n := 0 // callModel holds its lock while it calls next
	h.api.modelAdapter = &callModel{next: func(string) model.Call {
		n++
		return model.Call{Name: draftSwapTool, Args: json.RawMessage(fmt.Sprintf(`{"sell_asset":"ETH","buy_asset":"USDC","amount":"[AMT_9%d]"}`, n))}
	}}
	conv := newConversation(t, h)
	for i := range probeLimit + 1 {
		done := sendAndWait(t, h, conv, "swap please "+string(rune('a'+i)), string(rune('a'+i)))
		codes, results := toolSteps(t, h, done.TurnID)
		want := "amount_unknown"
		if i == probeLimit {
			want = "probe_limit"
		}
		if len(codes) != 1 || codes[0] != want {
			t.Fatalf("swap %d: tool steps %q %q, want %s", i+1, codes, results, want)
		}
	}
}

// Recording typed amounts in every mode leaves web search as it was: in a local mode a query
// may repeat digits the user typed as an amount, and hosted_strict still refuses it.
func TestTypedAmountRecordsKeepLocalWebSearch(t *testing.T) {
	assets, err := allowedAssets()
	if err != nil {
		t.Fatal(err)
	}
	find := func(s string) []screen.TypedAmount { return screen.TypedAmounts(s, assets) }
	const raw = "Send 2500 USDC to 0x52908400098527886E0F7030069857D2E4169EE7"
	for _, mode := range allModes {
		t.Run(string(mode), func(t *testing.T) {
			ctx := t.Context()
			h := newTestHarness(t)
			coord, res, err := h.api.screenUserTurnWith(ctx, newConversation(t, h), 1, raw, nil, nil, false, userScreen{mode: mode, typedAmounts: find})
			if err != nil {
				t.Fatal(err)
			}
			recorded := false
			for _, e := range coord.Snapshot().Entries {
				recorded = recorded || e.Kind == vault.KindAmount && e.CanonicalValue == "2500"
			}
			if !recorded {
				t.Fatalf("no typed amount record in %s", mode)
			}
			scope := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(mode, coord, 1), seq: 1, ingress: IngressTurn{ScreenedText: res.Text, Spans: res.Spans}}
			scope.setProtectedSpans(raw)
			err = scope.screenSearch("history of the 2500 year old coin")
			if masked := mode.MasksAmounts(); masked != (err != nil) {
				t.Fatalf("%s search check = %v", mode, err)
			}
		})
	}
}

// A typed amount longer than the vault keeps still sends in a local mode, as before.
func TestLongTypedAmountSendsInALocalMode(t *testing.T) {
	f := newAmountFixture(t, false)
	f.model(func(string, bool) string { return `{"tool":"reply","args":{"text":"That is a large amount."}}` })
	long := "1" + strings.Repeat(",000", 16)
	if done := sendAndWait(t, f.h, f.conv, "Can I send "+long+" USDC to "+typedPayee+"?", "long"); done.State != "answered" {
		t.Fatalf("turn = %+v", done)
	}
	if reqs := f.llama.requests(); len(reqs) != 1 || !strings.Contains(reqs[0], long+" USDC") {
		t.Fatalf("model requests = %d", len(reqs))
	}
}

// A probe charge that the store cannot write fails closed: the call of each tool that takes
// an amount returns an error result and evaluates nothing.
func TestProbeChargeFailsClosed(t *testing.T) {
	for _, tool := range amountTools {
		t.Run(tool, func(t *testing.T) {
			ctx := t.Context()
			h := newTestHarness(t)
			setupHarnessCleanupRuntime(t, h, core.Sepolia, true, "")
			h.api.modelAdapter = &callModel{next: func(user string) model.Call {
				// The store loses the budget table after the screen and before the tool runs.
				if _, err := store.ExecutionDB(h.store).ExecContext(ctx, `ALTER TABLE probe_budget RENAME TO probe_budget_gone`); err != nil {
					t.Error(err)
				}
				// A typed USDC amount used as ETH counts, and would pass if it were evaluated.
				return paymentCall(tool, addrHandleRe.FindString(user), amtRe.FindString(user), "ETH", "")
			}}
			conv := newConversation(t, h)
			done := sendAndWait(t, h, conv, "Send 5 USDC to "+typedPayee, "r")
			codes, results := toolSteps(t, h, done.TurnID)
			if len(codes) != 1 || codes[0] != turn.CodeInternal || !strings.Contains(results[0], `"status":"error"`) {
				t.Fatalf("turn %+v, tool steps %q %q", done, codes, results)
			}
			checkPaymentOutcome(t, h, tool, done.TurnID, turn.CodeInternal, "", "")
		})
	}
}

// The currency gate reads every binding of the digits (spec 7.2 rule 2): a fiat tag refuses
// an asset the user did not type after those digits, whichever binding came first and in
// whichever turn, and a match of the scanner's word path ("50 dollars of ETH") adds no
// binding that turns the gate off. Each tool that takes an amount gives the same outcome.
func TestCurrencyGateReadsEveryBinding(t *testing.T) {
	a, b := aliceAddr.Checksum(), typedPayee
	for _, tc := range []struct {
		name  string
		turns []string
		asset string
		code  string
	}{
		{"one turn, asset first", []string{"Send 50 USDC to " + a + " and $50 of ETH to " + b}, "ETH", "currency_unit_mismatch"},
		{"one turn, sign first", []string{"Send $50 of ETH to " + b + " and 50 USDC to " + a}, "ETH", "currency_unit_mismatch"},
		{"one turn, typed asset", []string{"Send 50 USDC to " + a + " and $50 of ETH to " + b}, "USDC", ""},
		{"two turns, sign first", []string{"Send $50 of ETH to " + b, "I got 50 USDC yesterday"}, "ETH", "currency_unit_mismatch"},
		{"two turns, asset first", []string{"I got 50 USDC yesterday", "Send $50 of ETH to " + b}, "ETH", "currency_unit_mismatch"},
		{"two turns, typed asset", []string{"Send $50 of ETH to " + b, "I got 50 USDC yesterday"}, "USDC", ""},
		{"sign alone", []string{"Send $50 of ETH to " + b}, "ETH", "currency_unit_mismatch"},
		{"word path with dollars", []string{"Send $50 of ETH to " + b + ", that is 50 dollars of ETH"}, "ETH", "currency_unit_mismatch"},
		{"word path with USD", []string{"Send $50 of ETH to " + b + ", i.e. 50 USD worth of ETH"}, "ETH", "currency_unit_mismatch"},
	} {
		for _, tool := range amountTools {
			for _, hosted := range []bool{false, true} {
				t.Run(tc.name+"/"+tool+"/"+string(testMode(hosted)), func(t *testing.T) {
					h := newTestHarness(t)
					setupHarnessCleanupRuntime(t, h, core.Sepolia, hosted, "")
					var mu sync.Mutex
					turn, to, ref := 0, "", ""
					h.api.modelAdapter = &callModel{next: func(user string) model.Call {
						mu.Lock()
						defer mu.Unlock()
						turn++
						if to == "" {
							to = addrHandleRe.FindString(user)
						}
						if ref == "" {
							ref = amtRe.FindString(user)
						}
						if turn < len(tc.turns) {
							return model.Call{}
						}
						amount := ref
						if !hosted {
							amount = "50"
						}
						return paymentCall(tool, to, amount, tc.asset, "")
					}}
					conv := newConversation(t, h)
					var done ChatDoneNotice
					for i, text := range tc.turns {
						done = sendAndWait(t, h, conv, text, string(rune('a'+i)))
					}
					codes, results := toolSteps(t, h, done.TurnID)
					if len(codes) != 1 || codes[0] != tc.code {
						t.Fatalf("tool steps %q %q, want code %q", codes, results, tc.code)
					}
					checkPaymentOutcome(t, h, tool, done.TurnID, tc.code, "50", tc.asset)
				})
			}
		}
	}
}
