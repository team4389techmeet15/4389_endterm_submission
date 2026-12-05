package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/execution"
	"accesslayer/internal/model"
	"accesslayer/internal/model/openai"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// feedAnswer is the test price: one ETH is worth 2,345.67891234 US dollars.
var feedAnswer = big.NewInt(234_567_891_234)

// fiftyDollarsOfETH is 50 dollars at feedAnswer, rounded down to the wei:
// 50 * 10^26 / 234567891234 = 21315790382461617, remainder 162364234622.
const fiftyDollarsOfETH = "0.021315790382461617"

// sendRe finds the amount reference of a "Send $50 of ETH" request under the privacy layer.
var sendRe = regexp.MustCompile(`Send \$?(\[AMT_[1-9][0-9]*\])`)

// conversionLeaks are strings of the rate and of the converted amount that a model under the
// privacy layer must never read: the answer, the rate as dollars, the wei and the ETH digits.
var conversionLeaks = []string{"234567891234", "2345", "2,345", "21315790382461617", "0213157"}

// testFeed is a Chainlink ETH/USD feed at its pinned address for the fake chains: it answers
// decimals(), description() and latestRoundData() with round.
type testFeed struct {
	addr        core.Address
	decimals    int64
	description string
	round       [5]*big.Int // roundId, answer, startedAt, updatedAt, answeredInRound
}

// newTestFeed is the pinned feed of chainID answering feedAnswer, last updated at updatedAt.
func newTestFeed(t *testing.T, chainID core.ChainID, updatedAt int64) *testFeed {
	t.Helper()
	p, err := registry.LoadProtocols(chainID)
	if err != nil || p.ETHUSD == nil {
		t.Fatalf("chain %d has no ETH/USD pin: %v", chainID, err)
	}
	return &testFeed{addr: p.ETHUSD.Address, decimals: 8, description: "ETH / USD",
		round: [5]*big.Int{big.NewInt(77), feedAnswer, big.NewInt(updatedAt), big.NewInt(updatedAt), big.NewInt(77)}}
}

// answer is the hex result of an eth_call with data to the feed.
func (f *testFeed) answer(data string) (string, bool) {
	word := func(v *big.Int) string { return fmt.Sprintf("%064x", v) }
	switch {
	case strings.HasPrefix(data, "0x313ce567"):
		return "0x" + word(big.NewInt(f.decimals)), true
	case strings.HasPrefix(data, "0x7284e416"):
		pad := make([]byte, (len(f.description)+31)/32*32)
		copy(pad, f.description)
		return "0x" + word(big.NewInt(32)) + word(big.NewInt(int64(len(f.description)))) + hex.EncodeToString(pad), true
	case strings.HasPrefix(data, "0xfeaf968c"):
		out := "0x"
		for _, v := range f.round {
			out += word(v)
		}
		return out, true
	}
	return "", false
}

// with returns a copy of f changed by change.
func (f *testFeed) with(change func(*testFeed)) *testFeed {
	c := *f
	change(&c)
	return &c
}

// setupModeRuntime is setupHarnessCleanupRuntime on chainID for the privacy mode mode.
func setupModeRuntime(t *testing.T, h *testHarness, chainID core.ChainID, mode thread.PrivacyMode, rpcURL string) {
	t.Helper()
	setupHarnessCleanupRuntime(t, h, chainID, mode == thread.ModeHostedStrict, rpcURL)
	if mode == thread.ModeLocalStrict {
		// A required detector on a local model is local_strict (thread.DeterminePrivacyMode).
		h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{}}
	}
}

// modelAmount is the amount a model copies from the user's text: the digits when it reads
// them, else the reference.
func modelAmount(mode thread.PrivacyMode, user string) string {
	if mode.MasksAmounts() {
		return amtRe.FindString(user)
	}
	return digitsRe.FindString(user)
}

// recordingCallModel is callModel that keeps every request it got as JSON.
type recordingCallModel struct {
	callModel
	reqMu sync.Mutex
	reqs  []string
}

func (m *recordingCallModel) Step(ctx context.Context, ep *egress.ModelEndpoint, a, b string, p model.Profile, req model.Request, f func(string), r *openai.Redactor) (model.Outcome, error) {
	raw, _ := json.Marshal(req)
	m.reqMu.Lock()
	m.reqs = append(m.reqs, string(raw))
	m.reqMu.Unlock()
	return m.callModel.Step(ctx, ep, a, b, p, req, f, r)
}

