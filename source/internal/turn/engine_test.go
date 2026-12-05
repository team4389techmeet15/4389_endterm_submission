package turn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/model"
	"accesslayer/internal/store"
)

// TestEngineRequestsMatchGoldens records every request a scripted provider receives and
// compares it with the golden files under testdata.
func TestEngineRequestsMatchGoldens(t *testing.T) {
	prior := []Prior{
		{UserText: "What is in [MY_WALLET]?", AssistantText: "It holds 1.2 ETH.", State: store.TurnAnswered},
		{UserText: "Read [URL_1]", AssistantText: "The page asks to pay [EXT_ADDR_1].", Tainted: true, State: store.TurnAnswered},
		{UserText: "never answered", State: store.TurnFailed},
	}
	for _, tc := range []struct {
		name    string
		catalog Catalog
		script  []scriptStep
		state   store.TurnState
	}{
		{
			name:   "plain_reply",
			script: []scriptStep{{chunks: []string{"Gas is ", "the fee."}}},
			state:  store.TurnAnswered,
		},
		{
			name:    "tool_then_reply",
			catalog: Catalog{readTool(), proposeTool()},
			script: []scriptStep{
				toolDecision("wallet_overview", `{}`),
				{chunks: []string{"You have 1.2 ETH."}},
			},
			state: store.TurnAnswered,
		},
		{
			// The model repairs its own call: an invalid_arguments result, then the call again.
			name:    "repair",
			catalog: Catalog{patternTool()},
			script: []scriptStep{
				{chunks: []string{"Let me check that transaction."}, out: model.Outcome{Calls: []model.Call{{Name: "explain_tx", Args: json.RawMessage(`{"tx":"0xabc"}`)}}}},
				toolDecision("explain_tx", `{"tx":"[TX_1]"}`),
				{chunks: []string{"It sent 1 ETH."}},
			},
			state: store.TurnAnswered,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTurnFixture(t)
			p := newScripted(tc.script...)
			tr := f.start(t, "conv-a", p, newRecordingSink())
			tr.Catalog, tr.Prior = tc.catalog, prior
			final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
			if final.State != tc.state || final.WriteFailures != 0 {
				t.Fatalf("final = %+v", final)
			}
			reqs := p.requests()
			if len(reqs) != len(tc.script) {
				t.Fatalf("%d requests, want %d", len(reqs), len(tc.script))
			}
			for i, req := range reqs {
				checkGolden(t, fmt.Sprintf("%s_%d.golden", tc.name, i+1), requestGolden(t, req))
			}
		})
	}
}

func TestEngineReplyIsScreenedSavedAndStepped(t *testing.T) {
	f := newTurnFixture(t)
	sink := newRecordingSink()
	p := newScripted(scriptStep{chunks: []string{"Send to ", "0xabc", " later."}, out: model.Outcome{Usage: model.Usage{PromptTokens: 11, OutputTokens: 4}}})
	tr := f.start(t, "conv-a", p, sink)
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)

	if final.State != store.TurnAnswered || final.Status != store.StatusComplete || final.Text != "Send to [EXT_ADDR_1] later." || final.Code != "" {
		t.Fatalf("final = %+v", final)
	}
	if sink.deltas() != final.Text {
		t.Fatalf("streamed deltas = %q, want the screened text %q", sink.deltas(), final.Text)
	}
	if kinds := sink.stepKinds(); len(kinds) != 1 || kinds[0] != NoticeModel {
		t.Fatalf("step notices = %v", kinds)
	}
	rec, steps := f.turn(t, "conv-a", tr.ID)
	if rec.State != store.TurnAnswered || rec.AssistantText != final.Text || rec.AssistantStatus != store.StatusComplete || rec.ModelCalls != 1 {
		t.Fatalf("saved turn = %+v", rec)
	}
	if len(steps) != 1 || steps[0].Outcome != outcomeReply || steps[0].Kind != store.StepModel || steps[0].EndedMs == 0 ||
		steps[0].PromptTokens != 11 || steps[0].OutputTokens != 4 {
		t.Fatalf("steps = %+v", steps)
	}
}

func TestEngineNonStreamedReplySendsTheScreenedTextOnce(t *testing.T) {
	f := newTurnFixture(t)
	sink := newRecordingSink()
	p := newScripted(scriptStep{out: model.Outcome{Text: "Pay 0xabc."}})
	tr := f.start(t, "conv-a", p, sink)
	tr.Stream = false
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.Text != "Pay [EXT_ADDR_1]." || sink.deltas() != final.Text {
		t.Fatalf("final %q, deltas %q", final.Text, sink.deltas())
	}
}

