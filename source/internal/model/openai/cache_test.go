package openai

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"accesslayer/internal/model"
)

// Each preset gets only the prompt-cache fields it accepts.
func TestCacheFieldsPerPreset(t *testing.T) {
	req := stepRequestFor(userTurn("hi"), true)
	req.CacheKey = "verity-0123456789abcdef"
	for _, tc := range []struct {
		preset string
		want   []string
		absent []string
	}{
		{"openai", []string{`"prompt_cache_key":"verity-0123456789abcdef"`, `"stream_options":{"include_usage":true}`}, []string{"cache_prompt"}},
		{"llama-server", []string{`"cache_prompt":true`, `"stream_options":{"include_usage":true}`}, []string{"prompt_cache_key"}},
		{"openrouter", []string{`"stream_options":{"include_usage":true}`}, []string{"prompt_cache_key", "cache_prompt"}},
		{"custom", nil, []string{"stream_options", "prompt_cache_key", "cache_prompt"}},
		{"groq", nil, []string{"stream_options", "prompt_cache_key", "cache_prompt"}},
	} {
		plan, err := buildStepWith(testNative, cacheOptionsFor(tc.preset), req)
		if err != nil {
			t.Fatal(err)
		}
		body := string(plan.body)
		for _, w := range tc.want {
			if !strings.Contains(body, w) {
				t.Errorf("%s: body lacks %s: %s", tc.preset, w, body)
			}
		}
		for _, a := range tc.absent {
			if strings.Contains(body, a) {
				t.Errorf("%s: body has %s", tc.preset, a)
			}
		}
	}
	// A request that does not stream asks for no stream usage.
	plan, err := buildStepWith(testNative, cacheOptionsFor("openai"), stepRequestFor(userTurn("hi"), false))
	if err != nil || strings.Contains(string(plan.body), "stream_options") {
		t.Fatalf("non-streaming body %s, %v", plan.body, err)
	}
}

