// Package replay runs the current projection and policy code over stored rows
// (docs/design/observability-replay.md, Section 7.4). It calls no model, no RPC endpoint and
// no simulator, and it writes nothing.
//
// For each finished turn with diagnostics it makes three tests. Projection rebuilds the
// request of each model step from the stored rows with turn.Project and compares its digest
// and byte count with the stored ones. Policy calls turn.Decide with the inputs that each
// tool step's trace recorded and compares the answer and the code. Prefix measures the
// prefix between consecutive rebuilt requests and compares it with the stored values.
package replay

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"

	"accesslayer/internal/model"
	ostore "accesslayer/internal/observe/store"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/turntrace"
)

// Kind is the kind of a replay report.
const Kind = "replay"

// The three tests.
const (
	TestProjection = "projection"
	TestPolicy     = "policy"
	TestPrefix     = "prefix"
)

// Results of one turn.
const (
	ResultPass   = "pass"
	ResultDiffer = "differ"
	ResultSkip   = "skip"
)

// Reasons to skip a turn. A skipped turn is never a pass.
const (
	// SkipNoDiagnostics: the turn has no diagnostics row, or no step that recorded a request
	// digest or a policy answer.
	SkipNoDiagnostics = "no_diagnostics"
	// SkipNotFinished: the turn did not reach a final state.
	SkipNotFinished = "not_finished"
	// SkipSnapshotUnverified: the turn has no config snapshot, or the snapshot does not hash
	// to the turn's config hash, so the system prompt and the catalog are unknown.
	SkipSnapshotUnverified = "snapshot_unverified"
)

// Report is the result of a replay. Its JSON field order is the struct order.
type Report struct {
	SchemaVersion int     `json:"schema_version"`
	Kind          string  `json:"kind"`
	Summary       Summary `json:"summary"`
	Turns         []Turn  `json:"turns"`
}

// Summary counts the turns by result.
type Summary struct {
	Turns   int `json:"turns"`
	Passed  int `json:"passed"`
	Differ  int `json:"differ"`
	Skipped int `json:"skipped"`
}

// Turn is the result of one turn.
type Turn struct {
	TurnID         string `json:"turn_id"`
	ConversationID string `json:"conversation_id"`
	TurnSeq        int    `json:"turn_seq"`
	Result         string `json:"result"`
	// SkipReason is set for a skipped turn.
	SkipReason string `json:"skip_reason"`
	// Checks counts the comparisons each test made.
	Checks      Checks       `json:"checks"`
	Differences []Difference `json:"differences"`
}

// Checks counts the comparisons of each test.
type Checks struct {
	Projection int `json:"projection"`
	Policy     int `json:"policy"`
	Prefix     int `json:"prefix"`
}

// Difference is one comparison that failed: the step, the test, and the recorded and the
// replayed value. The request digest never appears: a projection difference shows the two
// byte counts.
type Difference struct {
	Step     int    `json:"step"`
	Test     string `json:"test"`
	Recorded string `json:"recorded"`
	Replay   string `json:"replay"`
}

// Differ reports whether any turn differs.
func (r Report) Differ() bool { return r.Summary.Differ > 0 }

// OneTurn replays one turn.
func OneTurn(ctx context.Context, r *ostore.Reader, turnID string) (Report, error) {
	rec, err := r.TurnRecordByID(ctx, turnID)
	if err != nil {
		return Report{}, err
	}
	turns, err := r.ListTurns(ctx, rec.ConversationID)
	if err != nil {
		return Report{}, err
	}
	c := newConversation(ctx, r, turns)
	i := slices.IndexFunc(turns, func(t store.TurnRecord) bool { return t.ID == turnID })
	if i < 0 {
		return Report{}, ostore.ErrNotFound
	}
	t, err := c.replay(i)
	if err != nil {
		return Report{}, err
	}
	return newReport([]Turn{t}), nil
}

// Conversation replays every turn of one conversation in turn order. A conversation with no
// turn is ostore.ErrNotFound.
func Conversation(ctx context.Context, r *ostore.Reader, conversationID string) (Report, error) {
	turns, err := r.ListTurns(ctx, conversationID)
	if err != nil {
		return Report{}, err
	}
	if len(turns) == 0 {
		return Report{}, ostore.ErrNotFound
	}
	out, err := newConversation(ctx, r, turns).replayAll()
	if err != nil {
		return Report{}, err
	}
	return newReport(out), nil
}

