package report

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"accesslayer/internal/turntrace"
)

// Target is one side of a diff: a turn, or the turns of a cohort whose Field equals Value.
type Target struct {
	TurnID string
	Field  string
	Value  string
}

// IsTurn reports whether the target is a turn.
func (t Target) IsTurn() bool { return t.TurnID != "" }

// String prints the target as the command line names it.
func (t Target) String() string {
	if t.IsTurn() {
		return "turn:" + t.TurnID
	}
	return "cohort:" + t.Field + "=" + t.Value
}

// ErrTarget is the error of a diff target that is not turn:<id> or cohort:<field>=<value>.
var ErrTarget = errors.New("a diff target is turn:<id> or cohort:<field>=<value>, with field config_hash, model_id, profile_name or privacy_mode")

// ParseTarget reads turn:<id> or cohort:<field>=<value>.
func ParseTarget(s string) (Target, error) {
	if id, ok := strings.CutPrefix(s, "turn:"); ok && id != "" {
		return Target{TurnID: id}, nil
	}
	if kv, ok := strings.CutPrefix(s, "cohort:"); ok {
		field, value, ok := strings.Cut(kv, "=")
		if ok && slices.Contains(CohortFields, field) {
			return Target{Field: field, Value: value}, nil
		}
	}
	return Target{}, ErrTarget
}

// SelectCohort keeps the samples whose cohort field equals value. A config hash also matches
// by a prefix of at least 12 digits, the short form the text output prints.
func SelectCohort(samples []Sample, field, value string) []Sample {
	var out []Sample
	for _, s := range samples {
		v := cohortOf(s.Trace).field(field)
		if v == value || field == "config_hash" && len(value) >= 12 && strings.HasPrefix(v, value) {
			out = append(out, s)
		}
	}
	return out
}

// Change is one value of the two sides of a diff, null when a side has none.
type Change struct {
	Name string   `json:"name"`
	A    *float64 `json:"a"`
	B    *float64 `json:"b"`
}

func num[T int | int64](v T) *float64 {
	f := float64(v)
	return &f
}

func optNum[T int | int64](p *T) *float64 {
	if p == nil {
		return nil
	}
	return num(*p)
}

func numText(p *float64) string {
	if p == nil {
		return dash
	}
	return strconv.FormatFloat(*p, 'f', -1, 64)
}

func sameNum(a, b *float64) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// TurnDiff compares two turns (spec Section 7.6). Its JSON field order is the struct order.
type TurnDiff struct {
	SchemaVersion int           `json:"schema_version"`
	Kind          string        `json:"kind"`
	A             DiffTurn      `json:"a"`
	B             DiffTurn      `json:"b"`
	Steps         []StepPair    `json:"steps"`
	Totals        []Change      `json:"totals"`
	Diagnosis     DiagnosisDiff `json:"diagnosis"`
}

// DiffTurn names one side of a turn diff.
type DiffTurn struct {
	ID             string `json:"id"`
	ConversationID string `json:"conversation_id"`
	TurnSeq        int    `json:"turn_seq"`
	State          string `json:"state"`
	Class          string `json:"class"`
}

// StepPair holds the steps of the two turns at one position. A side is null past the end
// of its turn.
type StepPair struct {
	Position int       `json:"position"`
	A        *StepSide `json:"a"`
	B        *StepSide `json:"b"`
	Same     bool      `json:"same"`
}

// StepSide is the part of a step that a diff compares.
type StepSide struct {
	N       int    `json:"n"`
	Kind    string `json:"kind"`
	Tool    string `json:"tool"`
	Outcome string `json:"outcome"`
	Code    string `json:"code"`
	Signal  string `json:"signal"`
}

// DiagnosisDiff compares two diagnoses. OnlyA and OnlyB hold the signals of one side that
// the other side has no signal with the same tool, code and class for.
type DiagnosisDiff struct {
	Class            [2]string          `json:"class"`
	FirstFailureStep [2]*int            `json:"first_failure_step"`
	Recovery         [2]string          `json:"recovery"`
	OnlyA            []turntrace.Signal `json:"only_a"`
	OnlyB            []turntrace.Signal `json:"only_b"`
}

func stepSide(s turntrace.Step) *StepSide {
	out := &StepSide{N: s.N, Kind: s.Kind, Outcome: s.Outcome, Code: s.Code, Signal: s.Signal}
	if s.ToolStep != nil {
		out.Tool = s.ToolStep.Tool
	}
	return out
}

