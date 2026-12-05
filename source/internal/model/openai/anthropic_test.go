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

func TestIsAnthropicAndResolveRoutes(t *testing.T) {
	if !IsAnthropic("anthropic", "https://api.anthropic.com/v1") {
		t.Fatal("expected IsAnthropic true for preset anthropic")
	}
	if !IsAnthropic("custom", "https://api.anthropic.com/v1") {
		t.Fatal("expected IsAnthropic true for api.anthropic.com host")
	}
	if IsAnthropic("openai", "https://api.openai.com/v1") {
		t.Fatal("expected IsAnthropic false for openai")
	}

	rs := ResolveRoutes("anthropic", "https://api.anthropic.com/v1")
	if rs.AuthProbePath != "/models" || rs.ModelsPath != "/models" || rs.ChatPath != "/messages" {
		t.Fatalf("unexpected anthropic routes with /v1: %+v", rs)
	}
	rsNoV1 := ResolveRoutes("anthropic", "https://api.anthropic.com")
	if rsNoV1.AuthProbePath != "/v1/models" || rsNoV1.ChatPath != "/v1/messages" {
		t.Fatalf("unexpected anthropic routes without /v1: %+v", rsNoV1)
	}
}

func TestBuildAnthropicStep(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"asset":{"type":"string","enum":["ETH"]}},"required":["asset"],"additionalProperties":false}`)
	req := model.Request{
		ModelID: "claude-sonnet-4-20250514",
		System:  "You are concise.",
		History: []model.Message{
			{Role: model.RoleUser, Text: "Check ETH"},
			{Role: model.RoleAssistant, Text: "Checking.", Calls: []model.Call{{ID: "c1", Name: "get_balance", Args: json.RawMessage(`{"asset":"ETH"}`)}}},
			{Role: model.RoleTool, CallID: "c1", Result: json.RawMessage(`{"wei":"0"}`)},
		},
		Catalog: []model.Tool{{Name: "get_balance", Description: "Read balance", Params: schema}},
	}

	plan, body, err := buildAnthropicStep(testNative, req)
	if err != nil {
		t.Fatalf("buildAnthropicStep: %v", err)
	}
	if plan.wire != model.WireNative {
		t.Fatalf("wire = %q, want native", plan.wire)
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	system, _ := raw["system"].([]any)
	if raw["model"] != "claude-sonnet-4-20250514" || len(system) != 1 ||
		fmt.Sprint(system[0]) != "map[cache_control:map[type:ephemeral] text:You are concise. type:text]" {
		t.Fatalf("unexpected top-level body: %v", raw)
	}
	tools, ok := raw["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("expected 1 tool, got %v", raw["tools"])
	}
}

func TestAnthropicStepNonStreamingAndStreaming(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"asset":{"type":"string","enum":["ETH"]}},"required":["asset"],"additionalProperties":false}`)
	req := model.Request{
		ModelID: "claude-sonnet-4-20250514",
		System:  "System",
		History: []model.Message{{Role: model.RoleUser, Text: "Balance?"}},
		Catalog: []model.Tool{{Name: "get_balance", Description: "Read balance", Params: schema}},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("x-api-key") != "sk-ant-test" || r.Header.Get("anthropic-version") != "2023-06-01" {
			http.Error(w, "missing headers", http.StatusUnauthorized)
			return
		}
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10}}}\n\n" +
					"data: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"text\"}}\n\n" +
					"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello \"}}\n\n" +
					"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"sk-ant-test!\"}}\n\n" +
					"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n" +
					"data: {\"type\":\"message_stop\"}\n\n",
			))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"message","content":[{"type":"text","text":"Checking."},{"type":"tool_use","id":"tu_1","name":"get_balance","input":{"asset":"ETH"}},{"type":"tool_use","id":"tu_2","name":"web_search","input":{"q":"eth"}}],"stop_reason":"tool_use","usage":{"input_tokens":12,"output_tokens":8}}`))
	}))
	defer srv.Close()

	rs := ResolveRoutes("anthropic", srv.URL+"/v1")
	ep, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{
		BaseURL:          srv.URL + "/v1",
		DestinationLabel: "https://api.anthropic.com",
		BearerToken:      []byte("sk-ant-test"),
		AuthHeaderName:   "x-api-key",
		ExtraHeaders:     map[string]string{"anthropic-version": "2023-06-01"},
		AllowedRoutes:    rs.AllowedRoutes(),
		Journal:          noopJournal{},
	})
	if err != nil {
		t.Fatalf("NewModelEndpoint: %v", err)
	}
	defer ep.Close()

	redactor := NewRedactor([][]byte{[]byte("sk-ant-test")}, nil)
	client := NewClient()

	out, err := client.Step(context.Background(), ep, "anthropic", srv.URL+"/v1", testNative, req, nil, redactor)
	if err != nil {
		t.Fatalf("non-streaming Step: %v", err)
	}
	if len(out.Calls) != 2 || out.Calls[0].Name != "get_balance" || out.Calls[1].Name != "web_search" || out.Text != "Checking." {
		t.Fatalf("unexpected non-streaming outcome: %+v", out)
	}

	req.Stream = true
	var streamed strings.Builder
	outStream, err := client.Step(context.Background(), ep, "anthropic", srv.URL+"/v1", testNative, req, func(s string) {
		streamed.WriteString(s)
	}, redactor)
	if err != nil {
		t.Fatalf("streaming Step: %v", err)
	}
	if strings.Contains(outStream.Text, "sk-ant-test") || strings.Contains(streamed.String(), "sk-ant-test") {
		t.Fatalf("secret leaked in stream: %q", outStream.Text)
	}
	if !strings.HasPrefix(outStream.Text, "Hello ") {
		t.Fatalf("unexpected streamed text: %q", outStream.Text)
	}
}

func TestAnthropicHistoryDropsEmptyTextAndMergesTurns(t *testing.T) {
	catalog := []model.Tool{{Name: "get_balance", Params: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)}}
	msgs, err := anthropicHistoryMessages(catalog, []model.Message{
		{Role: model.RoleUser, Text: "first"},
		{Role: model.RoleAssistant, Text: ""},
		{Role: model.RoleUser, Text: "second"},
		{Role: model.RoleAssistant, Text: "  ", Calls: []model.Call{{ID: "c1", Name: "get_balance", Args: json.RawMessage(`{}`)}, {ID: "c2", Name: "get_balance", Args: json.RawMessage(`{}`)}}},
		{Role: model.RoleTool, CallID: "c1", Result: json.RawMessage(`{"wei":"0"}`)},
		{Role: model.RoleTool, CallID: "c2", Result: json.RawMessage(`{"wei":"1"}`)},
	})
	if err != nil {
		t.Fatalf("anthropicHistoryMessages: %v", err)
	}
	body, err := json.Marshal(msgs)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(body), `"text":""`) || strings.Contains(string(body), `"text":"  "`) {
		t.Fatalf("empty or whitespace text block sent: %s", body)
	}
	if len(msgs) != 3 {
		t.Fatalf("want 3 turns (user, assistant, user), got %d: %s", len(msgs), body)
	}
	wantRoles := []string{"user", "assistant", "user"}
	for i, m := range msgs {
		if m.Role != wantRoles[i] {
			t.Fatalf("turn %d role = %q, want %q: %s", i, m.Role, wantRoles[i], body)
		}
	}
	if blocks := msgs[0].Content.([]anthropicBlock); len(blocks) != 2 {
		t.Fatalf("want both user texts merged into turn 0, got %d blocks", len(blocks))
	}
	if blocks := msgs[1].Content.([]anthropicBlock); len(blocks) != 2 || string(blocks[0].Input) != `{}` || string(blocks[1].Input) != `{}` {
		t.Fatalf("want both calls of the step as tool_use blocks, got %+v", blocks)
	}
	if blocks := msgs[2].Content.([]anthropicBlock); len(blocks) != 2 || blocks[0].Type != "tool_result" {
		t.Fatalf("want 2 merged tool_result blocks in turn 2, got %+v", blocks)
	}

	if _, err := anthropicHistoryMessages(catalog, []model.Message{{Role: model.RoleAssistant, Text: " "}}); err == nil {
		t.Fatal("want error when every turn is empty")
	}
}

func TestBuildAnthropicStepRejectsNonObjectSchema(t *testing.T) {
	schema := json.RawMessage(`{"type":"string"}`)
	_, _, err := buildAnthropicStep(testNative, model.Request{
		ModelID: "claude-sonnet-4-20250514",
		History: []model.Message{{Role: model.RoleUser, Text: "hi"}},
		Catalog: []model.Tool{{Name: "get_balance", Params: schema}},
	})
	if err == nil || !strings.Contains(err.Error(), "object schema") {
		t.Fatalf("want object-schema error, got %v", err)
	}
}

func TestBuildAnthropicStepSendsStrictToolsWithoutUnsupportedKeywords(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"note":{"type":"string","maxLength":40,"pattern":"^[a-z]+$"}},"required":["note"],"additionalProperties":false}`)
	req := model.Request{
		ModelID: "claude-sonnet-5-5",
		History: []model.Message{{Role: model.RoleUser, Text: "hi"}},
		Catalog: []model.Tool{{Name: "save_note", Params: schema}},
	}
	_, body, err := buildAnthropicStep(testNative, req)
	if err != nil {
		t.Fatalf("buildAnthropicStep: %v", err)
	}
	var raw struct {
		Tools []struct {
			Strict      bool           `json:"strict"`
			InputSchema map[string]any `json:"input_schema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(raw.Tools) != 1 || !raw.Tools[0].Strict {
		t.Fatalf("want one strict tool, got %s", body)
	}
	if strings.Contains(string(body), "maxLength") || strings.Contains(string(body), "pattern") {
		t.Fatalf("unsupported keywords sent to the API: %s", body)
	}
	// The catalog keeps the full schema, so the turn still enforces maxLength and pattern.
	if !strings.Contains(string(req.Catalog[0].Params), "maxLength") {
		t.Fatalf("catalog schema lost maxLength: %s", req.Catalog[0].Params)
	}
}

// strictToolSchema removes keywords, not arguments that share a keyword's name.
func TestStrictToolSchemaKeepsArgumentNamedPattern(t *testing.T) {
	out, err := strictToolSchema(json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string","pattern":"^a$"},"q":{"type":"string","maxLength":3},"items":{"type":"array","minItems":2,"maxItems":6,"items":{"type":"string"}}},"required":["pattern"]}`))
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	if strings.Contains(got, "minItems") || strings.Contains(got, "maxItems") || strings.Contains(got, "maxLength") {
		t.Fatalf("strictToolSchema kept unsupported keyword: %s", got)
	}
	if !strings.Contains(got, `"pattern":{"type":"string"}`) {
		t.Fatalf("strictToolSchema dropped argument named pattern: %s", got)
	}
}

func TestBuildAnthropicStepDisablesStrictAboveAnthropicLimits(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"a":{"type":"string","maxLength":16}},"required":["a"],"additionalProperties":false}`)
	var catalog []model.Tool
	for i := range 25 {
		catalog = append(catalog, model.Tool{
			Name:        fmt.Sprintf("tool_%d", i),
			Description: "test tool",
			Params:      schema,
		})
	}
	_, body, err := buildAnthropicStep(testNative, model.Request{
		ModelID: "claude-sonnet-5-5",
		History: []model.Message{{Role: model.RoleUser, Text: "hi"}},
		Catalog: catalog,
	})
	if err != nil {
		t.Fatalf("buildAnthropicStep: %v", err)
	}
	var raw struct {
		Tools []struct {
			Strict bool `json:"strict"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(raw.Tools) != 25 {
		t.Fatalf("got %d tools, want 25", len(raw.Tools))
	}
	for i, tool := range raw.Tools {
		if tool.Strict {
			t.Fatalf("tool %d unexpectedly enabled strict above Anthropic 20-tool cap", i)
		}
	}
}