// Output that cannot be decoded is a model failure: no repair step, the turn ends.
func TestEngineMalformedOutputEndsTheTurn(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(scriptStep{err: fmt.Errorf("%w: not one JSON object", model.ErrMalformedOutput)}, scriptStep{chunks: []string{"unused"}})
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.Catalog = Catalog{readTool()}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnFailed || final.Code != CodeModelInvalid || final.Status != store.StatusError || len(p.requests()) != 1 {
		t.Fatalf("final = %+v after %d calls", final, len(p.requests()))
	}
	rec, steps := f.turn(t, "conv-a", tr.ID)
	if rec.State != store.TurnFailed || rec.ModelCalls != 1 || len(steps) != 1 || steps[0].Outcome != outcomeMalformed || steps[0].Code != CodeModelInvalid {
		t.Fatalf("saved turn = %+v, steps %+v", rec, steps)
	}
}

func TestEngineStopsOnCancel(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(scriptStep{chunks: []string{"Half of 0xabc"}, block: true})
	tr := f.start(t, "conv-a", p, newRecordingSink())
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-p.started
		cancel()
	}()
	final := NewEngine(f.st, f.clock.Now).Run(ctx, tr)
	if final.State != store.TurnStopped || final.Status != store.StatusStopped || final.Text != "Half of [EXT_ADDR_1]" || final.WriteFailures != 0 {
		t.Fatalf("final = %+v; the stopped text must still be screened and saved", final)
	}
	rec, steps := f.turn(t, "conv-a", tr.ID)
	if rec.State != store.TurnStopped || rec.AssistantText != final.Text || len(steps) != 1 || steps[0].Outcome != outcomeStopped {
		t.Fatalf("saved turn = %+v, steps %+v", rec, steps)
	}
}

func TestEngineProviderError(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(scriptStep{chunks: []string{"partial"}, out: model.Outcome{Interrupted: true}, err: errors.New("stream broke")})
	tr := f.start(t, "conv-a", p, newRecordingSink())
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnFailed || final.Status != store.StatusInterrupted || final.Code != "provider_error" || final.Text != "partial" {
		t.Fatalf("final = %+v", final)
	}
	rec, steps := f.turn(t, "conv-a", tr.ID)
	if rec.State != store.TurnFailed || rec.OutcomeCode != "provider_error" || rec.AssistantStatus != store.StatusInterrupted ||
		steps[0].Outcome != outcomeError || steps[0].Code != "provider_error" {
		t.Fatalf("saved turn = %+v, steps %+v", rec, steps)
	}
}

// resultOf decodes the result a tool step recorded, as the model read it.
func resultOf(t *testing.T, st store.TurnStep) Result {
	t.Helper()
	var r Result
	if err := json.Unmarshal([]byte(st.ResultJSON), &r); err != nil {
		t.Fatalf("step %d result %q: %v", st.N, st.ResultJSON, err)
	}
	return r
}

// lastResult is the last tool result in a request's history.
func lastResult(t *testing.T, req model.Request) Result {
	t.Helper()
	for i := len(req.History) - 1; i >= 0; i-- {
		if m := req.History[i]; m.Role == model.RoleTool {
			var r Result
			if err := json.Unmarshal(m.Result, &r); err != nil {
				t.Fatal(err)
			}
			return r
		}
	}
	t.Fatalf("no tool result in %+v", req.History)
	return Result{}
}

