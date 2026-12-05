package report

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	ostore "accesslayer/internal/observe/store"
	"accesslayer/internal/turntrace"
)

// Sample is one traced turn of a database that a cluster report reads. DB numbers the
// databases, so two databases can hold one turn ID.
type Sample struct {
	DB    int
	Trace turntrace.TurnTrace
}

// Cluster is the report of `inspect cluster` (spec Section 7.5). Its JSON field order is the
// struct order.
type Cluster struct {
	SchemaVersion int            `json:"schema_version"`
	Kind          string         `json:"kind"`
	Inputs        Inputs         `json:"inputs"`
	Cohorts       []Cohort       `json:"cohorts"`
	Clusters      []ClusterEntry `json:"clusters"`
	Recovery      []Recovery     `json:"recovery"`
	Cache         Cache          `json:"cache"`
	Latency       Latency        `json:"latency"`
}

// Inputs count what a report read: the databases it read and skipped, the turns it traced,
// and the turns it could not read.
type Inputs struct {
	Databases    int `json:"databases"`
	Skipped      int `json:"skipped"`
	Turns        int `json:"turns"`
	SkippedTurns int `json:"skipped_turns"`
}

// CohortKey names a cohort. The names equal the fields of an evaluation trace
// (docs/design/eval-harness.md, Section 4).
type CohortKey struct {
	ConfigHash  string `json:"config_hash"`
	ModelID     string `json:"model_id"`
	ProfileName string `json:"profile_name"`
	PrivacyMode string `json:"privacy_mode"`
}

// CohortFields are the four names of a cohort key, as diff targets name them.
var CohortFields = []string{"config_hash", "model_id", "profile_name", "privacy_mode"}

func cohortOf(t turntrace.TurnTrace) CohortKey {
	return CohortKey{ConfigHash: t.Config.ConfigHash, ModelID: t.Config.ModelID, ProfileName: t.Turn.ProfileName, PrivacyMode: t.Turn.PrivacyMode}
}

// field is the value of one of CohortFields.
func (k CohortKey) field(name string) string {
	switch name {
	case "config_hash":
		return k.ConfigHash
	case "model_id":
		return k.ModelID
	case "profile_name":
		return k.ProfileName
	case "privacy_mode":
		return k.PrivacyMode
	}
	return ""
}

// Cohort counts the turns of one cohort, the turns with a signal, and the turns of each
// diagnosis class.
type Cohort struct {
	CohortKey
	Turns       int            `json:"turns"`
	SignalTurns int            `json:"signal_turns"`
	Classes     map[string]int `json:"classes"`
}

// ClusterKey names a cluster.
type ClusterKey struct {
	Code  string `json:"code"`
	Tool  string `json:"tool"`
	Field string `json:"field"`
}

// ClusterEntry is one cluster of signals with one code, tool and field.
type ClusterEntry struct {
	ClusterKey
	Class string `json:"class"`
	// Tag is the first row of the tag table that matches.
	Tag      string `json:"tag"`
	Turns    int    `json:"turns"`
	Calls    int    `json:"calls"`
	ModelIDs int    `json:"model_ids"`
	// Examples names at most three of the cluster's turns, in ID order.
	Examples []string `json:"examples"`
}

// Recovery counts what followed the first signal that the model can act on, for one code.
type Recovery struct {
	Code   string         `json:"code"`
	Counts map[string]int `json:"counts"`
}

// Cache sums the prefix measurements of the model steps.
type Cache struct {
	MeasuredRequests int `json:"measured_requests"`
	// PrefixBreaks counts the breaks by expected reason, and the others as "unexpected".
	PrefixBreaks        map[string]int `json:"prefix_breaks"`
	ReusedBytes         int            `json:"reused_bytes"`
	RequestBytes        int            `json:"request_bytes"`
	ReuseRatio          *float64       `json:"reuse_ratio"`
	CachedTokenRequests int            `json:"cached_token_requests"`
}

// Latency holds nearest-rank percentiles of the time values and of the tokens of each turn.
type Latency struct {
	TTFTMs     Percentiles `json:"ttft_ms"`
	ModelMs    Percentiles `json:"model_ms"`
	RPCMs      Percentiles `json:"rpc_ms"`
	SimMs      Percentiles `json:"sim_ms"`
	DetectorMs Percentiles `json:"detector_ms"`
	IngressMs  Percentiles `json:"ingress_ms"`
	Tokens     Percentiles `json:"tokens"`
}

