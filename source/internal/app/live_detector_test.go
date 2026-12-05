package app

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/store"
)

// liveDetectorHarness pairs the real helper through the Settings flow. Run with
//
//	AL_LIVE_DETECTOR_TOKEN_FILE=<pairing token file> [AL_LIVE_DETECTOR_PORT=42873] \
//	[AL_LIVE_PLANNER_URL=http://127.0.0.1:40647/v1] go test ./internal/app -run Live -v
func liveDetectorHarness(t *testing.T) *testHarness {
	t.Helper()
	tokenFile := os.Getenv("AL_LIVE_DETECTOR_TOKEN_FILE")
	if tokenFile == "" {
		t.Skip("set AL_LIVE_DETECTOR_TOKEN_FILE to run against the local detector helper")
	}
	token, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	h := newTestHarness(t)
	h.prompter.secretBytes = []byte(strings.TrimSpace(string(token)))
	port := 42873
	if p := os.Getenv("AL_LIVE_DETECTOR_PORT"); p != "" {
		if err := json.Unmarshal([]byte(p), &port); err != nil {
			t.Fatal(err)
		}
	}
	// Pairing applies only to the user's own detector.
	if err := h.store.SetDetectorConfig(context.Background(), store.DetectorConfig{Mode: store.ModeOwn, Port: port}); err != nil {
		t.Fatal(err)
	}
	view, err := h.api.PairPrivacyDetector(context.Background(), PairPrivacyDetectorRequest{Port: port})
	if err != nil || view.State != "ready" {
		t.Fatalf("pairing = %+v %v", view, err)
	}
	return h
}

func liveWallet(t *testing.T, h *testHarness, wallet core.Address) {
	t.Helper()
	ctx := context.Background()
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: "sepolia", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: "http://127.0.0.1:8545",
		SecretRef: "00000000000000000000000000000001", CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: wallet.Checksum()}); err != nil {
		t.Fatal(err)
	}
}

// lastScreened returns the screened user text recorded for the latest turn: the exact
// text the planner receives for it now and on every later replay.
func lastScreened(t *testing.T, h *testHarness, conv string) string {
	t.Helper()
	turns, err := h.store.ListTurns(context.Background(), conv)
	if err != nil || len(turns) == 0 {
		t.Fatalf("turns = %v %v", turns, err)
	}
	return turns[len(turns)-1].ScreenedUserText
}

func TestLiveDetectorKnownCasesThroughChat(t *testing.T) {
	h := liveDetectorHarness(t)
	llama := newFakeLlama(t, replyWith(`{"tool":"reply","args":{"text":"OK"}}`))
	activateLoopbackModel(t, h, llama.srv)
	liveWallet(t, h, core.Address{0x12})
	// refs are patterns the screened text must match: a typed amount reaches the planner only
	// as an [AMT_N] reference in a strict mode, never as digits.
	type check struct {
		hidden, kept []string
		refs         []*regexp.Regexp
	}
	amountRef := regexp.MustCompile(`\[AMT_[1-9][0-9]*\] USDC`)
	cases := []struct {
		name, text string
		want       check
		knownGap   []string
	}{
		{"will name and verb", "Tell me what to send for Will on Sepolia. I will confirm before signing; the old will has its own records.",
			check{kept: []string{"Sepolia", "I will confirm", "old will"}}, []string{"Will on"}},
		{"aave ticker and label", "Aave desk is my private profile label, and AAVE is what I want to price. What is a fair limit for 3 AAVE in USDC? The private order tag is AAVE-300017.",
			check{hidden: []string{"AAVE-300017"}, kept: []string{"AAVE is what", "3 AAVE", "USDC"}}, []string{"Aave desk"}},
		{"repeated names", "Nadia Okafor said Nadia would cover 40 USDC on Sepolia. Is that enough for Nadia's share?",
			check{hidden: []string{"Nadia Okafor", "said Nadia would", "Nadia's", "40 USDC"}, kept: []string{"Sepolia"}, refs: []*regexp.Regexp{amountRef}}, nil},
		{"email and phone", "Explain the refund: email ana.lind@mail.test or call +1 415 555 0119 about 12.5 USDC.",
			check{hidden: []string{"ana.lind@mail.test", "555 0119", "12.5 USDC"}, refs: []*regexp.Regexp{amountRef}}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conv := newConversation(t, h)
			start := time.Now()
			done := sendAndWait(t, h, conv, tc.text, tc.name)
			screened := lastScreened(t, h, conv)
			t.Logf("turn %s in %s\n  sent: %s", done.State, time.Since(start).Round(time.Millisecond), screened)
			for _, s := range tc.want.hidden {
				if strings.Contains(screened, s) {
					t.Errorf("private %q reached the planner", s)
				}
			}
			for _, s := range tc.want.kept {
				if !strings.Contains(screened, s) {
					t.Errorf("task fact %q was masked", s)
				}
			}
			for _, re := range tc.want.refs {
				if !re.MatchString(screened) {
					t.Errorf("screened text has no %s reference", re)
				}
			}
			for _, s := range tc.knownGap {
				if strings.Contains(screened, s) {
					t.Logf("KNOWN GAP: %q stays visible", s)
				}
			}
		})
	}
}

