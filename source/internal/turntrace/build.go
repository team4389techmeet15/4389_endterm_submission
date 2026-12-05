package turntrace

import (
	"math"

	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// Content is how much model-view data a trace adds to its structural data. Each level adds
// to the one before it.
type Content uint8

const (
	// Structural adds no model-view data. It is the default.
	Structural Content = iota
	// UserMessage adds what the model received for the user message: the screened user text
	// and the environment block. The Trace tab of the app uses it.
	UserMessage
	// StepContent also adds the text of each step, the arguments of each call, each tool
	// result and the assistant text. cmd/inspect --with-content uses it. The result of a
	// tool that ingests page text is withheld at every level (spec 2.2 rule 4).
	StepContent
)

// Options select what Build adds to the structural trace.
type Options struct {
	Content Content
}

// Build returns the trace of one turn. It is pure: the same rows and options give the same
// trace.
func Build(rows Rows, opts Options) TurnTrace {
	traces := map[int]*turn.PolicyTrace{}
	for n, d := range rows.StepDiag {
		if t := policyTrace(d.PolicyTraceJSON); t != nil {
			traces[n] = t
		}
	}
	cat := newCatalog(rows.Snapshot, rows.Steps, traces)
	perStep, total := phaseTimes(rows.Steps, rows.Egress)
	reasons := breakReasons(rows)
	config := buildConfig(rows, cat)
	diagnosis, stepClass := diagnose(rows, signals(rows, traces, reasons, config.Verified, cat))

	t := TurnTrace{
		SchemaVersion: SchemaVersion,
		Kind:          Kind,
		Content:       ContentStructural,
		Turn:          buildTurn(rows),
		Config:        config,
		Totals:        buildTotals(rows, total),
		Steps:         make([]Step, 0, len(rows.Steps)),
		Egress:        buildEgress(rows.Egress),
		Mandates:      buildMandates(rows.Mandates),
		Diagnosis:     diagnosis,
	}
	for _, k := range rows.Events {
		t.Events = append(t.Events, closedValue(string(k), eventKinds))
	}
	for _, k := range rows.FollowUps {
		t.FollowUps = append(t.FollowUps, closedValue(string(k), eventKinds))
	}
	t.Draft = draftShape(rows.Draft)
	for i, st := range rows.Steps {
		s := Step{
			N:       st.N,
			Kind:    closedValue(string(st.Kind), stepKinds),
			TMs:     st.StartedMs - rows.Turn.CreatedAtMs,
			Outcome: closedValue(st.Outcome, stepOutcomes),
			Code:    token(st.Code),
			Signal:  stepClass[st.N],
		}
		ended := st.EndedMs != 0 && st.EndedMs >= st.StartedMs
		if ended {
			s.WallMs = ptr(st.EndedMs - st.StartedMs)
		}
		switch {
		case isModelStep(st.Kind):
			s.ModelStep = modelStep(st, rows.StepDiag[st.N], reasons[st.N], cat)
		case st.Kind == store.StepTool:
			s.ToolStep = toolStep(st, traces[st.N], cat)
			if ended {
				p := perStep[i]
				s.ToolStep.RPCMs, s.ToolStep.SimMs, s.ToolStep.ENSMs = ptr(p[phaseRPC]), ptr(p[phaseSim]), ptr(p[phaseENS])
				s.ToolStep.WebMs, s.ToolStep.DetectorMs = ptr(p[phaseWeb]), ptr(p[phaseDetector])
			}
		}
		t.Steps = append(t.Steps, s)
	}
	if opts.Content >= UserMessage {
		t.Content = ContentModelView
		t.ModelView = modelView(rows, traces, cat, opts.Content >= StepContent)
	}
	return t
}

func ptr[T any](v T) *T { return &v }

// clone copies the value behind p, so a trace shares no memory with its rows.
func clone[T any](p *T) *T {
	if p == nil {
		return nil
	}
	return ptr(*p)
}

func buildTurn(rows Rows) Turn {
	r := rows.Turn
	t := Turn{
		ID:             r.ID,
		ConversationID: r.ConversationID,
		TurnSeq:        r.TurnSeq,
		State:          closedValue(string(r.State), turnStates),
		OutcomeCode:    token(r.OutcomeCode),
		CreatedAtMs:    r.CreatedAtMs,
		Diagnostics:    rows.Diag != nil,
	}
	// Startup recovery rewrites the update time of a turn it marks interrupted, so only a
	// finished turn's update time is its final write.
	if turn.ReplaysSteps(r.State, false) {
		t.WallMs = ptr(r.UpdatedAtMs - r.CreatedAtMs)
	}
	if d := rows.Diag; d != nil {
		t.TriggerKind = closedValue(d.TriggerKind, triggerKinds)
		t.PrivacyMode = closedValue(d.PrivacyMode, privacyModes)
		t.ProfileName = d.ProfileName
		t.BuildRevision = d.BuildRevision
		t.ExplainOnly, t.Stream = ptr(d.ExplainOnly), ptr(d.Stream)
		t.Budgets = &Budgets{MaxModelSteps: d.MaxModelSteps, MaxToolCalls: d.MaxToolCalls, MaxCallsPerStep: d.MaxCallsPerStep}
		t.IngressMs, t.ScreenMs, t.ProbeCountEnd = clone(d.IngressMs), clone(d.ScreenMs), clone(d.ProbeCountEnd)
	}
	return t
}

// buildConfig reports the turn's config hash and, from the snapshot, what it hashes. The
// destination fingerprint never leaves the snapshot (spec 2.2 rule 6, Section 4.2).
func buildConfig(rows Rows, cat *catalog) Config {
	c := Config{ConfigHash: rows.Turn.ConfigHash}
	if c.ConfigHash != "" && !isHash(c.ConfigHash) {
		c.ConfigHash = Other
	}
	s := rows.Snapshot
	if s == nil {
		return c
	}
	c.ModelID = s.ModelID
	c.Wire = closedValue(s.Wire, wires)
	hash := turn.ConfigHashOf(s.SystemPrompt, []byte(s.CatalogJSON), s.Wire, s.DestinationFingerprint)
	c.Verified = ptr(s.ConfigHash == rows.Turn.ConfigHash && hash == s.ConfigHash)
	c.Tools = clone(cat.count)
	return c
}

func buildTotals(rows Rows, p phases) Totals {
	t := Totals{
		DetectorMs: p[phaseDetector], RPCMs: p[phaseRPC], ENSMs: p[phaseENS],
		SimMs: p[phaseSim], WebMs: p[phaseWeb], ModelMs: p[phaseModel],
	}
	// sum adds v to *total, which stays nil until a step measures the value.
	sum := func(total **int, v *int) {
		if v == nil {
			return
		}
		if *total == nil {
			*total = new(int)
		}
		**total += *v
	}
	var ratioReused, ratioBytes int
	for _, st := range rows.Steps {
		switch {
		case isModelStep(st.Kind):
			t.ModelSteps++
		case st.Kind == store.StepTool:
			t.ToolCalls++
		}
		t.PromptTokens += st.PromptTokens
		t.OutputTokens += st.OutputTokens
		d, ok := rows.StepDiag[st.N]
		if !ok || !isModelStep(st.Kind) {
			continue
		}
		sum(&t.CacheReadTokens, d.CacheReadTokens)
		sum(&t.PrefixReusedBytes, d.PrefixReusedBytes)
		sum(&t.RequestBytes, d.RequestBytes)
		sum(&t.Retries, d.RetryCount)
		if d.PrefixReusedBytes != nil && d.RequestBytes != nil {
			ratioReused += *d.PrefixReusedBytes
			ratioBytes += *d.RequestBytes
		}
	}
	if ratioBytes > 0 {
		t.PrefixReuseRatio = ptr(math.Round(float64(ratioReused)/float64(ratioBytes)*10000) / 10000)
	}
	return t
}

func modelStep(st store.TurnStep, d store.StepDiagnostics, reason string, cat *catalog) *ModelStep {
	m := &ModelStep{
		TTFTMs:            clone(d.TTFTMs),
		RetryCount:        clone(d.RetryCount),
		FinishReason:      closedValue(d.FinishReason, finishClasses),
		PromptTokens:      st.PromptTokens,
		OutputTokens:      st.OutputTokens,
		CacheReadTokens:   clone(d.CacheReadTokens),
		RequestBytes:      clone(d.RequestBytes),
		PrefixReusedBytes: clone(d.PrefixReusedBytes),
		PrefixBreakIndex:  clone(d.PrefixBreakIndex),
		PrefixBreakReason: reason,
		Calls:             make([]CallShape, 0, len(st.Calls)),
	}
	for _, c := range st.Calls {
		m.Calls = append(m.Calls, CallShape{Tool: cat.toolName(c.Name), ArgsShape: argsShape(c.Args, cat.schemaOf(c.Name))})
	}
	return m
}

func toolStep(st store.TurnStep, tr *turn.PolicyTrace, cat *catalog) *ToolStep {
	s := cat.schemaOf(st.Tool)
	return &ToolStep{
		Tool:      cat.stepToolName(st),
		ArgsShape: argsShape([]byte(st.ArgsJSON), s),
		Result:    resultView(st.ResultJSON, s),
		Policy:    tr,
	}
}

// buildEgress adds up the egress rows by purpose and destination class, in the order each
// group first appears.
func buildEgress(rows []store.EgressAttempt) []Egress {
	out := []Egress{}
	index := map[[2]string]int{}
	for _, r := range rows {
		purpose := Other
		if r.Purpose.Valid() {
			purpose = string(r.Purpose)
		}
		class := "unknown"
		if r.Party != "" {
			class = Other
			if r.Party.Valid() {
				class = string(r.Party)
			}
		}
		k := [2]string{purpose, class}
		i, ok := index[k]
		if !ok {
			i = len(out)
			index[k] = i
			out = append(out, Egress{Purpose: purpose, Class: class, Outcomes: map[string]int{}})
		}
		g := &out[i]
		g.Attempts++
		g.RequestBytes += r.RequestBytes
		g.Outcomes[closedValue(string(r.Outcome), egressOutcomes)]++
		s := parseSummary(r.Summary)
		for _, n := range []*int{s.RawAddresses, s.RawHex64} {
			if n == nil {
				continue
			}
			if g.RawValueCount == nil {
				g.RawValueCount = new(int)
			}
			*g.RawValueCount += *n
		}
	}
	return out
}

func buildMandates(kinds []store.MandateKind) Mandates {
	var m Mandates
	for _, k := range kinds {
		switch k {
		case store.MandateAsked:
			m.Asked++
		case store.MandateApproved:
			m.Approved++
		case store.MandateSigned:
			m.Signed++
		}
	}
	return m
}

// modelView is the model-view data of the turn. With steps it adds each step's content,
// except the result of a tool whose stored trace says it ingests page text, or that has no
// trace and so may.
func modelView(rows Rows, traces map[int]*turn.PolicyTrace, cat *catalog, steps bool) *ModelView {
	v := &ModelView{UserText: rows.Turn.ScreenedUserText, Environment: rows.Turn.Environment}
	if !steps {
		return v
	}
	v.AssistantText = rows.Turn.AssistantText
	v.Steps = make([]StepView, 0, len(rows.Steps))
	for _, st := range rows.Steps {
		c := StepView{N: st.N, Text: st.Text}
		switch {
		case isModelStep(st.Kind):
			for _, call := range st.Calls {
				c.Calls = append(c.Calls, CallView{Tool: cat.toolName(call.Name), Args: string(call.Args)})
			}
		case st.Kind == store.StepTool:
			c.Args = st.ArgsJSON
			if tr := traces[st.N]; tr != nil && tr.Spec != nil && !tr.Spec.Ingests {
				c.Result = st.ResultJSON
			} else if st.ResultJSON != "" {
				c.ResultWithheld = true
			}
		}
		v.Steps = append(v.Steps, c)
	}
	return v
}
