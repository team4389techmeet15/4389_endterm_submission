package turn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/model"
	"accesslayer/internal/store"
)

// pageTool is a page read whose result carries a page handle and page text.
func pageTool() *fakeTool {
	return &fakeTool{
		name: "read_page", spec: Spec{Ingests: true},
		params:      json.RawMessage(`{"type":"object","properties":{"page":{"type":"string"},"offset":{"type":"integer"}},"required":["page"],"additionalProperties":false}`),
		result:      json.RawMessage(`{"page":"[PAGE_1]","section":"s2","offset":0,"next_offset":14,"text":"` + strings.Repeat("Long page text. ", 40) + `"}`),
		webEvidence: true,
	}
}

// cachePriors are n finished earlier turns with a question and an answer each.
func cachePriors(n int) []Prior {
	var out []Prior
	for i := 1; i <= n; i++ {
		out = append(out, Prior{TurnSeq: i, UserText: fmt.Sprintf("question %d", i), AssistantText: fmt.Sprintf("answer %d", i), State: store.TurnAnswered})
	}
	return out
}

// promptBytes is the prompt in the order a provider caches it (EncodeRequest).
func promptBytes(t *testing.T, req model.Request) []byte {
	t.Helper()
	b, err := EncodeRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// simulatedPrefixCache plays a provider with automatic prefix caching: a request reads from the cache
// the longest prefix it shares with the request before it, at 4 bytes per token.
func simulatedPrefixCache(t *testing.T, step StepFunc) StepFunc {
	var prev []byte
	return func(ctx context.Context, req model.Request, onText func(string)) (model.Outcome, error) {
		cur := promptBytes(t, req)
		n := 0
		for n < len(prev) && n < len(cur) && prev[n] == cur[n] {
			n++
		}
		prev = cur
		out, err := step(ctx, req, onText)
		cached := n / 4
		out.Usage.PromptTokens, out.Diag.CachedTokens = len(cur)/4, &cached
		return out, err
	}
}

// Every step sends the same system prompt and tool list, and a history that starts with every
// message of the step before it, byte for byte.
func TestRequestPrefixIsByteStableAcrossSteps(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(
		toolDecision("fetch_page", `{"url":"[URL_1]"}`),
		toolDecision("read_page", `{"page":"[PAGE_1]","offset":14}`),
		toolDecision("wallet_overview", `{}`),
		scriptStep{chunks: []string{"The page says gas is a fee."}},
	)
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.Catalog, tr.Prior, tr.Environment = Catalog{readTool(), webTool(), pageTool()}, cachePriors(3), "[Environment]\nnetwork: sepolia"
	tr.CacheKey = "verity-test"
	if final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr); final.State != store.TurnAnswered {
		t.Fatalf("final = %+v", final)
	}
	reqs := p.requests()
	if len(reqs) != 4 {
		t.Fatalf("%d requests", len(reqs))
	}
	for k := 1; k < len(reqs); k++ {
		before, after := promptBytes(t, reqs[k-1]), promptBytes(t, reqs[k])
		if !strings.HasPrefix(string(after), string(before)) {
			t.Fatalf("step %d prompt does not start with step %d prompt", k+1, k)
		}
		if reqs[k].PriorMessages != 6 || reqs[k].CacheKey != "verity-test" {
			t.Fatalf("step %d prior messages %d, key %q", k+1, reqs[k].PriorMessages, reqs[k].CacheKey)
		}
	}
	checkGolden(t, "prefix_steps_4.golden", requestGolden(t, reqs[3]))
}

// The step diagnostics keep the provider's cached-token count, and with a prefix-caching
// provider the steps after the first read most of their prompt from the cache.
func TestTraceShowsCacheHitsFromStepTwo(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(
		toolDecision("fetch_page", `{"url":"[URL_1]"}`),
		toolDecision("read_page", `{"page":"[PAGE_1]","offset":14}`),
		scriptStep{chunks: []string{"Done."}},
	)
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.Catalog, tr.Prior = Catalog{webTool(), pageTool()}, cachePriors(2)
	tr.Step = simulatedPrefixCache(t, p.step)
	if final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr); final.State != store.TurnAnswered {
		t.Fatalf("final = %+v", final)
	}
	_, steps := f.turn(t, "conv-a", tr.ID)
	diags, err := f.st.ListStepDiagnostics(context.Background(), tr.ID)
	if err != nil {
		t.Fatal(err)
	}
	var models []store.TurnStep
	for _, st := range steps {
		if st.Kind == store.StepModel {
			models = append(models, st)
		}
	}
	if len(models) != 3 {
		t.Fatalf("model steps %+v", models)
	}
	for i, st := range models {
		d, ok := diags[st.N]
		if !ok || d.CacheReadTokens == nil {
			t.Fatalf("step %d has no cache count: %+v", st.N, d)
		}
		cached := *d.CacheReadTokens
		if i == 0 && cached != 0 || i > 0 && cached*100 < st.PromptTokens*60 {
			t.Fatalf("step %d read %d of %d prompt tokens from the cache", st.N, cached, st.PromptTokens)
		}
	}
}

