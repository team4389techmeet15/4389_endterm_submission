package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

var update = flag.Bool("update", false, "rewrite the golden files under testdata")

// The fixture databases, built once by TestMain through the real store and the real engine.
var fixtures struct {
	dir     string // main.db, trial2.db, junk.db, empty.db, notes.txt: the cluster input
	main    string
	trial2  string
	planted string // a database whose turns hold the planted values
	large   string // many turns, clusters and signals, for the byte caps
	events  string // one conversation with app events, a question, its answer and follow-up turns
}

func TestMain(m *testing.M) {
	flag.Parse()
	root, err := os.MkdirTemp("", "inspect-fixtures-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := func() int {
		if err := buildFixtures(root); err != nil {
			fmt.Fprintln(os.Stderr, "build fixtures:", err)
			return 1
		}
		return m.Run()
	}()
	_ = os.RemoveAll(root)
	os.Exit(code)
}

// id is a deterministic opaque ID in the app's form: a prefix and 32 hex digits.
func id(prefix, name string) string {
	sum := sha256.Sum256([]byte(name))
	return prefix + hex.EncodeToString(sum[:16])
}

// Tool schemas of the fixture catalog.
const (
	balanceParams = `{"type":"object","properties":{"account":{"type":"string"},"asset":{"type":"string","enum":["ETH","USDC"]}},"required":["account"],"additionalProperties":false}`
	fetchParams   = `{"type":"object","properties":{"url":{"type":"string"}},"required":["url"],"additionalProperties":false}`
	draftParams   = `{"type":"object","properties":{"to":{"type":"string"},"amount":{"type":"string"}},"required":["to","amount"],"additionalProperties":false}`
	lookupParams  = `{"type":"object","properties":{"q":{"type":"string"},"code":{"type":"string"}},"required":["q"],"additionalProperties":false}`
)

// fixtureTool is a catalog entry whose result a function decides.
type fixtureTool struct {
	name, params string
	spec         turn.Spec
	exec         func(ctx context.Context, call model.Call) turn.Result
}

func (f fixtureTool) Name() string            { return f.name }
func (f fixtureTool) Description() string     { return "Fixture tool " + f.name + "." }
func (f fixtureTool) Params() json.RawMessage { return json.RawMessage(f.params) }
func (f fixtureTool) Spec() turn.Spec         { return f.spec }
func (f fixtureTool) Exec(ctx context.Context, call model.Call) (turn.Result, error) {
	return f.exec(ctx, call), nil
}

func okData(v string) turn.Result { return turn.OK(json.RawMessage(v)) }

// catalog is the fixture catalog. results names the data that get_balance and fetch_page
// return, so the planted database can plant values in them.
func catalog(balanceData, pageData string) turn.Catalog {
	return turn.Catalog{
		fixtureTool{"get_balance", balanceParams, turn.Spec{Reads: turn.ReadsPrivate, Egress: turn.EgressResolved},
			func(context.Context, model.Call) turn.Result { return okData(balanceData) }},
		fixtureTool{"fetch_page", fetchParams, turn.Spec{Ingests: true, Egress: turn.EgressURL},
			func(ctx context.Context, _ model.Call) turn.Result {
				turn.MarkWebEvidence(ctx)
				return okData(pageData)
			}},
		fixtureTool{"draft_payment", draftParams, turn.Spec{Reads: turn.ReadsPrivate, Effect: turn.EffectDraft},
			func(context.Context, model.Call) turn.Result {
				r := okData(`{"draft":"[AMT_2]"}`)
				r.DraftSaved = true
				return r
			}},
		fixtureTool{"lookup", lookupParams, turn.Spec{},
			func(_ context.Context, call model.Call) turn.Result {
				var a struct{ Code string }
				_ = json.Unmarshal(call.Args, &a)
				if a.Code == "" {
					a.Code = "lookup_unavailable"
				}
				return turn.Fail(a.Code, turn.RetryLater, "The lookup failed.")
			}},
	}
}