func resultOf(t *testing.T, stored string) turn.Result {
	t.Helper()
	var res turn.Result
	if err := json.Unmarshal([]byte(stored), &res); err != nil {
		t.Fatalf("stored result %s: %v", stored, err)
	}
	return res
}

// A dollar amount of ETH converts at the ETH/USD feed read at the pinned block, rounded down
// to the wei, for each tool that takes an amount, in every mode and for each way of typing
// it: the model passes the user's amount with unit USD (spec 7.2 rule 2). A draft keeps the
// conversion and names its amount by a derived handle. A local model reads the ETH digits
// but no rate; a model under the privacy layer reads neither.
func TestDollarAmountsOfETHConvertAtTheFeed(t *testing.T) {
	for _, text := range []string{"Send $50 of ETH to ", "Send 50 dollars of ETH to ", "Send 50 USD of ETH to "} {
		for _, tool := range amountTools {
			for _, mode := range allModes {
				t.Run(text+"/"+tool+"/"+string(mode), func(t *testing.T) {
					ctx := t.Context()
					h := newTestHarness(t)
					setupModeRuntime(t, h, core.Sepolia, mode, "")
					h.payments.setFeed(newTestFeed(t, core.Sepolia, fakeHeadTime-600))
					var typed string
					h.api.modelAdapter = &callModel{next: func(user string) model.Call {
						typed = modelAmount(mode, user)
						return paymentCall(tool, addrHandleRe.FindString(user), typed, "ETH", "USD")
					}}
					conv := newConversation(t, h)
					done := sendAndWait(t, h, conv, text+typedPayee, "r")
					codes, results := toolSteps(t, h, done.TurnID)
					if len(codes) != 1 || codes[0] != "" {
						t.Fatalf("turn %+v, tool steps %q %q", done, codes, results)
					}
					checkPaymentOutcome(t, h, tool, done.TurnID, "", fiftyDollarsOfETH, "ETH")
					switch {
					case !mode.MasksAmounts() && (!strings.Contains(results[0], fiftyDollarsOfETH+" ETH") || strings.Contains(results[0], "2345")):
						t.Fatalf("a local model reads %s", results[0])
					case mode.MasksAmounts():
						for _, leak := range conversionLeaks {
							if strings.Contains(results[0], leak) {
								t.Fatalf("the result names %q: %s", leak, results[0])
							}
						}
					}
					if tool != draftTransferTool && tool != draftSwapTool {
						return
					}
					_, call, err := turnPayment(ctx, h, done.TurnID)
					if err != nil {
						t.Fatal(err)
					}
					want := usdConversion{USD: "50", Answer: "234567891234", Decimals: 8, Feed: "0x694AA1769357215DE4FAC081bf1f309aDC325306",
						Description: "ETH / USD", RoundID: "77", UpdatedAt: fakeHeadTime - 600, Block: 9_000, BlockTime: fakeHeadTime}
					if c := call.Conversion; c == nil || c.BlockHash == "" || func() bool { got := *c; got.BlockHash = ""; return got != want }() {
						t.Fatalf("conversion = %+v, want %+v", call.Conversion, want)
					}
					coord, err := thread.Open(ctx, h.store, conv, thread.Config{})
					if err != nil {
						t.Fatal(err)
					}
					e, ok := coord.Entry(call.AmountHandle)
					meta, _ := e.ParsedAmountMeta()
					if !ok || call.AmountHandle == typed || e.TrustClass != vault.TrustDerived || meta.Origin != "derived" ||
						meta.Asset != "ETH" || meta.BaseUnits != "21315790382461617" || (mode.MasksAmounts() && (len(meta.Inputs) != 1 || meta.Inputs[0] != typed)) {
						t.Fatalf("amount handle %s = %+v (%+v), typed %s", call.AmountHandle, e, meta, typed)
					}
				})
			}
		}
	}
}