// A context-length refusal is retried once with the history compacted: earlier tool results
// become stubs that keep their page handle, and droppable earlier turns are left out.
func TestContextLengthRefusalRetriesOnceCompacted(t *testing.T) {
	f := newTurnFixture(t)
	refusal := &model.ContextLengthError{Window: 8192, PromptTokens: 9000, Err: errors.New("provider says too long")}
	p := newScripted(
		toolDecision("read_page", `{"page":"[PAGE_1]"}`),
		toolDecision("read_page", `{"page":"[PAGE_1]","offset":14}`),
		scriptStep{err: refusal},
		scriptStep{chunks: []string{"The answer is on the page."}},
	)
	tr := f.start(t, "conv-a", p, newRecordingSink())
	prior := cachePriors(4)
	prior[1].State = store.TurnProposed
	tr.Catalog, tr.Prior = Catalog{pageTool()}, prior
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || final.ContextWindow != 8192 || final.Text == "" {
		t.Fatalf("final = %+v", final)
	}
	reqs := p.requests()
	if len(reqs) != 4 {
		t.Fatalf("%d requests", len(reqs))
	}
	var users, results []string
	for _, m := range reqs[3].History {
		switch m.Role {
		case model.RoleUser:
			users = append(users, m.Text)
		case model.RoleTool:
			results = append(results, string(m.Result))
		}
	}
	// The proposed turn stays; the other earlier turns are dropped with one note.
	if len(users) != 2 || !strings.HasPrefix(users[0], "[Context note: 3 earlier turns") || !strings.HasSuffix(users[0], "question 2") {
		t.Fatalf("retry user messages %q", users)
	}
	if len(results) != 2 || !strings.Contains(results[0], `"compacted":true`) || !strings.Contains(results[0], `"page":"[PAGE_1]"`) ||
		strings.Contains(results[0], "Long page text") || !strings.Contains(results[1], "Long page text") {
		t.Fatalf("retry results %q", results)
	}
	// Stored steps keep the full results.
	_, steps := f.turn(t, "conv-a", tr.ID)
	for _, st := range steps {
		if st.Kind == store.StepTool && !strings.Contains(st.ResultJSON, "Long page text") {
			t.Fatalf("stored result was rewritten: %s", st.ResultJSON)
		}
	}
}

// A second refusal ends the turn with a fixed message, never the provider's error, and a
// refusal with nothing to compact ends it at once.
func TestContextLengthRefusalEndsWithAFixedMessage(t *testing.T) {
	f := newTurnFixture(t)
	refusal := &model.ContextLengthError{Err: errors.New("raw provider text with a prompt quote")}
	p := newScripted(scriptStep{err: refusal}, scriptStep{err: refusal})
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.Prior = cachePriors(2)
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnFailed || final.Code != CodeContextFull || final.Message != contextFullMessage ||
		strings.Contains(final.Message+final.Text, "raw provider") || len(p.requests()) != 2 {
		t.Fatalf("final = %+v after %d requests", final, len(p.requests()))
	}
	p = newScripted(scriptStep{err: refusal})
	tr = f.start(t, "conv-b", p, newRecordingSink())
	if final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr); final.Code != CodeContextFull || len(p.requests()) != 1 {
		t.Fatalf("nothing to compact: final = %+v after %d requests", final, len(p.requests()))
	}
}

