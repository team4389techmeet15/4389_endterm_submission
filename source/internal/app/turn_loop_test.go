package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/turn"
	"accesslayer/internal/urlgate"
)

// Each tool declares the Spec that the turn's policy reads; a wrong Spec would move a tool
// out of its rules.
func TestToolSpecsDeclareWhatThePolicyReads(t *testing.T) {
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
	read := turn.Spec{Reads: turn.ReadsPrivate, Egress: turn.EgressResolved}
	draft := turn.Spec{Reads: turn.ReadsPrivate, Egress: turn.EgressResolved, Effect: turn.EffectDraft}
	want := map[string]turn.Spec{
		chainBalanceTool:     read,
		chainActivityTool:    read,
		chainExplainTxTool:   read,
		chainGasTool:         gasSpec,
		chainAllowancesTool:  read,
		calcEvalTool:         {Reads: turn.ReadsPrivate, Egress: turn.EgressNone},
		simulateTransferTool: read,
		simulateSwapTool:     read,
		draftTransferTool:    draft,
		draftSwapTool:        draft,
		discardDraftTool:     draft,
		saveContactTool:      {Effect: turn.EffectLocalWrite, Confirms: true},
		webSearchTool:        {Ingests: true, Egress: turn.EgressFreeText, Spends: turn.SpendX402Budget},
		webOpenLinkTool:      {Ingests: true, Egress: turn.EgressFreeText, Spends: turn.SpendX402Budget},
		webFetchTool:         {Ingests: true, Egress: turn.EgressURL, Spends: turn.SpendX402Budget},
		webReadTool:          {Ingests: true},
		protocolLookupTool:   {Reads: turn.ReadsNothing, Egress: turn.EgressNone},
		contractLookupTool:   {Reads: turn.ReadsPrivate, Ingests: true, Egress: turn.EgressService},
		contractReadTool:     {Reads: turn.ReadsPrivate, Ingests: true, Egress: turn.EgressService},
		memoryRecallTool:     {Reads: turn.ReadsPrivate, Egress: turn.EgressResolved},
		memorySaveTool:       {Effect: turn.EffectLocalWrite, Confirms: true},
		memoryNoteTool:       {Effect: turn.EffectLocalWrite, Confirms: true},
		readDocumentTool:     readDocumentSpec,
		askUserTool:          {Interactive: true},
		simulateActionTool:   read,
		draftActionTool:      draft,
		chainPositions:       read,
		saveOrderTool:        {Reads: turn.ReadsPrivate, Effect: turn.EffectLocalWrite},
		cancelOrderTool:      {Reads: turn.ReadsPrivate, Effect: turn.EffectLocalWrite},
		// Lighter's testnet API: public market listing sends zero user data; account read sends MY_WALLET.
		lighterMarketsTool: {Egress: turn.EgressNone},
		lighterAccountTool: {Reads: turn.ReadsPrivate, Egress: turn.EgressService},
		// Synthetic card data stays on the computer.
		"cards_list":     {Reads: turn.ReadsPrivate},
		"cards_totals":   {Reads: turn.ReadsPrivate},
		"cards_import":   {Reads: turn.ReadsPrivate, Effect: turn.EffectLocalWrite},
		"cards_simulate": {Reads: turn.ReadsPrivate, Effect: turn.EffectLocalWrite},
		// DeFi reads (DA-95).
		"defi_read":     read,
		"morpho_action": draftSpec,
		// The contract watcher's local writes, each after a native dialog.
		"watch_alert_ack": {Reads: turn.ReadsPrivate, Effect: turn.EffectLocalWrite},
		"watch_expect":    {Reads: turn.ReadsPrivate, Effect: turn.EffectLocalWrite},
		// An offer card leads to a payment draft, so the policy treats it as one; its native
		// dialog confirms the exact payment before anything is drafted.
		offerExternalPaymentToolName: {Reads: turn.ReadsPrivate, Effect: turn.EffectDraft, Confirms: true},
		// Offered on every turn whose native dialog can show (DA-130 as amended), and the
		// private wallet ones on Sepolia with a wallet (DA-150).
		listGrantsTool: read, requestGrantTool: permissionSpec, revokeGrantTool: permissionSpec,
		accountDelegationTool: read, accountUpgradeTool: draft,
		privateBalanceTool: read, privateSetupTool: draft, privateSendTool: draft,
	}
	for name, spec := range want {
		tool, ok := cat.Lookup(name)
		if !ok {
			t.Errorf("%s is not in the catalog %v", name, catalogNames(cat))
			continue
		}
		if tool.Spec() != spec {
			t.Errorf("%s declares %+v, want %+v", name, tool.Spec(), spec)
		}
	}
	if len(cat) != len(want) {
		t.Errorf("catalog %v has tools this test does not check", catalogNames(cat))
	}
}

