package app

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// Every mutating tool (EffectDraft, EffectLocalWrite) and URL-egress tool in the catalog
// implements FieldExtractor, and every native-dialog tool is omitted when prompter is nil.
func TestCatalogMutatingToolsExtractFieldsAndGateDialogsOnPrompter(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	setSearchURL(t, h, "http://127.0.0.1:18080")
	conv := newConversation(t, h)
	coord, screened, err := h.api.screenUserTurn(t.Context(), conv, 1, "hello", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	scope := toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: screened, seq: 1}
	cat, err := scope.catalog(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range cat {
		spec := tool.Spec()
		if spec.Effect != turn.EffectNone || spec.Egress == turn.EgressURL {
			tt, ok := tool.(turnTool)
			if !ok || tt.extract == nil {
				t.Errorf("tool %s (effect=%v egress=%v) missing FieldExtractor", tool.Name(), spec.Effect, spec.Egress)
			}
		}
	}

	// Headless (prompter == nil) omits all native-dialog tools.
	origPrompter := h.api.prompter
	h.api.prompter = nil
	headlessCat, err := scope.catalog(t.Context())
	h.api.prompter = origPrompter
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{
		"cards_import", "cards_simulate", "watch_alert_ack", "watch_expect",
		saveOrderTool, cancelOrderTool, saveContactTool, memorySaveTool, webSearchTool, webFetchTool,
	} {
		if _, ok := headlessCat.Lookup(forbidden); ok {
			t.Errorf("headless catalog exposed dialog tool %s", forbidden)
		}
	}
}

// Native-dialog declines across card, saved-order, and watcher-ack tools all return
// StatusDeclined (never StatusOK or RetryFixArguments), so repeated declined calls hit
// turn.Engine's failLimit and cannot spam confirmation dialogs.
func TestNativeDialogDeclinesReturnStatusDeclinedAndHitFailLimit(t *testing.T) {
	ctx := t.Context()

	t.Run("cards_import_and_simulate_declined_and_paused", func(t *testing.T) {
		h, conv, _, _ := callDraftHarness(t, 100)
		if _, err := h.api.Cards(ctx, CardsRequest{Action: "add", Provider: "sample_b", Nickname: "Travel"}); err != nil {
			t.Fatal(err)
		}
		profiles, err := h.api.cardProfiles(ctx, "Travel")
		if err != nil || len(profiles) != 1 {
			t.Fatalf("profiles = %+v, %v", profiles, err)
		}
		h.prompter.confirmAllow = true
		if _, err := h.api.Cards(ctx, CardsRequest{Action: "demo_link", ProfileID: profiles[0].ID}); err != nil {
			t.Fatal(err)
		}

		// Direct Exec on declined cards_import and cards_simulate must return StatusDeclined.
		h.prompter.confirmAllow = false
		scope := toolScope{api: h.api, turnID: "turn_card_test", out: newResultBuilder(thread.ModeLocalStandard, nil, 1)}
		var importTool, simTool turnTool
		for _, tool := range scope.cardTools() {
			tt := tool.(turnTool)
			switch tt.name {
			case "cards_import":
				importTool = tt
			case "cards_simulate":
				simTool = tt
			}
		}
		if res := execTool(t, ctx, importTool, `{"card":"Travel"}`); res.Status != turn.StatusDeclined {
			t.Fatalf("declined cards_import = %+v, want StatusDeclined", res)
		}
		if res := execTool(t, ctx, simTool, `{"action":"freeze","card":"Travel"}`); res.Status != turn.StatusDeclined {
			t.Fatalf("declined cards_simulate = %+v, want StatusDeclined", res)
		}

		// In a full turn, repeating declined cards_import with distinct argument variants
		// (evading repeatLimit) hits CodeToolPaused after failLimit (3).
		h.prompter.confirmReqs = nil
		var fourthResult turn.Result
		h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
			callStep("cards_import", func([]string) json.RawMessage { return json.RawMessage(`{"card":"Travel"}`) }),
			callStep("cards_import", func([]string) json.RawMessage { return json.RawMessage(`{"card":"travel"}`) }),
			callStep("cards_import", func([]string) json.RawMessage { return json.RawMessage(`{"card":"TRAVEL"}`) }),
			callStep("cards_import", func([]string) json.RawMessage { return json.RawMessage(`{"card":"Travel "}`) }),
			keepResult(t, &fourthResult, replyStep("Stopped.")),
		}}
		sendAndWait(t, h, conv, "import travel card", "req-card-spam")
		if fourthResult.Status != turn.StatusNotRun || fourthResult.Code != turn.CodeToolPaused {
			t.Fatalf("4th declined cards_import = %+v, want not_run/%s", fourthResult, turn.CodeToolPaused)
		}
		if len(h.prompter.confirmReqs) != 3 {
			t.Fatalf("confirm dialogs opened = %d, want 3 (stopped by failLimit)", len(h.prompter.confirmReqs))
		}
	})

	t.Run("save_order_and_cancel_order_declined", func(t *testing.T) {
		h, conv, _, _ := callDraftHarness(t, 100)
		h.payments.setFeed(feedAt(t, 1900))
		h.prompter.confirmAllow = false
		res := toolTurn(t, h, conv, saveOrderTool, `{"action":"weth_wrap","amount":"0.5","direction":"below","price":"1800","expires_hours":24}`, "req-save-dec")
		if res.Status != turn.StatusDeclined || res.Retry != "" {
			t.Fatalf("declined save_order = %+v, want StatusDeclined with empty retry", res)
		}
		h.prompter.confirmAllow = true
		if okRes := toolTurn(t, h, conv, saveOrderTool, `{"action":"weth_wrap","amount":"0.5","direction":"below","price":"1800","expires_hours":24}`, "req-save-ok"); okRes.Status != turn.StatusOK {
			t.Fatalf("approved save_order = %+v", okRes)
		}
		h.prompter.confirmAllow = false
		cancelRes := toolTurn(t, h, conv, cancelOrderTool, `{"order":"O1"}`, "req-cancel-dec")
		if cancelRes.Status != turn.StatusDeclined || cancelRes.Retry != "" {
			t.Fatalf("declined cancel_order = %+v, want StatusDeclined with empty retry", cancelRes)
		}
	})

	t.Run("watch_alert_ack_declined", func(t *testing.T) {
		e := newWatchTestEnv(t)
		owner, err := e.h.api.watchOwner(ctx)
		if err != nil {
			t.Fatal(err)
		}
		alerts, err := e.h.store.SaveWatchPass(ctx, store.WatchPass{
			Alerts: []store.WatchAlert{{
				DedupeKey: "test-alert-1", ChainID: uint64(core.Sepolia), Owner: owner,
				RuleID: "code_changed", Kind: "contract_changed", Severity: "critical",
				HoldVenue: "uniswap", Message: "Contract code changed", CreatedMs: 100,
			}},
		})
		if err != nil || len(alerts) != 1 {
			t.Fatalf("SaveWatchPass = %+v, %v", alerts, err)
		}
		e.h.prompter.confirmAllow = false
		scope := toolScope{api: e.h.api, out: newResultBuilder(thread.ModeLocalStandard, nil, 1)}
		var ackTool turnTool
		for _, tool := range scope.defiTools(true, true) {
			if tt, ok := tool.(turnTool); ok && tt.name == "watch_alert_ack" {
				ackTool = tt
				break
			}
		}
		res := execTool(t, ctx, ackTool, `{"alert_id":"`+strconv.FormatInt(alerts[0].ID, 10)+`"}`)
		if res.Status != turn.StatusDeclined || res.Retry != "" {
			t.Fatalf("declined watch_alert_ack = %+v, want StatusDeclined with empty retry", res)
		}
	})
}

