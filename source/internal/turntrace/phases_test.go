package turntrace

import (
	"testing"

	"accesslayer/internal/store"
)

func TestPhaseTimes(t *testing.T) {
	row := func(purpose store.EgressPurpose, start, end int64, summary string) store.EgressAttempt {
		return store.EgressAttempt{Purpose: purpose, StartedAtMs: start, CompletedAtMs: &end, Summary: summary}
	}
	open := store.EgressAttempt{Purpose: store.EgressPurposeRPC, StartedAtMs: 100}
	backwards := row(store.EgressPurposeRPC, 200, 150, "")
	step := func(start, end int64) store.TurnStep {
		return store.TurnStep{Kind: store.StepTool, StartedMs: start, EndedMs: end}
	}
	lookup := `{"nameLookups":1}`

	for _, tc := range []struct {
		name    string
		steps   []store.TurnStep
		rows    []store.EgressAttempt
		perStep []phases
		total   phases
	}{
		{name: "no rows", steps: []store.TurnStep{step(0, 100)}, perStep: []phases{{}}},
		{
			name:    "overlapping requests merge, so a sum never exceeds its window",
			steps:   []store.TurnStep{step(100, 200)},
			rows:    []store.EgressAttempt{row(store.EgressPurposeRPC, 100, 180, ""), row(store.EgressPurposeRPC, 120, 200, ""), row(store.EgressPurposeRPC, 130, 140, "")},
			perStep: []phases{{phaseRPC: 100}},
			total:   phases{phaseRPC: 100},
		},
		{
			name:    "a request is clipped to each window it crosses",
			steps:   []store.TurnStep{step(100, 150), step(150, 300)},
			rows:    []store.EgressAttempt{row(store.EgressPurposeSim, 120, 200, "")},
			perStep: []phases{{phaseSim: 30}, {phaseSim: 50}},
			total:   phases{phaseSim: 80},
		},
		{
			name:    "totals count rows before the first step and after the last",
			steps:   []store.TurnStep{step(100, 200)},
			rows:    []store.EgressAttempt{row(store.EgressPurposeDetect, 10, 20, ""), row(store.EgressPurposeDetect, 150, 160, ""), row(store.EgressPurposeModel, 400, 450, "")},
			perStep: []phases{{phaseDetector: 10}},
			total:   phases{phaseDetector: 20, phaseModel: 50},
		},
		{
			name:    "a name lookup counts as rpc and ens; fetch and search count as web",
			steps:   []store.TurnStep{step(0, 1000)},
			rows:    []store.EgressAttempt{row(store.EgressPurposeRPC, 0, 10, lookup), row(store.EgressPurposeRPC, 20, 30, ""), row(store.EgressPurposeFetch, 100, 200, ""), row(store.EgressPurposeSearch, 150, 250, "")},
			perStep: []phases{{phaseRPC: 20, phaseENS: 10, phaseWeb: 150}},
			total:   phases{phaseRPC: 20, phaseENS: 10, phaseWeb: 150},
		},
		{
			name:    "a request with no completion, or one that ends before it starts, covers nothing",
			steps:   []store.TurnStep{step(0, 1000)},
			rows:    []store.EgressAttempt{open, backwards, row(store.EgressPurposeBroadcast, 0, 100, ""), row(store.EgressPurposeRPC, 5, 5, "")},
			perStep: []phases{{}},
		},
		{
			name:    "a step that did not end has an empty window",
			steps:   []store.TurnStep{step(100, 0)},
			rows:    []store.EgressAttempt{row(store.EgressPurposeRPC, 100, 200, "")},
			perStep: []phases{{}},
			total:   phases{phaseRPC: 100},
		},
		{
			name:    "unsorted rows",
			steps:   []store.TurnStep{step(0, 100)},
			rows:    []store.EgressAttempt{row(store.EgressPurposeModel, 50, 90, ""), row(store.EgressPurposeModel, 0, 60, ""), row(store.EgressPurposeModel, 95, 99, "")},
			perStep: []phases{{phaseModel: 94}},
			total:   phases{phaseModel: 94},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			perStep, total := phaseTimes(tc.steps, tc.rows)
			if len(perStep) != len(tc.perStep) {
				t.Fatalf("got %d step windows, want %d", len(perStep), len(tc.perStep))
			}
			for i := range perStep {
				if perStep[i] != tc.perStep[i] {
					t.Errorf("step %d = %v, want %v", i, perStep[i], tc.perStep[i])
				}
			}
			if total != tc.total {
				t.Errorf("total = %v, want %v", total, tc.total)
			}
		})
	}
}
