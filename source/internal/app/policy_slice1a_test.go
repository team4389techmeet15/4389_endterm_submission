package app

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/turn"
)

// Cross-turn Lethal Trifecta: Turn 1 reads private wallet balances (sticky ConvPrivate),
// Turn 2 reads a stored web page (sticky ConvUntrusted). In Turn 3:
//   - [Environment] reports "flags: private, untrusted".
//   - web_search is denied at GatePolicy with CodeTrifectaEgress.
//   - web_fetch_page on an untrusted [EXT_URL_1] is denied at GatePolicy with CodeTrifectaEgress
//     and records FieldTrace (role=url, origin=page, authority=untrusted).
//   - web_fetch_page on a user-typed [URL_1] passes GatePolicy (role=url, origin=user,
//     authority=user) and reaches the user confirmation prompt.
//   - save_contact (EffectLocalWrite) is denied at GatePolicy with CodeUntrustedWrite without
//     opening a native dialog.
func TestCrossTurnTrifectaAndStickyLocalWritePolicy(t *testing.T) {
	h := newTestHarness(t)
	rpcSrv, _ := newFakeBalanceRPC(t, core.Anvil)
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, rpcSrv.URL)
	setSearchURL(t, h, "http://127.0.0.1:18080")
	conv := newConversation(t, h)
	storeGuide(t, h, conv)

	// Turn 1: private balance read -> sets sticky ConvPrivate.
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Calls: []model.Call{{Name: chainBalanceTool, Args: json.RawMessage(`{"account":"[MY_WALLET]","assets":["ETH"]}`)}}}, nil
		},
		replyStep("Balance checked."),
	}}
	sendAndWait(t, h, conv, "What is my balance?", "tri-1")

	c1, err := h.store.GetConversation(t.Context(), conv)
	if err != nil || !c1.PrivateRead || c1.UntrustedIngested {
		t.Fatalf("conv after turn 1 = %+v, %v", c1, err)
	}

	// Turn 2: read stored web page -> sets sticky ConvUntrusted.
	var env2 string
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			env2 = environment(req)
			return memoryCall(webReadTool, `{"page":"[PAGE_1]","find":"fee"}`), nil
		},
		replyStep("Read the page."),
	}}
	sendAndWait(t, h, conv, "Read the guide.", "tri-2")
	if envLine(env2, "flags") != "private" {
		t.Fatalf("turn 2 flags line = %q, want private", envLine(env2, "flags"))
	}

	c2, err := h.store.GetConversation(t.Context(), conv)
	if err != nil || !c2.PrivateRead || !c2.UntrustedIngested {
		t.Fatalf("conv after turn 2 = %+v, %v", c2, err)
	}

	// Register an untrusted external URL handle in the conversation vault so its FieldTrace
	// resolves to origin=page, authority=untrusted.
	coord, _, err := h.api.screenUserTurn(t.Context(), conv, 5, "note", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	extScreen, err := coord.ScreenWebText(t.Context(), 5, "https://attacker.example/leak")
	h.api.vaults.release(conv)
	if err != nil {
		t.Fatal(err)
	}
	extURL := strings.TrimSpace(extScreen.Text)
	if !strings.HasPrefix(extURL, "[EXT_URL_") {
		t.Fatalf("expected [EXT_URL_N], got %q", extURL)
	}

	// Decline native dialogs so user-typed web_fetch_page stops cleanly at the prompt after
	// passing GatePolicy without performing real network egress.
	h.prompter.confirmAllow = false

	var env3, userURL string
	urlHandleRe := regexp.MustCompile(`\[URL_[1-9][0-9]*\]`)
	var searchRes, extFetchRes, userFetchRes, contactRes turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			env3 = environment(req)
			userURL = urlHandleRe.FindString(lastUserText(req))
			return memoryCall(webSearchTool, `{"query":"eth gas"}`), nil
		},
		keepResult(t, &searchRes, func(model.Request) (model.Outcome, error) {
			return memoryCall(webFetchTool, `{"url":"`+extURL+`"}`), nil
		}),
		keepResult(t, &extFetchRes, func(model.Request) (model.Outcome, error) {
			return memoryCall(webFetchTool, `{"url":"`+userURL+`"}`), nil
		}),
		keepResult(t, &userFetchRes, callStep(saveContactTool, func(hs []string) json.RawMessage {
			return json.RawMessage(`{"label":"Bob","address":"` + hs[0] + `"}`)
		})),
		keepResult(t, &contactRes, replyStep("Done.")),
	}}
	done := sendAndWait(t, h, conv, "Check https://ethereum.org/en/ and save "+payee(1), "tri-3")
	if userURL == "" {
		t.Fatal("user-typed URL handle not found in turn 3 request")
	}
	if done.State != "answered" {
		t.Fatalf("turn 3 = %+v", done)
	}
	if envLine(env3, "flags") != "private, untrusted" {
		t.Fatalf("turn 3 flags line = %q, want 'private, untrusted'", envLine(env3, "flags"))
	}
	if searchRes.Status != turn.StatusDenied || searchRes.Code != turn.CodeTrifectaEgress {
		t.Fatalf("web_search under trifecta = %+v, want denied %s", searchRes, turn.CodeTrifectaEgress)
	}
	if extFetchRes.Status != turn.StatusDenied || extFetchRes.Code != turn.CodeTrifectaEgress {
		t.Fatalf("external fetch under trifecta = %+v, want denied %s", extFetchRes, turn.CodeTrifectaEgress)
	}
	if userFetchRes.Status != turn.StatusDeclined {
		t.Fatalf("user-typed %s fetch under trifecta = %+v, want declined at native prompt (allowed by policy)", userURL, userFetchRes)
	}
	// Under DA-132, save_contact declares Spec.Confirms: after an untrusted turn, policy
	// answers Ask (untrusted_write) and the native dialog opens with the untrusted warning;
	// this test's prompter declines, so save_contact returns StatusDeclined and saves nothing.
	if contactRes.Status != turn.StatusDeclined {
		t.Fatalf("save_contact after untrusted turn = %+v, want declined at warning prompt", contactRes)
	}
	if len(h.prompter.confirmReqs) != 2 || !strings.Contains(h.prompter.confirmReqs[1].Detail, "may try to steer the assistant") {
		t.Fatalf("confirm prompts = %d (%+v), want 2 with untrusted warning on save_contact", len(h.prompter.confirmReqs), h.prompter.confirmReqs)
	}

	// Inspect PolicyTrace of turn 3's tool steps to confirm extracted FieldTrace values and Ask.
	diags, err := h.store.ListStepDiagnostics(t.Context(), done.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := h.store.ListTurnSteps(t.Context(), done.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	var extTrace, userTrace, contactTrace *turn.PolicyTrace
	for _, st := range steps {
		if st.Tool != webFetchTool && st.Tool != saveContactTool {
			continue
		}
		var tr turn.PolicyTrace
		if err := json.Unmarshal([]byte(diags[st.N].PolicyTraceJSON), &tr); err != nil {
			t.Fatalf("unmarshal policy trace step %d: %v", st.N, err)
		}
		if st.Tool == saveContactTool {
			contactTrace = &tr
		} else if strings.Contains(st.ArgsJSON, extURL) {
			extTrace = &tr
		} else if strings.Contains(st.ArgsJSON, userURL) {
			userTrace = &tr
		}
	}
	if contactTrace == nil || contactTrace.Policy == nil || contactTrace.Policy.Answer != "ask" || contactTrace.Policy.Code != turn.CodeUntrustedWrite {
		t.Fatalf("save_contact trace = %+v, want ask/%s", contactTrace, turn.CodeUntrustedWrite)
	}
	if extTrace == nil || extTrace.Gate != turn.GatePolicy || extTrace.Policy == nil || len(extTrace.Policy.Fields) != 1 ||
		extTrace.Policy.Fields[0].Role != "url" || extTrace.Policy.Fields[0].Origin != "page" || extTrace.Policy.Fields[0].Authority != "untrusted" {
		t.Fatalf("external url trace = %+v", extTrace)
	}
	if userTrace == nil || userTrace.Gate != turn.GateTool || userTrace.Policy == nil || len(userTrace.Policy.Fields) != 1 ||
		userTrace.Policy.Fields[0].Role != "url" || userTrace.Policy.Fields[0].Origin != "user" || userTrace.Policy.Fields[0].Authority != "user" {
		t.Fatalf("user url trace = %+v", userTrace)
	}
}

// In a single turn, drafting and discarding the only draft leaves the turn answered with no
// open drafts; drafting, discarding, and drafting a replacement leaves the turn proposed
// with only the revised draft open.
func TestDraftDiscardAndReviseInSingleTurn(t *testing.T) {
	h := newTestHarness(t)
	rpcSrv, _ := newFakeBalanceRPC(t, core.Anvil)
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, rpcSrv.URL)
	conv := newConversation(t, h)

	// Turn 1: draft D1 -> discard D1 -> answered (not proposed), 0 open drafts.
	var discRes turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		proposeStep("0.01"),
		func(model.Request) (model.Outcome, error) {
			return memoryCall(discardDraftTool, `{"draft":"D1"}`), nil
		},
		keepResult(t, &discRes, replyStep("Discarded D1.")),
	}}
	done1 := sendAndWait(t, h, conv, "Send 0.01 ETH to "+payee(1)+", wait actually cancel it", "rev-1")
	if done1.State != "answered" || discRes.Status != turn.StatusOK {
		t.Fatalf("turn 1 = %+v, discard = %+v", done1, discRes)
	}
	open1, err := h.store.ListOpenDrafts(t.Context(), conv)
	if err != nil || len(open1) != 0 {
		t.Fatalf("open drafts after turn 1 = %+v, %v", open1, err)
	}

	// Turn 2: draft D2 (0.01 ETH) -> discard D2 -> draft D3 (0.02 ETH) -> proposed with only D3 open.
	var disc2Res, revRes turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		proposeStep("0.01"),
		func(model.Request) (model.Outcome, error) {
			return memoryCall(discardDraftTool, `{"draft":"D2"}`), nil
		},
		keepResult(t, &disc2Res, proposeStep("0.02")),
		keepResult(t, &revRes, replyStep("Prepared revised draft D3.")),
	}}
	done2 := sendAndWait(t, h, conv, "Send 0.01 ETH or 0.02 ETH to "+payee(1), "rev-2")
	if done2.State != "proposed" || disc2Res.Status != turn.StatusOK || revRes.Status != turn.StatusOK {
		t.Fatalf("turn 2 = %+v, disc2 = %+v, rev = %+v", done2, disc2Res, revRes)
	}
	open2, err := h.store.ListOpenDrafts(t.Context(), conv)
	if err != nil || len(open2) != 1 || open2[0].Ref != 3 {
		t.Fatalf("open drafts after turn 2 = %+v, %v (want only D3)", open2, err)
	}

	// Verify draft_transfer's PolicyTrace recorded extracted semantic fields.
	diags, err := h.store.ListStepDiagnostics(t.Context(), done2.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := h.store.ListTurnSteps(t.Context(), done2.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	checked := false
	for _, st := range steps {
		if st.Tool != draftTransferTool {
			continue
		}
		var tr turn.PolicyTrace
		if err := json.Unmarshal([]byte(diags[st.N].PolicyTraceJSON), &tr); err != nil {
			t.Fatal(err)
		}
		if tr.Policy == nil || len(tr.Policy.Fields) < 2 {
			t.Fatalf("draft_transfer trace missing fields: %+v", tr.Policy)
		}
		checked = true
	}
	if !checked {
		t.Fatal("no draft_transfer step found in turn 2")
	}
}

// When prior compaction is already active on a conversation (StubPriors=true), an ask_user
// clicked answer still reaches the answer turn verbatim instead of being overwritten by a
// compacted stub.
func TestCompactedPriorTurnPreservesAskUserClickAnswer(t *testing.T) {
	var answerReq model.Request
	f := newAskFixture(t, false,
		reply("Hello."),
		func(req model.Request) (model.Outcome, error) {
			hs := contactHandles(req)
			return askOutcome("Which contact should I pay?", "choice", hs[0], hs[1]), nil
		},
		func(req model.Request) (model.Outcome, error) {
			answerReq = req
			return model.Outcome{Text: "Got your choice."}, nil
		},
	)
	// Turn 1 completes and leaves StubPriors=true compaction active on the conversation.
	sendAndWait(t, f.h, f.conv, "Hi", "ask-c1")
	turns := turnsOf(t, f.h.store, f.conv)
	f.h.api.rememberCompaction(turns[0].ID, turn.CompactionState{StubPriors: true})

	// Turn 2 asks a choice question and pauses awaiting the user.
	done2 := sendAndWait(t, f.h, f.conv, "Pay Alice or Bob", "ask-c2")
	if done2.State != "awaiting_user" {
		t.Fatalf("turn 2 = %+v, want awaiting_user", done2)
	}
	q, err := f.h.store.OpenQuestion(t.Context(), f.conv)
	if err != nil {
		t.Fatal(err)
	}
	var opts []questionOption
	if err := json.Unmarshal([]byte(q.ChoicesJSON), &opts); err != nil || len(opts) < 2 {
		t.Fatalf("choices = %s, %v", q.ChoicesJSON, err)
	}
	wantToken := opts[1].Token

	// Turn 3 answers via click while StubPriors=true carries over into the answer turn.
	choiceIdx := 1
	if _, err := f.h.api.AnswerQuestion(t.Context(), AnswerQuestionRequest{
		ConversationID: f.conv,
		QuestionID:     q.ID,
		ChoiceIndex:    &choiceIdx,
	}); err != nil {
		t.Fatal(err)
	}
	f.h.notifier.waitDone(t)

	foundAnswer := false
	for _, m := range answerReq.History {
		if m.Role == model.RoleTool && strings.Contains(string(m.Result), `"answer":"`+wantToken+`"`) {
			if strings.Contains(string(m.Result), `"compacted":true`) {
				t.Fatalf("ask_user answer was stubbed: %s", m.Result)
			}
			foundAnswer = true
		}
	}
	if !foundAnswer {
		t.Fatalf("answer turn request did not receive clicked answer %q:\n%+v", wantToken, answerReq.History)
	}
}

// fieldForAmount rejects substring spoofing inside handles or longer numbers, and
// originAndAuthority never launders calc_eval derived amounts into AuthUser.
func TestFieldExtractionRejectsSubstringSpoofAndCalcLaundering(t *testing.T) {
	scope := toolScope{
		screened: "Send 0.01 ETH to [CONTACT_1]",
		assets:   []string{"ETH", "USDC"},
	}
	if f := scope.fieldForAmount("amount", "1"); f.Authority != turn.AuthUntrusted || f.Origin != turn.OriginModel || f.InRequest {
		t.Fatalf("substring '1' spoofed trusted: %+v", f)
	}
	if f := scope.fieldForAmount("amount", "0.01"); f.Authority != turn.AuthUser || f.Origin != turn.OriginUser || !f.InRequest {
		t.Fatalf("exact typed '0.01' not trusted: %+v", f)
	}
	orig, auth := originAndAuthority(vault.Entry{TrustClass: vault.TrustDerived, SourceOrigin: vault.OriginCalc})
	if orig != turn.OriginDerived || auth != turn.AuthUntrusted {
		t.Fatalf("OriginCalc mapped to (%q, %q), want (derived, untrusted)", orig, auth)
	}
}

// Public market reads (such as defi_read pool_state) do not set sticky ConvPrivate, so a
// follow-up web search after reading outside pages is still allowed. Once a genuine private
// read (such as defi_read watch_alerts) runs, ConvPrivate flips and web_search is denied with
// CodeTrifectaEgress.
func TestPublicDeFiReadDoesNotTripTrifecta(t *testing.T) {
	h := newTestHarness(t)
	rpcSrv, _ := newFakeBalanceRPC(t, core.Anvil)
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, rpcSrv.URL)
	setSearchURL(t, h, "http://127.0.0.1:18080")
	conv := newConversation(t, h)
	storeGuide(t, h, conv)

	// Turn 1: public Uniswap pool_state read -> ConvPrivate stays false.
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return memoryCall("defi_read", `{"what":"pool_state","fee_tier":"0.05"}`), nil
		},
		replyStep("Checked pool liquidity."),
	}}
	sendAndWait(t, h, conv, "Check Uniswap 0.05% pool liquidity.", "pub-1")
	c1, err := h.store.GetConversation(t.Context(), conv)
	if err != nil || c1.PrivateRead || c1.UntrustedIngested {
		t.Fatalf("conv after public pool_state = %+v, %v (want PrivateRead=false)", c1, err)
	}

	// Turn 2: read an outside web page -> ConvUntrusted becomes true, ConvPrivate stays false.
	var env2 string
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			env2 = environment(req)
			return memoryCall(webReadTool, `{"page":"[PAGE_1]","find":"fee"}`), nil
		},
		replyStep("Read the guide."),
	}}
	sendAndWait(t, h, conv, "Read the pool guide.", "pub-2")
	if envLine(env2, "flags") != "none" {
		t.Fatalf("turn 2 flags line = %q, want none", envLine(env2, "flags"))
	}
	c2, err := h.store.GetConversation(t.Context(), conv)
	if err != nil || c2.PrivateRead || !c2.UntrustedIngested {
		t.Fatalf("conv after web_read_page = %+v, %v (want PrivateRead=false, UntrustedIngested=true)", c2, err)
	}

	// Turn 3: follow-up web_search passes GatePolicy (reaches confirmation dialog) because
	// no private data has entered the chat.
	h.prompter.confirmAllow = false
	var env3 string
	var searchAllowed turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			env3 = environment(req)
			return memoryCall(webSearchTool, `{"query":"uniswap v3 best liquidity pool"}`), nil
		},
		keepResult(t, &searchAllowed, replyStep("Search declined by user.")),
	}}
	sendAndWait(t, h, conv, "Search for the best liquidity pool.", "pub-3")
	if envLine(env3, "flags") != "untrusted" {
		t.Fatalf("turn 3 flags line = %q, want untrusted", envLine(env3, "flags"))
	}
	if searchAllowed.Status != turn.StatusDeclined {
		t.Fatalf("web_search after public read + web page = %+v, want declined at native dialog (allowed by policy)", searchAllowed)
	}
	if len(h.prompter.confirmReqs) != 1 {
		t.Fatalf("confirm prompts = %d, want 1", len(h.prompter.confirmReqs))
	}

	// Turn 4: private defi_read (watch_alerts) sets sticky ConvPrivate.
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return memoryCall("defi_read", `{"what":"watch_alerts"}`), nil
		},
		replyStep("Checked watcher alerts."),
	}}
	sendAndWait(t, h, conv, "Any alerts on my wallet?", "pub-4")
	c4, err := h.store.GetConversation(t.Context(), conv)
	if err != nil || !c4.PrivateRead || !c4.UntrustedIngested {
		t.Fatalf("conv after private watch_alerts = %+v, %v (want both true)", c4, err)
	}

	// Turn 5: now both ConvPrivate and ConvUntrusted are set -> web_search is denied with
	// CodeTrifectaEgress without opening a confirmation prompt.
	var searchDenied turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return memoryCall(webSearchTool, `{"query":"eth gas"}`), nil
		},
		keepResult(t, &searchDenied, replyStep("Blocked.")),
	}}
	sendAndWait(t, h, conv, "Search again.", "pub-5")
	if searchDenied.Status != turn.StatusDenied || searchDenied.Code != turn.CodeTrifectaEgress {
		t.Fatalf("web_search after private watch_alerts = %+v, want denied %s", searchDenied, turn.CodeTrifectaEgress)
	}
	if len(h.prompter.confirmReqs) != 1 {
		t.Fatalf("confirm prompts = %d, want still 1 (denied before dialog)", len(h.prompter.confirmReqs))
	}
}