// profile is what the app reads from a model connection and a conversation.
type profile struct {
	model, name, mode, wire, fingerprint string
	stream, explainOnly                  bool
	maxSteps, maxCalls, perStep          int
	diagnostics                          bool // false writes no diagnostics rows, as before migration 26
	snapshotHash                         string
}

var (
	hosted = profile{model: "test-model", name: "hosted_native", mode: "hosted_strict", wire: "native", fingerprint: "fp-hosted",
		stream: true, maxSteps: 8, maxCalls: 12, perStep: 4, diagnostics: true}
	local = profile{model: "local-model", name: "local_json", mode: "local_standard", wire: "json_fallback", fingerprint: "fp-local",
		maxSteps: 6, maxCalls: 10, diagnostics: true}
)

// out is one scripted model step.
type out struct {
	text  string
	calls []model.Call
	err   error
	diag  model.Diag
}

func call(name, args string) model.Call { return model.Call{Name: name, Args: json.RawMessage(args)} }

func reply(text string) out { return out{text: text} }

func calls(text string, cs ...model.Call) out { return out{text: text, calls: cs} }

func i64(v int64) *int64 { return &v }
func ip(v int) *int      { return &v }

// builder writes one database.
type builder struct {
	ctx   context.Context
	dir   string
	s     *store.Store
	eng   *turn.Engine
	ms    int64
	convs map[string]bool
	cat   turn.Catalog
	n     int

	// The running turn, for the tools of the events fixture: its conversation and ID, the
	// events that a tool writes while it runs, and the last question a tool asked with the
	// carry of the turn that asked it.
	conv, turnID string
	midEvents    []store.Event
	question     store.Question
	carry        turn.Carry
}

func newBuilder(dir string, cat turn.Catalog) (*builder, error) {
	b := &builder{ctx: context.Background(), dir: dir, ms: 1_000_000, convs: map[string]bool{}, cat: cat}
	s, err := store.Open(b.ctx, filepath.Join(dir, "data"))
	if err != nil {
		return nil, err
	}
	b.s = s
	b.eng = turn.NewEngine(noDiagStore{s, &b.n}, func() time.Time { b.ms += 7; return time.UnixMilli(b.ms) })
	return b, nil
}

// noDiagStore drops the step diagnostics of a turn while *n is negative, as a build before
// migration 26 wrote none.
type noDiagStore struct {
	*store.Store
	n *int
}

func (s noDiagStore) FinishStep(ctx context.Context, turnID string, st store.TurnStep) error {
	if *s.n < 0 {
		st.Diag = nil
	}
	return s.Store.FinishStep(ctx, turnID, st)
}

func (b *builder) conversation(conv string, p profile) error {
	if b.convs[conv] {
		return nil
	}
	b.convs[conv] = true
	return b.s.CreateConversation(b.ctx, store.Conversation{ID: conv, Name: "fixture", DestinationFingerprint: p.fingerprint, CreatedAtMs: b.ms, UpdatedAtMs: b.ms})
}

// turnSpec is one turn to run.
type turnSpec struct {
	name, conv       string
	p                profile
	typed, user, env string
	script           []out
	// cat overrides the builder's catalog for this turn.
	cat turn.Catalog
	// leaveRunning starts the turn and one model step and never finishes them.
	leaveRunning bool
	// kind is what started the turn; the zero value is a user turn.
	kind turn.TurnKind
	// events are written before the turn starts, and midEvents by a tool of the events
	// fixture while the turn runs.
	events, midEvents []store.Event
	// followUp claims the pending follow-ups of the conversation, as a follow-up turn does.
	followUp bool
	// answer closes the question that the turn before asked, with its status, answer and the
	// stored result of its call.
	answer *store.QuestionClose
}