// A refusal after a step the provider took gets its own retry.
func TestContextLengthRetryResetsAfterAStep(t *testing.T) {
	f := newTurnFixture(t)
	refusal := &model.ContextLengthError{Err: errors.New("too long")}
	p := newScripted(
		toolDecision("read_page", `{"page":"[PAGE_1]"}`),
		scriptStep{err: refusal},
		toolDecision("read_page", `{"page":"[PAGE_1]","offset":14}`),
		toolDecision("read_page", `{"page":"[PAGE_1]","offset":28}`),
		scriptStep{err: refusal},
		scriptStep{chunks: []string{"Done."}},
	)
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.Catalog, tr.Prior = Catalog{pageTool()}, cachePriors(2)
	if final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr); final.State != store.TurnAnswered || len(p.requests()) != 6 {
		t.Fatalf("final = %+v after %d requests", final, len(p.requests()))
	}
}

// A reported prompt near the provider's window compacts the next request once in the turn,
// and later requests extend the compacted one, even while the prompt stays near the window.
func TestNearWindowPromptCompactsOnceThenStaysAppendOnly(t *testing.T) {
	f := newTurnFixture(t)
	near := toolDecision("read_page", `{"page":"[PAGE_1]"}`)
	near.out.Usage.PromptTokens = 900
	stillNear := toolDecision("read_page", `{"page":"[PAGE_1]","offset":14}`)
	stillNear.out.Usage.PromptTokens = 950
	p := newScripted(near, stillNear, scriptStep{chunks: []string{"Done."}})
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.Catalog, tr.Prior, tr.ContextWindow = Catalog{pageTool()}, cachePriors(4), 1000
	if final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr); final.State != store.TurnAnswered || final.ContextWindow != 1000 {
		t.Fatalf("final = %+v", final)
	}
	reqs := p.requests()
	if reqs[0].PriorMessages != 8 || reqs[1].PriorMessages != 4 || reqs[2].PriorMessages != 4 {
		t.Fatalf("prior messages %d %d %d", reqs[0].PriorMessages, reqs[1].PriorMessages, reqs[2].PriorMessages)
	}
	if last := reqs[1].History[len(reqs[1].History)-1]; !strings.Contains(string(last.Result), "Long page text") {
		t.Fatalf("unread result was stubbed: %s", last.Result)
	}
	if !strings.HasPrefix(string(promptBytes(t, reqs[2])), string(promptBytes(t, reqs[1]))) {
		t.Fatal("the request after a compaction does not extend the compacted request")
	}
}

// An earlier turn that replays only its final text has no result to stub, so a refusal with
// nothing else to compact ends the turn instead of sending the same request again.
func TestContextLengthRefusalWithOnlyTextPriorsIsNotRetried(t *testing.T) {
	f := newTurnFixture(t)
	refusal := &model.ContextLengthError{Err: errors.New("too long")}
	p := newScripted(scriptStep{err: refusal}, scriptStep{chunks: []string{"unused"}})
	tr := f.start(t, "conv-a", p, newRecordingSink())
	prior := cachePriors(1)
	prior[0].State, prior[0].Tainted = store.TurnProposed, true
	prior[0].Steps = []store.TurnStep{
		{N: 1, Kind: store.StepModel, Calls: []store.StepCall{{ID: "call_1", Name: "read_page", Args: json.RawMessage(`{}`)}}},
		{N: 2, Kind: store.StepTool, CallID: "call_1", ResultJSON: `{"status":"ok","data":{"page":"[PAGE_1]","text":"old page words"}}`},
	}
	tr.Prior = prior
	if final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr); final.Code != CodeContextFull || len(p.requests()) != 1 {
		t.Fatalf("final = %+v after %d requests", final, len(p.requests()))
	}
}

func TestCompactionNeverDropsTheProposalOrPendingQuestion(t *testing.T) {
	prior := cachePriors(6)
	prior[1].State, prior[3].State, prior[4].State = store.TurnProposed, store.TurnAwaitingUser, store.TurnProposed
	var c compaction
	c.advance(nil, prior, true)
	kept, cur := c.apply(prior, Current{UserText: "now"})
	var texts []string
	for _, p := range kept {
		texts = append(texts, p.AssistantText)
	}
	if fmt.Sprint(texts) != "[answer 4 answer 5]" || cur.UserText != "now" || !strings.HasPrefix(kept[0].UserText, "[Context note: 4 earlier turns") {
		t.Fatalf("kept %v, current %q", texts, cur.UserText)
	}
	var none compaction
	none.advance(nil, cachePriors(2), true)
	kept, cur = none.apply(cachePriors(2), Current{UserText: "now"})
	if len(kept) != 0 || !strings.HasSuffix(cur.UserText, "\n\nnow") {
		t.Fatalf("kept %d, current %q", len(kept), cur.UserText)
	}
	if none.advance(nil, cachePriors(2), true) {
		t.Fatal("a compaction with nothing left to compact changed the view")
	}
}

