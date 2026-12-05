// Package otel writes the trace of one stored turn as one file in the OTLP JSON form
// (resourceSpans, scopeSpans, spans) with the span names and attributes of the OpenTelemetry
// GenAI conventions (docs/design/observability-replay.md, Section 7.10). It is a file export
// only: no exporter, no network.
//
// The file holds one root span for the turn, one CLIENT span for each model step and one
// span for each tool step. Values of Verity carry the prefix "verity.". The file never holds
// the GenAI attributes that carry content: the input and output messages, the system
// instructions, the tool definitions, and the arguments and result of a tool call. It omits
// gen_ai.provider.name, because no row stores the adapter of a turn, so the file is
// GenAI-shaped and not conformance-tested. The trace and span IDs are the leading bytes of a
// SHA-256 over the turn ID and the step number, so two exports of one turn are equal.
package otel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strconv"

	ostore "accesslayer/internal/observe/store"
	"accesslayer/internal/store"
	"accesslayer/internal/turntrace"
)

// AgentName is the gen_ai.agent.name of every turn.
const AgentName = "verity"

// OTLP enum values, which the OTLP JSON form encodes as integers.
const (
	spanKindInternal = 1
	spanKindClient   = 3
	statusError      = 2
)

type (
	file struct {
		ResourceSpans []resourceSpans `json:"resourceSpans"`
	}
	resourceSpans struct {
		Resource   resource     `json:"resource"`
		ScopeSpans []scopeSpans `json:"scopeSpans"`
	}
	resource struct {
		Attributes []attribute `json:"attributes"`
	}
	scopeSpans struct {
		Scope scope  `json:"scope"`
		Spans []span `json:"spans"`
	}
	scope struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	span struct {
		TraceID           string      `json:"traceId"`
		SpanID            string      `json:"spanId"`
		ParentSpanID      string      `json:"parentSpanId,omitempty"`
		Name              string      `json:"name"`
		Kind              int         `json:"kind"`
		StartTimeUnixNano string      `json:"startTimeUnixNano"`
		EndTimeUnixNano   string      `json:"endTimeUnixNano"`
		Attributes        []attribute `json:"attributes"`
		Status            *status     `json:"status,omitempty"`
	}
	attribute struct {
		Key   string   `json:"key"`
		Value anyValue `json:"value"`
	}
	anyValue struct {
		StringValue *string     `json:"stringValue,omitempty"`
		IntValue    *string     `json:"intValue,omitempty"`
		DoubleValue *float64    `json:"doubleValue,omitempty"`
		ArrayValue  *arrayValue `json:"arrayValue,omitempty"`
	}
	arrayValue struct {
		Values []anyValue `json:"values"`
	}
	status struct {
		Code int `json:"code"`
	}
)

// attrs builds the attributes of one span in order. Each add method skips an unknown value.
type attrs []attribute

func (a *attrs) str(k, v string) {
	if v != "" {
		*a = append(*a, attribute{k, anyValue{StringValue: &v}})
	}
}

func (a *attrs) num(k string, v int64) {
	s := strconv.FormatInt(v, 10)
	*a = append(*a, attribute{k, anyValue{IntValue: &s}})
}

func optNum[T int | int64](a *attrs, k string, p *T) {
	if p != nil {
		a.num(k, int64(*p))
	}
}

func (a *attrs) strs(k string, vs ...string) {
	arr := &arrayValue{Values: []anyValue{}}
	for _, v := range vs {
		arr.Values = append(arr.Values, anyValue{StringValue: &v})
	}
	*a = append(*a, attribute{k, anyValue{ArrayValue: arr}})
}

// File reads one turn and returns its OTLP JSON file.
func File(ctx context.Context, r *ostore.Reader, turnID string) ([]byte, error) {
	rows, err := turntrace.Load(ctx, r, turnID)
	if err != nil {
		return nil, err
	}
	callIDs := map[int]string{}
	for _, st := range rows.Steps {
		if st.Kind == store.StepTool && callIDRe.MatchString(st.CallID) {
			callIDs[st.N] = st.CallID
		}
	}
	return Render(turntrace.Build(rows, turntrace.Options{}), callIDs)
}

// callIDRe is the form of the call IDs that the engine writes. Any other stored ID is left
// out of the file.
var callIDRe = regexp.MustCompile(`^call_[1-9][0-9]{0,5}$`)

func traceID(turnID string) string {
	sum := sha256.Sum256([]byte("verity.trace\x00" + turnID))
	return hex.EncodeToString(sum[:16])
}

// spanID is the ID of the span of step n, and of the turn for n 0.
func spanID(turnID string, n int) string {
	sum := sha256.Sum256([]byte("verity.span\x00" + turnID + "\x00" + strconv.Itoa(n)))
	return hex.EncodeToString(sum[:8])
}

func nanos(ms int64) string { return strconv.FormatInt(ms*1_000_000, 10) }

// failed reports whether a step outcome or a turn state is a failure.
func failed(s string) bool { return s == "error" || s == "malformed" || s == "empty" || s == "failed" }

