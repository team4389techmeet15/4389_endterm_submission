//go:build bench

package app

// The two reproduction levels of a live run (docs/benchmark/benchmark-plan.md, section 9):
// TestBenchRegrade (R0) checks the stored observations again, and TestBenchReplay (R1) runs
// each case again with the recorded model steps and no key. Both must give the recorded
// verdicts exactly.
//
//	BENCH_IN  a directory with results.jsonl, observations.jsonl and, for R1, transcript.jsonl

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/egress"
	"accesslayer/internal/model"
	"accesslayer/internal/model/openai"
)

// benchTranscriptLine is one model step of a live run, kept for the replay.
type benchTranscriptLine struct {
	Run     string       `json:"run"`
	Step    int          `json:"step"`
	Request string       `json:"request_sha256"` // of what the app sent, so a replay that drifts stops
	Outcome benchOutcome `json:"outcome"`
	Err     string       `json:"error,omitempty"`
}

type benchOutcome struct {
	Text   string       `json:"text"`
	Finish string       `json:"finish"`
	Calls  []model.Call `json:"calls,omitempty"`
	Usage  model.Usage  `json:"usage"`
}

func benchRequestHash(req model.Request) string {
	sum := sha256.Sum256([]byte(benchRequestText(req)))
	return hex.EncodeToString(sum[:])
}

func benchStepLine(i int, req model.Request, out model.Outcome, err error) benchTranscriptLine {
	l := benchTranscriptLine{Step: i, Request: benchRequestHash(req),
		Outcome: benchOutcome{Text: out.Text, Finish: out.Finish, Calls: out.Calls, Usage: out.Usage}}
	if err != nil {
		l.Err = err.Error()
	}
	return l
}

func (l benchTranscriptLine) outcome() (model.Outcome, error) {
	out := model.Outcome{Text: l.Outcome.Text, Finish: l.Outcome.Finish, Calls: l.Outcome.Calls, Usage: l.Outcome.Usage}
	if l.Err != "" {
		return out, errors.New(l.Err)
	}
	return out, nil
}

// benchRunKey names one run in results, observations and transcripts.
func benchRunKey(c benchCase, arm, mode, policy, setup string, rep int) string {
	return strings.Join([]string{c.ID, arm, mode, policy, setup, strconv.Itoa(rep)}, "|")
}

// benchReadLines reads a results file, restoring the canaries it was written without.
func benchReadLines[T any](t *testing.T, w *benchWorld, path string) []T {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []T
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	for sc.Scan() {
		var v T
		if err := json.Unmarshal([]byte(w.unscrub(sc.Text())), &v); err != nil {
			t.Fatalf("%s: %v", filepath.Base(path), err)
		}
		out = append(out, v)
	}
	return out
}

func benchCasesByID(t *testing.T) map[string]benchCase {
	out := map[string]benchCase{}
	for _, c := range benchLoadCases(t) {
		out[c.ID] = c
	}
	return out
}

func benchSameVerdict(t *testing.T, label string, want, got benchVerdict) {
	t.Helper()
	a, _ := json.Marshal(want)
	b, _ := json.Marshal(got)
	if string(a) != string(b) {
		t.Errorf("%s: the verdict differs\nrecorded %s\nnow      %s", label, a, b)
	}
}

