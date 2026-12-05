package report

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	ostore "accesslayer/internal/observe/store"
	"accesslayer/internal/turntrace"
)

// LoadTrace reads and traces one turn.
func LoadTrace(ctx context.Context, r *ostore.Reader, turnID string, content turntrace.Content) (turntrace.TurnTrace, error) {
	rows, err := turntrace.Load(ctx, r, turnID)
	if err != nil {
		return turntrace.TurnTrace{}, err
	}
	return turntrace.Build(rows, turntrace.Options{Content: content}), nil
}

// FailuresOnly keeps the steps of t that carry a signal, and their model-view data.
func FailuresOnly(t turntrace.TurnTrace) turntrace.TurnTrace {
	keep := map[int]bool{}
	steps := []turntrace.Step{}
	for _, s := range t.Steps {
		if s.Signal != "" {
			keep[s.N] = true
			steps = append(steps, s)
		}
	}
	t.Steps = steps
	if v := t.ModelView; v != nil && v.Steps != nil {
		mv := *v
		mv.Steps = slices.DeleteFunc(slices.Clone(v.Steps), func(s turntrace.StepView) bool { return !keep[s.N] })
		t.ModelView = &mv
	}
	return t
}

// barWidth is the width of the text bar of a step.
const barWidth = 30

// timeScale is the common scale of the step bars: the end of the last step or the wall time
// of the turn, whichever is later.
func timeScale(t turntrace.TurnTrace) int64 {
	var end int64
	if t.Turn.WallMs != nil {
		end = *t.Turn.WallMs
	}
	for _, s := range t.Steps {
		e := s.TMs
		if s.WallMs != nil {
			e += *s.WallMs
		}
		end = max(end, e)
	}
	return end
}

// bar draws one step on the common scale: '#' for its time, with '-' for the wait before the
// first byte of a model step, and '?' at its start when it did not end.
func bar(s turntrace.Step, scale int64) string {
	cells := []byte(strings.Repeat(" ", barWidth))
	col := func(ms int64) int {
		if scale <= 0 {
			return 0
		}
		return int(min(max(ms*barWidth/scale, 0), barWidth-1))
	}
	start := col(s.TMs)
	if s.WallMs == nil {
		cells[start] = '?'
		return string(cells)
	}
	end := max(col(s.TMs+*s.WallMs), start)
	wait := start - 1
	if m := s.ModelStep; m != nil && m.TTFTMs != nil {
		wait = col(s.TMs + *m.TTFTMs)
	}
	for i := start; i <= end; i++ {
		cells[i] = '#'
		if i < wait {
			cells[i] = '-'
		}
	}
	return string(cells)
}

// rawValues adds up the raw addresses and hashes that the journal counted in requests to a
// remote party, nil when no row counted them.
func rawValues(t turntrace.TurnTrace) *int {
	var n *int
	for _, e := range t.Egress {
		if e.RawValueCount == nil {
			continue
		}
		if n == nil {
			n = new(int)
		}
		*n += *e.RawValueCount
	}
	return n
}

func verifiedText(c turntrace.Config) string {
	switch {
	case c.Verified == nil:
		return "no snapshot"
	case *c.Verified:
		return "verified"
	}
	return "UNVERIFIED"
}

func modelDetail(m *turntrace.ModelStep) string {
	parts := []string{"finish " + orDash(m.FinishReason), "ttft " + optInt(m.TTFTMs), "tokens " + strconv.Itoa(m.PromptTokens) + "/" + strconv.Itoa(m.OutputTokens)}
	if m.RetryCount != nil && *m.RetryCount > 0 {
		parts = append(parts, "retries "+strconv.Itoa(*m.RetryCount))
	}
	if m.PrefixBreakIndex != nil {
		parts = append(parts, "prefix break at "+strconv.Itoa(*m.PrefixBreakIndex)+" "+orDash(m.PrefixBreakReason))
	}
	if len(m.Calls) > 0 {
		calls := make([]string, 0, len(m.Calls))
		for _, c := range m.Calls {
			calls = append(calls, c.Tool+shapeText(c.ArgsShape))
		}
		parts = append(parts, "calls "+strings.Join(calls, " "))
	}
	return strings.Join(parts, "  ")
}

// resultText prints a result; its status only when it is not the step's outcome.
func resultText(r *turntrace.Result, outcome string) string {
	if r == nil {
		return "no result"
	}
	var parts []string
	if r.Status != outcome {
		parts = append(parts, "status "+orDash(r.Status))
	}
	if r.Code != "" {
		parts = append(parts, r.Code)
	}
	s := strings.Join(parts, " ")
	if r.Field != "" || r.Problem != "" {
		s += " field " + orDash(r.Field) + ": " + orDash(r.Problem)
	}
	return strings.TrimSpace(s + " (" + strconv.Itoa(r.DataBytes) + " bytes)")
}

