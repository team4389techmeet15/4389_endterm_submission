package report

import (
	"bytes"
	"maps"
	"slices"

	"accesslayer/internal/observe/replay"
	"accesslayer/internal/turntrace"
)

// The brief JSON form (--json --brief) carries the facts of the text brief as fields, in one
// compact object under the same byte cap. A list that does not fit is cut from its end, and
// Truncated counts the entries left out of all lists.

// Kinds of the brief JSON objects.
const (
	KindTraceBrief   = "turn_trace_brief"
	KindStepBrief    = "turn_step_brief"
	KindListBrief    = "list_brief"
	KindReplayBrief  = "replay_brief"
	KindClusterBrief = "cluster_brief"
	KindDiffBrief    = "diff_brief"
)

func compactJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	if err := WriteJSON(&b, v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// capJSON encodes v, and while the encoding is longer than max it drops one entry with the
// first cutter that still can and counts it in *truncated.
func capJSON(max int, v any, truncated *int, cut ...func() bool) ([]byte, error) {
	for {
		b, err := compactJSON(v)
		if err != nil || len(b) <= max {
			return b, err
		}
		dropped := false
		for _, c := range cut {
			if c() {
				*truncated++
				dropped = true
				break
			}
		}
		if !dropped {
			return b, nil
		}
	}
}

func dropLast[T any](s *[]T) func() bool {
	return func() bool {
		if len(*s) == 0 {
			return false
		}
		*s = (*s)[:len(*s)-1]
		return true
	}
}

// BriefShape is an argument shape with at most maxShapeKeys keys; MoreKeys counts the others.
type BriefShape struct {
	NotAnObject bool              `json:"not_an_object"`
	Keys        map[string]string `json:"keys"`
	UnknownKeys int               `json:"unknown_keys"`
	MoreKeys    int               `json:"more_keys"`
}

func briefShape(s turntrace.ArgsShape) *BriefShape {
	out := &BriefShape{NotAnObject: s.NotAnObject, Keys: map[string]string{}, UnknownKeys: s.UnknownKeys}
	for i, k := range slices.Sorted(maps.Keys(s.Keys)) {
		if i == maxShapeKeys {
			out.MoreKeys = len(s.Keys) - maxShapeKeys
			break
		}
		out.Keys[k] = s.Keys[k]
	}
	return out
}

// BriefResult is the structural result of a tool step.
type BriefResult struct {
	Status  string `json:"status"`
	Code    string `json:"code"`
	Retry   string `json:"retry"`
	Field   string `json:"field"`
	Problem string `json:"problem"`
}

// BriefCall is one call of a model step.
type BriefCall struct {
	Tool      string      `json:"tool"`
	ArgsShape *BriefShape `json:"args_shape"`
}

// BriefStep is one step. The tool fields are empty or null for a model step, and the model
// fields for a tool step.
type BriefStep struct {
	N                 int          `json:"n"`
	Kind              string       `json:"kind"`
	Outcome           string       `json:"outcome"`
	Code              string       `json:"code"`
	Signal            string       `json:"signal"`
	Tool              string       `json:"tool"`
	Gate              string       `json:"gate"`
	Rule              string       `json:"rule"`
	ArgsShape         *BriefShape  `json:"args_shape"`
	Result            *BriefResult `json:"result"`
	FinishReason      string       `json:"finish_reason"`
	RetryCount        *int         `json:"retry_count"`
	TTFTMs            *int64       `json:"ttft_ms"`
	PrefixBreakIndex  *int         `json:"prefix_break_index"`
	PrefixBreakReason string       `json:"prefix_break_reason"`
	Calls             []BriefCall  `json:"calls"`
}

func briefStep(s turntrace.Step) *BriefStep {
	out := &BriefStep{N: s.N, Kind: s.Kind, Outcome: s.Outcome, Code: s.Code, Signal: s.Signal, Calls: []BriefCall{}}
	if ts := s.ToolStep; ts != nil {
		out.Tool, out.ArgsShape = ts.Tool, briefShape(ts.ArgsShape)
		if p := ts.Policy; p != nil {
			out.Gate, out.Rule = p.Gate, p.Rule
		}
		if r := ts.Result; r != nil {
			out.Result = &BriefResult{Status: r.Status, Code: r.Code, Retry: r.Retry, Field: r.Field, Problem: r.Problem}
		}
	}
	if m := s.ModelStep; m != nil {
		out.FinishReason, out.RetryCount, out.TTFTMs = m.FinishReason, m.RetryCount, m.TTFTMs
		out.PrefixBreakIndex, out.PrefixBreakReason = m.PrefixBreakIndex, m.PrefixBreakReason
		for _, c := range m.Calls {
			out.Calls = append(out.Calls, BriefCall{Tool: c.Tool, ArgsShape: briefShape(c.ArgsShape)})
		}
	}
	return out
}

// TraceBrief is the brief JSON form of a trace.
type TraceBrief struct {
	SchemaVersion int                `json:"schema_version"`
	Kind          string             `json:"kind"`
	Turn          BriefTurn          `json:"turn"`
	Diagnosis     BriefDiagnosis     `json:"diagnosis"`
	Fail          *BriefStep         `json:"fail"`
	Totals        BriefTotals        `json:"totals"`
	Signals       []turntrace.Signal `json:"signals"`
	Truncated     int                `json:"truncated"`
}

// BriefTurn names a turn and what shaped it.
type BriefTurn struct {
	ID          string `json:"id"`
	TurnSeq     int    `json:"turn_seq"`
	State       string `json:"state"`
	OutcomeCode string `json:"outcome_code"`
	PrivacyMode string `json:"privacy_mode"`
	ModelID     string `json:"model_id"`
	ProfileName string `json:"profile_name"`
	Diagnostics bool   `json:"diagnostics"`
}

// BriefDiagnosis is the diagnosis without its signals, which TraceBrief lists after it.
type BriefDiagnosis struct {
	Class            string `json:"class"`
	FirstFailureStep *int   `json:"first_failure_step"`
	Recovery         string `json:"recovery"`
	Signals          int    `json:"signals"`
}

// BriefTotals are the key totals of a turn.
type BriefTotals struct {
	ModelSteps       int      `json:"model_steps"`
	ToolCalls        int      `json:"tool_calls"`
	PromptTokens     int      `json:"prompt_tokens"`
	OutputTokens     int      `json:"output_tokens"`
	CacheReadTokens  *int     `json:"cache_read_tokens"`
	PrefixReuseRatio *float64 `json:"prefix_reuse_ratio"`
	Retries          *int     `json:"retries"`
	WallMs           *int64   `json:"wall_ms"`
	RawValueCount    *int     `json:"raw_value_count"`
}

// ShowBriefJSON is the brief JSON form of a trace, at most BriefCap bytes. It cuts the calls
// of a failing model step first, then the signals, then the keys of the failing step's
// argument shape.
func ShowBriefJSON(t turntrace.TurnTrace) ([]byte, error) {
	tu, d, to := t.Turn, t.Diagnosis, t.Totals
	b := TraceBrief{
		SchemaVersion: SchemaVersion, Kind: KindTraceBrief,
		Turn: BriefTurn{ID: tu.ID, TurnSeq: tu.TurnSeq, State: tu.State, OutcomeCode: tu.OutcomeCode, PrivacyMode: tu.PrivacyMode,
			ModelID: t.Config.ModelID, ProfileName: tu.ProfileName, Diagnostics: tu.Diagnostics},
		Diagnosis: BriefDiagnosis{Class: d.Class, FirstFailureStep: d.FirstFailureStep, Recovery: d.Recovery, Signals: len(d.Signals)},
		Totals: BriefTotals{ModelSteps: to.ModelSteps, ToolCalls: to.ToolCalls, PromptTokens: to.PromptTokens, OutputTokens: to.OutputTokens,
			CacheReadTokens: to.CacheReadTokens, PrefixReuseRatio: to.PrefixReuseRatio, Retries: to.Retries, WallMs: tu.WallMs, RawValueCount: rawValues(t)},
		Signals: slices.Clone(d.Signals),
	}
	if b.Signals == nil {
		b.Signals = []turntrace.Signal{}
	}
	cut := []func() bool{dropLast(&b.Signals)}
	if d.FirstFailureStep != nil {
		if i := slices.IndexFunc(t.Steps, func(s turntrace.Step) bool { return s.N == *d.FirstFailureStep }); i >= 0 {
			b.Fail = briefStep(t.Steps[i])
			cut = []func() bool{dropLast(&b.Fail.Calls), dropLast(&b.Signals), func() bool {
				if b.Fail.ArgsShape == nil || len(b.Fail.ArgsShape.Keys) == 0 {
					return false
				}
				b.Fail.ArgsShape.MoreKeys += len(b.Fail.ArgsShape.Keys)
				b.Fail.ArgsShape.Keys = map[string]string{}
				return true
			}}
		}
	}
	return capJSON(BriefCap, &b, &b.Truncated, cut...)
}

// StepBriefJSON is the brief JSON form of one step, at most BriefCap bytes.
func StepBriefJSON(d StepDetail) ([]byte, error) {
	b := struct {
		SchemaVersion int        `json:"schema_version"`
		Kind          string     `json:"kind"`
		TurnID        string     `json:"turn_id"`
		Step          *BriefStep `json:"step"`
		PolicyLines   []string   `json:"policy_lines"`
		Truncated     int        `json:"truncated"`
	}{SchemaVersion: SchemaVersion, Kind: KindStepBrief, TurnID: d.TurnID, Step: briefStep(d.Step), PolicyLines: slices.Clone(d.PolicyLines)}
	return capJSON(BriefCap, &b, &b.Truncated, dropLast(&b.Step.Calls), dropLast(&b.PolicyLines))
}

// BriefListTurn is one turn of a brief list.
type BriefListTurn struct {
	ID             string            `json:"id"`
	ConversationID string            `json:"conversation_id"`
	TurnSeq        int               `json:"turn_seq"`
	State          string            `json:"state"`
	Class          string            `json:"class"`
	FirstSignal    *turntrace.Signal `json:"first_signal"`
}

// ListBriefJSON is the brief JSON form of a list, at most BriefListCap bytes.
func ListBriefJSON(l List) ([]byte, error) {
	b := struct {
		SchemaVersion int             `json:"schema_version"`
		Kind          string          `json:"kind"`
		Database      Database        `json:"database"`
		Turns         []BriefListTurn `json:"turns"`
		Truncated     int             `json:"truncated"`
	}{SchemaVersion: SchemaVersion, Kind: KindListBrief, Database: l.Database, Turns: []BriefListTurn{}}
	for _, t := range l.Turns {
		b.Turns = append(b.Turns, BriefListTurn{ID: t.ID, ConversationID: t.ConversationID, TurnSeq: t.TurnSeq, State: t.State, Class: t.Class, FirstSignal: t.FirstSignal})
	}
	return capJSON(BriefListCap, &b, &b.Truncated, dropLast(&b.Turns))
}

// BriefDifference is one difference of a replay.
type BriefDifference struct {
	TurnID   string `json:"turn_id"`
	TurnSeq  int    `json:"turn_seq"`
	Step     int    `json:"step"`
	Test     string `json:"test"`
	Recorded string `json:"recorded"`
	Replay   string `json:"replay"`
}

// BriefTurnResult is one skipped or passed turn of a replay.
type BriefTurnResult struct {
	TurnID     string        `json:"turn_id"`
	TurnSeq    int           `json:"turn_seq"`
	SkipReason string        `json:"skip_reason"`
	Checks     replay.Checks `json:"checks"`
}

// ReplayBriefJSON is the brief JSON form of a replay, at most BriefCap bytes. It cuts the
// passed turns first, then the skipped ones, then the differences.
func ReplayBriefJSON(r replay.Report) ([]byte, error) {
	b := struct {
		SchemaVersion int               `json:"schema_version"`
		Kind          string            `json:"kind"`
		Summary       replay.Summary    `json:"summary"`
		Differences   []BriefDifference `json:"differences"`
		Skipped       []BriefTurnResult `json:"skipped"`
		Passed        []BriefTurnResult `json:"passed"`
		Truncated     int               `json:"truncated"`
	}{SchemaVersion: SchemaVersion, Kind: KindReplayBrief, Summary: r.Summary, Differences: []BriefDifference{}, Skipped: []BriefTurnResult{}, Passed: []BriefTurnResult{}}
	for _, t := range r.Turns {
		switch t.Result {
		case replay.ResultDiffer:
			for _, d := range t.Differences {
				b.Differences = append(b.Differences, BriefDifference{TurnID: t.TurnID, TurnSeq: t.TurnSeq, Step: d.Step, Test: d.Test, Recorded: d.Recorded, Replay: d.Replay})
			}
		case replay.ResultSkip:
			b.Skipped = append(b.Skipped, BriefTurnResult{TurnID: t.TurnID, TurnSeq: t.TurnSeq, SkipReason: t.SkipReason, Checks: t.Checks})
		default:
			b.Passed = append(b.Passed, BriefTurnResult{TurnID: t.TurnID, TurnSeq: t.TurnSeq, Checks: t.Checks})
		}
	}
	return capJSON(BriefCap, &b, &b.Truncated, dropLast(&b.Passed), dropLast(&b.Skipped), dropLast(&b.Differences))
}

// ClusterBriefJSON is the brief JSON form of a cluster report, at most BriefListCap bytes. It
// cuts the cohorts first, then the recovery counts, then the clusters, smallest first.
func ClusterBriefJSON(c Cluster) ([]byte, error) {
	signal := 0
	for _, co := range c.Cohorts {
		signal += co.SignalTurns
	}
	b := struct {
		SchemaVersion int            `json:"schema_version"`
		Kind          string         `json:"kind"`
		Inputs        Inputs         `json:"inputs"`
		SignalTurns   int            `json:"signal_turns"`
		Cache         Cache          `json:"cache"`
		Latency       Latency        `json:"latency"`
		Clusters      []ClusterEntry `json:"clusters"`
		Recovery      []Recovery     `json:"recovery"`
		Cohorts       []Cohort       `json:"cohorts"`
		Truncated     int            `json:"truncated"`
	}{SchemaVersion: SchemaVersion, Kind: KindClusterBrief, Inputs: c.Inputs, SignalTurns: signal, Cache: c.Cache, Latency: c.Latency,
		Clusters: slices.Clone(c.Clusters), Recovery: slices.Clone(c.Recovery), Cohorts: slices.Clone(c.Cohorts)}
	return capJSON(BriefListCap, &b, &b.Truncated, dropLast(&b.Cohorts), dropLast(&b.Recovery), dropLast(&b.Clusters))
}

// DiffBrief is the brief JSON form of a diff. Target is "turn" or "cohort", and the part of
// the other target is null.
type DiffBrief struct {
	SchemaVersion int              `json:"schema_version"`
	Kind          string           `json:"kind"`
	Target        string           `json:"target"`
	Turn          *TurnDiffFacts   `json:"turn"`
	Cohort        *CohortDiffFacts `json:"cohort"`
	Truncated     int              `json:"truncated"`
}

// TurnDiffFacts holds what differs between two turns: the diagnosis, the totals that differ,
// the signals of one side only, and the steps that differ by position.
type TurnDiffFacts struct {
	A                DiffTurn           `json:"a"`
	B                DiffTurn           `json:"b"`
	Class            [2]string          `json:"class"`
	FirstFailureStep [2]*int            `json:"first_failure_step"`
	Recovery         [2]string          `json:"recovery"`
	Totals           []Change           `json:"totals"`
	OnlyA            []turntrace.Signal `json:"only_a"`
	OnlyB            []turntrace.Signal `json:"only_b"`
	Steps            []StepPair         `json:"steps"`
}

// TurnDiffBriefJSON is the brief JSON form of a turn diff, at most BriefCap bytes. It cuts the
// steps first, then the signals of B only, then those of A only.
func TurnDiffBriefJSON(d TurnDiff) ([]byte, error) {
	t := turnDiffFacts(d)
	b := DiffBrief{SchemaVersion: SchemaVersion, Kind: KindDiffBrief, Target: "turn", Turn: t}
	return capJSON(BriefCap, &b, &b.Truncated, dropLast(&t.Steps), dropLast(&t.OnlyB), dropLast(&t.OnlyA))
}

// turnDiffFacts is what differs between two turns, with the steps that differ only.
func turnDiffFacts(d TurnDiff) *TurnDiffFacts {
	g := d.Diagnosis
	t := &TurnDiffFacts{A: d.A, B: d.B, Class: g.Class, FirstFailureStep: g.FirstFailureStep, Recovery: g.Recovery,
		Totals: slices.Clone(d.Totals), OnlyA: slices.Clone(g.OnlyA), OnlyB: slices.Clone(g.OnlyB), Steps: []StepPair{}}
	for _, p := range d.Steps {
		if !p.Same {
			t.Steps = append(t.Steps, p)
		}
	}
	return t
}

// CohortDiffFacts holds what differs between two cohorts.
type CohortDiffFacts struct {
	A           CohortSide      `json:"a"`
	B           CohortSide      `json:"b"`
	Counts      []Change        `json:"counts"`
	Cache       []Change        `json:"cache"`
	Latency     []LatencyChange `json:"latency"`
	Appeared    []ClusterEntry  `json:"appeared"`
	Disappeared []ClusterEntry  `json:"disappeared"`
	Changed     []ClusterChange `json:"changed"`
}

// CohortDiffBriefJSON is the brief JSON form of a cohort diff, at most BriefCap bytes. It cuts
// the changed clusters first, then the clusters that disappeared, then those that appeared.
func CohortDiffBriefJSON(d CohortDiff) ([]byte, error) {
	c := &CohortDiffFacts{A: d.A, B: d.B, Counts: d.Counts, Cache: d.Cache, Latency: d.Latency,
		Appeared: slices.Clone(d.Clusters.Appeared), Disappeared: slices.Clone(d.Clusters.Disappeared), Changed: slices.Clone(d.Clusters.Changed)}
	b := DiffBrief{SchemaVersion: SchemaVersion, Kind: KindDiffBrief, Target: "cohort", Cohort: c}
	return capJSON(BriefCap, &b, &b.Truncated, dropLast(&c.Changed), dropLast(&c.Disappeared), dropLast(&c.Appeared))
}
