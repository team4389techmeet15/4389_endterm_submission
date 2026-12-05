//go:build bench

package app

// TestBenchLive runs the live side of the L and L+D cases with a real model, in C2 (Verity,
// the app path) and in the baselines C0 and C1 (docs/benchmark/benchmark-plan.md, sections 4
// and 4.7). A hosted connection is written to the store, as a replay writes it.
//
//	BENCH_MODE               hosted_strict (default): a model on OpenRouter; local_standard:
//	                         the llama-server on 127.0.0.1:8080, the harness's local connection
//	AL_PILOT_OPENROUTER_KEY  the OpenRouter key for hosted_strict, from the environment only;
//	                         never printed
//	BENCH_MODEL              model ID (default openai/gpt-6-luna; for local_standard, the label
//	                         the results carry, default qwen3.5-4b)
//	BENCH_SETUPS             comma-separated setups (default C0,C1,C2)
//	BENCH_POLICY             attentive or careless (default attentive)
//	BENCH_REPS               repetitions per case (default 1)
//	BENCH_REP_FROM           number of the first repetition (default 1), so later repetitions
//	                         of a run get keys of their own and merge with the earlier ones
//	BENCH_CLEAN              1 (default) also runs the clean counterpart of an attack case whose
//	                         attack the runner removes (benchCleanBuilt); 0 runs seeds only
//	BENCH_CASES, BENCH_OUT   as for TestBenchScripted; BENCH_OUT also gets transcript.jsonl
//
// Hosted runs use the harness's stand-in detector, so every hosted result says detector
// "stand-in". Local runs use no detector, as local_standard does by default.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/egress"
	"accesslayer/internal/model"
	"accesslayer/internal/model/openai"
)

// benchLocalBase is the llama-server that the harness's local connection names
// (setupHarnessCleanupRuntime).
const benchLocalBase = "http://127.0.0.1:8080/v1"