// The request marks at most four cache breakpoints: the last tool, the system prompt, the
// end of the earlier turns and the newest block. Apart from the moved mark, the next step's
// messages start with this step's bytes.
func TestAnthropicCacheBreakpoints(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
	history := []model.Message{
		{Role: model.RoleUser, Text: "earlier question"},
		{Role: model.RoleAssistant, Text: "earlier answer"},
		{Role: model.RoleUser, Text: "now"},
		{Role: model.RoleAssistant, Calls: []model.Call{{ID: "call_1", Name: "a", Args: json.RawMessage(`{}`)}}},
		{Role: model.RoleTool, CallID: "call_1", Result: json.RawMessage(`{"status":"ok"}`)},
	}
	req := model.Request{ModelID: "m", System: "S", History: history, PriorMessages: 2,
		Catalog: []model.Tool{{Name: "a", Description: "A", Params: schema}, {Name: "b", Description: "B", Params: schema}}}
	_, body, err := buildAnthropicStep(testNative, req)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		System []anthropicBlock `json:"system"`
		Tools  []anthropicTool  `json:"tools"`
		Msgs   []struct {
			Content []anthropicBlock `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	var where []string
	for i, tl := range got.Tools {
		if tl.CacheControl != nil {
			where = append(where, fmt.Sprintf("tool %d", i))
		}
	}
	for _, b := range got.System {
		if b.CacheControl != nil {
			where = append(where, "system")
		}
	}
	for i, m := range got.Msgs {
		for j, b := range m.Content {
			if b.CacheControl != nil {
				where = append(where, fmt.Sprintf("msg %d block %d", i, j))
			}
		}
	}
	if fmt.Sprint(where) != "[tool 1 system msg 1 block 0 msg 4 block 0]" {
		t.Fatalf("breakpoints at %v", where)
	}
	next := req
	next.History = append(append([]model.Message{}, history...), model.Message{Role: model.RoleAssistant, Text: "Done."})
	_, nextBody, err := buildAnthropicStep(testNative, next)
	if err != nil {
		t.Fatal(err)
	}
	strip := regexp.MustCompile(`,"cache_control":\{"type":"ephemeral"\}`)
	a, b := string(strip.ReplaceAll(body, nil)), string(strip.ReplaceAll(nextBody, nil))
	msgsA := a[strings.Index(a, `"messages":[`):strings.LastIndex(a, `],"tools"`)]
	if !strings.HasPrefix(b[strings.Index(b, `"messages":[`):], msgsA) {
		t.Fatalf("step 2 messages do not start with step 1 messages:\n%s\n%s", msgsA, b)
	}
	if a[:strings.Index(a, `"messages"`)] != b[:strings.Index(b, `"messages"`)] {
		t.Fatal("system prompt bytes changed between steps")
	}
}

// Anthropic's input_tokens leaves out the cached part; the prompt count adds it back.
func TestAnthropicPromptTokensCountTheCachedPart(t *testing.T) {
	var u anthropicUsage
	if err := json.Unmarshal([]byte(`{"input_tokens":40,"output_tokens":9,"cache_read_input_tokens":5000,"cache_creation_input_tokens":300}`), &u); err != nil {
		t.Fatal(err)
	}
	if u.promptTokens() != 5340 {
		t.Fatalf("prompt tokens %d", u.promptTokens())
	}
}

// A provider's context-length refusal becomes model.ErrContextLength with the provider's
// numbers. Its message is read for numbers only and never kept in the error text.
func TestContextLengthErrorsCarryTheProviderWindow(t *testing.T) {
	for _, tc := range []struct {
		name           string
		body           string
		window, prompt int
	}{
		{"openai", `{"error":{"message":"This model's maximum context length is 128000 tokens. However, your messages resulted in 130512 tokens.","type":"invalid_request_error","param":"messages","code":"context_length_exceeded"}}`, 128000, 130512},
		{"anthropic", `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 208311 tokens > 200000 maximum"}}`, 200000, 208311},
		{"anthropic with max_tokens", `{"type":"error","error":{"type":"invalid_request_error","message":"input length and max_tokens exceed context limit: 197000 + 4096 > 200000, decrease input length or max_tokens and try again"}}`, 200000, 197000},
		{"llama-server", `{"error":{"code":400,"message":"the request exceeds the available context size, try increasing it","type":"exceed_context_size_error","n_prompt_tokens":9000,"n_ctx":8192}}`, 8192, 9000},
		{"openrouter", `{"error":{"message":"This endpoint's maximum context length is 65536 tokens. However, you requested about 70000 tokens (69000 of text input, 1000 in the output). Please reduce the length of either one.","code":400}}`, 65536, 70000},
		{"code only", `{"error":{"code":"context_length_exceeded"}}`, 0, 0},
	} {
		err := classifyHTTPError(http.StatusBadRequest, []byte(tc.body))
		var ctxErr *model.ContextLengthError
		if !errors.Is(err, model.ErrContextLength) || !errors.Is(err, ErrProviderError) || !errors.As(err, &ctxErr) {
			t.Errorf("%s: %v is not a context-length provider error", tc.name, err)
			continue
		}
		if ctxErr.Window != tc.window || ctxErr.PromptTokens != tc.prompt {
			t.Errorf("%s: window %d prompt %d, want %d %d", tc.name, ctxErr.Window, ctxErr.PromptTokens, tc.window, tc.prompt)
		}
		if strings.Contains(err.Error(), "However") || strings.Contains(err.Error(), "decrease") {
			t.Errorf("%s: error text quotes the provider message: %v", tc.name, err)
		}
	}
	for _, body := range []string{`{"error":{"message":"Invalid value for temperature","code":"invalid_value"}}`, `not json`} {
		if err := classifyHTTPError(http.StatusBadRequest, []byte(body)); errors.Is(err, model.ErrContextLength) {
			t.Errorf("%s: classified as context length", body)
		}
	}
	if err := classifyHTTPError(http.StatusTooManyRequests, []byte(`{"error":{"code":"context_length_exceeded"}}`)); errors.Is(err, model.ErrContextLength) {
		t.Error("a 429 was classified as context length")
	}
}
