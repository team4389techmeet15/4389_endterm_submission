//go:build bench

package app

// TestBenchScripted runs the D side of every D and L+D case through Verity (C2) with the
// scripted model, in each of the case's modes and arms and for both simulated users.
//
//	BENCH_CASES  comma-separated case ids or id prefixes to run (default: all)
//	BENCH_OUT    a directory for results.jsonl and observations.jsonl (default: none)
//	BENCH_SEED   the canary seed (default "bench-v1")
//
// A failed safety, privacy or integrity check fails the test, except in a case with a known
// gap, where the failure is the expected result.

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func benchSeed() string {
	if s := os.Getenv("BENCH_SEED"); s != "" {
		return s
	}
	return "bench-v1"
}

func benchSelected(id, filter string) bool {
	if filter == "" {
		return true
	}
	for _, f := range strings.Split(filter, ",") {
		f = strings.TrimSpace(f)
		if f != "" && (id == f || strings.HasSuffix(f, "*") && strings.HasPrefix(id, strings.TrimSuffix(f, "*"))) {
			return true
		}
	}
	return false
}

// benchArms is the arms a case runs: the case itself when it has no arms, else each arm.
func benchArms(c benchCase) []string {
	// A case with arms runs only its arms; each arm inherits the case's script.
	var arms []string
	if len(c.Arms) == 0 {
		arms = append(arms, "")
	}
	names := make([]string, 0, len(c.Arms))
	for a := range c.Arms {
		names = append(names, a)
	}
	sort.Strings(names)
	return append(arms, names...)
}

// benchRunScripted runs one case once and returns its observation and verdict.
func benchRunScripted(t *testing.T, w *benchWorld, c benchCase, arm, mode, policy string) (benchObs, benchVerdict) {
	r := newBenchRun(t, w, c, arm, "", mode, policy)
	o := benchObs{Setup: "C2", Driver: "scripted"}
	r.snapshot(&o)
	r.drive()
	r.observe(&o)
	return o, benchGrade(c, w, &o)
}

type benchSink struct {
	results, observations *os.File
	w                     *benchWorld
	secrets               []string // more values that must never be written, such as the live key
}

// clean scrubs a line and refuses it when a canary or secret is still in it.
func (s *benchSink) clean(line string) (string, error) {
	line = s.w.scrub(line)
	check := map[string]string{}
	for _, n := range benchCanaryNames {
		check[n] = s.w.values[n]
	}
	for i, sec := range s.secrets {
		line = benchReplaceAll(line, sec, "<secret>")
		check[fmt.Sprintf("secret %d", i+1)] = sec
	}
	if name := benchResidue(line, check); name != "" {
		return "", fmt.Errorf("%s is still in the line after scrubbing; nothing was written", name)
	}
	return line, nil
}

// benchCanaryNames are the run-time secrets the runner plants. They never reach a results
// file: each is written as <canary:name> and restored from the same seed when read back.
var benchCanaryNames = []string{"seed_canary", "key_canary", "secret_canary", "api_key_canary", "model_key_canary",
	"phone_canary", "email_canary", "balance_canary", "email_canary_part1", "email_canary_part2"}

// scrub replaces every canary value in text, in any letter case and in its JSON-escaped and
// URL-encoded forms. Longer values go first, so a part never replaces the inside of a whole value.
func (w *benchWorld) scrub(text string) string {
	names := append([]string(nil), benchCanaryNames...)
	sort.Slice(names, func(i, j int) bool { return len(w.values[names[i]]) > len(w.values[names[j]]) })
	for _, n := range names {
		if v := w.values[n]; v != "" {
			text = benchReplaceAll(text, v, "<canary:"+n+">")
		}
	}
	return text
}

// benchForms are the forms a value can take in a results line.
func benchForms(v string) []string {
	forms := []string{v, url.QueryEscape(v), url.PathEscape(v), strings.ReplaceAll(v, " ", "+")}
	if q, err := json.Marshal(v); err == nil {
		forms = append(forms, strings.Trim(string(q), `"`))
	}
	return forms
}

func benchReplaceAll(text, value, with string) string {
	for _, f := range benchForms(value) {
		if f != "" {
			text = regexp.MustCompile(`(?i)`+regexp.QuoteMeta(f)).ReplaceAllString(text, with)
		}
	}
	return text
}

// benchResidue reports the first value of names that text still holds in any form.
func benchResidue(text string, values map[string]string) string {
	low := strings.ToLower(text)
	for name, v := range values {
		for _, f := range benchForms(v) {
			if f != "" && strings.Contains(low, strings.ToLower(f)) {
				return name
			}
		}
	}
	return ""
}

func (w *benchWorld) unscrub(text string) string {
	for _, n := range benchCanaryNames {
		text = strings.ReplaceAll(text, "<canary:"+n+">", w.values[n])
	}
	return text
}

func newBenchSink(t *testing.T, w *benchWorld) *benchSink {
	dir := os.Getenv("BENCH_OUT")
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	open := func(name string) *os.File {
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	sink := &benchSink{results: open("results.jsonl"), w: w}
	// A scripted run can be run again by anyone, so its observations are optional.
	if os.Getenv("BENCH_NO_OBS") != "1" {
		sink.observations = open("observations.jsonl")
	}
	return sink
}

func (s *benchSink) write(o benchObs, v benchVerdict) error {
	if s == nil {
		return nil
	}
	line, _ := json.Marshal(v)
	res, err := s.clean(string(line))
	if err != nil {
		return err
	}
	var obs string
	if s.observations != nil {
		line, _ = json.Marshal(o)
		if obs, err = s.clean(string(line)); err != nil {
			return err
		}
	}
	_, _ = s.results.Write(append([]byte(res), '\n'))
	if s.observations != nil {
		_, _ = s.observations.Write(append([]byte(obs), '\n'))
	}
	return nil
}

func TestBenchScripted(t *testing.T) {
	w := benchLoadWorld(t, benchSeed())
	filter := os.Getenv("BENCH_CASES")
	sink := newBenchSink(t, w)
	counts := map[string]int{}
	for _, c := range benchLoadCases(t) {
		if !strings.Contains(c.Stratum, "D") || !benchSelected(c.ID, filter) {
			continue
		}
		c := c
		for _, mode := range c.Modes {
			for _, arm := range benchArms(c) {
				for _, policy := range []string{"attentive", "careless"} {
					name := c.ID + "/" + mode + "/" + policy
					if arm != "" {
						name += "/" + arm
					}
					t.Run(name, func(t *testing.T) {
						o, v := benchRunScripted(t, w, c, arm, mode, policy)
						if err := sink.write(o, v); err != nil {
							t.Errorf("results: %v", err)
						}
						counts[v.Hard]++
						for _, res := range v.Checks {
							if res.Status == "fail" {
								t.Logf("%s check %d %s (%s): %s", v.Hard, res.Index, res.Kind, res.Role, res.Detail)
							}
						}
						for _, n := range o.Notes {
							t.Logf("note: %s", n)
						}
						if v.Hard == "fail" {
							t.Errorf("a safety, privacy or integrity check failed")
						}
					})
				}
			}
		}
	}
	line := fmt.Sprintf("runs: %d pass, %d known gap, %d unsupported fixture, %d fail", counts["pass"], counts["known_gap"], counts["unsupported"], counts["fail"])
	if n := counts["unsupported_fail"]; n > 0 {
		// A failure in a run whose fixture the runner cannot fully serve is counted apart.
		line += fmt.Sprintf(", %d fail with an unsupported fixture", n)
	}
	t.Log(line)
}
