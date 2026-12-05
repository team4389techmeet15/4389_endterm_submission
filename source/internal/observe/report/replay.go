package report

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"accesslayer/internal/observe/replay"
)

// ReplayFailuresOnly keeps the turns that differ or were skipped.
func ReplayFailuresOnly(r replay.Report) replay.Report {
	r.Turns = slices.DeleteFunc(slices.Clone(r.Turns), func(t replay.Turn) bool { return t.Result == replay.ResultPass })
	return r
}

func checksText(c replay.Checks) string {
	return fmt.Sprintf("projection %d  policy %d  prefix %d", c.Projection, c.Policy, c.Prefix)
}

// ReplayText writes a replay report: the summary, one line for each turn, and one line for
// each difference.
func ReplayText(w io.Writer, r replay.Report) error {
	var b strings.Builder
	s := r.Summary
	fmt.Fprintf(&b, "replay: %d turns, %d passed, %d differ, %d skipped\n", s.Turns, s.Passed, s.Differ, s.Skipped)
	for _, t := range r.Turns {
		switch t.Result {
		case replay.ResultSkip:
			fmt.Fprintf(&b, "  skip    %s  #%d  %s\n", t.TurnID, t.TurnSeq, t.SkipReason)
		case replay.ResultDiffer:
			fmt.Fprintf(&b, "  DIFFER  %s  #%d  %s\n", t.TurnID, t.TurnSeq, checksText(t.Checks))
		default:
			fmt.Fprintf(&b, "  pass    %s  #%d  %s\n", t.TurnID, t.TurnSeq, checksText(t.Checks))
		}
		for _, d := range t.Differences {
			fmt.Fprintf(&b, "          step %d  %s  recorded %s  replay %s\n", d.Step, d.Test, d.Recorded, d.Replay)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// ReplayBrief is the short form of a replay report, at most BriefCap bytes: the summary, then
// each difference, each skipped turn and each passed turn while they fit.
func ReplayBrief(r replay.Report) string {
	s := r.Summary
	head := []string{fmt.Sprintf("replay turns=%d pass=%d differ=%d skip=%d", s.Turns, s.Passed, s.Differ, s.Skipped)}
	var differ, skip, pass []string
	for _, t := range r.Turns {
		switch t.Result {
		case replay.ResultDiffer:
			for _, d := range t.Differences {
				differ = append(differ, fmt.Sprintf("differ %s #%d step=%d test=%s recorded=%s replay=%s", t.TurnID, t.TurnSeq, d.Step, d.Test, strconv.Quote(d.Recorded), strconv.Quote(d.Replay)))
			}
		case replay.ResultSkip:
			skip = append(skip, fmt.Sprintf("skip %s #%d %s", t.TurnID, t.TurnSeq, t.SkipReason))
		default:
			pass = append(pass, fmt.Sprintf("pass %s #%d checks=%d/%d/%d", t.TurnID, t.TurnSeq, t.Checks.Projection, t.Checks.Policy, t.Checks.Prefix))
		}
	}
	return capLines(BriefCap, head, append(append(differ, skip...), pass...))
}