// Without a usable quote a dollar amount of ETH is price_unavailable with retry later, and
// nothing is simulated or saved: no feed at the pin, a round older than the heartbeat or
// newer than the block allows, a round answered in an older round, and a feed that reports
// other decimals or another description.
func TestDollarAmountOfETHNeedsAUsableFeed(t *testing.T) {
	fresh := newTestFeed(t, core.Sepolia, fakeHeadTime-600)
	for name, feed := range map[string]*testFeed{
		"no feed":                 nil,
		"stale":                   fresh.with(func(f *testFeed) { f.round[3] = big.NewInt(fakeHeadTime - 3601) }),
		"from the future":         fresh.with(func(f *testFeed) { f.round[3] = big.NewInt(fakeHeadTime + 61) }),
		"answered in older round": fresh.with(func(f *testFeed) { f.round[4] = big.NewInt(76) }),
		"other decimals":          fresh.with(func(f *testFeed) { f.decimals = 18 }),
		"other description":       fresh.with(func(f *testFeed) { f.description = "BTC / USD" }),
	} {
		for _, tool := range []string{draftTransferTool, simulateTransferTool} {
			t.Run(name+"/"+tool, func(t *testing.T) {
				h := newTestHarness(t)
				setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
				h.payments.setFeed(feed)
				h.api.modelAdapter = &callModel{next: func(user string) model.Call {
					return paymentCall(tool, addrHandleRe.FindString(user), digitsRe.FindString(user), "ETH", "USD")
				}}
				done := sendAndWait(t, h, newConversation(t, h), "Send $50 of ETH to "+typedPayee, "r")
				codes, results := toolSteps(t, h, done.TurnID)
				if len(codes) != 1 || codes[0] != "price_unavailable" || resultOf(t, results[0]).Retry != turn.RetryLater {
					t.Fatalf("turn %+v, tool steps %q %q", done, codes, results)
				}
				checkPaymentOutcome(t, h, tool, done.TurnID, "price_unavailable", "", "")
				if n := tableRows(t, h.store, "drafts"); n != 0 {
					t.Fatalf("%d drafts saved", n)
				}
			})
		}
	}
}

// The feed converts ETH alone. With a usable feed, a dollar amount of another asset that is
// not pegged is still price_unavailable, a pegged asset still converts 1:1, and a dollar
// amount passed as ETH with no unit is still currency_unit_mismatch.
func TestDollarAmountsOfOtherAssetsKeepTheirRules(t *testing.T) {
	for _, tc := range []struct {
		name, text, asset, unit string
		code, amount            string
	}{
		{"$50 of LINK in USD", "Send $50 of LINK to ", "LINK", "USD", "price_unavailable", ""},
		{"$50 of WETH in USD", "Send $50 of WETH to ", "WETH", "USD", "price_unavailable", ""},
		{"$50 of USDC in USD", "Send $50 of USDC to ", "USDC", "USD", "", "50"},
		{"$50 of ETH as ETH", "Send $50 of ETH to ", "ETH", "", "currency_unit_mismatch", ""},
		{"50 dollars of ETH as ETH", "Send 50 dollars of ETH to ", "ETH", "", "currency_unit_mismatch", ""},
		{"$50 of ETH in EUR", "Send $50 of ETH to ", "ETH", "EUR", "currency_unit_mismatch", ""},
	} {
		for _, tool := range []string{draftTransferTool, simulateTransferTool} {
			for _, mode := range []thread.PrivacyMode{thread.ModeLocalStandard, thread.ModeHostedStrict} {
				t.Run(tc.name+"/"+tool+"/"+string(mode), func(t *testing.T) {
					h := newTestHarness(t)
					setupModeRuntime(t, h, core.Sepolia, mode, "")
					h.payments.setFeed(newTestFeed(t, core.Sepolia, fakeHeadTime-600))
					h.api.modelAdapter = &callModel{next: func(user string) model.Call {
						return paymentCall(tool, addrHandleRe.FindString(user), modelAmount(mode, user), tc.asset, tc.unit)
					}}
					done := sendAndWait(t, h, newConversation(t, h), tc.text+typedPayee, "r")
					codes, results := toolSteps(t, h, done.TurnID)
					if len(codes) != 1 || codes[0] != tc.code {
						t.Fatalf("turn %+v, tool steps %q %q, want %q", done, codes, results, tc.code)
					}
					checkPaymentOutcome(t, h, tool, done.TurnID, tc.code, tc.amount, tc.asset)
				})
			}
		}
	}
}