// A tool body's error becomes the result the model reads. Only a failed privacy screen
// stops the turn, and no raw error text reaches the model.
func TestToolResultMapsErrorsToCodes(t *testing.T) {
	h := newTestHarness(t)
	const private = "0x52908400098527886E0F7030069857D2E4169EE7 at https://rpc.example.invalid/key"
	for _, tc := range []struct {
		name   string
		err    error
		status turn.Status
		code   string
		retry  turn.Retry
		stop   bool
	}{
		{"recoverable", turn.RecoverableError{Code: "unsupported_asset", Data: "Use a listed asset."}, turn.StatusError, "unsupported_asset", turn.RetryFixArguments, false},
		{"recoverable by pointer", fmt.Errorf("wrapped: %w", &turn.RecoverableError{Code: "invalid_amount"}), turn.StatusError, "invalid_amount", turn.RetryFixArguments, false},
		{"recoverable that ends drafts", turn.RecoverableError{Code: "recipient_lookalike", DisableProposals: true}, turn.StatusError, "recipient_lookalike", turn.RetryNever, false},
		{"recoverable with a hint", turn.RecoverableError{Code: "tx_not_found", Retry: turn.RetryNever}, turn.StatusError, "tx_not_found", turn.RetryNever, false},
		{"rate limited chain read", fmt.Errorf("read %s: %w", private, rpc.ErrRateLimited), turn.StatusError, "network_busy", turn.RetryLater, false},
		{"tor not ready", errTorNotReady, turn.StatusError, "network_busy", turn.RetryLater, false},
		{"other error", fmt.Errorf("store write for %s failed", private), turn.StatusError, turn.CodeInternal, turn.RetryNever, false},
		{"denied in the body", errURLNotAllowed, turn.StatusDenied, "url_not_allowed", "", false},
		{"declined dialog", declinedError{message: "The user declined the web search."}, turn.StatusDeclined, "user_declined", "", false},
		{"screen failure", screenError{errors.New("detector " + private)}, "", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := toolResult(t.Context(), h.api, "tool", tc.err)
			if tc.stop {
				if err == nil {
					t.Fatalf("result = %+v; a failed screen must stop the turn", res)
				}
				return
			}
			if err != nil || res.Status != tc.status || res.Code != tc.code || res.Retry != tc.retry {
				t.Fatalf("result = %+v, %v", res, err)
			}
			if raw, _ := json.Marshal(res); strings.Contains(string(raw), "0x5290") || strings.Contains(string(raw), "rpc.example") {
				t.Fatalf("result carries raw error text: %s", raw)
			}
		})
	}
}