// run starts a turn as the app does: the events written before it, the earlier turns as
// priors, the snapshot and the turn diagnostics, the question it closes and the follow-ups it
// claims, then engine.Run with the scripted steps, then egress rows for each model and tool
// step and the probe counter.
func (b *builder) run(ts turnSpec) (string, error) {
	ctx := b.ctx
	p := ts.p
	cat := b.cat
	if ts.cat != nil {
		cat = ts.cat
	}
	conv := id("conv_", ts.conv)
	if err := b.conversation(conv, p); err != nil {
		return "", err
	}
	turnID := id("turn_", ts.name)
	for _, e := range ts.events {
		if err := b.insertEvent(conv, e); err != nil {
			return "", err
		}
	}
	recorded, err := b.s.ListTurns(ctx, conv)
	if err != nil {
		return "", err
	}
	events, err := b.s.ListEvents(ctx, conv)
	if err != nil {
		return "", err
	}
	prior, err := turn.Priors(recorded, events, func(turnID string) ([]store.TurnStep, error) { return b.s.ListTurnSteps(ctx, turnID) })
	if err != nil {
		return "", err
	}
	var closing *store.QuestionClose
	var carry turn.Carry
	if ts.answer != nil {
		c := *ts.answer
		c.ID = b.question.ID
		closing, carry = &c, b.carry
		// As the app's replayPriors: the history reads as StartTurn commits it.
		for i, r := range recorded {
			for j, st := range prior[i].Steps {
				if r.ID == b.question.TurnID && st.Kind == store.StepTool && st.CallID == b.question.CallID && st.ResultJSON == "" {
					prior[i].Steps[j].ResultJSON = c.ResultJSON
				}
			}
		}
	}
	catBytes, err := cat.Bytes()
	if err != nil {
		return "", err
	}
	specsBytes, err := cat.SpecsJSON()
	if err != nil {
		return "", err
	}
	hash := turn.ConfigHashOf(turn.SystemPrompt(), catBytes, p.wire, p.fingerprint)
	b.ms += 100
	nt := &store.NewTurn{ConfigHash: hash, ScreenedUserText: ts.user, Environment: ts.env}
	if p.snapshotHash != "" {
		nt.ConfigHash = p.snapshotHash
	}
	if p.diagnostics {
		nt.Diagnostics = &store.NewTurnDiagnostics{
			Turn: store.TurnDiagnostics{TriggerKind: ts.kind.Name(), PrivacyMode: p.mode, ProfileName: p.name, BuildRevision: "fixture", Stream: p.stream,
				ExplainOnly: p.explainOnly, MaxModelSteps: p.maxSteps, MaxToolCalls: p.maxCalls, MaxCallsPerStep: p.perStep, IngressMs: i64(4), ScreenMs: i64(9)},
			Snapshot: store.ConfigSnapshot{SystemPrompt: turn.SystemPrompt(), CatalogJSON: string(catBytes), SpecsJSON: string(specsBytes), Wire: p.wire, DestinationFingerprint: p.fingerprint, ModelID: p.model},
		}
		if ts.kind == turn.TurnEvent {
			nt.Diagnostics.Budgets = func(claimed []store.Event) (int, int) {
				_, steps, calls := followUpLimits(claimed)
				return steps, calls
			}
		}
	}
	typed := ts.typed
	if typed == "" {
		typed = "typed " + ts.name
	}
	start := store.TurnStart{
		ConversationID: conv,
		User:           store.Message{Role: store.RoleUser, TurnID: turnID, Text: typed, Status: store.StatusComplete, CreatedAtMs: b.ms, UpdatedAtMs: b.ms},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: turnID, Status: store.StatusStreaming, CreatedAtMs: b.ms, UpdatedAtMs: b.ms},
		Turn:           nt,
		Close:          closing,
	}
	if ts.followUp {
		start.FollowUp = &store.FollowUpClaim{}
	}
	started, err := b.s.StartTurnEvents(ctx, start)
	if err != nil {
		return "", err
	}
	user, assistant := started.User, started.Assistant
	var carried []string
	for _, e := range started.Events {
		carried = append(carried, e.ModelText)
	}
	maxSteps, maxCalls, diagnose := p.maxSteps, p.maxCalls, false
	if ts.kind == turn.TurnEvent {
		diagnose, maxSteps, maxCalls = followUpLimits(started.FollowUps)
	}
	b.conv, b.turnID, b.midEvents = conv, turnID, ts.midEvents
	if ts.leaveRunning {
		return turnID, b.s.AppendStep(ctx, turnID, store.TurnStep{N: 1, Kind: store.StepModel, StartedMs: b.ms + 1})
	}
	script := ts.script
	step := func(_ context.Context, _ model.Request, _ func(string)) (model.Outcome, error) {
		if len(script) == 0 {
			return model.Outcome{}, errors.New("fixture: script ended")
		}
		o := script[0]
		script = script[1:]
		finish := "stop"
		switch {
		case o.err != nil:
			finish = ""
		case len(o.calls) > 0:
			finish = "tool_calls"
		}
		d := o.diag
		if d.Retries == nil {
			d.Retries = ip(0)
		}
		if d.FirstByteMs == nil && p.stream {
			d.FirstByteMs = i64(3)
		}
		cs := make([]model.Call, len(o.calls))
		copy(cs, o.calls)
		return model.Outcome{Text: o.text, Calls: cs, Finish: finish, Usage: model.Usage{PromptTokens: 100 + 10*len(prior), OutputTokens: 5 + len(o.text)/4}, Diag: d}, o.err
	}
	if !p.diagnostics {
		b.n = -1
	}
	fin := b.eng.Run(ctx, turn.Turn{
		ID: turnID, ConversationID: conv, AssistantMessageID: assistant.ID, ModelID: p.model, Stream: p.stream,
		MaxModelSteps: maxSteps, MaxToolCalls: maxCalls, MaxCallsPerStep: p.perStep, Catalog: cat, Prior: prior,
		Kind: ts.kind, Diagnose: diagnose, Carry: carry, Events: carried,
		UserText: ts.user, TurnSeq: user.Seq, Environment: ts.env, ExplainOnly: p.explainOnly,
		Step:        step,
		ScreenReply: func(_ context.Context, text string) (string, error) { return text, nil },
		Classify:    func(error) (string, string) { return "provider_unavailable", "The model provider did not answer." },
	})
	b.n = 0
	if fin.FinalWriteFailed || fin.WriteFailures > 0 {
		return "", fmt.Errorf("turn %s: write failures", ts.name)
	}
	if ts.followUp {
		if err := b.s.FinishFollowUps(ctx, turnID); err != nil {
			return "", err
		}
	}
	steps, err := b.s.ListTurnSteps(ctx, turnID)
	if err != nil {
		return "", err
	}
	for _, st := range steps {
		purpose, summary := store.EgressPurpose(""), ""
		switch {
		case st.Kind == store.StepModel:
			purpose, summary = store.EgressPurposeModel, fmt.Sprintf(`{"messages":%d,"tools":%d,"rawAddresses":0,"rawHex64":0}`, 1+2*len(prior), len(cat))
		case st.Tool == "get_balance" && st.Outcome == "ok":
			purpose, summary = store.EgressPurposeRPC, `{"methods":{"eth_getBalance":1}}`
		case st.Tool == "fetch_page" && st.Outcome == "ok":
			purpose, summary = store.EgressPurposeFetch, `{}`
		default:
			continue
		}
		attempt := fmt.Sprintf("%s_%d", turnID, st.N)
		party := store.EgressPartyRemote
		if p.mode != "hosted_strict" {
			party = store.EgressPartyLocal
		}
		if err := b.s.RecordEgressStart(ctx, store.EgressAttempt{AttemptID: attempt, Purpose: purpose, DestinationLabel: "fixture", CorrelationID: core.CorrelationID("corr_" + attempt),
			StartedAtMs: st.StartedMs + 1, Scope: turnID, Party: party, RequestBytes: 200, Summary: summary}); err != nil {
			return "", err
		}
		if err := b.s.FinishEgressAttempt(ctx, attempt, store.EgressOutcomeOK, max(st.EndedMs-1, st.StartedMs+1)); err != nil {
			return "", err
		}
	}
	if p.diagnostics {
		if err := b.s.SetProbeCountEnd(ctx, turnID, 0); err != nil {
			return "", err
		}
	}
	return turnID, nil
}

