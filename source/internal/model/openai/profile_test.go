package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"accesslayer/internal/egress"
	"accesslayer/internal/model"
)

// The engine's per-step cap is the only call limit a model meets: every built-in cap sits
// below the adapter's memory-safety ceiling.
func TestBuiltinProfileCapsStayBelowTheAdapterCeiling(t *testing.T) {
	for _, p := range []model.Profile{model.HostedNative(), model.LocalNative(), model.JSONFallback()} {
		if p.MaxCallsPerStep <= 0 || p.MaxCallsPerStep >= maxStepCalls {
			t.Errorf("%s caps %d calls per step; the adapter ceiling is %d", p.Name, p.MaxCallsPerStep, maxStepCalls)
		}
	}
}

func f64(v float64) *float64 { return &v }

// customProfile sets every optional request field.
func customProfile(wire model.Wire) model.Profile {
	return model.Profile{
		Wire:     wire,
		Tokens:   model.TokenLimits{MaxOutputTokens: 321},
		Sampling: model.Sampling{Temperature: f64(0), TopP: f64(0.9)},
	}
}

// The built-in profiles send no sampling and no output cap; a profile that sets them sends
// them. A temperature of 0 is sent, not dropped.
func TestChatCompletionsSendsSamplingAndOutputCapOnlyWhenSet(t *testing.T) {
	req := stepRequestFor(toolRoundTrip(), true)
	for _, p := range []model.Profile{model.HostedNative(), model.LocalNative(), model.JSONFallback()} {
		body := requestJSON(t, p, req)
		for _, key := range []string{"max_tokens", "temperature", "top_p"} {
			if _, ok := body[key]; ok {
				t.Errorf("%s sends %q: %s", p.Name, key, body[key])
			}
		}
	}
	for _, wire := range []model.Wire{model.WireNative, model.WireJSONFallback} {
		body := requestJSON(t, customProfile(wire), req)
		if string(body["max_tokens"]) != "321" || string(body["temperature"]) != "0" || string(body["top_p"]) != "0.9" {
			t.Errorf("%s custom profile sends max_tokens %s, temperature %s, top_p %s", wire, body["max_tokens"], body["temperature"], body["top_p"])
		}
	}
	// The wire fields follow the profile: native calls in parallel, JSON fallback one object.
	if body := requestJSON(t, model.LocalNative(), req); string(body["parallel_tool_calls"]) != "true" || body["response_format"] != nil {
		t.Errorf("local_native body: parallel %s, response_format %s", body["parallel_tool_calls"], body["response_format"])
	}
	if body := requestJSON(t, model.JSONFallback(), req); body["tools"] != nil || body["parallel_tool_calls"] != nil || body["response_format"] == nil {
		t.Errorf("json_fallback body: tools %s, parallel %s, response_format %s", body["tools"], body["parallel_tool_calls"], body["response_format"])
	}
}