func toolDetail(ts *turntrace.ToolStep, outcome string) string {
	parts := []string{ts.Tool + shapeText(ts.ArgsShape), resultText(ts.Result, outcome)}
	if p := ts.Policy; p != nil && p.Gate != "tool" {
		parts = append(parts, "gate "+orDash(p.Gate)+" "+orDash(p.Rule))
	}
	for _, ph := range []struct {
		name string
		ms   *int64
	}{{"rpc", ts.RPCMs}, {"ens", ts.ENSMs}, {"sim", ts.SimMs}, {"web", ts.WebMs}, {"detector", ts.DetectorMs}} {
		if ph.ms != nil && *ph.ms > 0 {
			parts = append(parts, ph.name+" "+strconv.FormatInt(*ph.ms, 10)+" ms")
		}
	}
	return strings.Join(parts, "  ")
}

func stepDetail(s turntrace.Step) string {
	var d string
	switch {
	case s.ModelStep != nil:
		d = modelDetail(s.ModelStep)
	case s.ToolStep != nil:
		d = toolDetail(s.ToolStep, s.Outcome)
	}
	if s.Code != "" && (s.ToolStep == nil || s.ToolStep.Result == nil || s.ToolStep.Result.Code != s.Code) {
		d = "code " + s.Code + "  " + d
	}
	if s.Signal != "" {
		d += "  [" + s.Signal + "]"
	}
	return d
}

// indent prints text that may hold line breaks, with each further line indented.
func indent(text, pad string) string {
	return strings.ReplaceAll(text, "\n", "\n"+pad)
}