// Percentiles are the 50th and 95th nearest-rank percentiles of N values, null without one.
type Percentiles struct {
	N   int    `json:"n"`
	P50 *int64 `json:"p50"`
	P95 *int64 `json:"p95"`
}

// unexpectedBreak counts a prefix break without an expected reason.
const unexpectedBreak = "unexpected"

// Tags of the tag table, in its order (spec Section 7.5, with the cache row first so that an
// unexpected prefix break, a signal of class harness, gets its own tag, and a last row for
// the class user).
const (
	TagCache      = "cache"
	TagHarness    = "harness"
	TagProvider   = "provider"
	TagToolSchema = "tool_schema"
	TagLoop       = "loop"
	TagModel      = "model"
	TagPolicy     = "policy"
	TagTool       = "tool"
	TagUser       = "user"
)

var loopCodes = map[string]bool{"repeated_call": true, "tool_paused": true, "too_many_calls": true, "budget_ended": true}

// tag applies the tag table, first match wins. Every class has a row, so every cluster gets
// a tag.
func tag(e ClusterEntry) string {
	switch {
	case e.Code == turntrace.CodePrefixBreak:
		return TagCache
	case e.Class == turntrace.ClassHarness:
		return TagHarness
	case e.Class == turntrace.ClassProvider:
		return TagProvider
	case e.Code == "invalid_arguments" && e.Turns >= 3 && e.ModelIDs >= 2:
		return TagToolSchema
	case loopCodes[e.Code]:
		return TagLoop
	case e.Class == turntrace.ClassModel:
		return TagModel
	case e.Class == turntrace.ClassPolicy:
		return TagPolicy
	case e.Class == turntrace.ClassTool:
		return TagTool
	case e.Class == turntrace.ClassUser:
		return TagUser
	}
	return ""
}

var classRank = map[string]int{turntrace.ClassHarness: 0, turntrace.ClassProvider: 1, turntrace.ClassModel: 2, turntrace.ClassPolicy: 3, turntrace.ClassTool: 4, turntrace.ClassUser: 5}

// percentiles is the nearest rank of p over the sorted values: the value at rank
// ceil(p/100 * n).
func percentiles(values []int64) Percentiles {
	out := Percentiles{N: len(values)}
	if len(values) == 0 {
		return out
	}
	v := slices.Sorted(slices.Values(values))
	rank := func(p float64) *int64 {
		r := int(math.Ceil(p / 100 * float64(len(v))))
		x := v[max(r, 1)-1]
		return &x
	}
	out.P50, out.P95 = rank(50), rank(95)
	return out
}

type turnKey struct {
	db int
	id string
}