// All replays every turn of the database, one conversation at a time, the conversations in
// the order of their first turn.
func All(ctx context.Context, r *ostore.Reader) (Report, error) {
	refs, err := r.ListTurnRefs(ctx, "")
	if err != nil {
		return Report{}, err
	}
	var convs []string
	seen := map[string]bool{}
	for i := len(refs) - 1; i >= 0; i-- {
		if c := refs[i].ConversationID; !seen[c] {
			seen[c] = true
			convs = append(convs, c)
		}
	}
	out := []Turn{}
	for _, conv := range convs {
		turns, err := r.ListTurns(ctx, conv)
		if err != nil {
			return Report{}, err
		}
		res, err := newConversation(ctx, r, turns).replayAll()
		if err != nil {
			return Report{}, err
		}
		out = append(out, res...)
	}
	return newReport(out), nil
}

func newReport(turns []Turn) Report {
	rep := Report{SchemaVersion: 1, Kind: Kind, Turns: turns}
	for _, t := range turns {
		rep.Summary.Turns++
		switch t.Result {
		case ResultPass:
			rep.Summary.Passed++
		case ResultDiffer:
			rep.Summary.Differ++
		case ResultSkip:
			rep.Summary.Skipped++
		}
	}
	return rep
}

// conversation holds the turns of one conversation in turn order and what the replay has
// read and rebuilt for each.
type conversation struct {
	ctx    context.Context
	r      *ostore.Reader
	turns  []store.TurnRecord
	loaded map[int]*loaded
	steps  map[string][]store.TurnStep
	// events are the conversation's events, read once.
	events     []store.Event
	readEvents bool
}

// loaded is one turn's stored rows and what the replay derives from them. shapes holds the
// rebuilt request of each model step by step number; a step whose request cannot be rebuilt
// is absent.
type loaded struct {
	rows     turntrace.Rows
	trace    turntrace.TurnTrace
	verified bool
	catalog  turn.Catalog
	shapes   map[int]turn.RequestShape
	built    bool
}

func newConversation(ctx context.Context, r *ostore.Reader, turns []store.TurnRecord) *conversation {
	return &conversation{ctx: ctx, r: r, turns: turns, loaded: map[int]*loaded{}, steps: map[string][]store.TurnStep{}}
}