// save_order enforces the same strict amount-masking rule at creation time that
// draftSavedOrder applies at trigger time: plain decimals are rejected in strict modes,
// while user-typed [AMT_N] handles succeed.
func TestSaveOrderRejectsPlainDecimalInStrictPrivacyModes(t *testing.T) {
	ctx := t.Context()
	h, conv, _, _ := callDraftHarness(t, 100)
	h.payments.setFeed(feedAt(t, 1900))
	coord, screened, err := h.api.screenUserTurn(ctx, conv, 1, "wrap 0.5 ETH below 1800", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	amtHandle, err := coord.RegisterTypedAmount(ctx, 1, "0.5")
	if err != nil {
		t.Fatal(err)
	}
	h.prompter.confirmAllow = true
	for _, mode := range []thread.PrivacyMode{thread.ModeHostedStrict, thread.ModeLocalStrict} {
		scope := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(mode, coord, 1), screened: screened, seq: 1}
		_, err := scope.saveOrder(ctx, json.RawMessage(`{"action":"weth_wrap","amount":"0.5","direction":"below","price":"1800","expires_hours":24}`))
		if err == nil || !strings.Contains(err.Error(), "amount_not_typed") {
			t.Errorf("mode %s save_order plain decimal err = %v, want amount_not_typed", mode, err)
		}
		raw, err := scope.saveOrder(ctx, json.RawMessage(`{"action":"weth_wrap","amount":"`+amtHandle+`","direction":"below","price":"1800","expires_hours":24}`))
		if err != nil || !strings.Contains(string(raw), `"state":"open"`) {
			t.Errorf("mode %s save_order with %s = %s, %v; want open saved order", mode, amtHandle, raw, err)
		}
	}
}