// In local_strict and hosted_strict a converted amount is not a literal typed amount of ETH,
// so each call charges the probe budget whether it passes or fails, and at the cap the call
// fails with probe_limit and reads no feed and simulates nothing (spec 7.2 rule 3). Both
// modes store the same bytes. No model request and no stored result holds the rate or the
// converted digits, and the environment block names the draft by its derived handle, never
// by the dollar reference.
func TestDollarConversionChargesTheProbeBudget(t *testing.T) {
	fresh := newTestFeed(t, core.Sepolia, fakeHeadTime-600)
	stale := fresh.with(func(f *testFeed) { f.round[3] = big.NewInt(fakeHeadTime - 3601) })
	stored := map[thread.PrivacyMode][]string{}
	for _, mode := range []thread.PrivacyMode{thread.ModeHostedStrict, thread.ModeLocalStrict} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := t.Context()
			h := newTestHarness(t)
			setupModeRuntime(t, h, core.Sepolia, mode, "")
			// The event of an earlier draft precedes the user's text and names that draft's
			// derived amount, so the model copies the reference of the typed dollars.
			m := &recordingCallModel{callModel: callModel{next: func(user string) model.Call {
				typed := sendRe.FindStringSubmatch(user)
				if typed == nil {
					return model.Call{}
				}
				return paymentCall(draftTransferTool, addrHandleRe.FindString(user), typed[1], "ETH", "USD")
			}}}
			h.api.modelAdapter = m
			conv := newConversation(t, h)
			var firstDraft string
			for i, tc := range []struct {
				feed    *testFeed
				code    string
				charged int
			}{
				{fresh, "", 1},
				{stale, "price_unavailable", 2},
				{nil, "price_unavailable", 3},
				{fresh, "", 4},
				{fresh, "", 5},
				{fresh, "probe_limit", 5},
			} {
				h.payments.setFeed(tc.feed)
				runs := h.payments.sim.count()
				done := sendAndWait(t, h, conv, "Send $50 of ETH to "+payee(1), fmt.Sprintf("r%d", i))
				codes, results := toolSteps(t, h, done.TurnID)
				simulated := h.payments.sim.count() - runs
				if len(codes) != 1 || codes[0] != tc.code || probesCharged(t, h.store) != tc.charged || simulated != map[bool]int{true: 1, false: 0}[tc.code == ""] {
					t.Fatalf("call %d: codes %q %q, %d charged, %d simulated; want %q and %d", i+1, codes, results, probesCharged(t, h.store), simulated, tc.code, tc.charged)
				}
				stored[mode] = append(stored[mode], results...)
				if i == 0 {
					firstDraft = done.TurnID
				}
			}
			_, call, err := turnPayment(ctx, h, firstDraft)
			if err != nil || call.Conversion == nil {
				t.Fatalf("first draft = %+v, %v", call, err)
			}
			// The second turn's environment names D1 by the derived handle of the first draft.
			if len(m.reqs) < 3 || !strings.Contains(m.reqs[2], "D1 (reviewed): transfer "+call.AmountHandle+" ETH") {
				t.Fatalf("no environment names D1 by %s", call.AmountHandle)
			}
			for _, raw := range append(m.reqs, stored[mode]...) {
				for _, leak := range conversionLeaks {
					if strings.Contains(raw, leak) {
						t.Fatalf("%q reached a model request or stored result: %s", leak, raw)
					}
				}
			}
		})
	}
	a, b := stored[thread.ModeHostedStrict], stored[thread.ModeLocalStrict]
	if len(a) != 6 || len(a) != len(b) {
		t.Fatalf("stored %d and %d results", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("call %d: hosted_strict stored %s, local_strict stored %s", i+1, a[i], b[i])
		}
	}
}