// web_fetch_page keeps its rules: an external URL only from this turn's search results, and
// no second fetch of one URL in a turn. Each refusal is a result, and the turn goes on.
func TestFetchKeepsItsRulesAsResults(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, "")
	search := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]string{{
			"title": "Fees", "url": "https://docs.example.com/payments-guide", "content": "Fees today",
		}}})
	}))
	t.Cleanup(search.Close)
	setSearchURL(t, h, search.URL)
	prompter := harnessWebPrompter{h.prompter, make(chan string, 4)}
	h.api.prompter = prompter
	conv := newConversation(t, h)

	extURL := regexp.MustCompile(`\[EXT_URL_[1-9][0-9]*\]`)
	var discovered string
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Calls: []model.Call{{Name: webSearchTool, Args: json.RawMessage(`{"query":"ethereum fees"}`)}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			discovered = extURL.FindString(string(okData(t, req.History[len(req.History)-1].Result)))
			return model.Outcome{Text: "I found a guide."}, nil
		},
	}}
	if done := sendAndWait(t, h, conv, "What do fees cost?", "search"); done.State != "answered" || discovered == "" {
		t.Fatalf("search turn = %+v, discovered %q", done, discovered)
	}

	typed := regexp.MustCompile(`\[URL_[1-9][0-9]*\]`)
	var results []turn.Result
	fetch := func(handle string) model.Outcome {
		args, _ := json.Marshal(map[string]string{"url": handle})
		return model.Outcome{Calls: []model.Call{{Name: webFetchTool, Args: args}}}
	}
	var link string
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			link = typed.FindString(req.History[len(req.History)-1].Text)
			// A result of the last turn's search is not a result of this turn's search.
			return fetch(discovered), nil
		},
		func(req model.Request) (model.Outcome, error) {
			results = append(results, lastToolResult(t, req))
			return fetch(link), nil
		},
		func(req model.Request) (model.Outcome, error) {
			results = append(results, lastToolResult(t, req))
			return fetch(link), nil
		},
		func(req model.Request) (model.Outcome, error) {
			results = append(results, lastToolResult(t, req))
			return model.Outcome{Text: "I could not read those pages."}, nil
		},
	}}
	done := sendAndWait(t, h, conv, "Read https://docs.example.org/fees and that guide", "fetch")
	if done.State != "answered" || len(results) != 3 || link == "" {
		t.Fatalf("fetch turn = %+v, results %+v, link %q", done, results, link)
	}
	// A result of an earlier turn is an external link like a page's: the user decides (DA-122).
	if r := results[0]; r.Status != turn.StatusDeclined {
		t.Fatalf("fetch of an earlier turn's result = %+v, want the user's decline", r)
	}
	if r := results[1]; r.Status != turn.StatusDeclined {
		t.Fatalf("fetch of the typed link = %+v, want the user's decline", r)
	}
	if r := results[2]; r.Status != turn.StatusDenied || r.Code != "url_already_fetched" {
		t.Fatalf("second fetch of the typed link = %+v", r)
	}
	if n := len(prompter.fetchTarget); n != 2 {
		t.Fatalf("%d fetch dialogs, want 2", n)
	}
}

// A hop that the URL gate refuses is denied before any dialog, with its own code.
func TestWebHopRefusedByTheGateIsDeniedWithoutADialog(t *testing.T) {
	h := newTestHarness(t)
	prompter := harnessWebPrompter{h.prompter, make(chan string, 1)}
	h.api.prompter = prompter
	s := toolScope{api: h.api}
	ok, err := s.approveWebHop(t.Context(), "https://docs.example.com/", urlgate.Verdict{MustType: true, Domain: "example.com", Host: "docs.example.com"})
	res, stop := toolResult(t.Context(), h.api, webFetchTool, err)
	if ok || stop != nil || res.Status != turn.StatusDenied || res.Code != "url_blocked" || len(prompter.fetchTarget) != 0 {
		t.Fatalf("hop = %t, result %+v, %v, dialogs %d", ok, res, stop, len(prompter.fetchTarget))
	}
}

// A swap draft leaves the app's note when the model writes no text, so replay keeps the turn.
func TestSwapDraftLeavesAssistantText(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Calls: []model.Call{{Name: draftSwapTool, Args: json.RawMessage(`{"sell_asset":"ETH","buy_asset":"USDC","amount":"0.01"}`)}}}, nil
		},
		func(model.Request) (model.Outcome, error) { return model.Outcome{}, nil },
	}}
	conv := newConversation(t, h)
	done := sendAndWait(t, h, conv, "swap 0.01 ETH for USDC", "swap")
	const note = "Draft D1 for user review on Sepolia: swap 0.01 ETH for USDC. It is not signed or sent; the user approves or rejects it in the app."
	if done.State != "proposed" || done.Text != note {
		t.Fatalf("swap turn = %+v", done)
	}
	if turns := turnsOf(t, h.store, conv); len(turns) != 1 || turns[0].AssistantText != note {
		t.Fatalf("saved turns = %+v", turns)
	}
}