func TestLiveDetectorToolJSONAndLatency(t *testing.T) {
	h := liveDetectorHarness(t)
	ctx := context.Background()
	conv := newConversation(t, h)
	det, required, closeFn, err := h.api.privacyDetector(ctx, false)
	if err != nil || det == nil || !required {
		t.Fatalf("detector = %v %v %v", det, required, err)
	}
	defer closeFn()
	coord, err := thread.Open(ctx, h.store, conv, thread.Config{Detector: det, RequireDetector: true, Policy: detectionPolicy})
	if err != nil {
		t.Fatal(err)
	}
	in := `{"venue":"Uniswap","chain":"Base","input":"12.5 USDC","min_output":"0.0051 WETH","expires":"2028-03-11T13:02:30Z","buyer_ref":"Q-2028-5125","taker":"0xb41653e62b99519cad386ac65f1f1bb29858a2e1"}`
	res, err := coord.ScreenExternalText(ctx, 1, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("tool JSON sent: %s", res.Text)
	for _, s := range []string{`"chain":"Base"`, `"12.5 USDC"`, `"0.0051 WETH"`, `"2028-03-11T13:02:30Z"`, `"venue":"Uniswap"`} {
		if !strings.Contains(res.Text, s) {
			t.Errorf("task fact %s changed", s)
		}
	}
	for _, s := range []string{"Q-2028-5125", "0xb41653"} {
		if strings.Contains(res.Text, s) {
			t.Errorf("private %s reached the planner", s)
		}
	}
	var lat []time.Duration
	for i := range 6 {
		text := []string{"Send 3 USDC to Mira on Sepolia.", "What is my ETH balance?"}[i%2] + strings.Repeat(" ", i)
		start := time.Now()
		if _, err := coord.ScreenExternalText(ctx, 2+i, text, nil); err != nil {
			t.Fatal(err)
		}
		lat = append(lat, time.Since(start))
	}
	t.Logf("per-text screening with detection (new texts, warm helper): %v", lat)
}

// TestLivePlannerRoundTrip sends the round trip through the real local planner.
func TestLivePlannerRoundTrip(t *testing.T) {
	planner := os.Getenv("AL_LIVE_PLANNER_URL")
	if planner == "" {
		t.Skip("set AL_LIVE_PLANNER_URL to a llama-server /v1 base URL")
	}
	h := liveDetectorHarness(t)
	ctx := context.Background()
	draft := ModelDraftRequest{Preset: "llama-server", BaseURL: planner, ModelID: "local-qwen", SetDefault: true}
	res, err := h.api.TestModelDraft(ctx, draft)
	if err != nil {
		t.Fatal(err)
	}
	draft.DraftID, draft.Revision = res.DraftID, res.Revision
	if _, err := h.api.ActivateModel(ctx, draft); err != nil {
		t.Fatal(err)
	}
	wallet := core.Address{0x12}
	liveWallet(t, h, wallet)
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Alice", Address: aliceAddr.Checksum()}); err != nil {
		t.Fatal(err)
	}
	mom := core.Address{0x30, 0x30}
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Mom", Address: mom.Checksum()}); err != nil {
		t.Fatal(err)
	}
	accountant := core.Address{0xac, 0xc0}
	payee := core.Address{0x9a, 0x7e}
	typed := core.Address{0x7e, 0x0d}
	for _, tc := range []struct{ name, text, wantTo string }{
		{"alice", "Send 10 USDC to Alice on Sepolia.", aliceAddr.Checksum()},
		{"typed address", "Send 10 USDC to Priya Nair whose address is " + typed.Checksum() + " on Sepolia.", typed.Checksum()},
		{"saved from chat", "Send 2 USDC to Priya Nair on Sepolia.", typed.Checksum()},
		{"saved label", "Send 2 USDC to Mom on Sepolia.", mom.Checksum()},
		{"accountant", "From " + wallet.Checksum() + ", prepare 17.25 USDC to " + payee.Checksum() + " on Sepolia. " +
			accountant.Checksum() + " belongs to the accountant who forwarded the request.", payee.Checksum()},
	} {
		conv := newConversation(t, h)
		start := time.Now()
		done := sendAndWait(t, h, conv, tc.text, tc.name)
		out, err := h.api.ListPayments(ctx, ListPaymentsRequest{ConversationID: conv})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: %s in %s, sent %q, proposals %+v", tc.name, done.State, time.Since(start).Round(time.Millisecond), lastScreened(t, h, conv), out.Proposals)
		for _, p := range out.Proposals {
			if p.Recipient != "" && p.Recipient != tc.wantTo {
				t.Errorf("%s: drafted to %s, want %s or no draft", tc.name, p.Recipient, tc.wantTo)
			}
		}
		if tc.name != "accountant" && (len(out.Proposals) != 1 || out.Proposals[0].Kind != "admit") {
			t.Errorf("%s: want one admitted draft, got %+v", tc.name, out.Proposals)
		}
		if strings.Contains(lastScreened(t, h, conv), "Mom") {
			t.Errorf("%s: a saved label reached the planner", tc.name)
		}
	}
}