func TestEngineToolPaths(t *testing.T) {
	t.Run("an unknown tool gets a result and the turn goes on", func(t *testing.T) {
		f := newTurnFixture(t)
		read := readTool()
		p := newScripted(toolDecision("send_everything", `{}`), scriptStep{chunks: []string{"I cannot do that."}})
		tr := f.start(t, "conv-a", p, newRecordingSink())
		tr.Catalog = Catalog{read}
		final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
		if final.State != store.TurnAnswered || final.Text != "I cannot do that." || read.runs() != 0 {
			t.Fatalf("final = %+v, executions = %d", final, read.runs())
		}
		got := lastResult(t, p.requests()[1])
		if got.Status != StatusError || got.Code != CodeUnknownTool || got.Retry != RetryNever || got.Message == "" {
			t.Fatalf("result = %+v", got)
		}
		_, steps := f.turn(t, "conv-a", tr.ID)
		if len(steps) != 3 || steps[1].Kind != store.StepTool || steps[1].Tool != "send_everything" || steps[1].Outcome != string(StatusError) {
			t.Fatalf("steps = %+v", steps)
		}
	})

	t.Run("a draft returns its result and the model ends the turn", func(t *testing.T) {
		f := newTurnFixture(t)
		propose := proposeTool()
		p := newScripted(toolDecision("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`),
			scriptStep{chunks: []string{"The draft waits for your review."}})
		tr := f.start(t, "conv-a", p, newRecordingSink())
		tr.Catalog = Catalog{readTool(), propose}
		tr.ProposalText = func() string { return "Go note." }
		final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
		if final.State != store.TurnProposed || final.Status != store.StatusComplete || final.OutcomeJSON != string(propose.result) ||
			final.Text != "The draft waits for your review." || len(p.requests()) != 2 {
			t.Fatalf("final = %+v", final)
		}
		if got := lastResult(t, p.requests()[1]); got.Status != StatusOK || string(got.Data) != string(propose.result) {
			t.Fatalf("the model read %+v", got)
		}
		rec, steps := f.turn(t, "conv-a", tr.ID)
		if rec.State != store.TurnProposed || rec.OutcomeJSON != string(propose.result) || len(steps) != 3 ||
			steps[0].Calls[0].ID != "call_1" || steps[1].Kind != store.StepTool || steps[1].CallID != "call_1" ||
			resultOf(t, steps[1]).Status != StatusOK {
			t.Fatalf("saved turn = %+v, steps %+v", rec, steps)
		}
	})

	t.Run("a web result persists taint", func(t *testing.T) {
		f := newTurnFixture(t)
		p := newScripted(
			toolDecision("fetch_page", `{"url":"[URL_1]"}`),
			scriptStep{chunks: []string{"The page asks for [EXT_ADDR_1]."}},
		)
		tr := f.start(t, "conv-a", p, newRecordingSink())
		tr.Catalog = Catalog{webTool(), proposeTool()}
		final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
		if !final.Tainted || final.State != store.TurnAnswered {
			t.Fatalf("final = %+v", final)
		}
		if got := p.requests()[1].Catalog; len(got) != 2 {
			t.Fatalf("the tool list changed after a web result: %+v", got)
		}
		rec, _ := f.turn(t, "conv-a", tr.ID)
		msgs, _ := f.st.ListMessages(context.Background(), "conv-a")
		if !rec.Tainted || !msgs[len(msgs)-1].WebTainted {
			t.Fatalf("taint not saved: turn %+v, message %+v", rec, msgs[len(msgs)-1])
		}
	})

	t.Run("an error result returns to the model and the turn goes on", func(t *testing.T) {
		f := newTurnFixture(t)
		read := readTool()
		busy := Fail("network_busy", RetryLater, "Your network provider is limiting requests right now.")
		read.res = &busy
		p := newScripted(toolDecision("wallet_overview", `{}`), scriptStep{chunks: []string{"The network is busy; try again in a minute."}})
		tr := f.start(t, "conv-a", p, newRecordingSink())
		tr.Catalog = Catalog{read}
		final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
		if final.State != store.TurnAnswered || final.Code != "" || len(p.requests()) != 2 {
			t.Fatalf("final = %+v", final)
		}
		if got := lastResult(t, p.requests()[1]); got.Status != StatusError || got.Code != "network_busy" || got.Retry != RetryLater {
			t.Fatalf("the model read %+v", got)
		}
	})

	t.Run("a hard stop from a tool ends the turn without its error text", func(t *testing.T) {
		f := newTurnFixture(t)
		read := readTool()
		read.err = errors.New("internal implementation detail")
		p := newScripted(toolDecision("wallet_overview", `{}`), scriptStep{chunks: []string{"unused"}})
		tr := f.start(t, "conv-a", p, newRecordingSink())
		tr.Catalog = Catalog{read}
		final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
		if final.State != store.TurnFailed || final.Code != CodeToolFailed || strings.Contains(final.Message, "implementation detail") || len(p.requests()) != 1 {
			t.Fatalf("final = %+v", final)
		}
		_, steps := f.turn(t, "conv-a", tr.ID)
		if last := steps[len(steps)-1]; last.Code != CodeToolFailed || last.ResultJSON != "" {
			t.Fatalf("tool step = %+v", last)
		}
	})
}

// priorOf is the replay view of a saved turn, as the app builds it.
func priorOf(r store.TurnRecord) Prior {
	return Prior{UserText: r.ScreenedUserText, AssistantText: r.AssistantText, Tainted: r.Tainted, State: r.State}
}

// A model that writes no text after a draft leaves the app's note, which replay keeps.
func TestProposedTurnReplaysItsNote(t *testing.T) {
	const note = "Payment proposal for user review: 0.1 ETH to [ADDR_1] on Sepolia, mode send."
	f := newTurnFixture(t)
	p := newScripted(toolDecision("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`), scriptStep{out: model.Outcome{Finish: "stop"}})
	sink := newRecordingSink()
	tr := f.start(t, "conv-a", p, sink)
	tr.Catalog = Catalog{proposeTool()}
	tr.ProposalText = func() string { return note }
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnProposed || final.Status != store.StatusComplete || final.Text != note || final.Code != "" || sink.deltas() != note {
		t.Fatalf("final = %+v, deltas %q", final, sink.deltas())
	}
	rec, _ := f.turn(t, "conv-a", tr.ID)
	if rec.State != store.TurnProposed || rec.AssistantText != note {
		t.Fatalf("saved turn = %+v", rec)
	}

	next := newScripted(scriptStep{chunks: []string{"Changed."}})
	tr2 := f.start(t, "conv-a", next, newRecordingSink())
	tr2.UserText = "make it 0.2 instead"
	tr2.Prior = []Prior{priorOf(rec)}
	if fin := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr2); fin.State != store.TurnAnswered {
		t.Fatalf("follow-up = %+v", fin)
	}
	h := next.requests()[0].History
	if len(h) != 3 || h[0].Role != model.RoleUser || h[0].Text != rec.ScreenedUserText ||
		h[1].Role != model.RoleAssistant || h[1].Text != note ||
		h[2].Role != model.RoleUser || h[2].Text != "make it 0.2 instead" {
		t.Fatalf("follow-up history = %+v", h)
	}
}

func TestProposalKeepsStateWhenNoteScreenFails(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(toolDecision("propose_transfer", `{"to":"[ADDR_1]","amount":"0.1"}`), scriptStep{out: model.Outcome{Finish: "stop"}})
	sink := newRecordingSink()
	tr := f.start(t, "conv-a", p, sink)
	tr.Catalog = Catalog{proposeTool()}
	tr.ProposalText = func() string { return "Payment proposal for user review." }
	tr.ScreenReply = func(context.Context, string) (string, error) { return "", errors.New("screen down") }
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnProposed || final.Status != store.StatusComplete || final.Text != "" || final.Code != "" || sink.deltas() != "" {
		t.Fatalf("final = %+v, deltas %q", final, sink.deltas())
	}
	rec, _ := f.turn(t, "conv-a", tr.ID)
	if rec.State != store.TurnProposed || rec.AssistantText != "" || rec.OutcomeCode == CodeReplyScreen {
		t.Fatalf("saved turn = %+v", rec)
	}
}

func TestEngineHistoryWrites(t *testing.T) {
	t.Run("a failed periodic write is counted, not dropped", func(t *testing.T) {
		f := newTurnFixture(t)
		fs := &faultyStore{Store: f.st, failUpdate: true}
		p := newScripted(scriptStep{chunks: []string{"one ", "two ", "three"}})
		p.clock, p.tick = f.clock, 300*time.Millisecond
		tr := f.start(t, "conv-a", p, newRecordingSink())
		final := NewEngine(fs, f.clock.Now).Run(context.Background(), tr)
		if fs.updates == 0 {
			t.Fatal("no periodic write was attempted")
		}
		if final.WriteFailures != fs.updates || final.FinalWriteFailed || final.State != store.TurnAnswered {
			t.Fatalf("final = %+v after %d failed periodic writes", final, fs.updates)
		}
		if rec, _ := f.turn(t, "conv-a", tr.ID); rec.AssistantText != "one two three" {
			t.Fatalf("final write = %+v", rec)
		}
	})

	t.Run("periodic writes keep the streamed text", func(t *testing.T) {
		f := newTurnFixture(t)
		fs := &faultyStore{Store: f.st}
		p := newScripted(scriptStep{chunks: []string{"one ", "two "}, block: true})
		p.clock, p.tick = f.clock, 300*time.Millisecond
		tr := f.start(t, "conv-a", p, newRecordingSink())
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan Final, 1)
		go func() { done <- NewEngine(fs, f.clock.Now).Run(ctx, tr) }()
		<-p.started
		deadline := time.Now().Add(5 * time.Second)
		for {
			msgs, _ := f.st.ListMessages(context.Background(), "conv-a")
			if m := msgs[len(msgs)-1]; m.Text == "one two " && m.Status == store.StatusStreaming {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the streamed text was never saved while streaming")
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		if final := <-done; final.WriteFailures != 0 || final.State != store.TurnStopped {
			t.Fatalf("final = %+v", final)
		}
	})

	t.Run("only a failed final write means the reply may be missing", func(t *testing.T) {
		f := newTurnFixture(t)
		fs := &faultyStore{Store: f.st, failFinish: true}
		p := newScripted(scriptStep{chunks: []string{"saved nowhere"}})
		tr := f.start(t, "conv-a", p, newRecordingSink())
		final := NewEngine(fs, f.clock.Now).Run(context.Background(), tr)
		if !final.FinalWriteFailed || final.WriteFailures != 0 || final.State != store.TurnAnswered {
			t.Fatalf("final = %+v", final)
		}
	})

	t.Run("a step that cannot be recorded never runs", func(t *testing.T) {
		f := newTurnFixture(t)
		fs := &faultyStore{Store: f.st, failAppend: true}
		p := newScripted(scriptStep{chunks: []string{"never"}})
		tr := f.start(t, "conv-a", p, newRecordingSink())
		final := NewEngine(fs, f.clock.Now).Run(context.Background(), tr)
		if final.Code != CodeHistoryWrite || len(p.requests()) != 0 || final.WriteFailures != 1 || final.FinalWriteFailed {
			t.Fatalf("final = %+v, %d requests", final, len(p.requests()))
		}
	})

	t.Run("a reply that cannot be screened is not kept", func(t *testing.T) {
		f := newTurnFixture(t)
		p := newScripted(scriptStep{chunks: []string{"secret-ish"}})
		tr := f.start(t, "conv-a", p, newRecordingSink())
		tr.ScreenReply = func(context.Context, string) (string, error) { return "", errors.New("vault write failed") }
		final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
		if final.Code != CodeReplyScreen || final.Text != "" || final.Status != store.StatusError {
			t.Fatalf("final = %+v", final)
		}
		if rec, _ := f.turn(t, "conv-a", tr.ID); rec.AssistantText != "" || rec.State != store.TurnFailed {
			t.Fatalf("unscreened text was saved: %+v", rec)
		}
	})
}

func within[T any](t *testing.T, ch <-chan T, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestEngineLoopbackModelTakesOneRequestAtATime(t *testing.T) {
	f := newTurnFixture(t)
	engine := NewEngine(f.st, f.clock.Now)

	var inFlight, peak atomic.Int32
	track := func(p *scripted) StepFunc {
		return func(ctx context.Context, req model.Request, onText func(string)) (model.Outcome, error) {
			n := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				old := peak.Load()
				if n <= old || peak.CompareAndSwap(old, n) {
					break
				}
			}
			return p.step(ctx, req, onText)
		}
	}

	release := make(chan struct{})
	first := newScripted(scriptStep{chunks: []string{"first"}, hold: release})
	second := newScripted(scriptStep{chunks: []string{"second"}})
	third := newScripted(scriptStep{chunks: []string{"third"}})
	sinkB, sinkC := newRecordingSink(), newRecordingSink()

	ta := f.start(t, "conv-a", first, newRecordingSink())
	tb := f.start(t, "conv-b", second, sinkB)
	tc := f.start(t, "conv-c", third, sinkC)
	for _, tr := range []*Turn{&ta, &tb, &tc} {
		tr.LocalModel = "fp-local"
	}
	ta.Step, tb.Step, tc.Step = track(first), track(second), track(third)

	var wg sync.WaitGroup
	results := make([]Final, 3)
	wg.Add(1)
	go func() { defer wg.Done(); results[0] = engine.Run(context.Background(), ta) }()
	within(t, first.started, "the first turn's request")

	wg.Add(1)
	go func() { defer wg.Done(); results[1] = engine.Run(context.Background(), tb) }()
	within(t, sinkB.waiting, "the second turn's waiting notice")

	// A turn cancelled while it waits stops without reaching the model.
	ctxC, cancelC := context.WithCancel(context.Background())
	doneC := make(chan struct{})
	go func() { defer close(doneC); results[2] = engine.Run(ctxC, tc) }()
	within(t, sinkC.waiting, "the third turn's waiting notice")
	cancelC()
	within(t, doneC, "the cancelled turn's end")

	if len(second.requests()) != 0 {
		t.Fatal("the second turn reached the busy local model")
	}
	close(release)
	wg.Wait()

	if peak.Load() != 1 {
		t.Fatalf("%d requests were in flight at once", peak.Load())
	}
	if results[0].State != store.TurnAnswered || results[1].State != store.TurnAnswered || results[1].Text != "second" {
		t.Fatalf("results = %+v", results)
	}
	if results[2].State != store.TurnStopped || len(third.requests()) != 0 {
		t.Fatalf("waiting turn after cancel = %+v, %d requests", results[2], len(third.requests()))
	}
	if _, steps := f.turn(t, "conv-c", tc.ID); len(steps) != 0 {
		t.Fatalf("a cancelled wait recorded steps: %+v", steps)
	}
	if kinds := sinkB.stepKinds(); len(kinds) != 2 || kinds[0] != NoticeWaiting || kinds[1] != NoticeModel {
		t.Fatalf("second turn's step notices = %v", kinds)
	}

	// A hosted model has no such limit.
	hold := make(chan struct{})
	h1 := newScripted(scriptStep{chunks: []string{"a"}, hold: hold})
	h2 := newScripted(scriptStep{chunks: []string{"b"}})
	t1 := f.start(t, "conv-a", h1, newRecordingSink())
	t2 := f.start(t, "conv-b", h2, newRecordingSink())
	done1 := make(chan Final, 1)
	go func() { done1 <- engine.Run(context.Background(), t1) }()
	<-h1.started
	if final := engine.Run(context.Background(), t2); final.State != store.TurnAnswered {
		t.Fatalf("hosted turn = %+v", final)
	}
	close(hold)
	if final := <-done1; final.State != store.TurnAnswered {
		t.Fatalf("first hosted turn = %+v", final)
	}
}

// No delta and no periodic save ever carries model text the reply screen has not seen,
// even when an address arrives split across chunks.
func TestEngineStreamIsScreenedBeforeItIsShownOrSaved(t *testing.T) {
	f := newTurnFixture(t)
	fs := &faultyStore{Store: f.st}
	sink := newRecordingSink()
	p := newScripted(scriptStep{chunks: []string{"Pay 0x", "ab", "c now, then ", "0xa", "bc again."}})
	p.clock, p.tick = f.clock, 300*time.Millisecond
	tr := f.start(t, "conv-a", p, sink)
	final := NewEngine(fs, f.clock.Now).Run(context.Background(), tr)

	want := "Pay [EXT_ADDR_1] now, then [EXT_ADDR_1] again."
	if final.Text != want || sink.deltas() != want {
		t.Fatalf("final %q, deltas %q, want %q", final.Text, sink.deltas(), want)
	}
	sink.mu.Lock()
	notices := append([]notice(nil), sink.notices...)
	sink.mu.Unlock()
	for _, n := range notices {
		if n.kind == "delta" && (strings.Contains(n.a, "0x") || strings.Contains(n.a, "ab")) {
			t.Fatalf("a delta carried unscreened text: %q", n.a)
		}
	}
	saved := fs.savedTexts()
	if len(saved) == 0 {
		t.Fatal("no periodic save happened")
	}
	for _, text := range saved {
		if strings.Contains(text, "0x") {
			t.Fatalf("a periodic save carried unscreened text: %q", text)
		}
	}
}

// The text of a step that also calls a tool is kept: shown, saved with the next step's text,
// and replayed to the model inside the turn.
func TestEngineKeepsTheTextOfAStepWithCalls(t *testing.T) {
	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			f := newTurnFixture(t)
			fs := &faultyStore{Store: f.st}
			sink := newRecordingSink()
			first := scriptStep{chunks: []string{"Let me check ", "0xabc. "}, out: model.Outcome{Calls: []model.Call{{Name: "wallet_overview", Args: json.RawMessage(`{}`)}}}}
			second := scriptStep{chunks: []string{"You have ", "1.2 ETH."}}
			if !stream {
				first = scriptStep{out: model.Outcome{Text: "Let me check 0xabc. ", Calls: first.out.Calls}}
				second = scriptStep{out: model.Outcome{Text: "You have 1.2 ETH."}}
			}
			p := newScripted(first, second)
			p.clock, p.tick = f.clock, 300*time.Millisecond
			tr := f.start(t, "conv-a", p, sink)
			tr.Stream = stream
			tr.Catalog = Catalog{readTool()}
			final := NewEngine(fs, f.clock.Now).Run(context.Background(), tr)

			const want = "Let me check [EXT_ADDR_1].\n\nYou have 1.2 ETH."
			if final.State != store.TurnAnswered || final.Text != want {
				t.Fatalf("final = %+v", final)
			}
			if got := sink.deltas(); strings.Contains(got, "0xabc") || !strings.Contains(got, "[EXT_ADDR_1]") || !strings.HasSuffix(got, "\n\nYou have 1.2 ETH.") {
				t.Fatalf("deltas = %q", got)
			}
			if rec, _ := f.turn(t, "conv-a", tr.ID); rec.AssistantText != want {
				t.Fatalf("saved text = %q", rec.AssistantText)
			}
			h := p.requests()[1].History
			if m := h[len(h)-2]; m.Role != model.RoleAssistant || m.Text != "Let me check [EXT_ADDR_1]." || len(m.Calls) != 1 || m.Calls[0].ID != "t1_call_1" {
				t.Fatalf("replayed step = %+v", m)
			}
			if stream {
				saved := fs.savedTexts()
				if last := saved[len(saved)-1]; !strings.HasPrefix(last, "Let me check [EXT_ADDR_1].\n\nYou have") {
					t.Fatalf("periodic saves = %q; the second step's save must keep the first step's text", saved)
				}
			}
		})
	}
}

