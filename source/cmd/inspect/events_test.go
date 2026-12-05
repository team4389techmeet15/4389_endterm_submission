package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/observe/replay"
	"accesslayer/internal/observe/report"
	"accesslayer/internal/turntrace"
)

// Replay rebuilds every request of a conversation whose turns carry app events, ask a
// question and answer it, and follow up on a reverted and a confirmed payment. Each recorded
// digest, byte count, policy answer and prefix reproduces.
func TestReplayReproducesTurnsWithEventsAndQuestions(t *testing.T) {
	r, code := replayJSON(t, "replay", "--conversation", id("conv_", "ev"), "--db", fixtures.events)
	turns := eventTurns()
	if code != exitOK || r.Summary != (replay.Summary{Turns: len(turns), Passed: len(turns)}) {
		t.Fatalf("exit %d, summary %+v, turns %+v", code, r.Summary, r.Turns)
	}
	var policy int
	for i, tr := range r.Turns {
		policy += tr.Checks.Policy
		if tr.TurnID != id("turn_", turns[i].name) || tr.Checks.Projection == 0 || i > 0 && tr.Checks.Prefix == 0 {
			t.Errorf("turn %s: %+v", turns[i].name, tr)
		}
	}
	if policy < 6 {
		t.Fatalf("%d policy checks, fewer than the calls that reached Decide", policy)
	}
}

func showTrace(t *testing.T, db, turnID string) turntrace.TurnTrace {
	t.Helper()
	stdout, stderr, code := runCLI(t, nil, "show", turnID, "--db", db, "--json")
	var tr turntrace.TurnTrace
	if code != exitOK || json.Unmarshal(stdout, &tr) != nil {
		t.Fatalf("show %s: exit %d\n%s%s", turnID, code, stdout, stderr)
	}
	return tr
}

func run0(t *testing.T, args ...string) []byte {
	t.Helper()
	stdout, stderr, code := runCLI(t, nil, args...)
	if code != exitOK {
		t.Fatalf("%v: exit %d\n%s%s", args, code, stdout, stderr)
	}
	return stdout
}