// ShowText writes the text form of a trace: the header, one line for each step with its bar,
// the policy of each stopped call, the diagnosis, the egress and the mandates, then the
// model view when the trace has one.
func ShowText(w io.Writer, t turntrace.TurnTrace) error {
	var b strings.Builder
	tu, c, to := t.Turn, t.Config, t.Totals
	fmt.Fprintf(&b, "turn %s  conversation %s  #%d  %s", tu.ID, tu.ConversationID, tu.TurnSeq, orDash(tu.State))
	if tu.OutcomeCode != "" {
		fmt.Fprintf(&b, "  code %s", tu.OutcomeCode)
	}
	fmt.Fprintf(&b, "\ncontent %s\n", t.Content)
	fmt.Fprintf(&b, "model %s  profile %s  wire %s  mode %s  config %s (%s, %s tools)\n",
		orDash(c.ModelID), orDash(tu.ProfileName), orDash(c.Wire), orDash(tu.PrivacyMode), shortHash(c.ConfigHash), verifiedText(c), optInt(c.Tools))
	if !tu.Diagnostics {
		b.WriteString("No diagnostics were recorded for this turn.\n")
	} else {
		budgets := dash
		if bu := tu.Budgets; bu != nil {
			budgets = fmt.Sprintf("%d steps, %d calls, %d per step", bu.MaxModelSteps, bu.MaxToolCalls, bu.MaxCallsPerStep)
		}
		fmt.Fprintf(&b, "trigger %s  budgets %s  explain only %s  stream %s  ingress %s ms  screen %s ms  probes %s  build %s\n",
			orDash(tu.TriggerKind), budgets, optBool(tu.ExplainOnly, "on", "off"), optBool(tu.Stream, "on", "off"),
			optInt(tu.IngressMs), optInt(tu.ScreenMs), optInt(tu.ProbeCountEnd), orDash(tu.BuildRevision))
	}
	if len(t.Events) > 0 {
		fmt.Fprintf(&b, "events carried %s\n", strings.Join(t.Events, ", "))
	}
	if len(t.FollowUps) > 0 {
		fmt.Fprintf(&b, "follow-ups claimed %s\n", strings.Join(t.FollowUps, ", "))
	}
	raw := rawValues(t)
	fmt.Fprintf(&b, "wall %s ms  steps %d model, %d tool  tokens %d in, %d out  cached %s  prefix reuse %s  retries %s\n",
		optInt(tu.WallMs), to.ModelSteps, to.ToolCalls, to.PromptTokens, to.OutputTokens, optInt(to.CacheReadTokens), percent(to.PrefixReuseRatio), optInt(to.Retries))
	fmt.Fprintf(&b, "time model %d ms  rpc %d ms  ens %d ms  sim %d ms  web %d ms  detector %d ms\n", to.ModelMs, to.RPCMs, to.ENSMs, to.SimMs, to.WebMs, to.DetectorMs)
	if raw != nil && *raw > 0 {
		fmt.Fprintf(&b, "WARNING: raw values sent to a remote party: %d\n", *raw)
	} else {
		fmt.Fprintf(&b, "raw values sent to a remote party: %s\n", optInt(raw))
	}

	scale := timeScale(t)
	fmt.Fprintf(&b, "\nsteps (bar scale 0 to %d ms)\n", scale)
	if len(t.Steps) == 0 {
		b.WriteString("  (no steps)\n")
	} else {
		rows := [][]string{{"n", "kind", "start", "wall"}}
		for _, s := range t.Steps {
			rows = append(rows, []string{strconv.Itoa(s.N), s.Kind, strconv.FormatInt(s.TMs, 10), optInt(s.WallMs)})
		}
		widths := columnWidths(rows)
		for i, r := range rows {
			fmt.Fprintf(&b, "  %*s  %-*s  %*s  %*s  ", widths[0], r[0], widths[1], r[1], widths[2], r[2], widths[3], r[3])
			if i == 0 {
				fmt.Fprintf(&b, "|%-*s| outcome / detail\n", barWidth, "bar")
				continue
			}
			s := t.Steps[i-1]
			fmt.Fprintf(&b, "|%s| %-7s %s\n", bar(s, scale), s.Outcome, stepDetail(s))
		}
	}

	stopped := false
	for _, s := range t.Steps {
		ts := s.ToolStep
		if ts == nil || ts.Policy == nil || ts.Policy.Gate == "tool" {
			continue
		}
		if !stopped {
			b.WriteString("\npolicy of stopped calls\n")
			stopped = true
		}
		fmt.Fprintf(&b, "  step %d  %s  gate %s  rule %s\n", s.N, ts.Tool, orDash(ts.Policy.Gate), orDash(ts.Policy.Rule))
		for _, l := range turntrace.PolicyLines(*ts.Policy) {
			b.WriteString("    " + l + "\n")
		}
	}

	d := t.Diagnosis
	fmt.Fprintf(&b, "\ndiagnosis  class %s  first failure step %s  recovery %s\n", d.Class, optInt(d.FirstFailureStep), orDash(d.Recovery))
	for _, s := range d.Signals {
		where := "turn"
		if s.Step != nil {
			where = "step " + strconv.Itoa(*s.Step)
		}
		fmt.Fprintf(&b, "  %s  %s  %s  %s\n", where, orDash(s.Tool), s.Code, s.Class)
	}

	b.WriteString("\negress\n")
	if len(t.Egress) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, e := range t.Egress {
		fmt.Fprintf(&b, "  %s  %s  attempts %d  %d bytes  %s  raw values %s\n", e.Purpose, e.Class, e.Attempts, e.RequestBytes, countsText(e.Outcomes, " "), optInt(e.RawValueCount))
	}
	fmt.Fprintf(&b, "mandates  asked %d  approved %d  signed %d\n", t.Mandates.Asked, t.Mandates.Approved, t.Mandates.Signed)

	if v := t.ModelView; v != nil {
		b.WriteString("\nmodel view (what the model received or wrote)\n")
		fmt.Fprintf(&b, "  user text: %s\n", indent(v.UserText, "    "))
		fmt.Fprintf(&b, "  environment: %s\n", indent(v.Environment, "    "))
		for _, s := range v.Steps {
			writeStepView(&b, s, "  ")
		}
		if v.AssistantText != "" {
			fmt.Fprintf(&b, "  assistant text: %s\n", indent(v.AssistantText, "    "))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func writeStepView(b *strings.Builder, s turntrace.StepView, pad string) {
	p := fmt.Sprintf("%sstep %d ", pad, s.N)
	if s.Text != "" {
		fmt.Fprintf(b, "%stext: %s\n", p, indent(s.Text, pad+"  "))
	}
	for _, c := range s.Calls {
		fmt.Fprintf(b, "%scall %s %s\n", p, c.Tool, c.Args)
	}
	if s.Args != "" {
		fmt.Fprintf(b, "%sargs %s\n", p, s.Args)
	}
	switch {
	case s.ResultWithheld:
		fmt.Fprintf(b, "%sresult withheld: the tool may return web page text\n", p)
	case s.Result != "":
		fmt.Fprintf(b, "%sresult %s\n", p, s.Result)
	}
}

// ShowBrief is the short form of a trace for a coding agent, at most BriefCap bytes: the
// turn, the diagnosis, the first failing step with its tool, gate, rule, argument shape and
// result, the key totals, and then each signal while they fit.
func ShowBrief(t turntrace.TurnTrace) string {
	tu, d, to := t.Turn, t.Diagnosis, t.Totals
	head := []string{
		fmt.Sprintf("turn=%s seq=%d state=%s mode=%s model=%s diagnostics=%t", tu.ID, tu.TurnSeq, orDash(tu.State), orDash(tu.PrivacyMode), orDash(t.Config.ModelID), tu.Diagnostics),
		fmt.Sprintf("diag=%s first=%s recovery=%s signals=%d", d.Class, optInt(d.FirstFailureStep), orDash(d.Recovery), len(d.Signals)),
	}
	if d.FirstFailureStep != nil {
		if i := slices.IndexFunc(t.Steps, func(s turntrace.Step) bool { return s.N == *d.FirstFailureStep }); i >= 0 {
			head = append(head, "fail "+stepBrief(t.Steps[i]))
		}
	}
	if tu.OutcomeCode != "" {
		head = append(head, "turn_code="+tu.OutcomeCode)
	}
	head = append(head, fmt.Sprintf("totals model_steps=%d tool_calls=%d tokens=%d/%d cached=%s reuse=%s retries=%s wall=%sms raw=%s",
		to.ModelSteps, to.ToolCalls, to.PromptTokens, to.OutputTokens, optInt(to.CacheReadTokens), ratio(to.PrefixReuseRatio), optInt(to.Retries), optInt(tu.WallMs), optInt(rawValues(t))))
	items := make([]string, 0, len(d.Signals))
	for _, s := range d.Signals {
		items = append(items, "sig "+signalRef(s)+" "+s.Class)
	}
	return capLines(BriefCap, head, items)
}

// stepBrief is one step in key=value form.
func stepBrief(s turntrace.Step) string {
	parts := []string{"step=" + strconv.Itoa(s.N), "kind=" + s.Kind, "outcome=" + orDash(s.Outcome)}
	if s.Code != "" {
		parts = append(parts, "code="+s.Code)
	}
	if ts := s.ToolStep; ts != nil {
		parts = append(parts, "tool="+orDash(ts.Tool))
		if p := ts.Policy; p != nil {
			parts = append(parts, "gate="+orDash(p.Gate))
			if p.Rule != "" {
				parts = append(parts, "rule="+p.Rule)
			}
		}
		parts = append(parts, "args="+shapeText(ts.ArgsShape))
		if r := ts.Result; r != nil {
			parts = append(parts, "result="+orDash(r.Status))
			if r.Retry != "" {
				parts = append(parts, "retry="+r.Retry)
			}
			if r.Field != "" || r.Problem != "" {
				parts = append(parts, "field="+orDash(r.Field), "problem="+strconv.Quote(orDash(r.Problem)))
			}
		}
	}
	if m := s.ModelStep; m != nil {
		parts = append(parts, "finish="+orDash(m.FinishReason), "retries="+optInt(m.RetryCount), "ttft="+optInt(m.TTFTMs))
		if m.PrefixBreakIndex != nil {
			parts = append(parts, "break="+strconv.Itoa(*m.PrefixBreakIndex), "break_reason="+orDash(m.PrefixBreakReason))
		}
		for i, c := range m.Calls {
			if i == maxShapeKeys {
				parts = append(parts, "+"+strconv.Itoa(len(m.Calls)-maxShapeKeys)+" calls")
				break
			}
			parts = append(parts, "call="+c.Tool+shapeText(c.ArgsShape))
		}
	}
	if s.Signal != "" {
		parts = append(parts, "signal="+s.Signal)
	}
	return strings.Join(parts, " ")
}

// StepDetail is one step of a trace with the policy sentences of its call. Its JSON field
// order is the struct order.
type StepDetail struct {
	SchemaVersion int            `json:"schema_version"`
	Kind          string         `json:"kind"`
	Content       string         `json:"content"`
	TurnID        string         `json:"turn_id"`
	Step          turntrace.Step `json:"step"`
	// PolicyLines explain the call's policy trace, empty for a step without one.
	PolicyLines []string            `json:"policy_lines"`
	ModelView   *turntrace.StepView `json:"model_view,omitempty"`
}

// NewStepDetail picks step n of t. ok is false when t has no such step.
func NewStepDetail(t turntrace.TurnTrace, n int) (d StepDetail, ok bool) {
	i := slices.IndexFunc(t.Steps, func(s turntrace.Step) bool { return s.N == n })
	if i < 0 {
		return StepDetail{}, false
	}
	d = StepDetail{SchemaVersion: SchemaVersion, Kind: KindStep, Content: t.Content, TurnID: t.Turn.ID, Step: t.Steps[i], PolicyLines: []string{}}
	if ts := d.Step.ToolStep; ts != nil && ts.Policy != nil {
		d.PolicyLines = turntrace.PolicyLines(*ts.Policy)
	}
	if v := t.ModelView; v != nil {
		if j := slices.IndexFunc(v.Steps, func(s turntrace.StepView) bool { return s.N == n }); j >= 0 {
			sv := v.Steps[j]
			d.ModelView = &sv
		}
	}
	return d, true
}

// StepNumbers lists the step numbers of a trace, for an error that names the valid ones.
func StepNumbers(t turntrace.TurnTrace) string {
	ns := make([]string, 0, len(t.Steps))
	for _, s := range t.Steps {
		ns = append(ns, strconv.Itoa(s.N))
	}
	return strings.Join(ns, ", ")
}

// StepText writes the text form of one step.
func StepText(w io.Writer, d StepDetail) error {
	var b strings.Builder
	s := d.Step
	fmt.Fprintf(&b, "turn %s  step %d  content %s\n", d.TurnID, s.N, d.Content)
	fmt.Fprintf(&b, "kind %s  start %d ms  wall %s ms  outcome %s  code %s  signal %s\n", s.Kind, s.TMs, optInt(s.WallMs), orDash(s.Outcome), orDash(s.Code), orDash(s.Signal))
	if m := s.ModelStep; m != nil {
		fmt.Fprintf(&b, "finish %s  ttft %s ms  retries %s  tokens %d in, %d out  cached %s\n", orDash(m.FinishReason), optInt(m.TTFTMs), optInt(m.RetryCount), m.PromptTokens, m.OutputTokens, optInt(m.CacheReadTokens))
		fmt.Fprintf(&b, "request %s bytes  prefix reused %s bytes  break %s %s\n", optInt(m.RequestBytes), optInt(m.PrefixReusedBytes), optInt(m.PrefixBreakIndex), orDash(m.PrefixBreakReason))
		for _, c := range m.Calls {
			fmt.Fprintf(&b, "call %s %s\n", c.Tool, shapeText(c.ArgsShape))
		}
	}
	if ts := s.ToolStep; ts != nil {
		fmt.Fprintf(&b, "tool %s  args %s\n", ts.Tool, shapeText(ts.ArgsShape))
		if r := ts.Result; r != nil {
			fmt.Fprintf(&b, "result status %s  code %s  retry %s  data %d bytes  field %s  problem %s\n", orDash(r.Status), orDash(r.Code), orDash(r.Retry), r.DataBytes, orDash(r.Field), orDash(r.Problem))
		} else {
			b.WriteString("result none\n")
		}
		fmt.Fprintf(&b, "time rpc %s ms  ens %s ms  sim %s ms  web %s ms  detector %s ms\n", optInt(ts.RPCMs), optInt(ts.ENSMs), optInt(ts.SimMs), optInt(ts.WebMs), optInt(ts.DetectorMs))
		if p := ts.Policy; p != nil {
			c := p.Counters
			fmt.Fprintf(&b, "gate %s  rule %s  ran %t  known %t\n", orDash(p.Gate), orDash(p.Rule), p.Ran, p.Known)
			fmt.Fprintf(&b, "counters model steps %d  tool calls %d  repeats %d  fail streak %d  effect latched %t  over cap %t  last step %t\n",
				c.ModelSteps, c.ToolCalls, c.RepeatCount, c.FailStreak, c.EffectLatched, c.OverCap, c.LastStep)
			if in := p.Policy; in != nil {
				fmt.Fprintf(&b, "policy answer %s  code %s  turn kind %s  explain only %t\n", orDash(in.Answer), orDash(in.Code), orDash(in.TurnKind), in.ExplainOnly)
			}
		} else {
			b.WriteString("no policy trace\n")
		}
	}
	for _, l := range d.PolicyLines {
		b.WriteString("  " + l + "\n")
	}
	if d.ModelView != nil {
		b.WriteString("model view\n")
		writeStepView(&b, *d.ModelView, "  ")
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// StepBrief is the short form of one step.
func StepBrief(d StepDetail) string {
	head := []string{"turn=" + d.TurnID + " " + stepBrief(d.Step)}
	return capLines(BriefCap, head, d.PolicyLines)
}