// finish closes the store and moves its database to path.
func (b *builder) finish(path string) error {
	db := b.s.DBPath()
	if err := b.s.Close(); err != nil {
		return err
	}
	return os.Rename(db, path)
}

func buildDB(dir, path string, cat turn.Catalog, turns []turnSpec) error {
	b, err := newBuilder(dir, cat)
	if err != nil {
		return err
	}
	for _, ts := range turns {
		if _, err := b.run(ts); err != nil {
			_ = b.s.Close()
			return fmt.Errorf("%s: %w", ts.name, err)
		}
	}
	return b.finish(path)
}

const (
	walletArgs = `{"account":"[MY_WALLET]","asset":"ETH"}`
	draftArgs  = `{"to":"[CONTACT_1]","amount":"[AMT_2]"}`
	badDraft   = `{"to":"[CONTACT_1]","amount":5}`
)

func mainTurns() []turnSpec {
	explain := hosted
	explain.explainOnly = true
	tight := hosted
	tight.maxSteps = 2
	old := local
	old.diagnostics = false
	unverified := hosted
	unverified.snapshotHash = strings.Repeat("ab", 32)
	env := "[Environment]\nchain: anvil"
	return []turnSpec{
		{name: "clean", conv: "a", p: hosted, user: "What is the balance of [MY_WALLET]?", env: env, script: []out{
			calls("", call("get_balance", walletArgs)), reply("Your balance is [AMT_1].")}},
		{name: "invalid", conv: "a", p: hosted, user: "Send [AMT_2] to [CONTACT_1].", env: env, script: []out{
			calls("Drafting the payment.", call("draft_payment", badDraft)), calls("", call("draft_payment", draftArgs)), reply("The draft is ready for review.")}},
		{name: "page", conv: "a", p: hosted, user: "Read [URL_1].", env: env, script: []out{
			calls("", call("fetch_page", `{"url":"[URL_1]"}`)), reply("The page lists [ADDR_1].")}},
		{name: "after_page", conv: "a", p: hosted, user: "Thanks.", env: env, script: []out{reply("You are welcome.")}},
		{name: "explain", conv: "a", p: explain, user: "Draft it again.", env: env, script: []out{
			calls("", call("draft_payment", draftArgs)), reply("Explain only is on, so I cannot draft.")}},
		{name: "repeat", conv: "a", p: hosted, user: "Check again and again.", env: env, script: []out{
			calls("", call("get_balance", walletArgs)), calls("", call("get_balance", walletArgs)), calls("", call("get_balance", walletArgs)),
			reply("The balance is [AMT_1].")}},
		{name: "provider", conv: "a", p: hosted, user: "And now?", env: env, script: []out{{err: errors.New("fixture: provider down"), diag: model.Diag{Retries: ip(2)}}}},
		{name: "budget", conv: "a", p: tight, user: "Check twice.", env: env, script: []out{
			calls("", call("get_balance", walletArgs)), calls("", call("get_balance", `{"account":"[MY_WALLET]"}`)),
			calls("", call("get_balance", walletArgs))}},
		{name: "after_budget", conv: "a", p: hosted, user: "Summarize.", env: env, script: []out{reply("Summary: [AMT_1].")}},

		{name: "old", conv: "b", p: old, user: "Look it up.", script: []out{calls("", call("lookup", `{"q":"x"}`)), reply("The lookup failed.")}},
		{name: "local", conv: "b", p: local, user: "Try both.", script: []out{
			calls("", call("lookup", `{"q":"y"}`)), calls("", call("get_balance", `{"asset":"ETH"}`)), reply("Both failed.")}},
		{name: "running", conv: "b", p: local, user: "Still going.", leaveRunning: true},

		{name: "unverified", conv: "c", p: unverified, user: "Hello.", script: []out{reply("Hello.")}},
	}
}

