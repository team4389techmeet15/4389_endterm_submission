// Package html renders the trace of one turn as one self-contained HTML file
// (docs/design/observability-replay.md, Section 7.7).
//
// The file holds structural data only. The renderer is html/template, and no value passes as
// trusted markup. The file has no script, no URL, no src attribute, no @import and no url(;
// steps open and close with details elements, and the bars are CSS widths. Its
// Content-Security-Policy is default-src 'none' with inline style only, so the file cannot
// load or send anything. A tripwire scans the page with the detectors of
// internal/privacy/secret before any write.
package html

import (
	"bytes"
	"errors"
	"fmt"
	stdhtml "html"
	"html/template"
	"maps"
	"slices"
	"strconv"
	"strings"

	"accesslayer/internal/observe/tripwire"
	"accesslayer/internal/turntrace"
)

// ErrModelView is the error of rendering a trace that holds model-view data: a written file
// holds structural data only, whatever the flags (spec 2.2 rule 2).
var ErrModelView = errors.New("html: a written file holds structural data only")

// TripwireError is the error of a page in which a detector of internal/privacy/secret found a
// secret or a raw address. Kinds names what the detectors found, never the value.
type TripwireError = tripwire.Error

// Check runs the secret and address detectors over page: each detector over the whole page,
// and also over each text node, where each value of the page stands alone (tripwire.Check).
func Check(page []byte) error {
	text := string(page)
	return tripwire.Check(text, textNodes(text))
}

// textNodes returns the text between the tags of page, unescaped.
func textNodes(page string) []string {
	var out []string
	for _, part := range strings.Split(page, "<") {
		if _, text, ok := strings.Cut(part, ">"); ok && strings.TrimSpace(text) != "" {
			out = append(out, stdhtml.UnescapeString(text))
		}
	}
	return out
}

// Write renders the trace and writes the page to path under the rules of tripwire.Write. It
// returns the bytes written.
func Write(path string, t turntrace.TurnTrace, o tripwire.Options) (int, error) {
	page, err := Render(t)
	if err != nil {
		return 0, err
	}
	if err := tripwire.Write(path, page, textNodes(string(page)), o); err != nil {
		return 0, err
	}
	return len(page), nil
}