// Render returns the OTLP JSON file of a structural trace. callIDs holds the call ID of each
// tool step by step number.
func Render(t turntrace.TurnTrace, callIDs map[int]string) ([]byte, error) {
	tu, c, to := t.Turn, t.Config, t.Totals
	trace, root := traceID(tu.ID), spanID(tu.ID, 0)
	end := tu.CreatedAtMs
	if tu.WallMs != nil {
		end += *tu.WallMs
	}
	var spans []span
	for _, s := range t.Steps {
		start := tu.CreatedAtMs + s.TMs
		stepEnd := start
		if s.WallMs != nil {
			stepEnd += *s.WallMs
		}
		end = max(end, stepEnd)
		sp := span{TraceID: trace, SpanID: spanID(tu.ID, s.N), ParentSpanID: root, StartTimeUnixNano: nanos(start), EndTimeUnixNano: nanos(stepEnd)}
		var a attrs
		switch {
		case s.ModelStep != nil:
			m := s.ModelStep
			sp.Name, sp.Kind = "chat", spanKindClient
			if c.ModelID != "" {
				sp.Name += " " + c.ModelID
			}
			a.str("gen_ai.operation.name", "chat")
			a.str("gen_ai.request.model", c.ModelID)
			if m.FinishReason != "" {
				a.strs("gen_ai.response.finish_reasons", m.FinishReason)
			}
			a.num("gen_ai.usage.input_tokens", int64(m.PromptTokens))
			a.num("gen_ai.usage.output_tokens", int64(m.OutputTokens))
			optNum(&a, "gen_ai.usage.cache_read.input_tokens", m.CacheReadTokens)
			stepAttrs(&a, s)
			optNum(&a, "verity.ttft_ms", m.TTFTMs)
			optNum(&a, "verity.retry_count", m.RetryCount)
			optNum(&a, "verity.request.bytes", m.RequestBytes)
			optNum(&a, "verity.prefix.reused_bytes", m.PrefixReusedBytes)
			optNum(&a, "verity.prefix.break_index", m.PrefixBreakIndex)
			a.str("verity.prefix.break_reason", m.PrefixBreakReason)
		case s.ToolStep != nil:
			ts := s.ToolStep
			sp.Name, sp.Kind = "execute_tool "+ts.Tool, spanKindInternal
			a.str("gen_ai.operation.name", "execute_tool")
			a.str("gen_ai.tool.name", ts.Tool)
			a.str("gen_ai.tool.call.id", callIDs[s.N])
			a.str("gen_ai.tool.type", "function")
			stepAttrs(&a, s)
			if p := ts.Policy; p != nil {
				a.str("verity.policy.gate", p.Gate)
				a.str("verity.policy.rule", p.Rule)
			}
			if r := ts.Result; r != nil {
				a.str("verity.result.status", r.Status)
				a.num("verity.result.data_bytes", int64(r.DataBytes))
			}
			optNum(&a, "verity.phase.rpc_ms", ts.RPCMs)
			optNum(&a, "verity.phase.ens_ms", ts.ENSMs)
			optNum(&a, "verity.phase.sim_ms", ts.SimMs)
			optNum(&a, "verity.phase.web_ms", ts.WebMs)
			optNum(&a, "verity.phase.detector_ms", ts.DetectorMs)
		default:
			sp.Name, sp.Kind = "step "+s.Kind, spanKindInternal
			stepAttrs(&a, s)
		}
		sp.Attributes = a
		if failed(s.Outcome) {
			sp.Status = &status{Code: statusError}
		}
		spans = append(spans, sp)
	}

	var a attrs
	a.str("gen_ai.operation.name", "invoke_agent")
	a.str("gen_ai.agent.name", AgentName)
	a.str("gen_ai.conversation.id", tu.ConversationID)
	a.str("verity.turn.id", tu.ID)
	a.num("verity.turn.seq", int64(tu.TurnSeq))
	a.str("verity.turn.state", tu.State)
	a.str("verity.turn.outcome_code", tu.OutcomeCode)
	a.str("verity.privacy_mode", tu.PrivacyMode)
	a.str("verity.profile", tu.ProfileName)
	a.str("verity.config_hash", shortHash(c.ConfigHash))
	a.str("verity.wire", c.Wire)
	a.str("verity.diagnosis.class", t.Diagnosis.Class)
	optNum(&a, "verity.prefix.reused_bytes", to.PrefixReusedBytes)
	if to.PrefixReuseRatio != nil {
		r := *to.PrefixReuseRatio
		a = append(a, attribute{"verity.prefix.reuse_ratio", anyValue{DoubleValue: &r}})
	}
	for _, ph := range []struct {
		name string
		ms   int64
	}{{"detector", to.DetectorMs}, {"rpc", to.RPCMs}, {"ens", to.ENSMs}, {"sim", to.SimMs}, {"web", to.WebMs}, {"model", to.ModelMs}} {
		a.num("verity.phase."+ph.name+"_ms", ph.ms)
	}
	turnSpan := span{TraceID: trace, SpanID: root, Name: "invoke_agent " + AgentName, Kind: spanKindInternal,
		StartTimeUnixNano: nanos(tu.CreatedAtMs), EndTimeUnixNano: nanos(end), Attributes: a}
	if failed(tu.State) {
		turnSpan.Status = &status{Code: statusError}
	}

	var res attrs
	res.str("service.name", AgentName)
	f := file{ResourceSpans: []resourceSpans{{
		Resource:   resource{Attributes: res},
		ScopeSpans: []scopeSpans{{Scope: scope{Name: "verity.inspect", Version: "1"}, Spans: append([]span{turnSpan}, spans...)}},
	}}}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(f); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func stepAttrs(a *attrs, s turntrace.Step) {
	a.num("verity.step.n", int64(s.N))
	a.str("verity.step.kind", s.Kind)
	a.str("verity.step.outcome", s.Outcome)
	a.str("verity.step.code", s.Code)
	a.str("verity.step.signal", s.Signal)
}

// shortHash is the first 12 digits of a config hash, the form the text output prints and
// diff takes. A whole hash is 64 hex digits next to an attribute "key", which the private
// key detector of the tripwire reads as a key.
func shortHash(h string) string {
	if len(h) == 64 {
		return h[:12]
	}
	return h
}