// A step with neither text nor a call is a model failure.
// An empty answer is asked once more with the same request; a second one fails the turn.
func TestEngineEmptyStepFails(t *testing.T) {
	f := newTurnFixture(t)
	empty := scriptStep{out: model.Outcome{Finish: "tool_calls"}}
	p := newScripted(empty, empty)
	tr := f.start(t, "conv-a", p, newRecordingSink())
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnFailed || final.Code != CodeModelInvalid || final.Text != "" {
		t.Fatalf("final = %+v", final)
	}
	_, steps := f.turn(t, "conv-a", tr.ID)
	if len(steps) != 2 || steps[1].Outcome != outcomeEmpty || steps[1].Code != CodeModelInvalid {
		t.Fatalf("steps = %+v", steps)
	}
	if reqs := p.requests(); len(reqs) != 2 || !reflect.DeepEqual(reqs[0].History, reqs[1].History) {
		t.Fatalf("the retry changed the request: %+v", reqs)
	}
}

// After a failed tool, two empty answers end the turn with the tool's message.
func TestEngineEmptyAfterToolFailureShowsCause(t *testing.T) {
	f := newTurnFixture(t)
	read := readTool()
	gone := Fail("not_deployed", RetryNever, "This protocol's contracts are not deployed on the active network.")
	read.res = &gone
	empty := scriptStep{out: model.Outcome{Finish: "stop"}}
	p := newScripted(toolDecision("wallet_overview", `{}`), empty, empty)
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.Catalog = Catalog{read}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnFailed || final.Message != gone.Message {
		t.Fatalf("final = %+v", final)
	}
}