func diffTurn(t turntrace.TurnTrace) DiffTurn {
	return DiffTurn{ID: t.Turn.ID, ConversationID: t.Turn.ConversationID, TurnSeq: t.Turn.TurnSeq, State: t.Turn.State, Class: t.Diagnosis.Class}
}

func totalsOf(t turntrace.TurnTrace) []Change {
	to := t.Totals
	ratio := (*float64)(nil)
	if to.PrefixReuseRatio != nil {
		r := *to.PrefixReuseRatio
		ratio = &r
	}
	return []Change{
		{Name: "wall_ms", A: optNum(t.Turn.WallMs)}, {Name: "model_steps", A: num(to.ModelSteps)}, {Name: "tool_calls", A: num(to.ToolCalls)},
		{Name: "prompt_tokens", A: num(to.PromptTokens)}, {Name: "output_tokens", A: num(to.OutputTokens)}, {Name: "cache_read_tokens", A: optNum(to.CacheReadTokens)},
		{Name: "prefix_reused_bytes", A: optNum(to.PrefixReusedBytes)}, {Name: "request_bytes", A: optNum(to.RequestBytes)}, {Name: "prefix_reuse_ratio", A: ratio},
		{Name: "retries", A: optNum(to.Retries)}, {Name: "detector_ms", A: num(to.DetectorMs)}, {Name: "rpc_ms", A: num(to.RPCMs)}, {Name: "ens_ms", A: num(to.ENSMs)},
		{Name: "sim_ms", A: num(to.SimMs)}, {Name: "web_ms", A: num(to.WebMs)}, {Name: "model_ms", A: num(to.ModelMs)},
	}
}

type signalKey struct{ tool, code, class string }

// onlyIn returns the signals of a that b has no matching signal for, matching each signal
// of b at most once.
func onlyIn(a, b []turntrace.Signal) []turntrace.Signal {
	left := map[signalKey]int{}
	for _, s := range b {
		left[signalKey{s.Tool, s.Code, s.Class}]++
	}
	out := []turntrace.Signal{}
	for _, s := range a {
		k := signalKey{s.Tool, s.Code, s.Class}
		if left[k] > 0 {
			left[k]--
			continue
		}
		out = append(out, s)
	}
	return out
}

// BuildTurnDiff compares turn a with turn b: the steps by position, the totals that differ,
// and the diagnosis. With failuresOnly it keeps the positions where a side has a signal.
func BuildTurnDiff(a, b turntrace.TurnTrace, failuresOnly bool) TurnDiff {
	out := TurnDiff{SchemaVersion: SchemaVersion, Kind: KindTurnDiff, A: diffTurn(a), B: diffTurn(b), Steps: []StepPair{}, Totals: []Change{}}
	for i := range max(len(a.Steps), len(b.Steps)) {
		p := StepPair{Position: i + 1}
		if i < len(a.Steps) {
			p.A = stepSide(a.Steps[i])
		}
		if i < len(b.Steps) {
			p.B = stepSide(b.Steps[i])
		}
		p.Same = p.A != nil && p.B != nil && p.A.Kind == p.B.Kind && p.A.Tool == p.B.Tool && p.A.Outcome == p.B.Outcome && p.A.Code == p.B.Code && p.A.Signal == p.B.Signal
		if failuresOnly && (p.A == nil || p.A.Signal == "") && (p.B == nil || p.B.Signal == "") {
			continue
		}
		out.Steps = append(out.Steps, p)
	}
	ta, tb := totalsOf(a), totalsOf(b)
	for i := range ta {
		if !sameNum(ta[i].A, tb[i].A) {
			out.Totals = append(out.Totals, Change{Name: ta[i].Name, A: ta[i].A, B: tb[i].A})
		}
	}
	da, db := a.Diagnosis, b.Diagnosis
	out.Diagnosis = DiagnosisDiff{
		Class: [2]string{da.Class, db.Class}, FirstFailureStep: [2]*int{da.FirstFailureStep, db.FirstFailureStep},
		Recovery: [2]string{da.Recovery, db.Recovery}, OnlyA: onlyIn(da.Signals, db.Signals), OnlyB: onlyIn(db.Signals, da.Signals),
	}
	return out
}

func sideText(s *StepSide) string {
	if s == nil {
		return dash
	}
	parts := []string{strconv.Itoa(s.N), s.Kind}
	for _, v := range []string{s.Tool, s.Outcome, s.Code} {
		if v != "" {
			parts = append(parts, v)
		}
	}
	if s.Signal != "" {
		parts = append(parts, "["+s.Signal+"]")
	}
	return strings.Join(parts, " ")
}

