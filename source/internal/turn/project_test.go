package turn

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"accesslayer/internal/model"
	"accesslayer/internal/store"
)

func TestSystemPromptIsTheEmbeddedFile(t *testing.T) {
	if !strings.HasPrefix(SystemPrompt(), "You are the assistant in a wallet app on an Ethereum test network.\n") ||
		!strings.HasSuffix(SystemPrompt(), "The app shows the user the real values.\n") {
		t.Fatalf("system prompt = %q", SystemPrompt())
	}
	if strings.ContainsAny(SystemPrompt(), "0123456789") {
		t.Fatal("the system prompt must hold no example placeholder numbers, which a small model copies")
	}
	// Steps hold several calls, and the prompt names no tool that the catalog may lack.
	for _, stale := range []string{"at most one", "ask_user", "propose_transfer", "Turn Context"} {
		if strings.Contains(SystemPrompt(), stale) {
			t.Errorf("system prompt still says %q", stale)
		}
	}
}

// history renders a request's messages one per line: role, text, calls, call ID and result.
func history(req model.Request) string {
	var b strings.Builder
	for _, m := range req.History {
		b.WriteString(string(m.Role) + ":" + m.Text)
		for _, c := range m.Calls {
			b.WriteString(" call(" + c.ID + " " + c.Name + " " + string(c.Args) + ")")
		}
		if m.CallID != "" {
			b.WriteString(" result(" + m.CallID + " " + string(m.Result) + ")")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// tracedTurn is an answered turn with turn_seq seq whose model step wrote text with two
// calls, each with a stored result, before the final text.
func tracedTurn(seq int) Prior {
	return Prior{
		TurnSeq:       seq,
		UserText:      "How much is in [MY_WALLET]?",
		Environment:   "[Environment]\ndate: 2026-11-28 (UTC+05:30)",
		AssistantText: "Let me check.\n\nYou have 1.2 ETH.",
		State:         store.TurnAnswered,
		Steps: []store.TurnStep{
			{N: 1, Kind: store.StepModel, Outcome: outcomeCall, Text: "Let me check.", Calls: []store.StepCall{
				{ID: "call_1", Name: "wallet_overview", Args: json.RawMessage(`{}`)},
				{ID: "call_2", Name: "explain_tx", Args: json.RawMessage(`{"tx":"[TX_1]"}`)},
			}},
			{N: 2, Kind: store.StepTool, Tool: "wallet_overview", CallID: "call_1", ArgsJSON: `{}`, ResultJSON: `{"status":"ok","data":{"amount":"1.2"}}`},
			{N: 3, Kind: store.StepTool, Tool: "explain_tx", CallID: "call_2", ArgsJSON: `{"tx":"[TX_1]"}`, ResultJSON: `{"status":"error","code":"network_busy","retry":"later"}`},
			{N: 4, Kind: store.StepModel, Outcome: outcomeReply},
		},
	}
}

func TestProjectReplaysTheToolTraceOfAnEarlierTurn(t *testing.T) {
	req := Project(SystemPrompt(), nil, []Prior{tracedTurn(1)}, Current{UserText: "And now?", Environment: "[Environment]\ndate: 2026-11-29 (UTC+05:30)"}, nil, "m", true)
	want := "user:How much is in [MY_WALLET]?\n\n[Environment]\ndate: 2026-11-28 (UTC+05:30)\n" +
		`assistant:Let me check. call(t1_call_1 wallet_overview {}) call(t1_call_2 explain_tx {"tx":"[TX_1]"})` + "\n" +
		`tool: result(t1_call_1 {"status":"ok","data":{"amount":"1.2"}})` + "\n" +
		`tool: result(t1_call_2 {"status":"error","code":"network_busy","retry":"later"})` + "\n" +
		"assistant:You have 1.2 ETH.\n" +
		"user:And now?\n\n[Environment]\ndate: 2026-11-29 (UTC+05:30)\n"
	if got := history(req); got != want {
		t.Fatalf("history:\n%s\nwant:\n%s", got, want)
	}
	if req.System != SystemPrompt() || req.ModelID != "m" || !req.Stream || len(req.Catalog) != 0 {
		t.Fatalf("request = %+v", req)
	}
}

func TestProjectEndsATurnWithoutFinalTextWithAFixedLine(t *testing.T) {
	failedAfterCall := tracedTurn(7)
	failedAfterCall.State, failedAfterCall.AssistantText = store.TurnFailed, "Let me check."
	prior := []Prior{
		{UserText: "stopped", State: store.TurnStopped},
		{UserText: "failed", AssistantText: "  ", State: store.TurnFailed},
		{UserText: "proposed", State: store.TurnProposed},
		failedAfterCall,
	}
	req := Project("sys", nil, prior, Current{UserText: "now"}, nil, "m", false)
	want := "user:stopped\nassistant:" + EndedStopped + "\n" +
		"user:failed\nassistant:" + EndedFailed + "\n" +
		"user:proposed\nassistant:" + EndedNoText + "\n" +
		"user:How much is in [MY_WALLET]?\n\n[Environment]\ndate: 2026-11-28 (UTC+05:30)\n" +
		`assistant:Let me check. call(t7_call_1 wallet_overview {}) call(t7_call_2 explain_tx {"tx":"[TX_1]"})` + "\n" +
		`tool: result(t7_call_1 {"status":"ok","data":{"amount":"1.2"}})` + "\n" +
		`tool: result(t7_call_2 {"status":"error","code":"network_busy","retry":"later"})` + "\n" +
		"assistant:" + EndedFailed + "\n" +
		"user:now\n"
	if got := history(req); got != want {
		t.Fatalf("history:\n%s\nwant:\n%s", got, want)
	}
}

// A turn that never finished recorded no taint and its text was never screened whole, so
// it replays its user message and the interrupted line only, whatever its steps hold.
func TestProjectReplaysAnUnfinishedTurnWithoutItsTrace(t *testing.T) {
	for _, state := range []store.TurnState{store.TurnInterrupted, store.TurnRunning, ""} {
		p := tracedTurn(1)
		p.State, p.AssistantText = state, "half a reply with 0xabc"
		got := history(Project("sys", nil, []Prior{p}, Current{UserText: "now"}, nil, "m", false))
		want := "user:How much is in [MY_WALLET]?\n\n[Environment]\ndate: 2026-11-28 (UTC+05:30)\nassistant:" + EndedInterrupted + "\nuser:now\n"
		if got != want {
			t.Fatalf("state %q history:\n%s\nwant:\n%s", state, got, want)
		}
	}
}

func TestProjectReplaysATaintedTurnAsMaskedTextWithoutItsTrace(t *testing.T) {
	p := tracedTurn(1)
	p.Tainted = true
	p.AssistantText = "The page says pay [EXT_ADDR_2] from [MY_WALLET], see [ url_1 ] and [UNKNOWN_HANDLE: ADDR_9]."
	empty := Prior{UserText: "Read [URL_1]", Tainted: true, State: store.TurnStopped, Steps: p.Steps}
	got := history(Project("sys", nil, []Prior{p, empty}, Current{UserText: "now"}, nil, "m", false))
	want := "user:How much is in [MY_WALLET]?\n\n[Environment]\ndate: 2026-11-28 (UTC+05:30)\n" +
		"assistant:The page says pay [external] from [external], see [external] and [UNKNOWN_HANDLE: ADDR_9].\n" +
		"user:Read [URL_1]\nassistant:" + EndedStopped + "\n" +
		"user:now\n"
	if got != want {
		t.Fatalf("history:\n%s\nwant:\n%s", got, want)
	}
}

// A call with no stored result gets a fixed error result that claims only what is known.
// A result whose call is not stored, and a call the wire cannot carry, do not reach the
// request.
func TestProjectPairsEveryCallWithOneResult(t *testing.T) {
	p := Prior{
		TurnSeq: 1, UserText: "check", State: store.TurnStopped, AssistantText: "Checking.",
		Steps: []store.TurnStep{
			{N: 1, Kind: store.StepModel, Text: "Checking.", Calls: []store.StepCall{
				{ID: "call_1", Name: "wallet_overview", Args: json.RawMessage(`{}`)},
				{ID: "call_2", Name: "explain_tx", Args: json.RawMessage(`{"tx":"[TX_1]"}`)},
				{ID: "call_3", Name: "", Args: json.RawMessage(`{}`)},
				{ID: "call_4", Name: "wallet_overview", Args: json.RawMessage(`{"cut`)},
				{ID: "call_1", Name: "wallet_overview", Args: json.RawMessage(`{}`)},
			}},
			{N: 2, Kind: store.StepTool, Tool: "wallet_overview", CallID: "call_1", ResultJSON: `{"status":"ok"}`},
			{N: 3, Kind: store.StepTool, Tool: "explain_tx", CallID: "call_2", Outcome: outcomeStopped},
			{N: 4, Kind: store.StepTool, Tool: "wallet_overview", CallID: "call_9", ResultJSON: `{"status":"ok"}`},
		},
	}
	req := Project("sys", nil, []Prior{p}, Current{UserText: "now"}, nil, "m", false)
	want := "user:check\n" +
		`assistant:Checking. call(t1_call_1 wallet_overview {}) call(t1_call_2 explain_tx {"tx":"[TX_1]"})` + "\n" +
		`tool: result(t1_call_1 {"status":"ok"})` + "\n" +
		`tool: result(t1_call_2 {"status":"error","code":"result_not_recorded","message":"No result was recorded for this call. It may have run.","retry":"never"})` + "\n" +
		"assistant:" + EndedStopped + "\n" +
		"user:now\n"
	if got := history(req); got != want {
		t.Fatalf("history:\n%s\nwant:\n%s", got, want)
	}
	checkPairing(t, req)
}

// checkPairing asserts what every provider wire needs: each assistant call is answered by
// exactly one tool message with its ID before the next assistant or user message, no tool
// message stands without its call, and no call ID repeats in the request.
func checkPairing(t *testing.T, req model.Request) {
	t.Helper()
	used := map[string]bool{}
	var open []string
	for i, m := range req.History {
		switch m.Role {
		case model.RoleTool:
			if len(open) == 0 || open[0] != m.CallID {
				t.Fatalf("message %d answers %q, want the next open call of %v", i, m.CallID, open)
			}
			open = open[1:]
		default:
			if len(open) != 0 {
				t.Fatalf("message %d follows unanswered calls %v", i, open)
			}
			for _, c := range m.Calls {
				if used[c.ID] {
					t.Fatalf("call ID %q repeats", c.ID)
				}
				used[c.ID] = true
				open = append(open, c.ID)
			}
		}
	}
	if len(open) != 0 {
		t.Fatalf("calls %v have no result", open)
	}
}

// A turn's messages are the same bytes in its own requests and in every later replay. The
// last request of turn N is a prefix of the first request of turn N+1, whose next message
// is turn N's final text, and turns 1..N-1 open both alike. The running turn holds the
// argument bytes the model wrote, which the store keeps compacted.
func TestProjectPrefixIsStableAcrossTurns(t *testing.T) {
	prior := []Prior{
		tracedTurn(1),
		{TurnSeq: 3, UserText: "stopped", State: store.TurnStopped},
		{TurnSeq: 5, UserText: "web", Tainted: true, AssistantText: "Pay [EXT_ADDR_1].", State: store.TurnAnswered},
	}
	stored := tracedTurn(7)
	stored.UserText = "And the fee?"
	modelStep := store.TurnStep{N: 1, Kind: store.StepModel, Outcome: outcomeCall, Text: "Let me check.", Calls: []store.StepCall{
		{ID: "call_1", Name: "wallet_overview", Args: json.RawMessage(`{ }`)},
		{ID: "call_2", Name: "explain_tx", Args: json.RawMessage(`{"tx": "[TX_1]"}`)},
	}}
	first := Current{TurnSeq: 7, UserText: stored.UserText, Environment: stored.Environment}
	last := first
	last.Steps = append([]store.TurnStep{modelStep}, stored.Steps[1:3]...)

	reqFirst := Project("sys", nil, prior, first, nil, "m", false)
	reqLast := Project("sys", nil, prior, last, nil, "m", false)
	reqNext := Project("sys", nil, append(append([]Prior(nil), prior...), stored), Current{TurnSeq: 9, UserText: "next"}, nil, "m", false)
	n := len(reqLast.History)
	if len(reqNext.History) != n+2 || !reflect.DeepEqual(reqLast.History, reqNext.History[:n]) {
		t.Fatalf("turn N's last request is not a prefix of turn N+1's:\n%s\nvs\n%s", history(reqLast), history(reqNext))
	}
	if final := reqNext.History[n]; final.Role != model.RoleAssistant || final.Text != "You have 1.2 ETH." || len(final.Calls) != 0 {
		t.Fatalf("message after the prefix = %+v", final)
	}
	if head := len(reqFirst.History); !reflect.DeepEqual(reqFirst.History, reqNext.History[:head]) {
		t.Fatalf("turns 1..N-1 or turn N's user message changed:\n%s\nvs\n%s", history(reqFirst), history(reqNext))
	}
	for _, req := range []model.Request{reqFirst, reqLast, reqNext} {
		checkPairing(t, req)
	}
}

func TestContextProjectorRewritesCopiesOnly(t *testing.T) {
	prior := []Prior{tracedTurn(1), tracedTurn(3)}
	cur := Current{TurnSeq: 5, UserText: "now", Environment: "[Environment]", Steps: tracedTurn(5).Steps[:3]}
	pristine := func() ([]Prior, Current) {
		return []Prior{tracedTurn(1), tracedTurn(3)}, Current{TurnSeq: 5, UserText: "now", Environment: "[Environment]", Steps: tracedTurn(5).Steps[:3]}
	}
	wantPrior, wantCur := pristine()

	if a, b := history(Project("sys", nil, prior, cur, nil, "m", false)),
		history(Project("sys", nil, prior, cur, func(p []Prior, c Current) ([]Prior, Current) { return p, c }, "m", false)); a != b {
		t.Fatalf("an identity projector changed the request:\n%s\nvs\n%s", a, b)
	}

	// A projector that writes through every slice it got and drops the first turn. It sees
	// the request IDs already set, so dropping a turn renumbers no other.
	var firstID string
	req := Project("sys", nil, prior, cur, func(p []Prior, c Current) ([]Prior, Current) {
		firstID = p[0].Steps[0].Calls[0].ID
		p[0].UserText = "rewritten"
		p[0].Steps[0].Text = "rewritten"
		p[0].Steps[0].Calls[0].Name = "rewritten"
		p[0].Steps[0].Calls[0].Args[0] = '['
		c.Steps[0].Calls[1].Args[0] = '['
		c.UserText = "rewritten now"
		return p[1:], c
	}, "m", false)
	if !reflect.DeepEqual(prior, wantPrior) || !reflect.DeepEqual(cur, wantCur) {
		t.Fatalf("the projector changed its inputs:\n%+v\n%+v", prior, cur)
	}
	got := history(req)
	if firstID != "t1_call_1" || strings.Count(got, "How much is in [MY_WALLET]?") != 1 || !strings.Contains(got, "user:rewritten now\n\n[Environment]") ||
		strings.Contains(got, "t1_") || !strings.Contains(got, "call(t3_call_1 wallet_overview {})") || !strings.Contains(got, "result(t5_call_1 ") {
		t.Fatalf("the request does not follow the projector:\n%s", got)
	}
}

func TestProjectReplaysTheCurrentTurnsSteps(t *testing.T) {
	cur := Current{
		TurnSeq:  3,
		UserText: "How much do I have?",
		Steps: []store.TurnStep{
			{N: 1, Kind: store.StepModel, Outcome: outcomeCall, Text: "Let me check.", Calls: []store.StepCall{
				{ID: "call_1", Name: "wallet_overview", Args: json.RawMessage(`{}`)},
				{ID: "call_2", Name: "explain_tx", Args: json.RawMessage(`{"tx":"[TX_1]"}`)},
			}},
			{N: 2, Kind: store.StepTool, Outcome: string(StatusOK), Tool: "wallet_overview", CallID: "call_1", ArgsJSON: `{}`, ResultJSON: `{"status":"ok","data":{"amount":"1.2"}}`},
			{N: 3, Kind: store.StepTool, Outcome: string(StatusNotRun), Tool: "explain_tx", CallID: "call_2", ArgsJSON: `{"tx":"[TX_1]"}`, ResultJSON: `{"status":"not_run","code":"one_effect_in_a_step"}`},
		},
		Notice: budgetNotice,
	}
	prior := []Prior{{UserText: "earlier", AssistantText: "earlier reply", State: store.TurnAnswered}}
	req := Project(SystemPrompt(), Catalog{readTool(), patternTool()}, prior, cur, nil, "m", false)
	h := req.History
	if len(h) != 7 {
		t.Fatalf("history = %+v", h)
	}
	if h[2].Role != model.RoleUser || h[2].Text != cur.UserText {
		t.Fatalf("current user message = %+v", h[2])
	}
	if h[3].Role != model.RoleAssistant || h[3].Text != "Let me check." || len(h[3].Calls) != 2 ||
		h[3].Calls[0].ID != "t3_call_1" || h[3].Calls[1].Name != "explain_tx" || string(h[3].Calls[1].Args) != `{"tx":"[TX_1]"}` {
		t.Fatalf("call message = %+v", h[3])
	}
	if h[4].Role != model.RoleTool || h[4].CallID != "t3_call_1" || string(h[4].Result) != `{"status":"ok","data":{"amount":"1.2"}}` ||
		h[5].Role != model.RoleTool || h[5].CallID != "t3_call_2" {
		t.Fatalf("tool results = %+v / %+v", h[4], h[5])
	}
	if h[6].Role != model.RoleUser || h[6].Text != budgetNotice {
		t.Fatalf("notice = %+v", h[6])
	}
	if len(req.Catalog) != 2 || req.Catalog[0].Name != "wallet_overview" {
		t.Fatalf("catalog = %+v", req.Catalog)
	}
}

func TestConfigHashIsStableAndCoversEveryPart(t *testing.T) {
	base, err := ConfigHash(SystemPrompt(), nil, "grammar", "fp-1")
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "config_hash_empty_catalog.golden", []byte(base+"\n"))
	again, _ := ConfigHash(SystemPrompt(), Catalog{}, "grammar", "fp-1")
	if again != base {
		t.Fatalf("nil and empty catalogs hash differently: %s vs %s", again, base)
	}

	spaced := readTool()
	spaced.params = json.RawMessage("{ \"type\": \"object\",\n \"properties\": {}, \"additionalProperties\": false }")
	h1, _ := ConfigHash(SystemPrompt(), Catalog{readTool()}, "grammar", "fp-1")
	h2, _ := ConfigHash(SystemPrompt(), Catalog{spaced}, "grammar", "fp-1")
	if h1 != h2 {
		t.Fatal("whitespace in a tool schema changed the hash")
	}

	seen := map[string]string{"base": base, "catalog": h1}
	for name, parts := range map[string][4]string{
		"system":      {SystemPrompt() + " ", "", "grammar", "fp-1"},
		"wire":        {SystemPrompt(), "", "native", "fp-1"},
		"destination": {SystemPrompt(), "", "grammar", "fp-2"},
		"boundary":    {SystemPrompt() + "g", "", "rammar", "fp-1"},
	} {
		h, err := ConfigHash(parts[0], nil, parts[2], parts[3])
		if err != nil {
			t.Fatal(err)
		}
		for other, v := range seen {
			if v == h {
				t.Fatalf("changing the %s gives the same hash as %s", name, other)
			}
		}
		seen[name] = h
	}
	if _, err := ConfigHash(SystemPrompt(), Catalog{&fakeTool{name: "bad", params: json.RawMessage(`{`)}}, "grammar", "fp"); err == nil {
		t.Fatal("a catalog with invalid params hashed")
	}
}

func TestCatalogCheck(t *testing.T) {
	if err := (Catalog{readTool(), proposeTool()}).Check(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Catalog{
		{readTool(), readTool()},
		{&fakeTool{name: "reply"}},
		{&fakeTool{name: ""}},
	} {
		if err := bad.Check(); err == nil {
			t.Errorf("catalog %v passed Check", bad)
		}
	}
}

func TestTaintedReplayMasksAliasHandles(t *testing.T) {
	req := Project("sys", nil, []Prior{{UserText: "hi", AssistantText: "Pay [PERSON_3] or [CONTACT_4] via [ADDR_2], cc [EMAIL_5]", Tainted: true, State: store.TurnAnswered}},
		Current{UserText: "now"}, nil, "m", false)
	got := req.History[1].Text
	if got != "Pay [external] or [external] via [external], cc [external]" {
		t.Fatalf("tainted replay = %q", got)
	}
}

func TestTaintedReplayMasksNameHandles(t *testing.T) {
	req := Project("sys", nil, []Prior{{UserText: "hi", AssistantText: "Pay [NAME_1] or [ name_2 ]", Tainted: true, State: store.TurnAnswered}},
		Current{UserText: "now"}, nil, "m", false)
	if got := req.History[1].Text; got != "Pay [external] or [external]" {
		t.Fatalf("tainted replay = %q", got)
	}
}

func TestTaintedReplayMasksAmountHandles(t *testing.T) {
	req := Project("sys", nil, []Prior{{UserText: "hi", AssistantText: "You sent [AMT_3] ETH, not [ amt_4 ].", Tainted: true, State: store.TurnAnswered}},
		Current{UserText: "now"}, nil, "m", false)
	if got := req.History[1].Text; got != "You sent [external] ETH, not [external]." {
		t.Fatalf("tainted replay = %q", got)
	}
}

// The engine passes the turn's projector to every request it builds.
func TestEngineAppliesTheTurnsContextProjector(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(toolDecision("wallet_overview", `{}`), scriptStep{chunks: []string{"Done."}})
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.Catalog, tr.Prior = Catalog{readTool()}, []Prior{tracedTurn(1)}
	var seen int
	tr.ContextProjector = func(prior []Prior, cur Current) ([]Prior, Current) {
		seen++
		return nil, cur
	}
	if final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr); final.State != store.TurnAnswered {
		t.Fatalf("final = %+v", final)
	}
	reqs := p.requests()
	if seen != 2 || len(reqs) != 2 || reqs[0].History[0].Text != "What is gas?" || len(reqs[1].History) != 3 {
		t.Fatalf("projector ran %d times; requests %+v", seen, reqs)
	}
}

// The projector gets the safe view: no steps for a tainted or unfinished turn, and masked
// handles in a tainted turn's text. Flags it changes bring back no trace and no handle.
func TestContextProjectorCannotUndoTheTaintFilter(t *testing.T) {
	tainted := tracedTurn(1)
	tainted.Tainted, tainted.AssistantText = true, "The page says pay [EXT_ADDR_2] from [MY_WALLET]."
	unfinished := tracedTurn(3)
	unfinished.State, unfinished.AssistantText = store.TurnInterrupted, "half a reply with [ADDR_1]"
	var seen []Prior
	req := Project("sys", nil, []Prior{tainted, unfinished}, Current{TurnSeq: 5, UserText: "now"}, func(p []Prior, c Current) ([]Prior, Current) {
		seen = append(seen, p...)
		p[0].Tainted = false
		p[1].State = store.TurnAnswered
		return p, c
	}, "m", false)
	for i, p := range seen {
		if len(p.Steps) != 0 || handleRe.MatchString(p.AssistantText) || strings.Contains(p.AssistantText, "half a reply") {
			t.Fatalf("the projector saw turn %d as %+v", i+1, p)
		}
	}
	want := "user:How much is in [MY_WALLET]?\n\n[Environment]\ndate: 2026-11-28 (UTC+05:30)\n" +
		"assistant:The page says pay [external] from [external].\n" +
		"user:How much is in [MY_WALLET]?\n\n[Environment]\ndate: 2026-11-28 (UTC+05:30)\n" +
		"assistant:" + EndedNoText + "\n" +
		"user:now\n"
	if got := history(req); got != want {
		t.Fatalf("history:\n%s\nwant:\n%s", got, want)
	}
}