// Earlier turns replay their tool results; a compaction stubs them too.
func TestCompactionStubsEarlierTurnResults(t *testing.T) {
	prior := cachePriors(1)
	prior[0].Steps = []store.TurnStep{
		{N: 1, Kind: store.StepModel, Calls: []store.StepCall{{ID: "call_1", Name: "read_page", Args: json.RawMessage(`{}`)}}},
		{N: 2, Kind: store.StepTool, CallID: "call_1", ResultJSON: `{"status":"ok","data":{"page":"[PAGE_1]","text":"old page words"}}`},
	}
	var c compaction
	if !c.advance(nil, prior, false) {
		t.Fatal("a prior with a tool result was not compacted")
	}
	kept, _ := c.apply(prior, Current{UserText: "now"})
	if len(kept) != 0 {
		// One droppable prior: the older half rounds up, so it is dropped.
		t.Fatalf("kept %+v", kept)
	}
	two := append(cachePriors(1), prior[0])
	two[1].TurnSeq = 2
	var c2 compaction
	c2.advance(nil, two, false)
	kept, _ = c2.apply(two, Current{UserText: "now"})
	if len(kept) != 1 || strings.Contains(kept[0].Steps[1].ResultJSON, "old page words") || prior[0].Steps[1].ResultJSON == kept[0].Steps[1].ResultJSON {
		t.Fatalf("kept %+v", kept)
	}
}

func TestStubKeepsHandlesAndPositionsOnly(t *testing.T) {
	stub := stubResult(`{"status":"ok","data":{"page":"[PAGE_2]","section":"s3","offset":12,"next_offset":30,"text":"page words","title":"T"}}`)
	var res Result
	if err := json.Unmarshal([]byte(stub), &res); err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusOK || res.Message != compactedMessage ||
		string(res.Data) != `{"compacted":true,"next_offset":30,"offset":12,"page":"[PAGE_2]","section":"s3"}` {
		t.Fatalf("stub %s", stub)
	}
}

// The window a refusal states reaches the turn's tools before the retry (OnContextWindow), so
// they can size what they return to it.
func TestARefusalTellsTheToolsTheWindow(t *testing.T) {
	f := newTurnFixture(t)
	refusal := &model.ContextLengthError{Window: 8192, PromptTokens: 9000, Err: errors.New("provider says too long")}
	var seen []int
	page := pageTool()
	p := newScripted(
		toolDecision("read_page", `{"page":"[PAGE_1]"}`),
		toolDecision("read_page", `{"page":"[PAGE_1]","offset":14}`),
		scriptStep{err: refusal},
		scriptStep{chunks: []string{"Done."}},
	)
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.Catalog = Catalog{page}
	tr.OnContextWindow = func(w int) { seen = append(seen, w) }
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || len(seen) != 1 || seen[0] != 8192 {
		t.Fatalf("final = %+v, windows seen %v", final, seen)
	}
}

// A conversation's compaction carries into its next turn: the next turn's first request starts
// from the compacted view the last turn ended with, so it extends the cached compacted prefix
// instead of replaying every earlier turn and compacting again.
func TestCompactionCarriesIntoTheNextTurn(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(scriptStep{chunks: []string{"Done."}})
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.Prior, tr.ContextWindow = cachePriors(4), 1000
	tr.Compaction = CompactionState{Dropped: []int{1, 2}, StubPriors: true}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || !final.Compaction.Equal(CompactionState{Dropped: []int{1, 2}, StubPriors: true}) {
		t.Fatalf("final = %+v", final)
	}
	first := p.requests()[0]
	if first.PriorMessages != 4 || !strings.HasPrefix(first.History[0].Text, "[Context note: 2 earlier turns") ||
		!strings.Contains(first.History[0].Text, "question 3") {
		t.Fatalf("first request of the next turn = %+v", first.History)
	}
	// A turn with no carried state replays everything and reports none.
	f2 := newTurnFixture(t)
	p2 := newScripted(scriptStep{chunks: []string{"Done."}})
	tr2 := f2.start(t, "conv-a", p2, newRecordingSink())
	tr2.Prior = cachePriors(4)
	if final := NewEngine(f2.st, f2.clock.Now).Run(context.Background(), tr2); !final.Compaction.IsZero() || p2.requests()[0].PriorMessages != 8 {
		t.Fatalf("uncompacted turn: final %+v, %d prior messages", final, p2.requests()[0].PriorMessages)
	}
	if got := (CompactionState{Dropped: []int{1}}).Merge(CompactionState{Dropped: []int{3}, StubPriors: true}); !got.Equal(CompactionState{Dropped: []int{1, 3}, StubPriors: true}) {
		t.Fatalf("merge = %+v", got)
	}
}