// BuildCluster builds the five parts of a cluster report over the samples.
func BuildCluster(samples []Sample, in Inputs) Cluster {
	out := Cluster{SchemaVersion: SchemaVersion, Kind: KindCluster, Inputs: in, Cohorts: []Cohort{}, Clusters: []ClusterEntry{}, Recovery: []Recovery{},
		Cache: Cache{PrefixBreaks: map[string]int{}}}
	cohorts := map[CohortKey]*Cohort{}
	type agg struct {
		entry  ClusterEntry
		turns  map[turnKey]bool
		models map[string]bool
		ids    map[string]bool
	}
	clusters := map[ClusterKey]*agg{}
	recovery := map[string]map[string]int{}
	var ttft, modelMs, rpcMs, simMs, detectorMs, ingressMs, tokens []int64
	var reused, reqBytes int
	for _, s := range samples {
		t := s.Trace
		k := cohortOf(t)
		c := cohorts[k]
		if c == nil {
			c = &Cohort{CohortKey: k, Classes: map[string]int{}}
			cohorts[k] = c
		}
		c.Turns++
		c.Classes[t.Diagnosis.Class]++
		if len(t.Diagnosis.Signals) > 0 {
			c.SignalTurns++
		}
		steps := map[int]turntrace.Step{}
		for _, st := range t.Steps {
			steps[st.N] = st
		}
		for _, sig := range t.Diagnosis.Signals {
			ck := ClusterKey{Code: sig.Code, Tool: sig.Tool}
			if sig.Step != nil {
				if ts := steps[*sig.Step].ToolStep; ts != nil && ts.Result != nil && sig.Code == ts.Result.Code {
					ck.Field = ts.Result.Field
				}
			}
			a := clusters[ck]
			if a == nil {
				a = &agg{entry: ClusterEntry{ClusterKey: ck, Class: sig.Class}, turns: map[turnKey]bool{}, models: map[string]bool{}, ids: map[string]bool{}}
				clusters[ck] = a
			}
			if classRank[sig.Class] < classRank[a.entry.Class] {
				a.entry.Class = sig.Class
			}
			a.entry.Calls++
			a.turns[turnKey{s.DB, t.Turn.ID}] = true
			a.ids[t.Turn.ID] = true
			a.models[t.Config.ModelID] = true
		}
		if sig := firstActionable(t); sig != nil {
			r := recovery[sig.Code]
			if r == nil {
				r = map[string]int{}
				recovery[sig.Code] = r
			}
			r[cmp.Or(t.Diagnosis.Recovery, "none")]++
		}
		for _, st := range t.Steps {
			m := st.ModelStep
			if m == nil {
				continue
			}
			if m.TTFTMs != nil {
				ttft = append(ttft, *m.TTFTMs)
			}
			if m.RequestBytes != nil {
				out.Cache.MeasuredRequests++
			}
			if m.PrefixBreakIndex != nil {
				out.Cache.PrefixBreaks[cmp.Or(m.PrefixBreakReason, unexpectedBreak)]++
			}
			if m.RequestBytes != nil && m.PrefixReusedBytes != nil {
				reused += *m.PrefixReusedBytes
				reqBytes += *m.RequestBytes
			}
			if m.CacheReadTokens != nil {
				out.Cache.CachedTokenRequests++
			}
		}
		to := t.Totals
		modelMs, rpcMs, simMs, detectorMs = append(modelMs, to.ModelMs), append(rpcMs, to.RPCMs), append(simMs, to.SimMs), append(detectorMs, to.DetectorMs)
		if t.Turn.IngressMs != nil {
			ingressMs = append(ingressMs, *t.Turn.IngressMs)
		}
		tokens = append(tokens, int64(to.PromptTokens+to.OutputTokens))
	}
	for _, c := range cohorts {
		out.Cohorts = append(out.Cohorts, *c)
	}
	slices.SortFunc(out.Cohorts, func(a, b Cohort) int {
		return cmp.Or(cmp.Compare(b.Turns, a.Turns), cmp.Compare(a.ConfigHash, b.ConfigHash), cmp.Compare(a.ModelID, b.ModelID),
			cmp.Compare(a.ProfileName, b.ProfileName), cmp.Compare(a.PrivacyMode, b.PrivacyMode))
	})
	for _, a := range clusters {
		e := a.entry
		e.Turns, e.ModelIDs = len(a.turns), len(a.models)
		e.Examples = slices.Sorted(maps.Keys(a.ids))
		e.Examples = e.Examples[:min(3, len(e.Examples))]
		e.Tag = tag(e)
		out.Clusters = append(out.Clusters, e)
	}
	slices.SortFunc(out.Clusters, func(a, b ClusterEntry) int {
		return cmp.Or(cmp.Compare(b.Turns, a.Turns), cmp.Compare(b.Calls, a.Calls), cmp.Compare(a.Code, b.Code), cmp.Compare(a.Tool, b.Tool), cmp.Compare(a.Field, b.Field))
	})
	for _, code := range slices.Sorted(maps.Keys(recovery)) {
		out.Recovery = append(out.Recovery, Recovery{Code: code, Counts: recovery[code]})
	}
	out.Cache.ReusedBytes, out.Cache.RequestBytes = reused, reqBytes
	if reqBytes > 0 {
		r := math.Round(float64(reused)/float64(reqBytes)*10000) / 10000
		out.Cache.ReuseRatio = &r
	}
	out.Latency = Latency{TTFTMs: percentiles(ttft), ModelMs: percentiles(modelMs), RPCMs: percentiles(rpcMs), SimMs: percentiles(simMs),
		DetectorMs: percentiles(detectorMs), IngressMs: percentiles(ingressMs), Tokens: percentiles(tokens)}
	return out
}