func (c *conversation) replayAll() ([]Turn, error) {
	out := make([]Turn, 0, len(c.turns))
	for i := range c.turns {
		t, err := c.replay(i)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

func (c *conversation) stepsOf(turnID string) ([]store.TurnStep, error) {
	if st, ok := c.steps[turnID]; ok {
		return st, nil
	}
	st, err := c.r.ListTurnSteps(c.ctx, turnID)
	if err != nil {
		return nil, err
	}
	c.steps[turnID] = st
	return st, nil
}

func (c *conversation) eventsOf() ([]store.Event, error) {
	if !c.readEvents {
		events, err := c.r.ListEvents(c.ctx, c.turns[0].ConversationID)
		if err != nil {
			return nil, err
		}
		c.events, c.readEvents = events, true
	}
	return c.events, nil
}

func (c *conversation) load(i int) (*loaded, error) {
	if l, ok := c.loaded[i]; ok {
		return l, nil
	}
	rows, err := turntrace.Load(c.ctx, c.r, c.turns[i].ID)
	if err != nil {
		return nil, err
	}
	l := &loaded{rows: rows, trace: turntrace.Build(rows, turntrace.Options{})}
	l.verified = l.trace.Config.Verified != nil && *l.trace.Config.Verified
	if l.verified {
		if l.catalog, err = stubCatalog(rows.Snapshot.CatalogJSON); err != nil {
			l.verified = false
		}
	}
	c.loaded[i] = l
	return l, nil
}

// shapesOf rebuilds the request of each model step of turn i. A step whose budget notice
// was not recorded has no rebuilt request, nor has any step of a turn without a verified
// snapshot.
func (c *conversation) shapesOf(i int) (*loaded, error) {
	l, err := c.load(i)
	if err != nil || l.built {
		return l, err
	}
	l.built, l.shapes = true, map[int]turn.RequestShape{}
	if !l.verified {
		return l, nil
	}
	events, err := c.eventsOf()
	if err != nil {
		return nil, err
	}
	rec0 := c.turns[i]
	convContext, through, err := c.r.TurnContext(c.ctx, rec0.ConversationID, rec0.ID)
	if err != nil {
		return nil, err
	}
	sent := slices.DeleteFunc(slices.Clone(c.turns[:i]), func(t store.TurnRecord) bool { return t.TurnSeq <= through })
	prior, err := turn.PriorsAfter(sent, events, c.stepsOf, through)
	if err != nil {
		return nil, err
	}
	prevSeq := 0
	if i > 0 {
		prevSeq = c.turns[i-1].TurnSeq
	}
	rec, snap := l.rows.Turn, l.rows.Snapshot
	carried := turn.CarriedEvents(events, prevSeq, rec.TurnSeq)
	rawCompaction, window, err := c.r.TurnCompactionStart(c.ctx, rec.ID)
	if err != nil {
		return nil, err
	}
	var startCompaction turn.CompactionState
	if rawCompaction != "" {
		if err := json.Unmarshal([]byte(rawCompaction), &startCompaction); err != nil {
			return nil, err
		}
	}
	comp := turn.NewCompactionReplay(startCompaction, window)
	lastModelIdx := -1
	for idx, st := range l.rows.Steps {
		if st.Kind == store.StepModel {
			lastModelIdx = idx
		}
	}
	for idx, st := range l.rows.Steps {
		if !isModelStep(st.Kind) {
			continue
		}
		before := stepsBefore(l.rows.Steps, st.N)
		proj := comp.BeforeModelStep(before, prior)
		if notice := l.rows.StepDiag[st.N].BudgetNotice; notice != nil {
			cur := turn.Current{TurnSeq: rec.TurnSeq, Events: carried, UserText: rec.ScreenedUserText, Environment: rec.Environment, Steps: before, ConversationContext: convContext}
			if *notice {
				cur.Notice = turn.BudgetNotice()
			}
			req := turn.Project(snap.SystemPrompt, l.catalog, prior, cur, proj, snap.ModelID, false)
			if shape, err := turn.ShapeRequest(req); err == nil {
				l.shapes[st.N] = shape
			}
		}
		contextRefused := st.Kind == store.StepModel && st.Outcome == "error" && idx < lastModelIdx
		discoveredWindow := 0
		if cw := l.rows.StepDiag[st.N].ContextWindow; cw != nil {
			discoveredWindow = *cw
		}
		comp.AfterModelStep(st, before, prior, contextRefused, discoveredWindow)
	}
	return l, nil
}

// stepsBefore is what the engine held when it projected step n: the steps before n that it
// finished, as it appends a step only after FinishStep.
func stepsBefore(steps []store.TurnStep, n int) []store.TurnStep {
	var out []store.TurnStep
	for _, st := range steps {
		if st.N < n && st.EndedMs != 0 {
			out = append(out, st)
		}
	}
	return out
}

func isModelStep(k store.StepKind) bool { return k == store.StepModel || k == store.StepRepair }

func (c *conversation) replay(i int) (Turn, error) {
	rec := c.turns[i]
	out := Turn{TurnID: rec.ID, ConversationID: rec.ConversationID, TurnSeq: rec.TurnSeq, Differences: []Difference{}}
	l, err := c.shapesOf(i)
	if err != nil {
		return Turn{}, err
	}
	switch {
	case l.rows.Diag == nil:
		out.Result, out.SkipReason = ResultSkip, SkipNoDiagnostics
		return out, nil
	case !turn.ReplaysSteps(rec.State, false):
		out.Result, out.SkipReason = ResultSkip, SkipNotFinished
		return out, nil
	case !l.verified:
		out.Result, out.SkipReason = ResultSkip, SkipSnapshotUnverified
		return out, nil
	}
	c.projection(l, &out)
	c.policy(l, &out)
	if err := c.prefix(i, l, &out); err != nil {
		return Turn{}, err
	}
	switch {
	case len(out.Differences) > 0:
		out.Result = ResultDiffer
	case out.Checks == Checks{}:
		out.Result, out.SkipReason = ResultSkip, SkipNoDiagnostics
	default:
		out.Result = ResultPass
	}
	return out, nil
}

// projection compares each rebuilt request with the stored digest and byte count. It
// reports the first step that differs.
func (c *conversation) projection(l *loaded, out *Turn) {
	for _, st := range l.rows.Steps {
		d := l.rows.StepDiag[st.N]
		if !isModelStep(st.Kind) || d.RequestDigest == "" || d.RequestBytes == nil {
			continue
		}
		out.Checks.Projection++
		shape, ok := l.shapes[st.N]
		switch {
		case !ok:
			out.Differences = append(out.Differences, Difference{Step: st.N, Test: TestProjection, Recorded: bytesValue(*d.RequestBytes), Replay: "no request"})
		case shape.Digest != d.RequestDigest || shape.Bytes != *d.RequestBytes:
			replay := bytesValue(shape.Bytes)
			if shape.Bytes == *d.RequestBytes {
				replay += ", other digest"
			}
			out.Differences = append(out.Differences, Difference{Step: st.N, Test: TestProjection, Recorded: bytesValue(*d.RequestBytes), Replay: replay})
		default:
			continue
		}
		return
	}
}

func bytesValue(n int) string { return strconv.Itoa(n) + " bytes" }

// policy calls turn.Decide with the inputs each tool step's trace recorded. The trace comes
// from turntrace, so every string in it already passed its closed list or the token rule.
func (c *conversation) policy(l *loaded, out *Turn) {
	for _, s := range l.trace.Steps {
		if s.ToolStep == nil || s.ToolStep.Policy == nil || s.ToolStep.Policy.Policy == nil {
			continue
		}
		tr := s.ToolStep.Policy
		in := tr.Policy
		spec, ok := SpecOf(tr.Spec)
		kind, kindOK := turn.KindOf(in.TurnKind)
		if !ok || !kindOK {
			continue
		}
		fields := make([]turn.Field, 0, len(in.Fields))
		for _, f := range in.Fields {
			fields = append(fields, turn.Field{Name: f.Name, Role: turn.FieldRole(f.Role), Kind: turn.ValueKind(f.Kind), Origin: turn.Origin(f.Origin),
				Authority: turn.AuthorityClass(f.Authority), InRequest: f.InRequest, RequestHasKind: f.RequestHasKind})
		}
		flags := turn.Flags{PageText: in.FlagsBefore.PageText, WebCall: in.FlagsBefore.WebCall, PrivateRead: in.FlagsBefore.PrivateRead,
			Drafted: in.FlagsBefore.Drafted, DraftsOff: in.FlagsBefore.DraftsOff, Diagnose: in.FlagsBefore.Diagnose,
			ConvPrivate: in.FlagsBefore.ConvPrivate, ConvUntrusted: in.FlagsBefore.ConvUntrusted}
		d := turn.Decide(spec, fields, flags, kind, in.ExplainOnly)
		out.Checks.Policy++
		recorded, replay := answerValue(in.Answer, in.Code), answerValue(answerNames[d.Answer], d.Code)
		if recorded != replay {
			out.Differences = append(out.Differences, Difference{Step: s.N, Test: TestPolicy, Recorded: recorded, Replay: replay})
		}
	}
}

func answerValue(answer, code string) string {
	if code == "" {
		return answer
	}
	return answer + " " + code
}

var (
	answerNames = map[turn.Answer]string{turn.Allow: "allow", turn.Ask: "ask", turn.Deny: "deny"}
	reads       = map[string]turn.Reads{"nothing": turn.ReadsNothing, "private": turn.ReadsPrivate}
	egress      = map[string]turn.Egress{"none": turn.EgressNone, "resolved": turn.EgressResolved, "free_text": turn.EgressFreeText, "url": turn.EgressURL, "service": turn.EgressService}
	effects     = map[string]turn.Effect{"none": turn.EffectNone, "draft": turn.EffectDraft, "permission": turn.EffectPermission, "local_write": turn.EffectLocalWrite}
	spends      = map[string]turn.Spend{"none": turn.SpendNone, "x402_budget": turn.SpendX402Budget}
)

// SpecOf is the Spec that a trace recorded. ok is false for a nil trace or a value outside
// the closed lists, which cannot be replayed.
func SpecOf(t *turn.SpecTrace) (spec turn.Spec, ok bool) {
	if t == nil {
		return turn.Spec{}, false
	}
	r, ok1 := reads[t.Reads]
	e, ok2 := egress[t.Egress]
	f, ok3 := effects[t.Effect]
	s, ok4 := spends[t.Spends]
	return turn.Spec{Reads: r, Ingests: t.Ingests, Egress: e, Effect: f, Spends: s, Interactive: t.Interactive, Confirms: t.Confirms}, ok1 && ok2 && ok3 && ok4
}

// prefix compares the stored prefix of each model step with the prefix of its rebuilt
// request over the rebuilt request before it: the model step before it in the turn, or, for
// the first, the last request of the latest earlier turn that asked the model. A first step
// with no stored prefix had no earlier request in the engine, as after an app start, so it
// has nothing to compare. A later step always had one, so a missing value there differs.
func (c *conversation) prefix(i int, l *loaded, out *Turn) error {
	var prev *turn.RequestShape
	inTurn := false
	for _, st := range l.rows.Steps {
		if !isModelStep(st.Kind) {
			continue
		}
		d := l.rows.StepDiag[st.N]
		cur, ok := l.shapes[st.N]
		if !inTurn {
			p, err := c.lastRequestBefore(i)
			if err != nil {
				return err
			}
			prev = p
		}
		stored := d.PrefixReusedBytes != nil || d.PrefixBreakIndex != nil
		switch {
		case d.RequestDigest == "" || !ok:
		case !stored && !inTurn:
		case prev == nil:
		default:
			out.Checks.Prefix++
			recorded := prefixValue(d.PrefixReusedBytes, d.PrefixBreakIndex)
			if replay := prefixValue(prevPrefix(cur, prev)); replay != recorded {
				out.Differences = append(out.Differences, Difference{Step: st.N, Test: TestPrefix, Recorded: recorded, Replay: replay})
			}
		}
		inTurn = true
		if ok {
			prev = &cur
		} else {
			prev = nil
		}
	}
	return nil
}

// prevPrefix measures cur over prev; with no prev it is the empty prefix.
func prevPrefix(cur turn.RequestShape, prev *turn.RequestShape) (*int, *int) {
	if prev == nil {
		return nil, nil
	}
	reused, breakIndex, extends := cur.Prefix(*prev)
	if extends {
		return &reused, nil
	}
	return &reused, &breakIndex
}

func prefixValue(reused, breakIndex *int) string {
	if reused == nil && breakIndex == nil {
		return "none"
	}
	s := "reused "
	if reused == nil {
		s += "none"
	} else {
		s += strconv.Itoa(*reused)
	}
	if breakIndex == nil {
		return s + ", no break"
	}
	return s + ", break at " + strconv.Itoa(*breakIndex)
}

// lastRequestBefore is the rebuilt last request of the latest turn before i that has a model
// step, or nil when there is none or it cannot be rebuilt.
func (c *conversation) lastRequestBefore(i int) (*turn.RequestShape, error) {
	for j := i - 1; j >= 0; j-- {
		steps, err := c.stepsOf(c.turns[j].ID)
		if err != nil {
			return nil, err
		}
		last := -1
		for _, st := range steps {
			if isModelStep(st.Kind) {
				last = st.N
			}
		}
		if last < 0 {
			continue
		}
		l, err := c.shapesOf(j)
		if err != nil {
			return nil, err
		}
		if s, ok := l.shapes[last]; ok && l.rows.StepDiag[last].RequestDigest != "" {
			return &s, nil
		}
		return nil, nil
	}
	return nil, nil
}

var errStubRan = errors.New("replay: a stub tool never runs")

// stubTool carries a snapshot tool's name, description and params into Project. It never
// runs.
type stubTool struct {
	name, description string
	params            json.RawMessage
}

func (s stubTool) Name() string            { return s.name }
func (s stubTool) Description() string     { return s.description }
func (s stubTool) Params() json.RawMessage { return s.params }
func (s stubTool) Spec() turn.Spec         { return turn.Spec{} }
func (s stubTool) Exec(context.Context, model.Call) (turn.Result, error) {
	return turn.Result{}, errStubRan
}

// stubCatalog builds the catalog of a snapshot from its catalog_json, the bytes of
// Catalog.Bytes.
func stubCatalog(catalogJSON string) (turn.Catalog, error) {
	var entries []struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Params      json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal([]byte(catalogJSON), &entries); err != nil {
		return nil, err
	}
	cat := make(turn.Catalog, 0, len(entries))
	for _, e := range entries {
		cat = append(cat, stubTool{name: e.Name, description: e.Description, params: e.Params})
	}
	return cat, nil
}