// Arguments outside the static schema come back as invalid_arguments, and the model fixes
// the call in the same turn.
func TestSchemaMismatchIsCorrectedInTheTurn(t *testing.T) {
	h := newTestHarness(t)
	rpcSrv, _ := newFakeBalanceRPC(t, core.Anvil)
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, rpcSrv.URL)
	var mismatch turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Calls: []model.Call{{Name: chainBalanceTool, Args: json.RawMessage(`{"account":"my wallet"}`)}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			mismatch = lastToolResult(t, req)
			return model.Outcome{Calls: []model.Call{{Name: chainBalanceTool, Args: json.RawMessage(`{"account":"[MY_WALLET]","assets":["ETH"]}`)}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			if r := lastToolResult(t, req); r.Status != turn.StatusOK {
				return model.Outcome{}, fmt.Errorf("corrected call = %+v", r)
			}
			return model.Outcome{Text: "You have 1 ETH."}, nil
		},
	}}
	done := sendAndWait(t, h, newConversation(t, h), "whats my balance?", "schema")
	var detail struct{ Field, Pattern string }
	_ = json.Unmarshal(mismatch.Data, &detail)
	if done.State != "answered" || done.Text != "You have 1 ETH." || mismatch.Code != turn.CodeInvalidArguments ||
		mismatch.Retry != turn.RetryFixArguments || detail.Field != "account" || detail.Pattern == "" || strings.Contains(string(mismatch.Data), "my wallet") {
		t.Fatalf("turn = %+v, mismatch = %+v", done, mismatch)
	}
}

// The text of a step that also calls a tool is kept: shown, saved with the answer, and
// replayed to the model inside the turn.
func TestTextOfAStepWithACallIsKept(t *testing.T) {
	h := newTestHarness(t)
	rpcSrv, _ := newFakeBalanceRPC(t, core.Anvil)
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, rpcSrv.URL)
	var replayed model.Message
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Text: "Let me check your balance.", Calls: []model.Call{{Name: chainBalanceTool, Args: json.RawMessage(`{"account":"[MY_WALLET]","assets":["ETH"]}`)}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			replayed = req.History[len(req.History)-2]
			return model.Outcome{Text: "You have 1 ETH."}, nil
		},
	}}
	conv := newConversation(t, h)
	done := sendAndWait(t, h, conv, "whats my balance?", "kept")
	const want = "Let me check your balance.\n\nYou have 1 ETH."
	if done.State != "answered" || done.Text != want || h.notifier.allDeltas() != want {
		t.Fatalf("turn = %+v, deltas %q", done, h.notifier.allDeltas())
	}
	if turns := turnsOf(t, h.store, conv); turns[0].AssistantText != want {
		t.Fatalf("saved text = %q", turns[0].AssistantText)
	}
	if replayed.Role != model.RoleAssistant || replayed.Text != "Let me check your balance." || len(replayed.Calls) != 1 {
		t.Fatalf("replayed step = %+v", replayed)
	}
}

// Two drafts in one step: the first runs and the card flow follows; the second does not run.
func TestTwoDraftsInOneStepRunOne(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, "")
	var second turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			to := findHandlePrefix(req.History[len(req.History)-1].Text, "[ADDR_")
			one := oneTransfer(to, "1", "ETH", "")
			two := oneTransfer(to, "2", "ETH", "")
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: one}, {Name: draftTransferTool, Args: two}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			second = lastToolResult(t, req)
			return model.Outcome{Text: "One payment waits for your review."}, nil
		},
	}}
	conv := newConversation(t, h)
	payee := core.Address{0xab, 0xcd, 0x02}
	done := sendAndWait(t, h, conv, "Send 1 ETH and 2 ETH to "+payee.Checksum(), "two")
	if done.State != "proposed" || second.Status != turn.StatusNotRun || second.Code != turn.CodeOneEffect {
		t.Fatalf("turn = %+v, second draft = %+v", done, second)
	}
	listed, err := h.api.ListPayments(context.Background(), ListPaymentsRequest{ConversationID: conv})
	if err != nil || len(listed.Proposals) != 1 || listed.Proposals[0].Amount != "1" {
		t.Fatalf("proposals = %+v, %v", listed, err)
	}
}
