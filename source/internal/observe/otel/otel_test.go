package otel

import (
	"encoding/json"
	"strings"
	"testing"

	"accesslayer/internal/turn"
	"accesslayer/internal/turntrace"
)

type otlpFile struct {
	ResourceSpans []struct {
		Resource struct {
			Attributes []attribute `json:"attributes"`
		} `json:"resource"`
		ScopeSpans []struct {
			Scope scope  `json:"scope"`
			Spans []span `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

func ptr[T any](v T) *T { return &v }

func sampleTrace() turntrace.TurnTrace {
	return turntrace.TurnTrace{
		Turn: turntrace.Turn{
			ID: "turn_1", ConversationID: "conv_1", TurnSeq: 3, State: "completed",
			CreatedAtMs: 1_000, WallMs: ptr[int64](500), PrivacyMode: "local_standard", ProfileName: "default",
		},
		Config: turntrace.Config{ConfigHash: strings.Repeat("ab", 32), ModelID: "test-model", Wire: "chat"},
		Totals: turntrace.Totals{PrefixReusedBytes: ptr(10), PrefixReuseRatio: ptr(0.5), RPCMs: 7, ModelMs: 300},
		Steps: []turntrace.Step{
			{N: 1, Kind: "model", TMs: 10, WallMs: ptr[int64](200), Outcome: "ok", ModelStep: &turntrace.ModelStep{
				FinishReason: "tool_calls", PromptTokens: 120, OutputTokens: 30, TTFTMs: ptr[int64](40), CacheReadTokens: ptr(64),
			}},
			{N: 2, Kind: "tool", TMs: 220, WallMs: ptr[int64](900), Outcome: "error", Code: "rpc_failed", ToolStep: &turntrace.ToolStep{
				Tool: "get_balance", Policy: &turn.PolicyTrace{Gate: "read", Rule: "allow"},
				Result: &turntrace.Result{Status: "error", DataBytes: 12}, RPCMs: ptr[int64](7),
			}},
			{N: 3, Kind: "compaction", TMs: 1200, Outcome: "ok"},
		},
		Diagnosis: turntrace.Diagnosis{Class: "tool_error"},
	}
}

func render(t *testing.T, tr turntrace.TurnTrace, callIDs map[int]string) (otlpFile, []byte) {
	t.Helper()
	b, err := Render(tr, callIDs)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	var f otlpFile
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, b)
	}
	return f, b
}

func attr(sp span, key string) (anyValue, bool) {
	for _, a := range sp.Attributes {
		if a.Key == key {
			return a.Value, true
		}
	}
	return anyValue{}, false
}

func strAttr(t *testing.T, sp span, key string) string {
	t.Helper()
	v, ok := attr(sp, key)
	if !ok || v.StringValue == nil {
		t.Fatalf("span %q: no string attribute %q", sp.Name, key)
	}
	return *v.StringValue
}

func intAttr(t *testing.T, sp span, key string) string {
	t.Helper()
	v, ok := attr(sp, key)
	if !ok || v.IntValue == nil {
		t.Fatalf("span %q: no int attribute %q", sp.Name, key)
	}
	return *v.IntValue
}

func TestRenderBuildsOneSpanPerStepUnderTheTurn(t *testing.T) {
	f, _ := render(t, sampleTrace(), map[int]string{2: "call_2"})
	if len(f.ResourceSpans) != 1 || len(f.ResourceSpans[0].ScopeSpans) != 1 {
		t.Fatalf("file shape = %+v", f)
	}
	res := f.ResourceSpans[0]
	if len(res.Resource.Attributes) != 1 || res.Resource.Attributes[0].Key != "service.name" || *res.Resource.Attributes[0].Value.StringValue != AgentName {
		t.Fatalf("resource = %+v", res.Resource)
	}
	sc := res.ScopeSpans[0]
	if sc.Scope.Name != "verity.inspect" || len(sc.Spans) != 4 {
		t.Fatalf("scope %q with %d spans, want verity.inspect with 4", sc.Scope.Name, len(sc.Spans))
	}
	root, model, tool, other := sc.Spans[0], sc.Spans[1], sc.Spans[2], sc.Spans[3]

	if root.Name != "invoke_agent verity" || root.ParentSpanID != "" || root.Kind != spanKindInternal || root.Status != nil {
		t.Fatalf("root span = %+v", root)
	}
	if root.TraceID != traceID("turn_1") || len(root.TraceID) != 32 || len(root.SpanID) != 16 {
		t.Fatalf("root IDs = %s %s", root.TraceID, root.SpanID)
	}
	// The turn ends at the latest step time: the unfinished step 3 starts at 1000 + 1200 ms,
	// after the turn's own wall time of 500 ms.
	if root.StartTimeUnixNano != "1000000000" || root.EndTimeUnixNano != "2200000000" {
		t.Fatalf("root times = %s..%s", root.StartTimeUnixNano, root.EndTimeUnixNano)
	}
	if got := strAttr(t, root, "verity.config_hash"); got != strings.Repeat("ab", 6) {
		t.Fatalf("config hash = %q, want the 12-digit short form", got)
	}
	if strAttr(t, root, "gen_ai.conversation.id") != "conv_1" || intAttr(t, root, "verity.turn.seq") != "3" || intAttr(t, root, "verity.phase.rpc_ms") != "7" {
		t.Fatal("root attributes")
	}
	if v, ok := attr(root, "verity.prefix.reuse_ratio"); !ok || v.DoubleValue == nil || *v.DoubleValue != 0.5 {
		t.Fatalf("reuse ratio = %+v", v)
	}

	if model.Name != "chat test-model" || model.Kind != spanKindClient || model.ParentSpanID != root.SpanID || model.TraceID != root.TraceID {
		t.Fatalf("model span = %+v", model)
	}
	if intAttr(t, model, "gen_ai.usage.input_tokens") != "120" || intAttr(t, model, "gen_ai.usage.cache_read.input_tokens") != "64" || intAttr(t, model, "verity.ttft_ms") != "40" {
		t.Fatal("model usage attributes")
	}
	if v, _ := attr(model, "gen_ai.response.finish_reasons"); v.ArrayValue == nil || len(v.ArrayValue.Values) != 1 || *v.ArrayValue.Values[0].StringValue != "tool_calls" {
		t.Fatalf("finish reasons = %+v", v)
	}
	if _, ok := attr(model, "verity.retry_count"); ok {
		t.Fatal("an unknown value was written")
	}

	if tool.Name != "execute_tool get_balance" || tool.Status == nil || tool.Status.Code != statusError {
		t.Fatalf("tool span = %+v", tool)
	}
	if strAttr(t, tool, "gen_ai.tool.call.id") != "call_2" || strAttr(t, tool, "verity.policy.gate") != "read" || strAttr(t, tool, "verity.step.code") != "rpc_failed" {
		t.Fatal("tool attributes")
	}
	if other.Name != "step compaction" || other.StartTimeUnixNano != other.EndTimeUnixNano {
		t.Fatalf("unfinished step span = %+v", other)
	}
}

// The file never holds content: no message, instruction, tool definition, argument or result
// attributes of the GenAI conventions.
func TestRenderWritesNoContentAttributes(t *testing.T) {
	_, b := render(t, sampleTrace(), nil)
	for _, key := range []string{
		"gen_ai.input.messages", "gen_ai.output.messages", "gen_ai.system_instructions",
		"gen_ai.tool.definitions", "gen_ai.tool.call.arguments", "gen_ai.tool.call.result", "gen_ai.provider.name",
	} {
		if strings.Contains(string(b), key) {
			t.Errorf("file holds %q", key)
		}
	}
	if strings.Contains(string(b), strings.Repeat("ab", 32)) {
		t.Error("file holds the whole config hash")
	}
}

func TestRenderIsDeterministicAndIDsDependOnTheTurn(t *testing.T) {
	_, a := render(t, sampleTrace(), map[int]string{2: "call_2"})
	_, b := render(t, sampleTrace(), map[int]string{2: "call_2"})
	if string(a) != string(b) {
		t.Fatal("two renders of one trace differ")
	}
	if traceID("turn_1") == traceID("turn_2") || spanID("turn_1", 1) == spanID("turn_1", 2) || spanID("turn_1", 0) == spanID("turn_2", 0) {
		t.Fatal("IDs collide")
	}
}

func TestRenderMarksAFailedTurn(t *testing.T) {
	tr := sampleTrace()
	tr.Turn.State = "failed"
	tr.Turn.WallMs = nil
	tr.Steps = nil
	f, _ := render(t, tr, nil)
	root := f.ResourceSpans[0].ScopeSpans[0].Spans[0]
	if root.Status == nil || root.Status.Code != statusError || root.EndTimeUnixNano != root.StartTimeUnixNano {
		t.Fatalf("failed turn root = %+v", root)
	}
}

func TestHelpers(t *testing.T) {
	for _, s := range []string{"error", "malformed", "empty", "failed"} {
		if !failed(s) {
			t.Errorf("failed(%q) = false", s)
		}
	}
	if failed("ok") || failed("completed") || failed("") {
		t.Error("a success counts as failed")
	}
	if shortHash("abc") != "abc" || shortHash(strings.Repeat("f", 64)) != strings.Repeat("f", 12) {
		t.Error("shortHash")
	}
	if nanos(3) != "3000000" {
		t.Error("nanos")
	}
	for id, want := range map[string]bool{"call_1": true, "call_999999": true, "call_0": false, "call_1234567": false, "x_1": false, "call_1\n": false} {
		if callIDRe.MatchString(id) != want {
			t.Errorf("callIDRe(%q) = %v", id, !want)
		}
	}
}