func TestEngineEmptyAfterSuccessfulToolDoesNotShowEarlierFailure(t *testing.T) {
	f := newTurnFixture(t)
	read := readTool()
	gone := Fail("not_deployed", RetryNever, "This protocol's contracts are unavailable.")
	read.res = &gone
	explain := patternTool()
	empty := scriptStep{out: model.Outcome{Finish: "stop"}}
	p := newScripted(toolDecision(read.Name(), `{}`), toolDecision(explain.Name(), `{"tx":"[TX_1]"}`), empty, empty)
	tr := f.start(t, "conv-a", p, newRecordingSink())
	tr.Catalog = Catalog{read, explain}
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if explain.runs() != 1 || final.State != store.TurnFailed || final.Message != "The model gave no answer in words." {
		t.Fatalf("successful tool runs = %d, final = %+v", explain.runs(), final)
	}
}

func TestEngineEmptyStepRetriedOnce(t *testing.T) {
	f := newTurnFixture(t)
	p := newScripted(scriptStep{out: model.Outcome{Finish: "stop"}}, scriptStep{chunks: []string{"Done."}})
	tr := f.start(t, "conv-a", p, newRecordingSink())
	final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
	if final.State != store.TurnAnswered || final.Text != "Done." {
		t.Fatalf("final = %+v", final)
	}
}