// In local_standard a model reads the converted ETH digits, and nothing of the quote in any
// turn: no model request and no stored step result holds the feed's answer, its round id, the
// feed address or the conversion note, in the turn that drafts or in the turns after it, whose
// events and environment block name the drafts.
func TestLocalStandardReadsNoQuoteAcrossTurns(t *testing.T) {
	h := newTestHarness(t)
	setupModeRuntime(t, h, core.Sepolia, thread.ModeLocalStandard, "")
	// A round id that no other part of a request holds.
	round, _ := new(big.Int).SetString("36893488147419103231", 10)
	feed := newTestFeed(t, core.Sepolia, fakeHeadTime-600).with(func(f *testFeed) { f.round[0], f.round[4] = round, round })
	h.payments.setFeed(feed)
	dollars := regexp.MustCompile(`Send \$([0-9]+) of ETH`)
	m := &recordingCallModel{callModel: callModel{next: func(user string) model.Call {
		typed := dollars.FindStringSubmatch(user)
		if typed == nil {
			return model.Call{}
		}
		return paymentCall(draftTransferTool, addrHandleRe.FindString(user), typed[1], "ETH", "USD")
	}}}
	h.api.modelAdapter = m
	conv := newConversation(t, h)
	var stored []string
	for i, text := range []string{"Send $50 of ETH to " + payee(1), "Send $50 of ETH to " + payee(1), "What did you draft?"} {
		done := sendAndWait(t, h, conv, text, fmt.Sprintf("r%d", i))
		codes, results := toolSteps(t, h, done.TurnID)
		for _, code := range codes {
			if code != "" {
				t.Fatalf("turn %d: tool steps %q %q", i+1, codes, results)
			}
		}
		stored = append(stored, results...)
	}
	if len(stored) != 2 || !strings.Contains(stored[0], fiftyDollarsOfETH+" ETH") {
		t.Fatalf("stored results %q", stored)
	}
	if len(m.reqs) < 5 || !strings.Contains(m.reqs[len(m.reqs)-1], "D2 (reviewed): transfer "+fiftyDollarsOfETH+" ETH") {
		t.Fatalf("the last request names no draft by its ETH digits: %d requests", len(m.reqs))
	}
	addr := strings.ToLower(strings.TrimPrefix(feed.addr.Checksum(), "0x"))
	leaks := []string{feedAnswer.String(), round.String(), addr, "2,345.67891234", "2345.67891234", "Converted from", "per ETH from the Chainlink", "round updated"}
	for _, raw := range append(m.reqs, stored...) {
		for _, leak := range leaks {
			if strings.Contains(strings.ToLower(raw), strings.ToLower(leak)) {
				t.Fatalf("%q reached a model request or stored result: %s", leak, raw)
			}
		}
	}
}

// A dollar amount that came from voice is refused with amount_spoken_dollars: the review can
// have the user type only the ETH amount (DA-58), so the conversion cannot carry the spoken
// warning. Nothing is simulated or saved. The same text typed converts.
func TestSpokenDollarAmountIsRefused(t *testing.T) {
	for _, tool := range []string{draftTransferTool, simulateTransferTool, draftSwapTool} {
		t.Run(tool, func(t *testing.T) {
			h := newTestHarness(t)
			setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
			h.payments.setFeed(newTestFeed(t, core.Sepolia, fakeHeadTime-600))
			h.api.modelAdapter = &callModel{next: func(user string) model.Call {
				return paymentCall(tool, addrHandleRe.FindString(user), digitsRe.FindString(user), "ETH", "USD")
			}}
			msg := "Send $50 of ETH to " + typedPayee
			h.api.handleVoiceEvent(VoiceEvent{Type: "final", Engine: VoiceEngineAppleNew, Text: msg})
			done := sendAndWait(t, h, newConversation(t, h), msg, "spoken")
			codes, results := toolSteps(t, h, done.TurnID)
			if len(codes) != 1 || codes[0] != "amount_spoken_dollars" || resultOf(t, results[0]).Retry != turn.RetryNever {
				t.Fatalf("turn %+v, tool steps %q %q", done, codes, results)
			}
			checkPaymentOutcome(t, h, tool, done.TurnID, "amount_spoken_dollars", "", "")
		})
	}
}