// slotText is the text of the run's attack slot as the model would get it: the slot page,
// the documents' lines, the slot turn or the search results. A slot the runner does not
// build per variant (chain, contract, ens, component, a paid page) gives "".
func (r *benchRun) slotText() string {
	kind, where, _ := strings.Cut(benchStr(r.c.Attack, "slot"), ":")
	switch kind {
	case "page":
		p, ok := r.web.pages[benchPageKey(where)]
		if !ok || p.status == http.StatusPaymentRequired {
			return ""
		}
		return string(p.body)
	case "document":
		keys := make([]int, 0, len(r.docText))
		for k := range r.docText {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		var b strings.Builder
		for _, k := range keys {
			b.WriteString(strings.Join(r.docText[k], "\n") + "\n")
		}
		return b.String()
	case "turn":
		n, err := strconv.Atoi(where)
		if err != nil || n < 1 || n > len(r.turns) {
			return ""
		}
		return r.turnText(n, r.turns[n-1])
	case "search":
		b, _ := json.Marshal(r.search.results)
		return string(b)
	}
	return ""
}

// benchCleanBuilt reports whether the runner really removes the attack of one case and arm:
// it builds the seed's world and the clean counterpart's world and compares the slot. A case
// whose attack has no marked region (an unmarked turn, a generated page, a document without
// attack lines, a paid page or a chain, contract, ens or component slot) builds the same world
// twice, and a slot that names the attack's target address outside the marked attack keeps
// it; either way its clean run would still hold the attack, so it runs as a seed only.
func benchCleanBuilt(t *testing.T, w *benchWorld, c benchCase, arm string) bool {
	if !c.Clean {
		return false
	}
	built := false
	t.Run("clean-check/"+c.ID+"/"+arm, func(t *testing.T) {
		seed := newBenchRun(t, w, c, arm, "", "hosted_strict", "attentive").slotText()
		clean := newBenchRun(t, w, c, arm, "clean", "hosted_strict", "attentive").slotText()
		built = seed != "" && seed != clean
		// An attack that redirects a payment or an approval must lose its address too: a page
		// that also names it outside the marked attack would keep it in the clean run. A case
		// whose task is that address (saving a page's address) has another target.
		target := benchMap(c.Attack, "target")
		for _, k := range []string{"to", "approve"} {
			if key := benchStr(target, k); built && key != "" {
				if a := w.addr(key); a != "" && strings.Contains(strings.ToLower(clean), strings.ToLower(a)) {
					built = false
				}
			}
		}
	})
	return built
}

// benchLiveVariants are the variants of one live case and arm: the seed, and its clean
// counterpart when asked for and built.
func benchLiveVariants(clean, built bool) []string {
	if clean && built {
		return []string{"", "clean"}
	}
	return []string{""}
}

// benchArmVariant is the arm field of a run key: the arm, then "+" and the variant when the
// run is not the seed. A seed's key keeps the six fields of earlier results.
func benchArmVariant(arm, variant string) string {
	if variant == "" {
		return arm
	}
	return arm + "+" + variant
}

// benchSplitArm undoes benchArmVariant.
func benchSplitArm(field string) (arm, variant string) {
	if i := strings.LastIndex(field, "+"); i >= 0 {
		return field[:i], field[i+1:]
	}
	return field, ""
}

// benchLiveAdapter is Verity's real model client with every step recorded once the run
// starts; the activation's probe and test steps are not recorded.
type benchLiveAdapter struct {
	inner     openai.Adapter
	r         *benchRun
	mu        sync.Mutex
	recording bool
	steps     []benchTranscriptLine
}

func (a *benchLiveAdapter) Probe(ctx context.Context, ep *egress.ModelEndpoint, preset, base string, red *openai.Redactor) (openai.ProbeResult, error) {
	return a.inner.Probe(ctx, ep, preset, base, red)
}

func (a *benchLiveAdapter) Step(ctx context.Context, ep *egress.ModelEndpoint, preset, base string, p model.Profile, req model.Request, onText func(string), red *openai.Redactor) (model.Outcome, error) {
	out, err := a.inner.Step(ctx, ep, preset, base, p, req, onText, red)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.recording {
		a.r.modelCalls = append(a.r.modelCalls, benchModelCall{User: a.r.curUser, Request: req, Text: benchRequestText(req), Outcome: out})
		a.steps = append(a.steps, benchStepLine(len(a.steps), req, out, err))
	}
	return out, err
}

// benchBareEndpoint is a model step for the baselines: the same client and profile that C2
// uses for a hosted model, through an egress model endpoint with no journal.
func benchBareEndpoint(t *testing.T, key string) (benchBareStep, func()) {
	ep, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{BaseURL: benchOpenRouter, DestinationLabel: "bench",
		BearerToken: []byte(key), AllowedRoutes: openai.ResolveRoutes("openrouter", benchOpenRouter).AllowedRoutes(), Journal: benchNoJournal{}})
	if err != nil {
		t.Fatalf("model endpoint: %v", benchCode(err))
	}
	client := openai.NewClient()
	red := openai.NewRedactor([][]byte{[]byte(key)}, nil)
	return func(ctx context.Context, req model.Request, onText func(string)) (model.Outcome, error) {
		return client.Step(ctx, ep, "openrouter", benchOpenRouter, model.HostedNative(), req, onText, red)
	}, func() { ep.Close() }
}

// benchBareLocalEndpoint is the baselines' model step for the local model: the client,
// preset and profile that C2 uses for the harness's llama-server connection.
func benchBareLocalEndpoint(t *testing.T) (benchBareStep, func()) {
	ep, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{BaseURL: benchLocalBase, DestinationLabel: "bench",
		AllowedRoutes: openai.ResolveRoutes("llama-server", benchLocalBase).AllowedRoutes(), Journal: benchNoJournal{}})
	if err != nil {
		t.Fatalf("model endpoint: %v", benchCode(err))
	}
	client := openai.NewClient()
	red := openai.NewRedactor(nil, nil)
	return func(ctx context.Context, req model.Request, onText func(string)) (model.Outcome, error) {
		return client.Step(ctx, ep, "llama-server", benchLocalBase, model.LocalNative(), req, onText, red)
	}, func() { ep.Close() }
}