// Near the window a turn compacts again only after a prompt fell back below it, so a turn
// that keeps reading can stay within its window without compacting on every step.
func TestNearWindowCompactsAgainAfterFallingBelow(t *testing.T) {
	f := newTurnFixture(t)
	step := func(tokens int, args string) scriptStep {
		s := toolDecision("read_page", args)
		s.out.Usage.PromptTokens = tokens
		return s
	}
	p := newScripted(
		step(900, `{"page":"[PAGE_1]"}`),             // near: compact before request 2
		step(700, `{"page":"[PAGE_1]","offset":7}`),  // below: armed again
		step(910, `{"page":"[PAGE_1]","offset":14}`), // near again: compact before request 4
		step(920, `{"page":"[PAGE_1]","offset":21}`), // still near: no compaction
		scriptStep{chunks: []string{"Done."}},
	)
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.Catalog, tr.Prior, tr.ContextWindow = Catalog{pageTool()}, cachePriors(6), 1000
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered {
		t.Fatalf("final = %+v", final)
	}
	reqs := p.requests()
	extends := func(a, b int) bool {
		return strings.HasPrefix(string(promptBytes(t, reqs[b])), string(promptBytes(t, reqs[a])))
	}
	// Request 2 follows the first compaction (older turns dropped), request 3 extends it,
	// request 4 follows the second compaction (more turns dropped, read results stubbed),
	// and request 5 extends request 4.
	pm := func(i int) int { return reqs[i].PriorMessages }
	if !(pm(1) < pm(0) && pm(2) == pm(1) && extends(1, 2) && pm(3) < pm(2) && extends(3, 4)) {
		t.Fatalf("prior messages %d %d %d %d %d; 3 extends 2: %v; 5 extends 4: %v", pm(0), pm(1), pm(2), pm(3), pm(4), extends(1, 2), extends(3, 4))
	}
	if !strings.Contains(string(promptBytes(t, reqs[3])), `"compacted":true`) {
		t.Fatal("the second compaction stubbed no read result")
	}
}

// Dropped earlier turns keep the app events they carried, such as a confirmed payment.
func TestDroppedTurnsKeepTheirEvents(t *testing.T) {
	prior := cachePriors(4)
	prior[0].Events = []string{"[EVENT] Payment D1 confirmed.[/EVENT]"}
	prior[1].Events = []string{"[EVENT] Payment D2 reverted.[/EVENT]"}
	c := compaction{count: 1, dropped: []int{1, 2}}
	view, cur := c.apply(prior, Current{UserText: "now"})
	if len(view) != 2 || len(view[0].Events) != 2 || view[0].Events[0] != prior[0].Events[0] || view[0].Events[1] != prior[1].Events[0] {
		t.Fatalf("view = %+v", view)
	}
	view, cur = (compaction{count: 1, dropped: []int{1, 2, 3, 4}}).apply(prior, Current{UserText: "now"})
	if len(view) != 0 || len(cur.Events) != 2 || !strings.HasPrefix(cur.UserText, "[Context note: 4 earlier turns") {
		t.Fatalf("all dropped: view %+v, cur %+v", view, cur)
	}
}

// A dropped turn stays dropped when a newer proposed turn makes an older proposed turn
// droppable: the same turns are left out, so nothing grows back and the prefix holds.
func TestDroppedTurnsStayDroppedWhenTheKeptTurnMoves(t *testing.T) {
	prior := cachePriors(3) // T1, T2, T3
	prior[0].State = store.TurnProposed
	var c compaction
	if !c.advance(nil, prior, false) {
		t.Fatal("first compaction did not change the view")
	}
	if !slices.Equal(c.dropped, []int{2}) {
		t.Fatalf("turn A dropped %v, want [2]", c.dropped)
	}
	carried := compactionFrom(c.state())
	prior = append(prior, Prior{TurnSeq: 4, UserText: "question 4", AssistantText: "answer 4", State: store.TurnProposed})
	view, _ := carried.apply(prior, Current{UserText: "now"})
	var seqs []int
	for _, p := range view {
		seqs = append(seqs, p.TurnSeq)
	}
	if !slices.Equal(seqs, []int{1, 3, 4}) {
		t.Fatalf("turn B replays %v, want [1 3 4]: T2 must stay dropped and T1 must stay", seqs)
	}
}