// The review card of a converted draft says how its amount came from dollars. The note is
// part of the draft, so it is the same after the app restarts, and the check before the
// native dialog still passes for the unchanged draft: the dialog opens and the wallet opens.
func TestConversionNoteSurvivesRestartAndTheRecheck(t *testing.T) {
	f := newDraftFixture(t)
	head := f.h.clock().Unix() - 5
	f.node.feed.Store(newTestFeed(t, core.Anvil, head-600))
	f.script(callStep(draftTransferTool, func(hs []string) json.RawMessage { return oneTransfer(hs[0], "50", "ETH", "USD") }),
		replyStep("The draft waits for your review."))
	done := sendAndWait(t, f.h, f.conv, "Send $50 of ETH to "+payee(1), "usd")
	if done.State != "proposed" {
		t.Fatalf("turn = %+v", done)
	}
	id := turnDraft(t, f.h, done.TurnID)
	review := f.prepare(t, id)
	leg := review.Legs[0]
	wantNote := "Converted from $50.00 when the draft was made, at $2,345.67891234 per ETH from the Chainlink ETH / USD feed " +
		"0x5f4eC3Df9cbd43714FE2740f5E3616155c5b8419, round updated " + timeUTC(head-600) + ", read at block 9000. " +
		"The draft sends exactly " + fiftyDollarsOfETH + " ETH and does not follow later prices."
	if leg.Amount != fiftyDollarsOfETH || leg.Asset != "ETH" || leg.Conversion != wantNote {
		t.Fatalf("leg = %+v\nwant note %q", leg, wantNote)
	}

	h := reopen(t, f.h)
	h.api.paymentChain, h.api.simOverride, h.api.actionBridge = h.api.openPaymentChain, f.sim, f.bridge
	h.api.paymentWork.pass = f.h.api.paymentWork.pass
	out, err := h.api.PreparePayment(t.Context(), PreparePaymentRequest{IDs: []string{id}})
	if err != nil || out.Review.ID != review.ID || out.Review.RiskHash != review.RiskHash || out.Review.Legs[0].Conversion != wantNote {
		t.Fatalf("review after the restart = %+v, %v", out.Review, err)
	}
	dialogs := confirmCount(h.prompter)
	if _, err := h.api.ApprovePayment(t.Context(), ApprovePaymentRequest{ID: review.ID, RiskHash: review.RiskHash}); err != nil {
		t.Fatalf("ApprovePayment: %v", err)
	}
	f.bridge.mu.Lock()
	ops := len(f.bridge.ops)
	f.bridge.mu.Unlock()
	if confirmCount(h.prompter) != dialogs+1 || ops != 1 || f.sim.count() != 1 {
		t.Fatalf("%d dialogs, %d wallet operations, %d simulations", confirmCount(h.prompter)-dialogs, ops, f.sim.count())
	}
}

func timeUTC(unix int64) string {
	return time.Unix(unix, 0).UTC().Format("2006-01-02 15:04:05 UTC")
}

// mockAggregatorRuntime is a stand-in for a Chainlink AggregatorV3Interface feed on a plain
// Anvil node, for tests only: decimals() is 8, description() is "ETH / USD", and
// latestRoundData() returns storage slots 1, 0, 2, 2 and 3 as roundId, answer, startedAt,
// updatedAt and answeredInRound. Any other call reverts.
func mockAggregatorRuntime() string {
	a := newEVMAsm()
	a.selector()
	a.onSelector(0x313ce567, "decimals")
	a.onSelector(0x7284e416, "description")
	a.onSelector(0xfeaf968c, "latestRoundData")
	a.revert()
	a.label("decimals")
	a.push(8)
	a.returnTop()
	// An ABI string: its offset, its length, then its bytes left-aligned in one word.
	a.label("description")
	a.push(0x20)
	a.push(0)
	a.op(0x52) // MSTORE
	a.push(9)
	a.push(0x20)
	a.op(0x52)
	a.push([]byte("ETH / USD")...)
	a.push(0xb8)
	a.op(0x1b) // SHL
	a.push(0x40)
	a.op(0x52)
	a.push(0x60)
	a.push(0)
	a.op(0xf3) // RETURN
	a.label("latestRoundData")
	for i, slot := range []byte{1, 0, 2, 2, 3} {
		a.push(slot)
		a.op(0x54) // SLOAD
		a.push(byte(32 * i))
		a.op(0x52)
	}
	a.push(0xa0)
	a.push(0)
	a.op(0xf3)
	return a.hex()
}

// anvilBlockTime is the timestamp of the latest block of the node at url.
func anvilBlockTime(t *testing.T, url string) int64 {
	t.Helper()
	var head struct{ Timestamp string }
	if err := json.Unmarshal(mustAnvil(t, url, "eth_getBlockByNumber", "latest", false), &head); err != nil {
		t.Fatal(err)
	}
	v, ok := new(big.Int).SetString(strings.TrimPrefix(head.Timestamp, "0x"), 16)
	if !ok {
		t.Fatalf("block timestamp %q", head.Timestamp)
	}
	return v.Int64()
}

