package turntrace

import (
	"cmp"
	"encoding/json"
	"math"
	"slices"

	"accesslayer/internal/store"
)

// The phases of spec Section 4.6: the egress rows that count toward each trace value.
const (
	phaseDetector = iota // purpose detect
	phaseRPC             // purpose rpc
	phaseENS             // purpose rpc with a name lookup in the summary
	phaseSim             // purpose sim
	phaseWeb             // purposes fetch and search
	phaseModel           // purpose model
	numPhases
)

// phases holds the wall time, in ms, that the requests of each phase covered.
type phases [numPhases]int64

type interval struct{ start, end int64 }

// phaseTimes returns the wall time that the egress rows of each phase covered in the window
// of each step, and in the whole scope. Rows that overlap are merged, so a phase never
// exceeds its window, and the totals count every row, including rows outside any step. A
// row with no completion time covers nothing, and a step that did not end has an empty
// window.
func phaseTimes(steps []store.TurnStep, rows []store.EgressAttempt) ([]phases, phases) {
	var byPhase [numPhases][]interval
	for _, r := range rows {
		if r.CompletedAtMs == nil || *r.CompletedAtMs < r.StartedAtMs {
			continue
		}
		iv := interval{r.StartedAtMs, *r.CompletedAtMs}
		for _, p := range phasesOf(r) {
			byPhase[p] = append(byPhase[p], iv)
		}
	}
	for p := range byPhase {
		slices.SortFunc(byPhase[p], func(a, b interval) int {
			return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.end, b.end))
		})
	}
	var total phases
	for p := range byPhase {
		total[p] = covered(byPhase[p], math.MinInt64, math.MaxInt64)
	}
	perStep := make([]phases, len(steps))
	for i, st := range steps {
		if st.EndedMs == 0 || st.EndedMs < st.StartedMs {
			continue
		}
		for p := range byPhase {
			perStep[i][p] = covered(byPhase[p], st.StartedMs, st.EndedMs)
		}
	}
	return perStep, total
}

func phasesOf(r store.EgressAttempt) []int {
	switch r.Purpose {
	case store.EgressPurposeDetect:
		return []int{phaseDetector}
	case store.EgressPurposeRPC:
		if parseSummary(r.Summary).NameLookups > 0 {
			return []int{phaseRPC, phaseENS}
		}
		return []int{phaseRPC}
	case store.EgressPurposeSim:
		return []int{phaseSim}
	case store.EgressPurposeFetch, store.EgressPurposeSearch:
		return []int{phaseWeb}
	case store.EgressPurposeModel:
		return []int{phaseModel}
	}
	return nil
}

// covered is the length of the union of ivs, sorted by start, clipped to [lo, hi].
func covered(ivs []interval, lo, hi int64) int64 {
	var sum, start, end int64
	open := false
	for _, iv := range ivs {
		s, e := max(iv.start, lo), min(iv.end, hi)
		if e <= s {
			continue
		}
		if open && s <= end {
			end = max(end, e)
			continue
		}
		if open {
			sum += end - start
		}
		start, end, open = s, e, true
	}
	if open {
		sum += end - start
	}
	return sum
}

// summaryCounts are the counters of an egress journal summary (egress.RequestSummary) that a
// trace reads. A test pins the key names against internal/egress, which this package may
// not import.
type summaryCounts struct {
	RawAddresses *int `json:"rawAddresses"`
	RawHex64     *int `json:"rawHex64"`
	NameLookups  int  `json:"nameLookups"`
}

// parseSummary reads the counters of a stored summary. A summary that does not parse counts
// nothing.
func parseSummary(text string) summaryCounts {
	var s summaryCounts
	if text != "" && json.Unmarshal([]byte(text), &s) != nil {
		return summaryCounts{}
	}
	return s
}