// Compaction preserves short ask_user results (clicked answer, typed pointer, and decline)
// intact so the answer turn always reads the user's choice even when prior turns are stubbed.
func TestCompactionPreservesAskUserAnswers(t *testing.T) {
	clicked := `{"status":"ok","data":{"answer":"[CONTACT_2]"}}`
	typed := `{"status":"ok","data":{"answer_in":"next_user_message"}}`
	declined := `{"status":"declined","code":"user_declined","message":"The user closed the question without answering."}`
	large := `{"status":"ok","data":{"page":"[PAGE_1]","text":"very long page text"}}`

	prior := []Prior{
		{
			TurnSeq: 1, UserText: "read page", State: store.TurnAnswered,
			Steps: []store.TurnStep{
				{N: 1, Kind: store.StepModel, Calls: []store.StepCall{{ID: "call_1", Name: "read_page", Args: json.RawMessage(`{"page":"[PAGE_1]"}`)}}},
				{N: 2, Kind: store.StepTool, Tool: "read_page", CallID: "call_1", ResultJSON: large},
			},
		},
		{
			TurnSeq: 2, UserText: "pay bob", State: store.TurnAwaitingUser,
			Steps: []store.TurnStep{
				{N: 1, Kind: store.StepModel, Calls: []store.StepCall{{ID: "call_1", Name: "ask_user", Args: json.RawMessage(`{"kind":"choice"}`)}}},
				{N: 2, Kind: store.StepTool, Tool: "ask_user", CallID: "call_1", ResultJSON: clicked},
			},
		},
	}
	c := compactionFrom(CompactionState{StubPriors: true})
	view, _ := c.apply(prior, Current{TurnSeq: 3})
	if len(view) != 2 {
		t.Fatalf("kept %d priors, want 2", len(view))
	}
	if got := view[0].Steps[1].ResultJSON; !strings.Contains(got, `"compacted":true`) || strings.Contains(got, "very long") {
		t.Fatalf("large page result was not stubbed: %s", got)
	}
	if got := view[1].Steps[1].ResultJSON; got != clicked {
		t.Fatalf("ask_user clicked answer was mangled by compaction:\ngot  %s\nwant %s", got, clicked)
	}
	if got := stubResult(typed); got != typed {
		t.Fatalf("ask_user typed pointer was mangled: %s", got)
	}
	if got := stubResult(declined); got != declined {
		t.Fatalf("ask_user decline was mangled: %s", got)
	}
	// A non-ask_user result that happens to include an "answer" key alongside other data is still compacted.
	extra := `{"status":"ok","data":{"answer":"x","body":"very long payload"}}`
	if got := stubResult(extra); !strings.Contains(got, `"compacted":true`) || strings.Contains(got, "very long payload") {
		t.Fatalf("multi-key result with answer key should compact: %s", got)
	}
	// If the only prior tool result is an ask_user answer, priorResults reports nothing left to stub.
	if priorResults(prior[1:]) {
		t.Fatal("priorResults returned true when only preserved ask_user answers existed")
	}
	// If all current-turn tool steps are preserved (no-op stub), advance returns false instead
	// of triggering a wasted identical retry.
	var noOp compaction
	onlyDeclined := []store.TurnStep{
		{N: 1, Kind: store.StepModel, Calls: []store.StepCall{{ID: "call_1", Name: "ask_user", Args: json.RawMessage(`{}`)}}},
		{N: 2, Kind: store.StepTool, Tool: "ask_user", CallID: "call_1", ResultJSON: declined},
		{N: 3, Kind: store.StepModel, Calls: []store.StepCall{{ID: "call_2", Name: "ask_user", Args: json.RawMessage(`{}`)}}},
		{N: 4, Kind: store.StepTool, Tool: "ask_user", CallID: "call_2", ResultJSON: declined},
	}
	if noOp.advance(onlyDeclined, nil, true) {
		t.Fatal("advance returned true when all tool results were preserved and nothing compacted")
	}
}
