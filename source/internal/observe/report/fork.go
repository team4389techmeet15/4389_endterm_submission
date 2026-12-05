package report

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"accesslayer/internal/turntrace"
)

// Kinds of the fork report.
const (
	KindFork      = "fork"
	KindForkBrief = "fork_brief"
)

// How a fork ended.
const (
	// ForkFinished: the engine ended the forked turn on its own.
	ForkFinished = "finished"
	// ForkStubMiss: the forked model made a call that no stored or mock result answers.
	ForkStubMiss = "stub_miss"
)

// Reasons of a stub miss.
const (
	// MissNoResult: the source turn recorded no result for the call, and no mock supplies one.
	MissNoResult = "no_result"
	// MissNoSpec: the source turn never called the tool, so its Spec is unknown.
	MissNoSpec = "no_spec"
)

// Fork compares a stored turn with its fork (spec Section 7.8). Its JSON field order is the
// struct order.
type Fork struct {
	SchemaVersion int    `json:"schema_version"`
	Kind          string `json:"kind"`
	Content       string `json:"content"`
	SourceTurnID  string `json:"source_turn_id"`
	FromStep      int    `json:"from_step"`
	// Overrides names each override by its flag, never by its value.
	Overrides []string `json:"overrides"`
	// Endpoint is the class of the model endpoint, loopback or remote. No output names the
	// endpoint itself.
	Endpoint string  `json:"endpoint"`
	Ended    ForkEnd `json:"ended"`
	// FirstDifference is the first step, from FromStep on, whose row differs between the
	// source and the fork; null when the fork wrote the same rows.
	FirstDifference *int `json:"first_difference"`
	// Comparison is the turn diff of the source (A) and the fork (B) without its time totals:
	// the scripted steps and the stubs take no time, so no time of the fork compares.
	Comparison TurnDiff `json:"comparison"`
	// ModelView is what the forked model received and wrote from FromStep on, set only with
	// --with-content.
	ModelView *turntrace.ModelView `json:"model_view,omitempty"`
}

// ForkEnd says how a fork ended. Step, Tool and ArgsShape name the call of a stub miss.
type ForkEnd struct {
	Outcome   string               `json:"outcome"`
	Reason    string               `json:"reason"`
	Step      *int                 `json:"step"`
	Tool      string               `json:"tool"`
	ArgsShape *turntrace.ArgsShape `json:"args_shape"`
}

// ForkComparison is the turn diff of a source turn and its fork without the time totals.
// With failuresOnly it keeps the positions where the two sides differ or a side carries a
// signal.
func ForkComparison(source, fork turntrace.TurnTrace, failuresOnly bool) TurnDiff {
	d := BuildTurnDiff(source, fork, false)
	d.Totals = slices.DeleteFunc(d.Totals, func(c Change) bool { return strings.HasSuffix(c.Name, "_ms") })
	if failuresOnly {
		d.Steps = slices.DeleteFunc(d.Steps, func(p StepPair) bool { return p.Same && p.A.Signal == "" })
	}
	return d
}

func overridesText(o []string, sep string) string {
	if len(o) == 0 {
		return dash
	}
	return strings.Join(o, sep)
}

var missReasons = map[string]string{
	MissNoResult: "the source turn recorded no result for this call",
	MissNoSpec:   "the source turn never called this tool, so its Spec is unknown",
}

func endText(e ForkEnd) string {
	if e.Outcome != ForkStubMiss {
		return e.Outcome
	}
	shape := ""
	if e.ArgsShape != nil {
		shape = shapeText(*e.ArgsShape)
	}
	return fmt.Sprintf("%s at step %s: %s%s (%s)", e.Outcome, optInt(e.Step), orDash(e.Tool), shape, missReasons[e.Reason])
}

// ForkText writes the text form of a fork report: how the fork ran and ended, the first
// step that differs, the turn comparison, and the model view when the report has one.
func ForkText(w io.Writer, f Fork) error {
	var b strings.Builder
	fmt.Fprintf(&b, "fork of turn %s from step %d  endpoint %s  content %s\n", f.SourceTurnID, f.FromStep, f.Endpoint, f.Content)
	fmt.Fprintf(&b, "overrides %s\n", overridesText(f.Overrides, ", "))
	fmt.Fprintf(&b, "ended %s\n", endText(f.Ended))
	if f.FirstDifference == nil {
		b.WriteString("first difference none: the fork wrote the same steps as the source\n")
	} else {
		fmt.Fprintf(&b, "first difference at step %d\n", *f.FirstDifference)
	}
	b.WriteString("\n")
	if err := TurnDiffText(&b, f.Comparison); err != nil {
		return err
	}
	if v := f.ModelView; v != nil {
		fmt.Fprintf(&b, "\nmodel view of the fork from step %d (what the model received or wrote)\n", f.FromStep)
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

// ForkBrief is the short form of a fork report, at most BriefCap bytes.
func ForkBrief(f Fork) string {
	e := f.Ended
	end := "ended=" + e.Outcome
	if e.Outcome == ForkStubMiss {
		end += " step=" + optInt(e.Step) + " tool=" + orDash(e.Tool)
		if e.ArgsShape != nil {
			end += " args=" + shapeText(*e.ArgsShape)
		}
		end += " reason=" + e.Reason
	}
	head := []string{
		fmt.Sprintf("fork source=%s from=%d endpoint=%s overrides=%s", f.SourceTurnID, f.FromStep, f.Endpoint, overridesText(f.Overrides, ",")),
		end + " first_difference=" + optInt(f.FirstDifference),
	}
	dh, items := turnDiffBriefLines(f.Comparison)
	return capLines(BriefCap, append(head, dh...), items)
}

// BriefForkEnd is how a fork ended, in the brief JSON form.
type BriefForkEnd struct {
	Outcome   string      `json:"outcome"`
	Reason    string      `json:"reason"`
	Step      *int        `json:"step"`
	Tool      string      `json:"tool"`
	ArgsShape *BriefShape `json:"args_shape"`
}

// ForkBriefJSON is the brief JSON form of a fork report, at most BriefCap bytes. It cuts the
// steps first, then the signals of the fork only, then those of the source only.
func ForkBriefJSON(f Fork) ([]byte, error) {
	t := turnDiffFacts(f.Comparison)
	e := f.Ended
	end := BriefForkEnd{Outcome: e.Outcome, Reason: e.Reason, Step: e.Step, Tool: e.Tool}
	if e.ArgsShape != nil {
		end.ArgsShape = briefShape(*e.ArgsShape)
	}
	b := struct {
		SchemaVersion   int            `json:"schema_version"`
		Kind            string         `json:"kind"`
		SourceTurnID    string         `json:"source_turn_id"`
		FromStep        int            `json:"from_step"`
		Overrides       []string       `json:"overrides"`
		Endpoint        string         `json:"endpoint"`
		Ended           BriefForkEnd   `json:"ended"`
		FirstDifference *int           `json:"first_difference"`
		Turn            *TurnDiffFacts `json:"turn"`
		Truncated       int            `json:"truncated"`
	}{SchemaVersion: SchemaVersion, Kind: KindForkBrief, SourceTurnID: f.SourceTurnID, FromStep: f.FromStep, Overrides: slices.Clone(f.Overrides),
		Endpoint: f.Endpoint, Ended: end, FirstDifference: f.FirstDifference, Turn: t}
	if b.Overrides == nil {
		b.Overrides = []string{}
	}
	return capJSON(BriefCap, &b, &b.Truncated, dropLast(&t.Steps), dropLast(&t.OnlyB), dropLast(&t.OnlyA))
}