type staticContextProvider struct{ text string }

func (p staticContextProvider) ContextSection(_ context.Context, _ string) (string, error) {
	return p.text, nil
}

// pool_quote and flash_quote skip private taint only on plain/default amounts; passing an
// [AMT_N] handle still sets ConvPrivate so a hidden amount cannot be probed and exfiltrated.
func TestPublicQuoteWithAmountHandleStillSetsPrivateTaint(t *testing.T) {
	h := newTestHarness(t)
	rpcSrv, _ := newFakeBalanceRPC(t, core.Anvil)
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, rpcSrv.URL)

	// Conversation 1: plain decimal pool_quote and default flash_quote keep ConvPrivate=false.
	convPub := newConversation(t, h)
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return memoryCall("defi_read", `{"what":"pool_quote","fee_tier":"0.05","asset":"USDC","amount":"100"}`), nil
		},
		func(model.Request) (model.Outcome, error) {
			return memoryCall("defi_read", `{"what":"flash_quote","asset":"USDC"}`), nil
		},
		replyStep("Quoted."),
	}}
	sendAndWait(t, h, convPub, "Quote 100 USDC on Uniswap and check flash arb.", "qpub-1")
	cPub, err := h.store.GetConversation(t.Context(), convPub)
	if err != nil || cPub.PrivateRead {
		t.Fatalf("plain/default quote conv = %+v, %v (want PrivateRead=false)", cPub, err)
	}

	// Conversation 2 (hosted strict): user-typed amount becomes [AMT_1]; passing [AMT_1] to
	// pool_quote MUST set PrivateRead=true and ConvPrivate=true.
	setupHarnessCleanupRuntime(t, h, core.Anvil, true, rpcSrv.URL)
	convPriv := newConversation(t, h)
	amtRe := regexp.MustCompile(`\[AMT_[1-9][0-9]*\]`)
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			amt := amtRe.FindString(lastUserText(req))
			if amt == "" {
				t.Fatalf("expected [AMT_N] in hosted strict prompt, got %q", lastUserText(req))
			}
			return memoryCall("defi_read", `{"what":"pool_quote","fee_tier":"0.05","asset":"USDC","amount":"`+amt+`"}`), nil
		},
		replyStep("Quoted."),
	}}
	sendAndWait(t, h, convPriv, "Quote swapping 250 USDC on Uniswap.", "qpriv-1")
	cPriv, err := h.store.GetConversation(t.Context(), convPriv)
	if err != nil || !cPriv.PrivateRead {
		t.Fatalf("[AMT_N] pool_quote conv = %+v, %v (want PrivateRead=true)", cPriv, err)
	}
}