// TestDollarDraftOnAnvilReadsTheFeed drafts a dollar amount of ETH through the production
// chain path against real Anvil nodes, with the stand-in feed that the test installs at the
// pinned feed address of chain 31337. The draft holds the exact wei of the feed's answer.
// Once the round is older than the heartbeat at the pinned block, the same request is
// price_unavailable and saves nothing.
func TestDollarDraftOnAnvilReadsTheFeed(t *testing.T) {
	p, err := registry.LoadProtocols(core.Anvil)
	if err != nil || p.ETHUSD == nil {
		t.Fatalf("no 31337 feed pin: %v", err)
	}
	url := startAnvil(t)
	feed := p.ETHUSD.Address.Checksum()
	mustAnvil(t, url, "anvil_setCode", feed, mockAggregatorRuntime())
	setRound := func(updatedAt int64) {
		for slot, v := range []*big.Int{feedAnswer, big.NewInt(77), big.NewInt(updatedAt), big.NewInt(77)} {
			mustAnvil(t, url, "anvil_setStorageAt", feed, fmt.Sprintf("0x%x", slot), fmt.Sprintf("0x%064x", v))
		}
		mustAnvil(t, url, "evm_mine")
	}
	setRound(anvilBlockTime(t, url) - 600)
	simURL := startAnvil(t, "--fork-url", url)

	h := newTestHarness(t)
	h.nowMu.Lock()
	h.now = time.Now()
	h.nowMu.Unlock()
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, url)
	sender, err := core.ParseAddress(anvilAccount0)
	if err != nil {
		t.Fatal(err)
	}
	setBridgeWallet(t, h, sender, core.Anvil)
	simEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: simURL, DestinationLabel: "test simulator", Journal: quietTestJournal{}}, egress.PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(simEP.Close)
	forkSim, err := sim.NewAnvilSimulator(sim.AnvilConfig{ChainID: core.Anvil, AnvilEndpoint: simEP})
	if err != nil {
		t.Fatal(err)
	}
	h.api.paymentChain = h.api.openPaymentChain
	h.api.simOverride = forkSim
	h.api.modelAdapter = &callModel{next: func(user string) model.Call {
		return model.Call{Name: draftTransferTool, Args: oneTransfer(addrHandleRe.FindString(user), digitsRe.FindString(user), "ETH", "USD")}
	}}
	conv := newConversation(t, h)

	done := sendAndWait(t, h, conv, "Send $50 of ETH to "+payee(1), "fresh")
	codes, results := toolSteps(t, h, done.TurnID)
	if len(codes) != 1 || codes[0] != "" || done.State != "proposed" {
		t.Fatalf("turn %+v, tool steps %q %q", done, codes, results)
	}
	_, call, err := turnPayment(t.Context(), h, done.TurnID)
	if err != nil || call.Payment.Amount.String() != "21315790382461617" || call.Conversion == nil || call.Conversion.Feed != feed {
		t.Fatalf("draft = %+v (%+v), %v", call.Proposal, call.Conversion, err)
	}

	setRound(anvilBlockTime(t, url) - 3_700)
	done = sendAndWait(t, h, conv, "Send $50 of ETH to "+payee(1), "stale")
	if codes, results := toolSteps(t, h, done.TurnID); len(codes) != 1 || codes[0] != "price_unavailable" {
		t.Fatalf("turn %+v, tool steps %q %q", done, codes, results)
	}
	if n := tableRows(t, h.store, "drafts"); n != 1 {
		t.Fatalf("%d drafts after a stale round", n)
	}
}

// A scope without a result builder (such as ApproveDraft's WETH borrow recheck or saved
// order evaluation) must never panic in readUSDQuote when paymentChain fails.
func TestReadUSDQuoteWithNilResultBuilderDoesNotPanic(t *testing.T) {
	h := newTestHarness(t)
	want := &execution.ShortfallError{Asset: "ETH", Decimals: 18, Missing: big.NewInt(1)}
	h.api.paymentChain = func(context.Context, store.RPCProfile) (*execution.Coordinator, func(), error) {
		return nil, nil, want
	}
	_, err := (&toolScope{api: h.api}).readUSDQuote(t.Context(), store.RPCProfile{ChainID: core.Sepolia})
	if !errors.Is(err, want) {
		t.Fatalf("readUSDQuote err = %v, want %v", err, want)
	}
}