func TestAnthropicSendsSamplingAndOutputCapOnlyWhenSet(t *testing.T) {
	req := model.Request{ModelID: "claude", History: userTurn("hi"), Catalog: testCatalog}
	decode := func(p model.Profile) map[string]json.RawMessage {
		_, body, err := buildAnthropicStep(p, req)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	// The Messages API requires max_tokens, so an unset cap keeps today's value.
	m := decode(model.HostedNative())
	if string(m["max_tokens"]) != "4096" || m["temperature"] != nil || m["top_p"] != nil {
		t.Fatalf("hosted_native: max_tokens %s, temperature %s, top_p %s", m["max_tokens"], m["temperature"], m["top_p"])
	}
	m = decode(customProfile(model.WireNative))
	if string(m["max_tokens"]) != "321" || string(m["temperature"]) != "0" || string(m["top_p"]) != "0.9" {
		t.Fatalf("custom: max_tokens %s, temperature %s, top_p %s", m["max_tokens"], m["temperature"], m["top_p"])
	}
}

// The Responses route sends an output cap when set, and never sampling, which the ChatGPT
// plan route refuses.
func TestResponsesSendsOutputCapAndNeverSampling(t *testing.T) {
	_, body, err := buildResponsesStep(model.HostedNative(), responsesReq())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "max_output_tokens") {
		t.Fatalf("hosted_native sends an output cap: %s", body)
	}
	_, body, err = buildResponsesStep(customProfile(model.WireNative), responsesReq())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"max_output_tokens":321`) || strings.Contains(string(body), "temperature") || strings.Contains(string(body), "top_p") {
		t.Fatalf("custom profile body: %s", body)
	}
}

// Past the memory-safety ceiling an adapter keeps the first calls in model order and
// ignores the rest, so the step, and the turn, go on.
func TestAdaptersKeepTheFirstCallsPastTheCeiling(t *testing.T) {
	n := maxStepCalls + 3
	name := func(i int) string { return fmt.Sprintf("tool_%d", i) }

	var chatCalls []any
	var anthropicBlocks []any
	var anthropicStream, responsesItems strings.Builder
	for i := range n {
		chatCalls = append(chatCalls, map[string]any{"id": fmt.Sprint(i), "type": "function", "function": map[string]string{"name": name(i), "arguments": "{}"}})
		anthropicBlocks = append(anthropicBlocks, map[string]any{"type": "tool_use", "id": fmt.Sprint(i), "name": name(i), "input": map[string]any{}})
		fmt.Fprintf(&anthropicStream, "data: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"tool_use\",\"name\":%q}}\n\n", name(i))
		fmt.Fprintf(&anthropicStream, "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{}\"}}\n\n")
		anthropicStream.WriteString("data: {\"type\":\"content_block_stop\"}\n\n")
		if i > 0 {
			responsesItems.WriteString(",")
		}
		fmt.Fprintf(&responsesItems, `{"type":"function_call","call_id":"c%d","name":%q,"arguments":"{}"}`, i, name(i))
	}
	chatJSON, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"finish_reason": "tool_calls", "message": map[string]any{"content": "", "tool_calls": chatCalls}}}})
	anthropicJSON, _ := json.Marshal(map[string]any{"type": "message", "content": anthropicBlocks, "stop_reason": "tool_use"})
	anthropicSSE := anthropicStream.String() + "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n"
	responses := sse(`{"type":"response.completed","response":{"output":[` + responsesItems.String() + `]}}`)
	var chatDeltas []toolDelta
	for i := range n {
		chatDeltas = append(chatDeltas, toolDelta{i, fmt.Sprint(i), name(i), "{}"})
	}

	for _, tc := range []struct {
		name, preset string
		stream       bool
		respond      http.HandlerFunc
	}{
		{"chat completions stream", "custom", true, sseResponder(toolCallSSE(chatDeltas...))},
		{"chat completions json", "custom", false, jsonResponder(chatJSON)},
		{"anthropic stream", "anthropic", true, rawResponder("text/event-stream", anthropicSSE)},
		{"anthropic json", "anthropic", false, jsonResponder(anthropicJSON)},
		{"responses", ChatGPTPresetID, true, rawResponder("text/event-stream", responses)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := stepAt(t, tc.preset, testNative, model.Request{ModelID: "m", History: userTurn("hi"), Stream: tc.stream}, tc.respond, nil)
			if err != nil || len(out.Calls) != maxStepCalls {
				t.Fatalf("%d calls: outcome %+v, %v; want the first %d", n, out, err, maxStepCalls)
			}
			for i, c := range out.Calls {
				if c.Name != name(i) || string(c.Args) != "{}" {
					t.Fatalf("call %d = %+v, want %s in model order", i, c, name(i))
				}
			}
		})
	}
}

// stepAt runs one Step for any adapter against respond and returns its outcome.
func stepAt(t *testing.T, presetID string, profile model.Profile, req model.Request, respond http.HandlerFunc, redactor *Redactor) (model.Outcome, error) {
	t.Helper()
	srv := httptest.NewServer(respond)
	defer srv.Close()
	base := srv.URL + "/v1"
	ep, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{
		BaseURL:       base,
		AllowedRoutes: ResolveRoutes(presetID, base).AllowedRoutes(),
		Journal:       noopJournal{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	if redactor == nil {
		redactor = NewRedactor(nil, nil)
	}
	return NewClient().Step(context.Background(), ep, presetID, base, profile, req, nil, redactor)
}