func signalsText(sigs []turntrace.Signal) string {
	if len(sigs) == 0 {
		return dash
	}
	parts := make([]string, 0, len(sigs))
	for _, s := range sigs {
		parts = append(parts, signalRef(s)+" "+s.Class)
	}
	return strings.Join(parts, ", ")
}

// TurnDiffText writes a turn diff.
func TurnDiffText(w io.Writer, d TurnDiff) error {
	var b strings.Builder
	fmt.Fprintf(&b, "A turn %s  #%d  %s  class %s\n", d.A.ID, d.A.TurnSeq, orDash(d.A.State), d.A.Class)
	fmt.Fprintf(&b, "B turn %s  #%d  %s  class %s\n", d.B.ID, d.B.TurnSeq, orDash(d.B.State), d.B.Class)
	b.WriteString("\nsteps by position (* marks a difference)\n")
	rows := [][]string{{"", "pos", "A", "B"}}
	for _, p := range d.Steps {
		mark := "*"
		if p.Same {
			mark = " "
		}
		rows = append(rows, []string{mark, strconv.Itoa(p.Position), sideText(p.A), sideText(p.B)})
	}
	writeTable(&b, "  ", rows)
	b.WriteString("\ntotals that differ (A -> B)\n")
	if len(d.Totals) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, c := range d.Totals {
		fmt.Fprintf(&b, "  %s  %s -> %s\n", c.Name, numText(c.A), numText(c.B))
	}
	g := d.Diagnosis
	fmt.Fprintf(&b, "\ndiagnosis (A -> B)\n  class %s -> %s\n  first failure step %s -> %s\n  recovery %s -> %s\n  only in A: %s\n  only in B: %s\n",
		g.Class[0], g.Class[1], optInt(g.FirstFailureStep[0]), optInt(g.FirstFailureStep[1]), orDash(g.Recovery[0]), orDash(g.Recovery[1]),
		signalsText(g.OnlyA), signalsText(g.OnlyB))
	_, err := io.WriteString(w, b.String())
	return err
}

// TurnDiffBrief is the short form of a turn diff, at most BriefCap bytes.
func TurnDiffBrief(d TurnDiff) string {
	head, items := turnDiffBriefLines(d)
	return capLines(BriefCap, head, items)
}

// turnDiffBriefLines are the head lines and the items of the short form of a turn diff.
func turnDiffBriefLines(d TurnDiff) (head, items []string) {
	g := d.Diagnosis
	head = []string{
		fmt.Sprintf("a=%s state=%s class=%s b=%s state=%s class=%s", d.A.ID, orDash(d.A.State), d.A.Class, d.B.ID, orDash(d.B.State), d.B.Class),
		fmt.Sprintf("diag class=%s->%s first=%s->%s recovery=%s->%s", g.Class[0], g.Class[1], optInt(g.FirstFailureStep[0]), optInt(g.FirstFailureStep[1]), orDash(g.Recovery[0]), orDash(g.Recovery[1])),
	}
	var totals []string
	for _, c := range d.Totals {
		totals = append(totals, c.Name+"="+numText(c.A)+"->"+numText(c.B))
	}
	if len(totals) > 0 {
		head = append(head, "totals "+strings.Join(totals, " "))
	}
	for _, s := range g.OnlyA {
		items = append(items, "only_a "+signalRef(s)+" "+s.Class)
	}
	for _, s := range g.OnlyB {
		items = append(items, "only_b "+signalRef(s)+" "+s.Class)
	}
	for _, p := range d.Steps {
		if !p.Same {
			items = append(items, fmt.Sprintf("step pos=%d a=%s b=%s", p.Position, strings.ReplaceAll(sideText(p.A), " ", ":"), strings.ReplaceAll(sideText(p.B), " ", ":")))
		}
	}
	return head, items
}

// CohortDiff compares two cohorts (spec Section 7.6). Its JSON field order is the struct
// order.
type CohortDiff struct {
	SchemaVersion int             `json:"schema_version"`
	Kind          string          `json:"kind"`
	A             CohortSide      `json:"a"`
	B             CohortSide      `json:"b"`
	Counts        []Change        `json:"counts"`
	Clusters      ClusterChanges  `json:"clusters"`
	Cache         []Change        `json:"cache"`
	Latency       []LatencyChange `json:"latency"`
}

// CohortSide names one side of a cohort diff and counts its turns.
type CohortSide struct {
	Field string `json:"field"`
	Value string `json:"value"`
	Turns int    `json:"turns"`
}