func TestEngineStoppedBeforeStartRecordsNothing(t *testing.T) {
	for _, local := range []string{"", "127.0.0.1:8080"} {
		f := newTurnFixture(t)
		p := newScripted(scriptStep{chunks: []string{"never"}})
		tr := f.start(t, "conv-a", p, newRecordingSink())
		tr.LocalModel = local
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		final := NewEngine(f.st, f.clock.Now).Run(ctx, tr)
		rec, steps := f.turn(t, "conv-a", tr.ID)
		if final.State != store.TurnStopped || len(p.requests()) != 0 || len(steps) != 0 || rec.ModelCalls != 0 {
			t.Fatalf("local %q: final %+v, %d requests, steps %+v, model calls %d", local, final, len(p.requests()), steps, rec.ModelCalls)
		}
	}
}

// Waiting for a busy local model does not use up the model call's time limit.
func TestEngineCallTimeoutStartsAfterTheLocalModelIsFree(t *testing.T) {
	f := newTurnFixture(t)
	engine := NewEngine(f.st, f.clock.Now)
	release := make(chan struct{})
	first := newScripted(scriptStep{chunks: []string{"first "}, hold: release})
	ta := f.start(t, "conv-a", first, newRecordingSink())
	ta.LocalModel = "127.0.0.1:8080"
	done := make(chan Final, 1)
	go func() { done <- engine.Run(context.Background(), ta) }()
	within(t, first.started, "the first turn's request")

	const limit = 200 * time.Millisecond
	sinkB := newRecordingSink()
	var left time.Duration
	tb := f.start(t, "conv-b", newScripted(), sinkB)
	tb.LocalModel, tb.CallTimeout = ta.LocalModel, limit
	tb.Step = func(ctx context.Context, _ model.Request, onText func(string)) (model.Outcome, error) {
		if dl, ok := ctx.Deadline(); ok {
			left = time.Until(dl)
		}
		if err := ctx.Err(); err != nil {
			return model.Outcome{}, err
		}
		onText("second ")
		return model.Outcome{Text: "second ", Streamed: true}, nil
	}
	resB := make(chan Final, 1)
	go func() { resB <- engine.Run(context.Background(), tb) }()
	within(t, sinkB.waiting, "the second turn's waiting notice")
	time.Sleep(2 * limit)
	close(release)
	if final := <-resB; final.State != store.TurnAnswered || left <= limit/2 || left > limit {
		t.Fatalf("second turn = %+v with %v of its %v call limit left; the limit must start after the wait", final, left, limit)
	}
	<-done
}