// Render returns the page of a structural trace.
func Render(t turntrace.TurnTrace) ([]byte, error) {
	if t.ModelView != nil || t.Content != turntrace.ContentStructural {
		return nil, ErrModelView
	}
	var b bytes.Buffer
	if err := pageTemplate.Execute(&b, newPage(t)); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

type field struct{ Name, Value string }

type stepRow struct {
	N       int
	Kind    string
	Title   string
	Outcome string
	Code    string
	Signal  string
	// Tone is one of a closed list of CSS class names.
	Tone string
	// Left, Wait and Width are percentages of the common time scale.
	Left, Wait, Width string
	Fields            []field
	Policy            []string
	Open              bool
}

type signalRow struct{ Where, Tool, Code, Class string }

type egressRow struct{ Purpose, Class, Attempts, Bytes, Outcomes, Raw string }

type page struct {
	Title         string
	Header        []field
	Totals        []field
	NoDiagnostics bool
	Raw           string
	RawWarn       bool
	Scale         string
	Steps         []stepRow
	Class         string
	First         string
	Recovery      string
	Signals       []signalRow
	Egress        []egressRow
	Mandates      string
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func num[T int | int64](p *T) string {
	if p == nil {
		return "-"
	}
	return strconv.FormatInt(int64(*p), 10)
}

func pct(v, scale int64) string {
	if scale <= 0 {
		return "0"
	}
	return strconv.FormatFloat(float64(min(max(v, 0), scale))*100/float64(scale), 'f', 2, 64)
}

func shape(s turntrace.ArgsShape) string {
	if s.NotAnObject {
		return "not_an_object"
	}
	keys := make([]string, 0, len(s.Keys))
	for k := range s.Keys {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys)+1)
	for _, k := range keys {
		parts = append(parts, k+": "+s.Keys[k])
	}
	if s.UnknownKeys > 0 {
		parts = append(parts, strconv.Itoa(s.UnknownKeys)+" unknown keys")
	}
	if len(parts) == 0 {
		return "{}"
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

var tones = map[string]string{
	turntrace.ClassHarness: "harness", turntrace.ClassProvider: "provider", turntrace.ClassModel: "model",
	turntrace.ClassPolicy: "policy", turntrace.ClassTool: "tool", turntrace.ClassUser: "user",
}

func newPage(t turntrace.TurnTrace) page {
	tu, c, to := t.Turn, t.Config, t.Totals
	verified := "no snapshot"
	if c.Verified != nil {
		verified = map[bool]string{true: "verified", false: "UNVERIFIED"}[*c.Verified]
	}
	hash := c.ConfigHash
	if len(hash) == 64 {
		hash = hash[:12]
	}
	ratio := "-"
	if to.PrefixReuseRatio != nil {
		ratio = strconv.FormatFloat(*to.PrefixReuseRatio*100, 'f', 1, 64) + "%"
	}
	p := page{
		Title: "Turn " + tu.ID,
		Header: []field{
			{"turn", tu.ID}, {"conversation", tu.ConversationID}, {"turn number", strconv.Itoa(tu.TurnSeq)},
			{"state", dash(tu.State)}, {"code", dash(tu.OutcomeCode)}, {"model", dash(c.ModelID)}, {"profile", dash(tu.ProfileName)},
			{"wire", dash(c.Wire)}, {"privacy mode", dash(tu.PrivacyMode)}, {"config", dash(hash) + " (" + verified + ")"},
		},
		Totals: []field{
			{"wall", num(tu.WallMs) + " ms"}, {"model steps", strconv.Itoa(to.ModelSteps)}, {"tool calls", strconv.Itoa(to.ToolCalls)},
			{"tokens", strconv.Itoa(to.PromptTokens) + " in / " + strconv.Itoa(to.OutputTokens) + " out"}, {"cached tokens", num(to.CacheReadTokens)},
			{"prefix reuse", ratio}, {"retries", num(to.Retries)}, {"model time", strconv.FormatInt(to.ModelMs, 10) + " ms"},
			{"rpc time", strconv.FormatInt(to.RPCMs, 10) + " ms"}, {"simulation time", strconv.FormatInt(to.SimMs, 10) + " ms"},
		},
		NoDiagnostics: !tu.Diagnostics,
		Class:         t.Diagnosis.Class,
		First:         num(t.Diagnosis.FirstFailureStep),
		Recovery:      dash(t.Diagnosis.Recovery),
		Mandates:      fmt.Sprintf("asked %d, approved %d, signed %d", t.Mandates.Asked, t.Mandates.Approved, t.Mandates.Signed),
	}
	if len(t.Events) > 0 {
		p.Header = append(p.Header, field{"events carried", strings.Join(t.Events, ", ")})
	}
	if len(t.FollowUps) > 0 {
		p.Header = append(p.Header, field{"follow-ups claimed", strings.Join(t.FollowUps, ", ")})
	}
	var raw *int
	for _, e := range t.Egress {
		if e.RawValueCount != nil {
			if raw == nil {
				raw = new(int)
			}
			*raw += *e.RawValueCount
		}
		outcomes := make([]string, 0, len(e.Outcomes))
		for _, k := range slices.Sorted(maps.Keys(e.Outcomes)) {
			outcomes = append(outcomes, k+" "+strconv.Itoa(e.Outcomes[k]))
		}
		p.Egress = append(p.Egress, egressRow{e.Purpose, e.Class, strconv.Itoa(e.Attempts), strconv.FormatInt(e.RequestBytes, 10), strings.Join(outcomes, ", "), num(e.RawValueCount)})
	}
	p.Raw, p.RawWarn = num(raw), raw != nil && *raw > 0

	var scale int64
	if tu.WallMs != nil {
		scale = *tu.WallMs
	}
	for _, s := range t.Steps {
		e := s.TMs
		if s.WallMs != nil {
			e += *s.WallMs
		}
		scale = max(scale, e)
	}
	p.Scale = strconv.FormatInt(scale, 10)
	for _, s := range t.Steps {
		p.Steps = append(p.Steps, newStepRow(s, scale))
	}
	for _, s := range t.Diagnosis.Signals {
		where := "turn"
		if s.Step != nil {
			where = "step " + strconv.Itoa(*s.Step)
		}
		p.Signals = append(p.Signals, signalRow{where, dash(s.Tool), s.Code, s.Class})
	}
	return p
}

// maxTitleNames bounds the distinct tool names in the title of a model step.
const maxTitleNames = 3

func newStepRow(s turntrace.Step, scale int64) stepRow {
	r := stepRow{N: s.N, Kind: s.Kind, Outcome: dash(s.Outcome), Code: s.Code, Signal: s.Signal, Tone: "ok", Open: s.Signal != ""}
	if tone, ok := tones[s.Signal]; ok {
		r.Tone = tone
	}
	wall := int64(0)
	if s.WallMs != nil {
		wall = *s.WallMs
	}
	r.Left, r.Width, r.Wait = pct(s.TMs, scale), pct(wall, scale), "0"
	r.Fields = []field{{"start", strconv.FormatInt(s.TMs, 10) + " ms"}, {"wall", num(s.WallMs) + " ms"}, {"outcome", dash(s.Outcome)}, {"code", dash(s.Code)}, {"signal", dash(s.Signal)}}
	switch {
	case s.ModelStep != nil:
		m := s.ModelStep
		var names []string
		for _, c := range m.Calls {
			if !slices.Contains(names, c.Tool) {
				names = append(names, c.Tool)
			}
			r.Fields = append(r.Fields, field{"call " + c.Tool, shape(c.ArgsShape)})
		}
		r.Title = "model"
		if len(names) > 0 {
			r.Title = "model: " + strings.Join(names[:min(len(names), maxTitleNames)], ", ")
		}
		if len(names) > maxTitleNames {
			r.Title += ", +" + strconv.Itoa(len(names)-maxTitleNames) + " more"
		}
		if m.TTFTMs != nil && wall > 0 {
			r.Wait = strconv.FormatFloat(float64(min(*m.TTFTMs, wall))*100/float64(wall), 'f', 2, 64)
		}
		r.Fields = append(r.Fields,
			field{"first byte", num(m.TTFTMs) + " ms"}, field{"retries", num(m.RetryCount)}, field{"finish", dash(m.FinishReason)},
			field{"tokens", strconv.Itoa(m.PromptTokens) + " in / " + strconv.Itoa(m.OutputTokens) + " out"}, field{"cached tokens", num(m.CacheReadTokens)},
			field{"request", num(m.RequestBytes) + " bytes"}, field{"prefix reused", num(m.PrefixReusedBytes) + " bytes"},
			field{"prefix break", num(m.PrefixBreakIndex) + " " + dash(m.PrefixBreakReason)})
	case s.ToolStep != nil:
		ts := s.ToolStep
		r.Title = ts.Tool
		r.Fields = append(r.Fields, field{"arguments", shape(ts.ArgsShape)})
		if res := ts.Result; res != nil {
			r.Fields = append(r.Fields, field{"result", dash(res.Status) + " " + dash(res.Code) + ", retry " + dash(res.Retry) + ", " + strconv.Itoa(res.DataBytes) + " bytes"})
			if res.Field != "" || res.Problem != "" {
				r.Fields = append(r.Fields, field{"failed field", dash(res.Field) + ": " + dash(res.Problem)})
			}
		}
		r.Fields = append(r.Fields, field{"rpc", num(ts.RPCMs) + " ms"}, field{"simulation", num(ts.SimMs) + " ms"}, field{"name lookups", num(ts.ENSMs) + " ms"},
			field{"web", num(ts.WebMs) + " ms"}, field{"detector", num(ts.DetectorMs) + " ms"})
		if pt := ts.Policy; pt != nil {
			r.Fields = append(r.Fields, field{"gate", dash(pt.Gate) + " " + dash(pt.Rule)})
			r.Policy = turntrace.PolicyLines(*pt)
		}
	default:
		r.Title = s.Kind
	}
	return r
}

var pageTemplate = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<style>
:root { --bg: #fafafa; --fg: #1d2024; --muted: #5d6670; --line: #dde1e6; --card: #ffffff; --track: #eef1f4;
  --ok: #3f8f5b; --wait: #9fc3ab; --harness: #b3261e; --provider: #c06000; --model: #a23ba8; --policy: #3156c4; --tool: #8a6d00; --user: #59636e; }
@media (prefers-color-scheme: dark) {
  :root { --bg: #15181c; --fg: #e4e7eb; --muted: #9aa4ae; --line: #2c3238; --card: #1c2025; --track: #262b31;
    --ok: #5cb87c; --wait: #2f5c3f; --harness: #f2766e; --provider: #f0a24e; --model: #d58bdb; --policy: #86a3f2; --tool: #d9b84a; --user: #a3adb7; }
}
* { box-sizing: border-box; }
body { margin: 0; padding: 24px; background: var(--bg); color: var(--fg); font: 14px/1.45 -apple-system, "Helvetica Neue", Helvetica, Arial, sans-serif; }
h1 { font-size: 18px; margin: 0 0 12px; font-weight: 600; }
h2 { font-size: 15px; margin: 28px 0 10px; font-weight: 600; }
.strip { display: flex; flex-wrap: wrap; gap: 6px 18px; padding: 12px 14px; background: var(--card); border: 1px solid var(--line); border-radius: 8px; }
.strip div { white-space: nowrap; }
.strip span { color: var(--muted); margin-right: 6px; }
.strip + .strip { margin-top: 8px; }
.note { margin-top: 10px; padding: 8px 12px; border-radius: 6px; border: 1px solid var(--line); background: var(--card); }
.warn { border-color: var(--harness); color: var(--harness); font-weight: 600; }
.steps { background: var(--card); border: 1px solid var(--line); border-radius: 8px; }
details { border-top: 1px solid var(--line); }
details:first-child { border-top: 0; }
summary { display: grid; grid-template-columns: 44px 220px 1fr 130px; gap: 12px; align-items: center; padding: 7px 12px; cursor: pointer; list-style: none; }
summary::-webkit-details-marker { display: none; }
summary .n { color: var(--muted); font-variant-numeric: tabular-nums; }
summary .name { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
summary .status { font-size: 12px; text-align: right; color: var(--muted); }
.track { position: relative; height: 14px; background: var(--track); border-radius: 3px; }
.bar { position: absolute; top: 0; height: 14px; min-width: 2px; border-radius: 3px; background: var(--ok); overflow: hidden; }
.bar .wait { height: 14px; background: var(--wait); }
.bar.harness { background: var(--harness); } .bar.provider { background: var(--provider); } .bar.model { background: var(--model); }
.bar.policy { background: var(--policy); } .bar.tool { background: var(--tool); } .bar.user { background: var(--user); }
.badge { display: inline-block; padding: 0 6px; border-radius: 9px; font-size: 11px; border: 1px solid currentColor; margin-left: 6px; }
.badge.harness { color: var(--harness); } .badge.provider { color: var(--provider); } .badge.model { color: var(--model); }
.badge.policy { color: var(--policy); } .badge.tool { color: var(--tool); } .badge.user { color: var(--user); }
.body { padding: 4px 12px 12px 68px; }
table { border-collapse: collapse; }
td, th { text-align: left; padding: 3px 14px 3px 0; vertical-align: top; }
th { color: var(--muted); font-weight: 500; }
.body td:first-child { color: var(--muted); white-space: nowrap; }
.policy { margin: 8px 0 0; padding: 8px 12px; border-left: 3px solid var(--policy); background: var(--track); border-radius: 0 6px 6px 0; }
.policy p { margin: 2px 0; }
.card { background: var(--card); border: 1px solid var(--line); border-radius: 8px; padding: 10px 14px; overflow-x: auto; }
</style>
</head>
<body>
<h1>{{.Title}}</h1>
<div class="strip">{{range .Header}}<div><span>{{.Name}}</span>{{.Value}}</div>{{end}}</div>
<div class="strip">{{range .Totals}}<div><span>{{.Name}}</span>{{.Value}}</div>{{end}}</div>
{{if .RawWarn}}<div class="note warn">Raw values sent to a remote party: {{.Raw}}</div>{{else}}<div class="note">Raw values sent to a remote party: {{.Raw}}</div>{{end}}
{{if .NoDiagnostics}}<div class="note">No diagnostics were recorded for this turn.</div>{{end}}

<h2>Steps <small>(time scale 0 to {{.Scale}} ms)</small></h2>
<div class="steps">
{{range .Steps}}<details{{if .Open}} open{{end}}>
<summary><span class="n">{{.N}}</span><span class="name">{{.Title}}{{if .Signal}}<span class="badge {{.Tone}}">{{.Signal}}</span>{{end}}</span><span class="track"><span class="bar {{.Tone}}" style="left: {{.Left}}%; width: {{.Width}}%"><span class="wait" style="display: block; width: {{.Wait}}%"></span></span></span><span class="status">{{.Kind}} {{.Outcome}}{{if .Code}} {{.Code}}{{end}}</span></summary>
<div class="body">
<table>{{range .Fields}}<tr><td>{{.Name}}</td><td>{{.Value}}</td></tr>{{end}}</table>
{{if .Policy}}<div class="policy">{{range .Policy}}<p>{{.}}</p>{{end}}</div>{{end}}
</div>
</details>
{{else}}<div class="note">No steps.</div>
{{end}}</div>

<h2>Diagnosis</h2>
<div class="card">
<p>Class <b>{{.Class}}</b>, first failure step {{.First}}, recovery {{.Recovery}}.</p>
{{if .Signals}}<table><tr><th>where</th><th>tool</th><th>code</th><th>class</th></tr>{{range .Signals}}<tr><td>{{.Where}}</td><td>{{.Tool}}</td><td>{{.Code}}</td><td>{{.Class}}</td></tr>{{end}}</table>{{end}}
</div>

<h2>Egress</h2>
<div class="card">
{{if .Egress}}<table><tr><th>purpose</th><th>class</th><th>attempts</th><th>request bytes</th><th>outcomes</th><th>raw values</th></tr>{{range .Egress}}<tr><td>{{.Purpose}}</td><td>{{.Class}}</td><td>{{.Attempts}}</td><td>{{.Bytes}}</td><td>{{.Outcomes}}</td><td>{{.Raw}}</td></tr>{{end}}</table>{{else}}<p>No egress rows.</p>{{end}}
<p>Mandates: {{.Mandates}}.</p>
</div>
</body>
</html>
`))