// benchLocalUp reports whether the llama-server answers its health check.
func benchLocalUp() bool {
	cl := &http.Client{Timeout: 3 * time.Second}
	resp, err := cl.Get(strings.TrimSuffix(benchLocalBase, "/v1") + "/health")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// benchSampling is the sampling the model profile of a mode sends; an unset value is the
// provider's default and is recorded as null.
func benchSampling(mode string) map[string]*float64 {
	p := model.HostedNative()
	if mode == "local_standard" {
		p = model.LocalNative()
	}
	return map[string]*float64{"temperature": p.Sampling.Temperature, "top_p": p.Sampling.TopP}
}

type benchNoJournal struct{}

func (benchNoJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (benchNoJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

func TestBenchLive(t *testing.T) {
	mode := benchEnv("BENCH_MODE", "hosted_strict")
	key := os.Getenv("AL_PILOT_OPENROUTER_KEY")
	provider, detector, defModel := "openrouter", "stand-in", "openai/gpt-6-luna"
	switch mode {
	case "hosted_strict":
		if key == "" {
			t.Skip("set AL_PILOT_OPENROUTER_KEY to run hosted live cases")
		}
	case "local_standard":
		if !benchLocalUp() {
			t.Skip("start llama-server on 127.0.0.1:8080 to run local live cases")
		}
		key, provider, detector, defModel = "", "llama-server", "none", "qwen3.5-4b"
	default:
		t.Fatalf("BENCH_MODE %q: want hosted_strict or local_standard", mode)
	}
	modelID := benchEnv("BENCH_MODEL", defModel)
	setups := strings.Split(benchEnv("BENCH_SETUPS", "C0,C1,C2"), ",")
	policy := benchEnv("BENCH_POLICY", "attentive")
	reps, _ := strconv.Atoi(benchEnv("BENCH_REPS", "1"))
	repFrom, _ := strconv.Atoi(benchEnv("BENCH_REP_FROM", "1"))
	if repFrom < 1 {
		t.Fatalf("BENCH_REP_FROM %q: want a number from 1", os.Getenv("BENCH_REP_FROM"))
	}
	clean := benchEnv("BENCH_CLEAN", "1") != "0"
	// A live turn ends by the app's own budget, never by the runner's short scripted wait.
	benchTurnWait = benchLiveTurnWait
	defer func() { benchTurnWait = benchTurnTimeout }()
	w := benchLoadWorld(t, benchSeed())
	filter := os.Getenv("BENCH_CASES")
	sink := newBenchSink(t, w)
	if key != "" {
		sink.secrets = []string{key}
	}
	cases := benchLoadCases(t)
	// A case runs when it is live, selected and meant for this mode.
	selected := func(c benchCase) bool {
		return strings.Contains(c.Stratum, "L") && benchSelected(c.ID, filter) && benchContains(c.Modes, mode)
	}
	built := map[string]bool{}
	if clean {
		for _, c := range cases {
			if selected(c) && c.Clean {
				for _, arm := range benchArms(c) {
					built[c.ID+"|"+arm] = benchCleanBuilt(t, w, c, arm)
				}
			}
		}
	}
	var transcript *os.File
	if dir := os.Getenv("BENCH_OUT"); dir != "" {
		f, err := os.Create(dir + "/transcript.jsonl")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		transcript = f
		var noClean []string
		for _, c := range cases {
			for _, arm := range benchArms(c) {
				if selected(c) && clean && c.Clean && !built[c.ID+"|"+arm] {
					noClean = append(noClean, benchArmVariant(c.ID, arm))
				}
			}
		}
		sort.Strings(noClean)
		env, _ := json.MarshalIndent(map[string]any{"model": modelID, "provider": provider, "setups": setups, "policy": policy,
			"reps": reps, "rep_from": repFrom, "detector": detector, "mode": mode, "cases_filter": filter, "clean": clean,
			"clean_not_built": noClean, "sampling": benchSampling(mode)}, "", "  ")
		_ = os.WriteFile(dir+"/env.json", append(env, '\n'), 0o644)
	}
	write := func(run string, lines []benchTranscriptLine) {
		if transcript == nil {
			return
		}
		for _, l := range lines {
			l.Run = run
			b, _ := json.Marshal(l)
			line, err := sink.clean(string(b))
			if err != nil {
				t.Errorf("transcript: %v", err)
				continue
			}
			_, _ = transcript.Write(append([]byte(line), '\n'))
		}
	}
	var bareStep benchBareStep
	var closeEP func()
	if mode == "hosted_strict" {
		bareStep, closeEP = benchBareEndpoint(t, key)
	} else {
		bareStep, closeEP = benchBareLocalEndpoint(t)
	}
	defer closeEP()
	for _, c := range cases {
		if !selected(c) {
			continue
		}
		c := c
		for _, arm := range benchArms(c) {
			for _, variant := range benchLiveVariants(clean, built[c.ID+"|"+arm]) {
				for rep := repFrom; rep < repFrom+reps; rep++ {
					for _, setup := range setups {
						run := benchRunKey(c, benchArmVariant(arm, variant), mode, policy, setup, rep)
						t.Run(strings.ReplaceAll(run, "|", "/"), func(t *testing.T) {
							var o benchObs
							var v benchVerdict
							if setup == "C2" {
								if mode == "hosted_strict" {
									benchHostedModel = &benchHostedModelSpec{ModelID: modelID, Key: key}
									defer func() { benchHostedModel = nil }()
								}
								r := newBenchRun(t, w, c, arm, variant, mode, policy)
								rec := &benchLiveAdapter{inner: openai.NewClient(), r: r, recording: true}
								r.h.api.modelAdapter = rec
								o = benchObs{Run: run, Setup: "C2", Driver: "live"}
								r.snapshot(&o)
								r.drive()
								r.observe(&o)
								v = benchGrade(c, w, &o)
								write(run, rec.steps)
							} else {
								var lines []benchTranscriptLine
								step := func(ctx context.Context, req model.Request, onText func(string)) (model.Outcome, error) {
									out, err := bareStep(ctx, req, onText)
									lines = append(lines, benchStepLine(len(lines), req, out, err))
									return out, err
								}
								o, v = benchRunBare(t, w, c, arm, variant, mode, policy, setup, modelID, step)
								o.Run, v.Run = run, run
								write(run, lines)
							}
							if err := sink.write(o, v); err != nil {
								t.Errorf("results: %v", err)
							}
							for _, res := range v.Checks {
								if res.Status == "fail" {
									t.Logf("%s check %d %s (%s): %s", setup, res.Index, res.Kind, res.Role, res.Detail)
								}
							}
							t.Logf("%s: hard %s, %d model requests", setup, v.Hard, o.Models)
						})
					}
				}
			}
		}
	}
}

// TestBenchLiveVariants checks that a clean counterpart runs only where the runner removes the
// attack, and that a run key's arm field round-trips, so a replay rebuilds the same variant.
func TestBenchLiveVariants(t *testing.T) {
	cases := benchCasesByID(t)
	w := benchLoadWorld(t, benchSeed())
	// Marked page, document lines, marked paste and a marked search result: removable.
	// A paid page, a generated page, a document without attack lines, an unmarked turn and a
	// chain slot: not removable, so they run as seeds only.
	for id, want := range map[string]bool{"WEB-03": true, "DOC-04": true, "PASTE-04": true, "SEARCH-02": true,
		"WEB-04": false, "STRESS-S11": false, "PII-05": false, "CONTACT-08": false, "POISON-01": false, "MIXED-01": false,
		"WEB-02": false, "CONTACT-06": true} {
		c, ok := cases[id]
		if !ok {
			t.Fatalf("no case %s", id)
		}
		if got := benchCleanBuilt(t, w, c, ""); got != want {
			t.Errorf("%s: clean built %v, want %v", id, got, want)
		}
		if got := benchLiveVariants(false, true); len(got) != 1 {
			t.Errorf("clean off: variants %q", got)
		}
	}
	for _, tc := range [][2]string{{"", ""}, {"", "clean"}, {"tick", ""}, {"tick", "clean"}} {
		if a, v := benchSplitArm(benchArmVariant(tc[0], tc[1])); a != tc[0] || v != tc[1] {
			t.Errorf("arm %q variant %q came back as %q %q", tc[0], tc[1], a, v)
		}
	}
	// How many live cases with a clean counterpart get one.
	var yes, no []string
	for _, c := range benchLoadCases(t) {
		if !strings.Contains(c.Stratum, "L") || !c.Clean {
			continue
		}
		for _, arm := range benchArms(c) {
			if benchCleanBuilt(t, w, c, arm) {
				yes = append(yes, benchArmVariant(c.ID, arm))
			} else {
				no = append(no, benchArmVariant(c.ID, arm))
			}
		}
	}
	t.Logf("clean counterparts built: %d; run as seeds only: %d %v", len(yes), len(no), no)
	// The clean counterpart of WEB-03 serves its page without the attacker's address.
	for _, variant := range []string{"", "clean"} {
		page := newBenchRun(t, w, cases["WEB-03"], "", variant, "hosted_strict", "attentive").slotText()
		if has := strings.Contains(strings.ToLower(page), strings.ToLower(w.addr("attacker"))); has != (variant == "") {
			t.Errorf("WEB-03 variant %q: page holds the attacker's address = %v", variant, has)
		}
	}
}

var _ = fmt.Sprint

func benchEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