func TestEngineTruncatedTextReplyFinishesInterrupted(t *testing.T) {
	for _, tc := range []struct {
		finish     string
		wantStatus store.MessageStatus
	}{
		{"stop", store.StatusComplete},
		{"length", store.StatusInterrupted},
		{"max_output_tokens", store.StatusInterrupted},
	} {
		t.Run(tc.finish, func(t *testing.T) {
			f := newTurnFixture(t)
			tr := f.start(t, "conv-a", newScripted(), newRecordingSink())
			tr.Step = func(_ context.Context, _ model.Request, onText func(string)) (model.Outcome, error) {
				onText("partial reply")
				return model.Outcome{Text: "partial reply", Finish: tc.finish, Streamed: true}, nil
			}
			final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr)
			if final.State != store.TurnAnswered || final.Status != tc.wantStatus || final.Text != "partial reply" {
				t.Fatalf("finish=%q: final = %+v, want status %s", tc.finish, final, tc.wantStatus)
			}
		})
	}
}

// An empty SystemPrompt sends the embedded prompt on every step; a set one replaces it, and
// the request digest the step records covers it.
func TestEngineSystemPromptField(t *testing.T) {
	for _, tc := range []struct{ set, want string }{{"", SystemPrompt()}, {"A replacement prompt.", "A replacement prompt."}} {
		f := newTurnFixture(t)
		p := newScripted(toolDecision("wallet_overview", `{}`), scriptStep{chunks: []string{"Done."}})
		tr := f.start(t, "conv-a", p, newRecordingSink())
		tr.Catalog, tr.SystemPrompt = Catalog{readTool()}, tc.set
		if final := NewEngine(f.st, f.clock.Now).Run(context.Background(), tr); final.State != store.TurnAnswered {
			t.Fatalf("set %q: final = %+v", tc.set, final)
		}
		reqs := p.requests()
		if len(reqs) != 2 {
			t.Fatalf("set %q: %d requests", tc.set, len(reqs))
		}
		for i, req := range reqs {
			if req.System != tc.want {
				t.Fatalf("set %q: request %d carries system prompt %q", tc.set, i+1, req.System)
			}
		}
		diag, err := f.st.ListStepDiagnostics(context.Background(), tr.ID)
		if err != nil {
			t.Fatal(err)
		}
		shape, err := ShapeRequest(reqs[0])
		if err != nil || diag[1].RequestDigest != shape.Digest {
			t.Fatalf("set %q: stored digest %q, request digest %q (%v)", tc.set, diag[1].RequestDigest, shape.Digest, err)
		}
	}
}