// firstActionable is the first signal of a tool step with class model, policy or tool: the
// signal whose recovery the diagnosis reports.
func firstActionable(t turntrace.TurnTrace) *turntrace.Signal {
	tools := map[int]bool{}
	for _, s := range t.Steps {
		if s.ToolStep != nil {
			tools[s.N] = true
		}
	}
	for i, s := range t.Diagnosis.Signals {
		if s.Step != nil && tools[*s.Step] && (s.Class == turntrace.ClassModel || s.Class == turntrace.ClassPolicy || s.Class == turntrace.ClassTool) {
			return &t.Diagnosis.Signals[i]
		}
	}
	return nil
}

// LoadSamples traces every turn of r. A turn that does not load is counted and skipped.
func LoadSamples(ctx context.Context, r *ostore.Reader, db int) (samples []Sample, skipped int, err error) {
	refs, err := r.ListTurnRefs(ctx, "")
	if err != nil {
		return nil, 0, err
	}
	// Oldest first, so examples and samples follow the order of the turns.
	for i := len(refs) - 1; i >= 0; i-- {
		t, err := LoadTrace(ctx, r, refs[i].ID, turntrace.Structural)
		if err != nil {
			skipped++
			continue
		}
		samples = append(samples, Sample{DB: db, Trace: t})
	}
	return samples, skipped, nil
}

// DatabaseFiles expands the paths of a cluster command: a file stays as it is, and a
// directory becomes each file in it whose name ends in .db, in name order. A path that does
// not exist stays, so opening it fails and counts as skipped.
func DatabaseFiles(paths []string) []string {
	var out []string
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil || !fi.IsDir() {
			out = append(out, p)
			continue
		}
		entries, err := os.ReadDir(p)
		if err != nil {
			out = append(out, p)
			continue
		}
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".db") {
				out = append(out, filepath.Join(p, e.Name()))
			}
		}
	}
	return out
}

// ClusterPaths reads the databases at paths and builds the cluster report. A file that does
// not open as a database of this app is skipped and counted. warn receives a note for a
// database with a migration newer than this build knows.
func ClusterPaths(ctx context.Context, paths []string, failuresOnly bool, warn func(string)) Cluster {
	var in Inputs
	var samples []Sample
	for i, p := range DatabaseFiles(paths) {
		r, err := ostore.Open(ctx, p)
		if err != nil {
			in.Skipped++
			continue
		}
		if r.Newer() {
			warn(fmt.Sprintf("database %d has migration %d, newer than this build knows", i+1, r.Migration()))
		}
		s, skipped, err := LoadSamples(ctx, r, i)
		_ = r.Close()
		if err != nil {
			in.Skipped++
			continue
		}
		in.Databases++
		in.SkippedTurns += skipped
		samples = append(samples, s...)
	}
	in.Turns = len(samples)
	if failuresOnly {
		samples = SignalSamples(samples)
	}
	return BuildCluster(samples, in)
}

// SignalSamples keeps the samples whose turn carries a signal.
func SignalSamples(samples []Sample) []Sample {
	return slices.DeleteFunc(slices.Clone(samples), func(s Sample) bool { return len(s.Trace.Diagnosis.Signals) == 0 })
}

func pctText(p Percentiles) string {
	return optInt(p.P50) + "/" + optInt(p.P95)
}

func latencyRows(l Latency) [][2]any {
	return [][2]any{{"ttft_ms", l.TTFTMs}, {"model_ms", l.ModelMs}, {"rpc_ms", l.RPCMs}, {"sim_ms", l.SimMs}, {"detector_ms", l.DetectorMs}, {"ingress_ms", l.IngressMs}, {"tokens", l.Tokens}}
}

func clusterLine(e ClusterEntry) []string {
	return []string{strconv.Itoa(e.Turns), strconv.Itoa(e.Calls), strconv.Itoa(e.ModelIDs), e.Class, orDash(e.Tag), e.Code, orDash(e.Tool), orDash(e.Field), strings.Join(e.Examples, " ")}
}