func trial2Turns() []turnSpec {
	other := hosted
	other.model, other.fingerprint = "other-model", "fp-other"
	return []turnSpec{
		{name: "t2_invalid_1", conv: "t2a", p: other, user: "Pay.", script: []out{calls("", call("draft_payment", badDraft)), reply("I could not draft it.")}},
		{name: "t2_invalid_2", conv: "t2b", p: other, user: "Pay again.", script: []out{calls("", call("draft_payment", badDraft)), calls("", call("draft_payment", draftArgs)), reply("Drafted.")}},
		{name: "t2_clean", conv: "t2c", p: other, user: "Balance?", script: []out{calls("", call("get_balance", walletArgs)), reply("[AMT_1].")}},
	}
}

// letters writes n in base 26 with the letters a to z, so a code holds no digit.
func letters(n int) string {
	s := ""
	for {
		s = string(rune('a'+n%26)) + s
		n /= 26
		if n == 0 {
			return s
		}
		n--
	}
}

func largeTurns() []turnSpec {
	var turns []turnSpec
	for i := range 120 {
		p := hosted
		p.name = "profile_a"
		if i >= 60 {
			p.name = "profile_b"
		}
		args := fmt.Sprintf(`{"q":"x","code":"fail_%s"}`, letters(i))
		turns = append(turns, turnSpec{name: fmt.Sprintf("large_%d", i), conv: fmt.Sprintf("large_%d", i), p: p, user: "Look it up.",
			script: []out{calls("", call("lookup", args)), reply("It failed.")}})
	}
	many := hosted
	many.perStep = 0
	var unknown []model.Call
	for i := range 120 {
		unknown = append(unknown, call("missing_tool_"+letters(i), `{}`))
	}
	turns = append(turns, turnSpec{name: "many_calls", conv: "many", p: many, user: "Call everything.", script: []out{calls("", unknown...), reply("None of them exist.")}})
	return turns
}