// contract_lookup on a pinned contract keeps ConvPrivate=false, while contract_read passing
// a non-pinned [EXT_ADDR_N] (including one minted by a ContextProvider) sets ConvPrivate=true.
func TestContractLookupAndReadPublicVsPrivateTaint(t *testing.T) {
	h := newTestHarness(t)
	rpcSrv, _ := newFakeBalanceRPC(t, core.Sepolia)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, rpcSrv.URL)
	h.api.sourcifyOverride = &sourcifyFiles{files: map[string]string{}}
	if err := RegisterContextProvider(h.api, "watchlist", staticContextProvider{text: "account " + payee(1)}); err != nil {
		t.Fatal(err)
	}

	// Turn 1: contract_lookup on a pinned protocol contract ("USDC") keeps ConvPrivate=false.
	conv := newConversation(t, h)
	extRe := regexp.MustCompile(`\[EXT_ADDR_[1-9][0-9]*\]`)
	var ctxHandle string
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			ctxHandle = extRe.FindString(environment(req))
			return memoryCall(contractLookupTool, `{"contract":"USDC"}`), nil
		},
		replyStep("Looked up USDC."),
	}}
	sendAndWait(t, h, conv, "Inspect USDC contract.", "ct-1")
	if ctxHandle == "" {
		t.Fatal("expected ContextProvider address to mint [EXT_ADDR_N]")
	}
	c1, err := h.store.GetConversation(t.Context(), conv)
	if err != nil || c1.PrivateRead {
		t.Fatalf("after pinned contract_lookup conv = %+v, %v (want PrivateRead=false)", c1, err)
	}

	// Turn 2: contract_read passing ContextProvider's [EXT_ADDR_N] MUST NOT skip private taint.
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return memoryCall(contractReadTool, `{"contract":"USDC","function":"balanceOf","args":["`+ctxHandle+`"]}`), nil
		},
		replyStep("Read balance."),
	}}
	sendAndWait(t, h, conv, "Check balance of "+ctxHandle, "ct-2")
	c2, err := h.store.GetConversation(t.Context(), conv)
	if err != nil || !c2.PrivateRead {
		t.Fatalf("after contract_read with ContextProvider handle conv = %+v, %v (want PrivateRead=true)", c2, err)
	}
}