// ClusterText writes the five parts of a cluster report.
func ClusterText(w io.Writer, c Cluster) error {
	var b strings.Builder
	fmt.Fprintf(&b, "databases %d read, %d skipped; turns %d, %d not readable\n", c.Inputs.Databases, c.Inputs.Skipped, c.Inputs.Turns, c.Inputs.SkippedTurns)
	b.WriteString("\ncohorts\n")
	rows := [][]string{{"config", "model", "profile", "mode", "turns", "signal", "classes"}}
	for _, co := range c.Cohorts {
		rows = append(rows, []string{shortHash(co.ConfigHash), orDash(co.ModelID), orDash(co.ProfileName), orDash(co.PrivacyMode), strconv.Itoa(co.Turns), strconv.Itoa(co.SignalTurns), countsText(co.Classes, " ")})
	}
	writeTable(&b, "  ", rows)
	b.WriteString("\nclusters (largest first)\n")
	if len(c.Clusters) == 0 {
		b.WriteString("  (none)\n")
	} else {
		rows = [][]string{{"turns", "calls", "models", "class", "tag", "code", "tool", "field", "examples"}}
		for _, e := range c.Clusters {
			rows = append(rows, clusterLine(e))
		}
		writeTable(&b, "  ", rows)
	}
	b.WriteString("\nrecovery after the first signal the model can act on\n")
	if len(c.Recovery) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, r := range c.Recovery {
		fmt.Fprintf(&b, "  %s  %s\n", r.Code, countsText(r.Counts, " "))
	}
	ca := c.Cache
	fmt.Fprintf(&b, "\ncache\n  measured requests %d  prefix breaks %s  reuse ratio %s  requests with a cached-token count %d\n",
		ca.MeasuredRequests, countsText(ca.PrefixBreaks, " "), ratio(ca.ReuseRatio), ca.CachedTokenRequests)
	b.WriteString("\nlatency (nearest rank)\n")
	rows = [][]string{{"metric", "n", "p50", "p95"}}
	for _, r := range latencyRows(c.Latency) {
		p := r[1].(Percentiles)
		rows = append(rows, []string{r[0].(string), strconv.Itoa(p.N), optInt(p.P50), optInt(p.P95)})
	}
	writeTable(&b, "  ", rows)
	_, err := io.WriteString(w, b.String())
	return err
}

// ClusterBrief is the short form of a cluster report, at most BriefListCap bytes: the
// inputs, the cache and the latency, then the clusters largest first, the recovery counts
// and the cohorts while they fit.
func ClusterBrief(c Cluster) string {
	signal := 0
	for _, co := range c.Cohorts {
		signal += co.SignalTurns
	}
	ca := c.Cache
	lat := []string{}
	for _, r := range latencyRows(c.Latency) {
		lat = append(lat, r[0].(string)+"="+pctText(r[1].(Percentiles)))
	}
	head := []string{
		fmt.Sprintf("dbs=%d skipped=%d turns=%d signal_turns=%d clusters=%d", c.Inputs.Databases, c.Inputs.Skipped, c.Inputs.Turns, signal, len(c.Clusters)),
		fmt.Sprintf("cache measured=%d breaks=%s reuse=%s cached=%d", ca.MeasuredRequests, strings.ReplaceAll(countsText(ca.PrefixBreaks, ":"), ", ", ","), ratio(ca.ReuseRatio), ca.CachedTokenRequests),
		"latency p50/p95 " + strings.Join(lat, " "),
	}
	var items []string
	for _, e := range c.Clusters {
		items = append(items, fmt.Sprintf("cluster tag=%s class=%s code=%s tool=%s field=%s turns=%d calls=%d models=%d ex=%s",
			orDash(e.Tag), e.Class, e.Code, orDash(e.Tool), orDash(e.Field), e.Turns, e.Calls, e.ModelIDs, strings.Join(e.Examples, ",")))
	}
	for _, r := range c.Recovery {
		items = append(items, "recovery code="+r.Code+" "+strings.ReplaceAll(countsText(r.Counts, "="), ", ", " "))
	}
	for _, co := range c.Cohorts {
		items = append(items, fmt.Sprintf("cohort config=%s model=%s profile=%s mode=%s turns=%d signal=%d %s", shortHash(co.ConfigHash), orDash(co.ModelID),
			orDash(co.ProfileName), orDash(co.PrivacyMode), co.Turns, co.SignalTurns, strings.ReplaceAll(countsText(co.Classes, "="), ", ", " ")))
	}
	return capLines(BriefListCap, head, items)
}
