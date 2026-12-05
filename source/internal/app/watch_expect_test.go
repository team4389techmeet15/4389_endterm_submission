package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/morpho"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/watch"
)

// The user says a payment is coming; the watcher alerts on its arrival in the next pass,
// partial payments add up, and an unrelated sender does not count.
func TestExpectedPaymentAlertsWhenItArrives(t *testing.T) {
	e := newWatchTestEnv(t)
	ctx := context.Background()
	watchTokenMeta.Store("11155111/"+morpho.USDC.LowerHex(), tokenMeta{symbol: "USDC", name: "USDC", decimals: 6})
	payer, stranger := core.Address{19: 0xb0}, core.Address{19: 0xc0}
	coord, screened, err := e.h.api.screenUserTurn(ctx, newConversation(t, e.h), 1, "expect 5 USDC from "+payer.Checksum(), nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	payerHandle := vault.TrustedAddressHandleRe.FindString(screened)
	if payerHandle == "" {
		t.Fatalf("expected [ADDR_N] handle in %q", screened)
	}
	scope := &toolScope{api: e.h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: screened, seq: 1}
	raw, err := scope.watchExpectTool(ctx, json.RawMessage(fmt.Sprintf(`{"action":"add","token":"usdc","amount":"5","from":"%s","note":"rent"}`, payerHandle)))
	if err != nil || !strings.Contains(string(raw), `"status":"open"`) {
		t.Fatalf("add: %s %v", raw, err)
	}
	if raw, err := scope.watchExpectTool(ctx, json.RawMessage(`{"action":"add","token":"DOGE","amount":"5"}`)); err == nil {
		t.Fatalf("an unknown token was accepted: %s", raw)
	}
	in := func(from core.Address, value int64, block uint64, idx int) watch.Log {
		return watch.Log{Address: morpho.USDC.LowerHex(), Topics: []string{watch.TransferTopic, watch.AddressTopic(from), watch.AddressTopic(e.owner)},
			Data: fmt.Sprintf("0x%064x", value), BlockNumber: "0x" + strconv.FormatUint(block, 16), BlockHash: fmt.Sprintf("0x%064x", block),
			TxHash: fmt.Sprintf("0x%064x", block*10+uint64(idx)), LogIndex: fmt.Sprintf("0x%x", idx)}
	}
	e.sepolia.logs = []watch.Log{in(stranger, 5_000_000, 19_000, 1), in(payer, 2_000_000, 19_001, 1)}
	e.pass(t)
	if got := alertsOfKind(e.open(t), "payment_arrived"); len(got) != 0 {
		t.Fatalf("arrived before the full amount: %+v", got)
	}
	part := alertsOfKind(e.open(t), "payment_partial")
	if len(part) != 1 || !strings.Contains(part[0].Message, "2 USDC of the 5 USDC") {
		t.Fatalf("partial: %+v", part)
	}
	// The rest arrives in a new block.
	e.sepolia.head = 20_100
	e.sepolia.logs = append(e.sepolia.logs, in(payer, 3_000_000, 20_050, 2))
	e.pass(t)
	got := alertsOfKind(e.open(t), "payment_arrived")
	if len(got) != 1 || !strings.Contains(got[0].Message, "rent") || got[0].Severity != "info" {
		t.Fatalf("arrived: %+v", got)
	}
	list := defiReadResult(t, scope, "watch_expected")
	if !strings.Contains(list, `"amount":"5 USDC"`) || !strings.Contains(list, `"from":"[EXT_ADDR_`) || strings.Contains(list, payer.Checksum()) || !strings.Contains(list, `"status":"met"`) {
		t.Fatalf("list: %s", list)
	}
}

// watch_expect requires native confirmation on both add and cancel, refuses raw 0x sender
// addresses in both schema and tool body, and refuses mutations after prior web taint.
func TestWatchExpectRequiresConfirmationHandleOnlyAndUntainted(t *testing.T) {
	e := newWatchTestEnv(t)
	ctx := context.Background()
	watchTokenMeta.Store("11155111/"+morpho.USDC.LowerHex(), tokenMeta{symbol: "USDC", name: "USDC", decimals: 6})
	payer := core.Address{19: 0xb1}
	coord, screened, err := e.h.api.screenUserTurn(ctx, newConversation(t, e.h), 1, "expect 5 USDC from "+payer.Checksum(), nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	payerHandle := vault.TrustedAddressHandleRe.FindString(screened)
	scope := &toolScope{api: e.h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: screened, seq: 1}

	// Schema rejects raw 0x address in "from".
	var expectTool turnTool
	for _, tool := range scope.defiTools(true, true) {
		if tt, ok := tool.(turnTool); ok && tt.name == "watch_expect" {
			expectTool = tt
			break
		}
	}
	rawArgs := json.RawMessage(fmt.Sprintf(`{"action":"add","token":"USDC","amount":"5","from":"%s"}`, payer.Checksum()))
	if err := model.ValidateArgs(expectTool.schema, rawArgs); err == nil {
		t.Fatal("watch_expect schema accepted a raw 0x sender address")
	}
	if _, err := scope.watchExpectTool(ctx, rawArgs); err == nil {
		t.Fatal("watchExpectTool accepted a raw 0x sender address")
	}

	// Declining native dialog on add writes nothing to SQLite.
	e.h.prompter.confirmAllow = false
	if _, err := scope.watchExpectTool(ctx, json.RawMessage(fmt.Sprintf(`{"action":"add","token":"USDC","amount":"5","from":"%s"}`, payerHandle))); !errors.As(err, &declinedError{}) {
		t.Fatalf("declined add err = %v, want declinedError", err)
	}
	if list, err := e.h.api.listWatchExpectations(ctx); err != nil || len(list) != 0 {
		t.Fatalf("expectations after declined add = %+v, %v", list, err)
	}

	// Nil prompter fails closed on add.
	origPrompter := e.h.api.prompter
	e.h.api.prompter = nil
	if _, err := scope.watchExpectTool(ctx, json.RawMessage(`{"action":"add","token":"ETH"}`)); !errors.As(err, &declinedError{}) {
		t.Fatalf("nil prompter add err = %v, want declinedError", err)
	}
	e.h.api.prompter = origPrompter

	// Approving add persists the expectation after one native confirmation dialog.
	e.h.prompter.confirmAllow = true
	e.h.prompter.confirmReqs = nil
	raw, err := scope.watchExpectTool(ctx, json.RawMessage(fmt.Sprintf(`{"action":"add","token":"USDC","amount":"5","from":"%s"}`, payerHandle)))
	if err != nil || !strings.Contains(string(raw), `"status":"open"`) {
		t.Fatalf("approved add = %s, %v", raw, err)
	}
	if len(e.h.prompter.confirmReqs) != 1 || e.h.prompter.confirmReqs[0].Title != "Watch for expected payment?" {
		t.Fatalf("add confirm reqs = %+v", e.h.prompter.confirmReqs)
	}

	// Declining cancel leaves the expectation open.
	e.h.prompter.confirmAllow = false
	if _, err := scope.watchExpectTool(ctx, json.RawMessage(`{"action":"cancel","id":"1"}`)); !errors.As(err, &declinedError{}) {
		t.Fatalf("declined cancel err = %v, want declinedError", err)
	}
	if list, err := e.h.api.listWatchExpectations(ctx); err != nil || len(list) != 1 || list[0].Status != "open" {
		t.Fatalf("expectations after declined cancel = %+v, %v", list, err)
	}

	// Tainted window refuses both add and cancel without opening a confirmation dialog.
	taintedScope := *scope
	taintedScope.priorTainted = true
	e.h.prompter.confirmAllow = true
	e.h.prompter.confirmReqs = nil
	for _, call := range []string{`{"action":"add","token":"ETH"}`, `{"action":"cancel","id":"1"}`} {
		var de deniedError
		if _, err := taintedScope.watchExpectTool(ctx, json.RawMessage(call)); !errors.As(err, &de) || de.code != "watch_expect_tainted" {
			t.Fatalf("tainted %s err = %v, want watch_expect_tainted", call, err)
		}
	}
	if len(e.h.prompter.confirmReqs) != 0 {
		t.Fatalf("tainted watch_expect opened %d dialogs", len(e.h.prompter.confirmReqs))
	}

	// Approving cancel on an untainted scope cancels the expectation.
	if _, err := scope.watchExpectTool(ctx, json.RawMessage(`{"action":"cancel","id":"1"}`)); err != nil {
		t.Fatalf("approved cancel = %v", err)
	}
	if list, err := e.h.api.listWatchExpectations(ctx); err != nil || len(list) != 1 || list[0].Status != "cancelled" {
		t.Fatalf("expectations after approved cancel = %+v, %v", list, err)
	}

	// Sender handle trust: [CONTACT_N] is accepted, while [EXT_ADDR_N] and [MY_WALLET] are rejected.
	contactAddr := core.Address{19: 0xab}
	if err := e.h.store.AddContact(ctx, store.Contact{
		ID: "c-pay", Label: "Alice", LabelKey: "alice", Address: contactAddr.Checksum(), ConfirmedAtMs: 1, CreatedAtMs: 1,
	}); err != nil {
		t.Fatal(err)
	}
	contactRef, err := coord.RegisterContactEntity(ctx, contactAddr, "c-pay", "", "Alice", vault.OriginContactBook, 1)
	if err != nil {
		t.Fatal(err)
	}
	extRes, err := coord.ScreenWebText(ctx, 1, "from "+core.Address{19: 0xcd}.Checksum())
	if err != nil {
		t.Fatal(err)
	}
	extHandle := vault.ExternalHandleRe.FindString(extRes.Text)
	e.h.prompter.confirmAllow = true
	if res := execTool(t, ctx, expectTool, fmt.Sprintf(`{"action":"add","token":"USDC","amount":"5","from":"%s"}`, contactRef.Handle())); res.Status != turn.StatusOK {
		t.Fatalf("[CONTACT_N] add via Exec = %+v, want StatusOK", res)
	}
	for _, badFrom := range []string{extHandle, vault.MyWalletHandle} {
		if res := execTool(t, ctx, expectTool, fmt.Sprintf(`{"action":"add","token":"USDC","amount":"5","from":"%s"}`, badFrom)); res.Status == turn.StatusOK {
			t.Errorf("sender %s unexpectedly succeeded: %+v", badFrom, res)
		}
	}

	// Via turnTool.Exec: declined -> StatusDeclined, tainted -> StatusDenied, unknown cancel ID -> unknown_expectation,
	// and nil prompter on cancel fails closed with StatusDeclined without probing unknown IDs.
	e.h.prompter.confirmAllow = false
	if res := execTool(t, ctx, expectTool, `{"action":"add","token":"ETH"}`); res.Status != turn.StatusDeclined {
		t.Fatalf("declined add Exec = %+v, want StatusDeclined", res)
	}
	var taintedTool turnTool
	for _, tool := range taintedScope.defiTools(true, true) {
		if tt, ok := tool.(turnTool); ok && tt.name == "watch_expect" {
			taintedTool = tt
			break
		}
	}
	if res := execTool(t, ctx, taintedTool, `{"action":"add","token":"ETH"}`); res.Status != turn.StatusDenied || res.Code != "watch_expect_tainted" {
		t.Fatalf("tainted add Exec = %+v, want StatusDenied/watch_expect_tainted", res)
	}
	e.h.prompter.confirmAllow = true
	if res := execTool(t, ctx, expectTool, `{"action":"cancel","id":"9999"}`); res.Code != "unknown_expectation" {
		t.Fatalf("unknown cancel ID Exec = %+v, want unknown_expectation", res)
	}
	e.h.api.prompter = nil
	if res := execTool(t, ctx, expectTool, `{"action":"cancel","id":"9999"}`); res.Status != turn.StatusDeclined {
		t.Fatalf("nil prompter cancel Exec = %+v, want StatusDeclined", res)
	}
	e.h.api.prompter = origPrompter
}

func TestHostedDefiAmountAcceptsOnlyVisiblyTypedNumbers(t *testing.T) {
	h := newTestHarness(t)
	s := &toolScope{api: h.api, out: newResultBuilder(thread.ModeHostedStrict, nil, 1), screened: "set my Morpho vault [PERSON_3] cap on weth-usdc-77 to 50."}
	if v, err := s.defiNumber(context.Background(), "50"); err != nil || v != "50" {
		t.Fatalf("a typed 50: %q %v", v, err)
	}
	for _, n := range []string{"5", "0.5", "77", "500"} {
		if _, err := s.defiNumber(context.Background(), n); err == nil {
			t.Errorf("%s was accepted though the user did not type it", n)
		}
	}
	if !typedVisibly("send 1.5 USDC", "1.5") || typedVisibly("send 1.5 USDC", "1") || typedVisibly("[AMT_50]", "50") {
		t.Error("typedVisibly word bounds")
	}
	for _, tc := range []struct {
		text, num string
		want      bool
	}{
		{"cap to 1,000", "1000", true},
		{"cap to 1,000.50", "1000.5", true},
		{"send 1.50 USDC", "1.5", true},
		{"send 1.5 USDC", "1.50", true},
		{"range 100-200", "100", true},
		{"range 100-200", "200", true},
		{"range 0.95-1.05", "0.95", true},
		{"range 0.95-1.05", "1.05", true},
		{"range $1,800-$2,200", "1800", true},
		{"range $1,800-$2,200", "2200", true},
		{"date 2026-01-15", "2026", false},
		{"date 2026-01-15", "01", false},
		{"date 2026-01-15", "15", false},
		{"statement 2026-01", "1", false},
		{"invoice 0050", "50", false},
		{"send 0,500 ETH", "500", false},
		{"limits 1000,500", "1000500", false},
		{"value 1,234,56", "1234", false},
		{"range -$100-$200", "200", false},
		{"range 100-$200-300", "300", false},
		{"version 1-2.3.4", "1", false},
		{"version 1.2.3-50", "50", false},
		{"value -50", "50", false},
		{"value -$50", "50", false},
		{"ref INV-50", "50", false},
		{"send 50k", "50", false},
	} {
		if got := typedVisibly(tc.text, tc.num); got != tc.want {
			t.Errorf("typedVisibly(%q, %q) = %v, want %v", tc.text, tc.num, got, tc.want)
		}
	}
}

func TestMixedCaseTokenSymbolsInReadsAndContracts(t *testing.T) {
	s := &toolScope{
		assets: []string{"ETH", "WETH", "USDC", "stETH", "wstETH", "rETH"},
	}
	got, err := s.resolveRequestedAssets([]string{"stETH", "WSTETH", "reth", "usdc"})
	if err != nil {
		t.Fatalf("resolveRequestedAssets: %v", err)
	}
	want := []string{"stETH", "wstETH", "rETH", "USDC"}
	if len(got) != len(want) {
		t.Fatalf("resolveRequestedAssets = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("resolveRequestedAssets[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if sym, ok := s.canonicalAsset("STETH"); !ok || sym != "stETH" {
		t.Fatalf("canonicalAsset(STETH) = %q, %v; want stETH, true", sym, ok)
	}

	// Schema regexes for contract_lookup and contract_read must accept mixed-case token symbols.
	lookupSchema, err := model.CompileSchema(schema(`"contract":`+contractTarget, `"contract"`))
	if err != nil {
		t.Fatalf("CompileSchema(lookup): %v", err)
	}
	readSchema, err := model.CompileSchema(schema(`"contract":`+contractTarget+`,"function":`+functionArg+`,"args":{"type":"array","items":`+readArg+`,"maxItems":8}`, `"contract","function"`))
	if err != nil {
		t.Fatalf("CompileSchema(read): %v", err)
	}
	for _, sym := range []string{"stETH", "wstETH", "rETH", "USDC", "lido.steth"} {
		if err := lookupSchema.Validate([]byte(`{"contract":"` + sym + `"}`)); err != nil {
			t.Errorf("contractTarget schema rejected %q: %v", sym, err)
		}
		if err := readSchema.Validate([]byte(`{"contract":"` + sym + `","function":"balanceOf","args":["` + sym + `"]}`)); err != nil {
			t.Errorf("readArg schema rejected %q: %v", sym, err)
		}
	}
	stethAddr := core.Address{0xae, 0x7a}
	pinned := map[string]core.Address{"stETH": stethAddr}
	for _, sym := range []string{"stETH", "STETH", "steth"} {
		if a, ok := lookupPinned(pinned, sym); !ok || a != stethAddr {
			t.Errorf("lookupPinned(%q) = %s, %v; want %s, true", sym, a.Hex(), ok, stethAddr.Hex())
		}
	}
}