// The trace of each turn of the events conversation says what started it, which events it
// carried and which follow-ups it claimed, with the budgets it ran with. The question's call
// is a step that asked, not a failure, so the asking turn has no signal and no failure list
// names it. Every command reads the conversation.
func TestEventsConversationTraces(t *testing.T) {
	db := fixtures.events
	ask, answer, follow, confirmed := id("turn_", "ev_ask"), id("turn_", "ev_answer"), id("turn_", "ev_follow"), id("turn_", "ev_confirmed")

	first := showTrace(t, db, id("turn_", "ev_first"))
	if !reflect.DeepEqual(first.Events, []string{"draft_discarded"}) || first.FollowUps != nil || first.Turn.TriggerKind != "user" {
		t.Errorf("first turn: events %v, follow-ups %v, trigger %s", first.Events, first.FollowUps, first.Turn.TriggerKind)
	}
	a := showTrace(t, db, ask)
	last := a.Steps[len(a.Steps)-1]
	if !reflect.DeepEqual(a.Events, []string{"draft_created", "approved"}) || a.Turn.State != "awaiting_user" || last.Outcome != "awaiting_user" ||
		last.Signal != "" || a.Diagnosis.Class != turntrace.ClassNone || len(a.Diagnosis.Signals) != 0 || a.Diagnosis.Recovery != "" {
		t.Errorf("asking turn: events %v, state %s, last step %+v, diagnosis %+v", a.Events, a.Turn.State, last, a.Diagnosis)
	}
	ans := showTrace(t, db, answer)
	search := ans.Steps[1].ToolStep
	if !reflect.DeepEqual(ans.Events, []string{"submitted"}) || ans.Turn.TriggerKind != "answer" || search == nil || search.Policy == nil ||
		search.Policy.Policy == nil || !search.Policy.Policy.FlagsBefore.PrivateRead || search.Policy.Rule != "search_not_first" {
		t.Errorf("answer turn: events %v, trigger %s, search step %+v", ans.Events, ans.Turn.TriggerKind, search)
	}
	f := showTrace(t, db, follow)
	read, draft := f.Steps[1].ToolStep, f.Steps[2].ToolStep
	if !reflect.DeepEqual(f.Events, []string{"reverted"}) || !reflect.DeepEqual(f.FollowUps, []string{"reverted"}) || f.Turn.TriggerKind != "event" ||
		f.Turn.Budgets == nil || f.Turn.Budgets.MaxModelSteps != 4 || f.Turn.Budgets.MaxToolCalls != 4 ||
		read.Policy.Policy == nil || !read.Policy.Policy.FlagsBefore.Diagnose || read.Policy.Policy.Answer != "allow" ||
		draft.Policy.Rule != "event_turn" || draft.Policy.Policy.Code != "event_turn" {
		t.Errorf("follow-up turn: events %v, follow-ups %v, turn %+v, read %+v, draft %+v", f.Events, f.FollowUps, f.Turn, read.Policy, draft.Policy)
	}
	c := showTrace(t, db, confirmed)
	if !reflect.DeepEqual(c.FollowUps, []string{"confirmed"}) || c.Turn.Budgets == nil || c.Turn.Budgets.MaxModelSteps != 1 || c.Turn.Budgets.MaxToolCalls != 0 {
		t.Errorf("confirmed follow-up turn: follow-ups %v, budgets %+v", c.FollowUps, c.Turn.Budgets)
	}

	text := string(run0(t, "show", follow, "--db", db))
	for _, want := range []string{"trigger event  budgets 4 steps, 4 calls", "\nevents carried reverted\nfollow-ups claimed reverted\n",
		"the turn was a follow-up to a reverted payment", "a settlement follow-up turn does not allow this tool"} {
		if !strings.Contains(text, want) {
			t.Errorf("show text lacks %q:\n%s", want, text)
		}
	}
	if brief := string(run0(t, "show", ask, "--db", db, "--brief")); !strings.Contains(brief, "state=awaiting_user") || !strings.Contains(brief, "diag=none") {
		t.Errorf("show --brief:\n%s", brief)
	}
	page := filepath.Join(t.TempDir(), "follow.html")
	run0(t, "show", follow, "--db", db, "--html", page)
	if b := mustRead(t, page); !bytes.Contains(b, []byte("<span>events carried</span>reverted")) || !bytes.Contains(b, []byte("<span>follow-ups claimed</span>reverted")) {
		t.Errorf("the HTML lacks the event lines")
	}

	var l report.List
	if err := json.Unmarshal(run0(t, "list", "--db", db, "--json", "--failures-only"), &l); err != nil {
		t.Fatal(err)
	}
	var failing []string
	for _, lt := range l.Turns {
		failing = append(failing, lt.ID)
	}
	if !reflect.DeepEqual(failing, []string{confirmed, follow, answer}) {
		t.Errorf("list --failures-only = %v", failing)
	}

	seed := filepath.Join(t.TempDir(), "ask.yaml")
	run0(t, "promote", ask, "--db", db, "--out", seed)
	if b := string(mustRead(t, seed)); !strings.Contains(b, "outcome: \"awaiting_user\"") || !strings.Contains(b, "final_state: \"awaiting_user\"") ||
		!strings.Contains(b, "diagnosis_class: \"none\"") {
		t.Errorf("promote:\n%s", b)
	}
	otel := filepath.Join(t.TempDir(), "ask.json")
	run0(t, "export-otel", ask, "--db", db, "--out", otel)
	if b := mustRead(t, otel); bytes.Contains(b, []byte(`"status"`)) || !bytes.Contains(b, []byte(`"execute_tool ask_user"`)) {
		t.Errorf("an asked question exports as a failed span:\n%s", b)
	}
	var cl report.Cluster
	if err := json.Unmarshal(run0(t, "cluster", db, "--json"), &cl); err != nil {
		t.Fatal(err)
	}
	if len(cl.Clusters) != 3 {
		t.Errorf("clusters = %+v", cl.Clusters)
	}
	for _, k := range cl.Clusters {
		if slices.Contains(k.Examples, ask) {
			t.Errorf("a cluster names the asking turn: %+v", k)
		}
	}
	if d := string(run0(t, "diff", "turn:"+ask, "turn:"+answer, "--db", db)); !strings.Contains(d, "4 tool ask_user awaiting_user") {
		t.Errorf("diff:\n%s", d)
	}
}

// eventForks fork each turn of the events conversation that has a scripted prefix from its
// last model step, where the model answers as the source model did.
var eventForks = []struct {
	turn, from string
	reply      chatReply
	state      string
}{
	{"ev_ask", "3", chatReply{text: "Shall I go on?", calls: [][2]string{{"ask_user", askArgs}}}, "awaiting_user"},
	{"ev_answer", "3", chatReply{text: "I cannot search now. The payment is on its way."}, "answered"},
	{"ev_follow", "4", chatReply{text: "The payment reverted. Your balance covers a retry."}, "answered"},
	{"ev_confirmed", "3", chatReply{text: "The payment is confirmed."}, "answered"},
}