// ask_user routes internal store failures through toolResult (StatusError/CodeInternal)
// instead of bypassing toolResult and hard-stopping the turn with CodeToolFailed, while
// preserving turn.ErrPrivacyScreen hard stops when screenReply fails.
func TestAskUserStoreErrorReturnsInternalToolResult(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	conv := newConversation(t, h)
	coord, screened, err := h.api.screenUserTurn(ctx, conv, 1, "send money", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	// Close the store, then verify:
	// 1. A plain question passes screenReply and fails InsertQuestion -> recoverable CodeInternal Result.
	// 2. A question containing a raw address forces screenReply to persist [EXT_ADDR_N] and fail -> hard-stop ErrPrivacyScreen.
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	scope := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: screened, seq: 1, turnID: "turn_1"}
	res, err := (askUser{s: scope}).Exec(ctx, model.Call{
		ID:   "c1",
		Name: askUserTool,
		Args: json.RawMessage(`{"question":"Proceed?","kind":"confirm"}`),
	})
	if err != nil {
		t.Fatalf("askUser.Exec returned hard-stop error %v, want recoverable CodeInternal result", err)
	}
	if res.Status != turn.StatusError || res.Code != turn.CodeInternal {
		t.Fatalf("askUser.Exec result = %+v, want error/%s", res, turn.CodeInternal)
	}
	if _, err := (askUser{s: scope}).Exec(ctx, model.Call{
		ID:   "c2",
		Name: askUserTool,
		Args: json.RawMessage(`{"question":"Send to 0x71C7656EC7ab88b098defB751B7401B5f6d8976F?","kind":"confirm"}`),
	}); !errors.Is(err, turn.ErrPrivacyScreen) {
		t.Fatalf("askUser.Exec screen failure err = %v, want turn.ErrPrivacyScreen", err)
	}
}

// Chain gating omits Sepolia-only Morpho/GMX/bridge tools and defi_read ops on Anvil while
// keeping them on Sepolia, and fieldScreen.text fails closed if resultBuilder is nil when
// privacy screening is active.
func TestDefiReadChainGatingAndFieldScreenFailClosed(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	conv := newConversation(t, h)
	coord, _, err := h.api.screenUserTurn(ctx, conv, 1, "check", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	scope := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), seq: 1}

	// Anvil omits morpho_action and filters Sepolia/L2-only defi_read ops out of the schema.
	scope.rpcProfile.ChainID = core.Anvil
	anvilTools := scope.defiTools(true, true)
	if _, ok := anvilTools.Lookup("morpho_action"); ok {
		t.Fatal("morpho_action should not be offered on Anvil")
	}
	anvilRead, ok := anvilTools.Lookup("defi_read")
	if !ok {
		t.Fatal("defi_read missing on Anvil")
	}
	for _, allowed := range []string{`{"what":"flash_status"}`, `{"what":"pool_state","fee_tier":"0.05"}`, `{"what":"watch_status"}`} {
		if err := model.ValidateArgs(anvilRead.Params(), json.RawMessage(allowed)); err != nil {
			t.Errorf("Anvil defi_read rejected %s: %v", allowed, err)
		}
	}
	for _, blocked := range []string{`{"what":"morpho_markets"}`, `{"what":"gmx_positions"}`, `{"what":"bridge_history"}`} {
		if err := model.ValidateArgs(anvilRead.Params(), json.RawMessage(blocked)); err == nil {
			t.Errorf("Anvil defi_read accepted Sepolia-only op %s", blocked)
		}
	}

	// Sepolia includes morpho_action and Sepolia/L2 defi_read ops.
	scope.rpcProfile.ChainID = core.Sepolia
	sepoliaTools := scope.defiTools(true, true)
	if _, ok := sepoliaTools.Lookup("morpho_action"); !ok {
		t.Fatal("morpho_action should be offered on Sepolia")
	}
	sepoliaRead, ok := sepoliaTools.Lookup("defi_read")
	if !ok {
		t.Fatal("defi_read missing on Sepolia")
	}
	for _, allowed := range []string{`{"what":"morpho_markets"}`, `{"what":"gmx_positions"}`, `{"what":"bridge_history"}`} {
		if err := model.ValidateArgs(sepoliaRead.Params(), json.RawMessage(allowed)); err != nil {
			t.Errorf("Sepolia defi_read rejected %s: %v", allowed, err)
		}
	}

	// fieldScreen.text fails closed with screenError when privacy != nil and resultBuilder == nil.
	nilOutScope := &toolScope{api: h.api, privacy: coord, out: nil, seq: 1}
	fs := nilOutScope.fields(ctx)
	if got := fs.text("sensitive note"); got != "" || !errors.Is(fs.err, turn.ErrPrivacyScreen) {
		t.Fatalf("fieldScreen.text with nil out = %q, err=%v; want empty + ErrPrivacyScreen", got, fs.err)
	}
	// With resultBuilder wired, fieldScreen.text screens through privateText cleanly.
	okFS := scope.fields(ctx)
	if got := okFS.text("pay 0x71C7656EC7ab88b098defB751B7401B5f6d8976F"); !strings.Contains(got, "[EXT_ADDR_") || okFS.err != nil {
		t.Fatalf("fieldScreen.text with out = %q, err=%v; want [EXT_ADDR_N]", got, okFS.err)
	}
}