// ClusterChanges are the clusters that appear in B, disappear from A, or change size.
type ClusterChanges struct {
	Appeared    []ClusterEntry  `json:"appeared"`
	Disappeared []ClusterEntry  `json:"disappeared"`
	Changed     []ClusterChange `json:"changed"`
}

// ClusterChange is a cluster of both sides whose turns or calls differ.
type ClusterChange struct {
	ClusterKey
	A ClusterSize `json:"a"`
	B ClusterSize `json:"b"`
}

// ClusterSize is the size of a cluster on one side.
type ClusterSize struct {
	Turns int `json:"turns"`
	Calls int `json:"calls"`
}

// LatencyChange holds one latency metric of both sides.
type LatencyChange struct {
	Metric string      `json:"metric"`
	A      Percentiles `json:"a"`
	B      Percentiles `json:"b"`
}

// BuildCohortDiff compares the cluster reports of two selections of turns.
func BuildCohortDiff(ta, tb Target, sa, sb []Sample) CohortDiff {
	a, b := BuildCluster(sa, Inputs{Turns: len(sa)}), BuildCluster(sb, Inputs{Turns: len(sb)})
	out := CohortDiff{SchemaVersion: SchemaVersion, Kind: KindCohortDiff,
		A: CohortSide{Field: ta.Field, Value: ta.Value, Turns: len(sa)}, B: CohortSide{Field: tb.Field, Value: tb.Value, Turns: len(sb)},
		Clusters: ClusterChanges{Appeared: []ClusterEntry{}, Disappeared: []ClusterEntry{}, Changed: []ClusterChange{}}}
	counts := func(c Cluster) map[string]int {
		m := map[string]int{"turns": 0, "signal_turns": 0}
		for _, co := range c.Cohorts {
			m["turns"] += co.Turns
			m["signal_turns"] += co.SignalTurns
			for k, n := range co.Classes {
				m["class:"+k] += n
			}
		}
		return m
	}
	out.Counts = changes(counts(a), counts(b))
	ka, kb := map[ClusterKey]ClusterEntry{}, map[ClusterKey]ClusterEntry{}
	for _, e := range a.Clusters {
		ka[e.ClusterKey] = e
	}
	for _, e := range b.Clusters {
		kb[e.ClusterKey] = e
		ea, ok := ka[e.ClusterKey]
		switch {
		case !ok:
			out.Clusters.Appeared = append(out.Clusters.Appeared, e)
		case ea.Turns != e.Turns || ea.Calls != e.Calls:
			out.Clusters.Changed = append(out.Clusters.Changed, ClusterChange{ClusterKey: e.ClusterKey, A: ClusterSize{ea.Turns, ea.Calls}, B: ClusterSize{e.Turns, e.Calls}})
		}
	}
	for _, e := range a.Clusters {
		if _, ok := kb[e.ClusterKey]; !ok {
			out.Clusters.Disappeared = append(out.Clusters.Disappeared, e)
		}
	}
	slices.SortFunc(out.Clusters.Changed, func(x, y ClusterChange) int {
		return cmp.Or(cmp.Compare(x.Code, y.Code), cmp.Compare(x.Tool, y.Tool), cmp.Compare(x.Field, y.Field))
	})
	cache := func(c Cache) map[string]*float64 {
		m := map[string]*float64{"measured_requests": num(c.MeasuredRequests), "cached_token_requests": num(c.CachedTokenRequests), "reuse_ratio": nil}
		if c.ReuseRatio != nil {
			r := *c.ReuseRatio
			m["reuse_ratio"] = &r
		}
		for k, n := range c.PrefixBreaks {
			m["breaks:"+k] = num(n)
		}
		return m
	}
	ca, cb := cache(a.Cache), cache(b.Cache)
	for _, k := range slices.Sorted(maps.Keys(mergeKeys(ca, cb))) {
		x, y := ca[k], cb[k]
		if strings.HasPrefix(k, "breaks:") {
			x, y = cmp.Or(x, num(0)), cmp.Or(y, num(0))
		}
		out.Cache = append(out.Cache, Change{Name: k, A: x, B: y})
	}
	la, lb := latencyRows(a.Latency), latencyRows(b.Latency)
	for i := range la {
		out.Latency = append(out.Latency, LatencyChange{Metric: la[i][0].(string), A: la[i][1].(Percentiles), B: lb[i][1].(Percentiles)})
	}
	return out
}

func mergeKeys[V any](a, b map[string]V) map[string]bool {
	m := map[string]bool{}
	for k := range a {
		m[k] = true
	}
	for k := range b {
		m[k] = true
	}
	return m
}