// A fork of each turn of the events conversation from its last model step reproduces the
// source: the scripted prefix sends the recorded requests with the events they carried, the
// answer turn starts with the asking turn's private read, the follow-up turns run with their
// kind, their Diagnose flag and the budgets they ran with, and the asking turn opens its
// question again with no result.
func TestForkReproducesQuestionAnswerAndFollowUpTurns(t *testing.T) {
	for _, c := range eventForks {
		m := newModelServer(t, func(chatRequest) chatReply { return c.reply })
		f, code := forkJSON(t, nil, id("turn_", c.turn), "--db", fixtures.events, "--from-step", c.from, "--endpoint", m.endpoint())
		if code != exitOK {
			e, _ := forkError(t, nil, id("turn_", c.turn), "--db", fixtures.events, "--from-step", c.from, "--endpoint", m.endpoint())
			t.Fatalf("%s: exit %d %+v", c.turn, code, e)
		}
		d := f.Comparison
		if f.Ended.Outcome != report.ForkFinished || f.FirstDifference != nil || d.A.State != c.state || d.B.State != c.state {
			t.Errorf("%s: ended %+v, first difference %v, states %s/%s", c.turn, f.Ended, f.FirstDifference, d.A.State, d.B.State)
		}
		for _, p := range d.Steps {
			if !p.Same {
				t.Errorf("%s: position %d differs: %+v %+v", c.turn, p.Position, p.A, p.B)
			}
		}
		if _, reqs, _ := m.seen(); len(reqs) != 1 {
			t.Errorf("%s: the model got %d requests, want 1", c.turn, len(reqs))
		}
	}
}

// An answer turn carries the flags of the turn that asked, which only the asking call's
// policy trace records; without that trace the turn does not fork.
func TestForkRefusesAnAnswerTurnWithoutTheAskingTrace(t *testing.T) {
	db := copyDB(t, fixtures.events)
	rewrite(t, db, `UPDATE step_diagnostics SET policy_trace_json = NULL WHERE turn_id = '`+id("turn_", "ev_ask")+`' AND n = 4`)
	m := newModelServer(t, func(chatRequest) chatReply { return chatReply{text: "Done."} })
	e, code := forkError(t, nil, id("turn_", "ev_answer"), "--db", db, "--from-step", "3", "--endpoint", m.endpoint())
	if code != exitError || e.Code != "not_forkable" || !strings.Contains(e.Message, "answers a question") {
		t.Fatalf("exit %d %+v", code, e)
	}
	if conns, _, _ := m.seen(); conns != 0 {
		t.Fatalf("%d connections", conns)
	}
}

// An answer turn finds the latest awaiting_user turn before it even if an unrelated stopped
// turn sits in between, and carries its private_read flag into the forked turn.
func TestForkFindsAskingTurnPastInterveningTurn(t *testing.T) {
	db := copyDB(t, fixtures.events)
	conv := id("conv_", "ev")
	ask := id("turn_", "ev_ask")
	answer := id("turn_", "ev_answer")
	// Insert a stopped turn at turn_seq 4 (between ev_ask at 3 and ev_answer at 5).
	rewrite(t, db, `INSERT INTO messages (id, conversation_id, seq, role, turn_id, text, status, created_at_ms, updated_at_ms)
		VALUES (901, '`+conv+`', 901, 'user', 'turn_mid', 'interrupted', 'complete', 250, 250)`)
	rewrite(t, db, `INSERT INTO messages (id, conversation_id, seq, role, turn_id, text, status, created_at_ms, updated_at_ms)
		VALUES (902, '`+conv+`', 902, 'assistant', 'turn_mid', '', 'stopped', 250, 250)`)
	rewrite(t, db, `INSERT INTO turns (id, conversation_id, user_message_id, assistant_message_id, turn_seq, state, config_hash, screened_user_text, created_at_ms, updated_at_ms)
		SELECT 'turn_mid', conversation_id, 901, 902, 4, 'stopped', config_hash, 'interrupted', 250, 250 FROM turns WHERE id = '`+ask+`'`)

	// With a changed prompt so digest verification is skipped (the synthetic middle turn changes
	// prior history), the fork must still find ev_ask and carry PrivateRead into ev_answer.
	prompt := writeFile(t, "p.txt", "Fork test prompt.")
	m := newModelServer(t, func(chatRequest) chatReply {
		return chatReply{text: "I cannot search now. The payment is on its way."}
	})
	f, code := forkJSON(t, nil, answer, "--db", db, "--from-step", "3", "--endpoint", m.endpoint(), "--system-prompt", prompt)
	if code != exitOK || f.Ended.Outcome != report.ForkFinished || f.Comparison.B.State != "answered" {
		t.Fatalf("intervening turn fork: exit %d %+v", code, f)
	}
}