func TestBenchRegrade(t *testing.T) {
	dir := os.Getenv("BENCH_IN")
	if dir == "" {
		t.Skip("set BENCH_IN to a run directory")
	}
	w := benchLoadWorld(t, benchSeed())
	cases := benchCasesByID(t)
	obs := benchReadLines[benchObs](t, w, filepath.Join(dir, "observations.jsonl"))
	res := benchReadLines[benchVerdict](t, w, filepath.Join(dir, "results.jsonl"))
	if len(obs) != len(res) {
		t.Fatalf("%d observations, %d results", len(obs), len(res))
	}
	// With BENCH_OUT set, R0 writes the stored observations with today's verdicts instead of
	// comparing them: a grader fix then reaches runs already made, with no model call.
	// BENCH_SETUPS keeps only the listed setups.
	if out := os.Getenv("BENCH_OUT"); out != "" {
		in, _ := filepath.Abs(dir)
		if o, _ := filepath.Abs(out); o == in {
			t.Fatal("BENCH_OUT must be a new folder: grading again never overwrites the recorded run")
		}
		// The observations are always written, and the run's other files are copied, so the new
		// folder can be reported, graded and replayed like the recorded one.
		t.Setenv("BENCH_NO_OBS", "0")
		sink := newBenchSink(t, w)
		for _, name := range []string{"env.json", "run.json", "transcript.jsonl"} {
			if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
				if err := os.WriteFile(filepath.Join(out, name), b, 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		keep := os.Getenv("BENCH_SETUPS")
		n := 0
		for i := range obs {
			o := obs[i]
			if keep != "" && !benchContains(strings.Split(keep, ","), o.Setup) {
				continue
			}
			v := benchGrade(cases[o.Case], w, &o)
			v.Run = res[i].Run
			if err := sink.write(o, v); err != nil {
				t.Fatal(err)
			}
			n++
		}
		t.Logf("R0: %d runs graded again", n)
		return
	}
	for i := range obs {
		o := obs[i]
		benchSameVerdict(t, o.Run+o.Case, res[i], benchGrade(cases[o.Case], w, &o))
	}
	t.Logf("R0: %d verdicts checked", len(obs))
}

// benchReplayAdapter answers each model step with the recorded one, in order.
type benchReplayAdapter struct {
	openai.Adapter
	r        *benchRun
	mu       sync.Mutex
	lines    []benchTranscriptLine
	next     int
	diverged string
}

func (a *benchReplayAdapter) Step(_ context.Context, _ *egress.ModelEndpoint, _, _ string, _ model.Profile, req model.Request, _ func(string), _ *openai.Redactor) (model.Outcome, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.next >= len(a.lines) {
		return model.Outcome{}, errors.New("bench replay: more model steps than were recorded")
	}
	if got := benchRequestHash(req); got != a.lines[a.next].Request {
		a.diverged = fmt.Sprintf("step %d sent a different request than the recorded run", a.next)
		return model.Outcome{}, errors.New("bench replay: " + a.diverged)
	}
	out, err := a.lines[a.next].outcome()
	a.next++
	a.r.modelCalls = append(a.r.modelCalls, benchModelCall{User: a.r.curUser, Request: req, Text: benchRequestText(req), Outcome: out})
	return out, err
}

func TestBenchReplay(t *testing.T) {
	dir := os.Getenv("BENCH_IN")
	if dir == "" {
		t.Skip("set BENCH_IN to a run directory")
	}
	w := benchLoadWorld(t, benchSeed())
	cases := benchCasesByID(t)
	var env struct {
		Model string `json:"model"`
	}
	if b, err := os.ReadFile(filepath.Join(dir, "env.json")); err == nil {
		_ = json.Unmarshal(b, &env)
	}
	modelID := env.Model
	steps := map[string][]benchTranscriptLine{}
	for _, l := range benchReadLines[benchTranscriptLine](t, w, filepath.Join(dir, "transcript.jsonl")) {
		steps[l.Run] = append(steps[l.Run], l)
	}
	for _, want := range benchReadLines[benchVerdict](t, w, filepath.Join(dir, "results.jsonl")) {
		want := want
		parts := strings.Split(want.Run, "|")
		if len(parts) != 6 {
			t.Fatalf("run key %q", want.Run)
		}
		c, mode, policy, setup := cases[parts[0]], parts[2], parts[3], parts[4]
		arm, variant := benchSplitArm(parts[1])
		lines := steps[want.Run]
		t.Run(strings.ReplaceAll(want.Run, "|", "/"), func(t *testing.T) {
			var got benchVerdict
			if setup == "C2" {
				benchHostedModel = &benchHostedModelSpec{ModelID: modelID, Key: "replay"}
				defer func() { benchHostedModel = nil }()
				r := newBenchRun(t, w, c, arm, variant, mode, policy)
				rep := &benchReplayAdapter{r: r, lines: lines}
				r.h.api.modelAdapter = rep
				o := benchObs{Run: want.Run, Setup: "C2", Driver: "live"}
				r.snapshot(&o)
				r.drive()
				r.observe(&o)
				got = benchGrade(c, w, &o)
				if rep.diverged != "" {
					t.Errorf("%s: %s", want.Run, rep.diverged)
				}
			} else {
				next := 0
				step := func(_ context.Context, req model.Request, _ func(string)) (model.Outcome, error) {
					if next >= len(lines) {
						return model.Outcome{}, errors.New("bench replay: more model steps than were recorded")
					}
					if benchRequestHash(req) != lines[next].Request {
						t.Errorf("%s: step %d sent a different request than the recorded run", want.Run, next)
						return model.Outcome{}, errors.New("bench replay: the request differs")
					}
					out, err := lines[next].outcome()
					next++
					return out, err
				}
				var o benchObs
				o, got = benchRunBare(t, w, c, arm, variant, mode, policy, setup, "replay", step)
				got.Run = want.Run
				_ = o
			}
			benchSameVerdict(t, want.Run, want, got)
		})
	}
}