func changes(a, b map[string]int) []Change {
	out := []Change{}
	for _, k := range slices.Sorted(maps.Keys(mergeKeys(a, b))) {
		out = append(out, Change{Name: k, A: num(a[k]), B: num(b[k])})
	}
	return out
}

func clusterKeyText(k ClusterKey) string {
	return k.Code + " " + orDash(k.Tool) + " " + orDash(k.Field)
}

// CohortDiffText writes a cohort diff.
func CohortDiffText(w io.Writer, d CohortDiff) error {
	var b strings.Builder
	fmt.Fprintf(&b, "A cohort %s=%s  %d turns\nB cohort %s=%s  %d turns\n", d.A.Field, d.A.Value, d.A.Turns, d.B.Field, d.B.Value, d.B.Turns)
	b.WriteString("\ncounts (A -> B)\n")
	for _, c := range d.Counts {
		fmt.Fprintf(&b, "  %s  %s -> %s\n", c.Name, numText(c.A), numText(c.B))
	}
	b.WriteString("\nclusters\n")
	for _, e := range d.Clusters.Appeared {
		fmt.Fprintf(&b, "  appeared     %s  %s %s  turns %d  calls %d\n", clusterKeyText(e.ClusterKey), e.Class, orDash(e.Tag), e.Turns, e.Calls)
	}
	for _, e := range d.Clusters.Disappeared {
		fmt.Fprintf(&b, "  disappeared  %s  %s %s  turns %d  calls %d\n", clusterKeyText(e.ClusterKey), e.Class, orDash(e.Tag), e.Turns, e.Calls)
	}
	for _, c := range d.Clusters.Changed {
		fmt.Fprintf(&b, "  changed      %s  turns %d -> %d  calls %d -> %d\n", clusterKeyText(c.ClusterKey), c.A.Turns, c.B.Turns, c.A.Calls, c.B.Calls)
	}
	if len(d.Clusters.Appeared)+len(d.Clusters.Disappeared)+len(d.Clusters.Changed) == 0 {
		b.WriteString("  (no change)\n")
	}
	b.WriteString("\ncache (A -> B)\n")
	for _, c := range d.Cache {
		fmt.Fprintf(&b, "  %s  %s -> %s\n", c.Name, numText(c.A), numText(c.B))
	}
	b.WriteString("\nlatency p50/p95 (A -> B)\n")
	for _, l := range d.Latency {
		fmt.Fprintf(&b, "  %s  %s (n %d) -> %s (n %d)\n", l.Metric, pctText(l.A), l.A.N, pctText(l.B), l.B.N)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// CohortDiffBrief is the short form of a cohort diff, at most BriefCap bytes.
func CohortDiffBrief(d CohortDiff) string {
	kv := func(cs []Change) string {
		parts := make([]string, 0, len(cs))
		for _, c := range cs {
			parts = append(parts, c.Name+"="+numText(c.A)+"->"+numText(c.B))
		}
		return strings.Join(parts, " ")
	}
	var lat []string
	for _, l := range d.Latency {
		lat = append(lat, l.Metric+"="+pctText(l.A)+"->"+pctText(l.B))
	}
	head := []string{
		fmt.Sprintf("a=%s=%s turns=%d b=%s=%s turns=%d", d.A.Field, d.A.Value, d.A.Turns, d.B.Field, d.B.Value, d.B.Turns),
		"counts " + kv(d.Counts),
		"cache " + kv(d.Cache),
		"latency " + strings.Join(lat, " "),
	}
	var items []string
	for _, e := range d.Clusters.Appeared {
		items = append(items, fmt.Sprintf("appeared code=%s tool=%s field=%s turns=%d calls=%d tag=%s", e.Code, orDash(e.Tool), orDash(e.Field), e.Turns, e.Calls, orDash(e.Tag)))
	}
	for _, e := range d.Clusters.Disappeared {
		items = append(items, fmt.Sprintf("disappeared code=%s tool=%s field=%s turns=%d calls=%d tag=%s", e.Code, orDash(e.Tool), orDash(e.Field), e.Turns, e.Calls, orDash(e.Tag)))
	}
	for _, c := range d.Clusters.Changed {
		items = append(items, fmt.Sprintf("changed code=%s tool=%s field=%s turns=%d->%d calls=%d->%d", c.Code, orDash(c.Tool), orDash(c.Field), c.A.Turns, c.B.Turns, c.A.Calls, c.B.Calls))
	}
	return capLines(BriefCap, head, items)
}