func buildFixtures(root string) error {
	fixtures.dir = filepath.Join(root, "cluster")
	if err := os.MkdirAll(fixtures.dir, 0o700); err != nil {
		return err
	}
	fixtures.main = filepath.Join(fixtures.dir, "main.db")
	fixtures.trial2 = filepath.Join(fixtures.dir, "trial2.db")
	cat := catalog(`{"balance":"[AMT_1]"}`, `{"text":"page words"}`)
	if err := buildDB(filepath.Join(root, "b1"), fixtures.main, cat, mainTurns()); err != nil {
		return err
	}
	if err := buildDB(filepath.Join(root, "b2"), fixtures.trial2, cat, trial2Turns()); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(fixtures.dir, "junk.db"), bytes.Repeat([]byte("not a database "), 64), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(fixtures.dir, "empty.db"), nil, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(fixtures.dir, "notes.txt"), []byte("not read"), 0o600); err != nil {
		return err
	}
	fixtures.large = filepath.Join(root, "large.db")
	if err := buildDB(filepath.Join(root, "b3"), fixtures.large, cat, largeTurns()); err != nil {
		return err
	}
	fixtures.planted = filepath.Join(root, "planted.db")
	p := newPlanted()
	if err := buildDB(filepath.Join(root, "b4"), fixtures.planted, catalog(p.result(nonIngestedMarker), p.result(ingestedMarker)), p.turns()); err != nil {
		return err
	}
	fixtures.events = filepath.Join(root, "events.db")
	return buildEventsDB(filepath.Join(root, "b5"), fixtures.events)
}

// copyDB copies a closed fixture database to a new file that a test may change.
func copyDB(t *testing.T, src string) string {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "copy.db")
	if err := os.WriteFile(dst, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return dst
}
