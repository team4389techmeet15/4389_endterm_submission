package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"accesslayer/internal/egress"
	"accesslayer/internal/model"
)

var balanceSchema = json.RawMessage(`{"type":"object","properties":{"asset":{"type":"string","enum":["ETH"]}},"required":["asset"],"additionalProperties":false}`)

func responsesReq() model.Request {
	return model.Request{
		ModelID: "gpt-test",
		System:  "SYS",
		History: []model.Message{
			{Role: model.RoleUser, Text: "Balance?"},
			{Role: model.RoleAssistant, Calls: []model.Call{{ID: "c1", Name: "get_balance", Args: json.RawMessage(`{"asset":"ETH"}`)}}},
			{Role: model.RoleTool, CallID: "c1", Result: json.RawMessage(`{"wei":"0"}`)},
		},
		Catalog: []model.Tool{{Name: "get_balance", Description: "Read balance", Params: balanceSchema}},
	}
}

func TestBuildResponsesStepFollowsPlanFlowRules(t *testing.T) {
	_, body, err := buildResponsesStep(testNative, responsesReq())
	if err != nil {
		t.Fatalf("buildResponsesStep: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	if raw["store"] != false || raw["stream"] != true || raw["instructions"] != "SYS" {
		t.Fatalf("store/stream/instructions wrong: %s", body)
	}
	for _, banned := range []string{`"temperature"`, `"top_p"`, `"metadata"`, `"role":"system"`, `"previous_response_id"`} {
		if strings.Contains(string(body), banned) {
			t.Fatalf("body contains %s, which the plan flow rejects: %s", banned, body)
		}
	}
	var parsed struct {
		Input []map[string]any `json:"input"`
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Input) != 3 || parsed.Input[1]["type"] != "function_call" || parsed.Input[1]["call_id"] != "c1" ||
		parsed.Input[2]["type"] != "function_call_output" || parsed.Input[1]["id"] != nil {
		t.Fatalf("unexpected input items: %s", body)
	}
	if len(parsed.Tools) != 1 || parsed.Tools[0]["strict"] != false {
		t.Fatalf("unexpected tools: %s", body)
	}
}

func sse(events ...string) string {
	var b strings.Builder
	for _, e := range events {
		b.WriteString("data: " + e + "\n\n")
	}
	return b.String()
}

func responsesServer(t *testing.T, payload string, status int, seen *string) (*egress.ModelEndpoint, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer tok-secret-123456" {
			http.Error(w, "bad", http.StatusUnauthorized)
			return
		}
		if seen != nil {
			b, _ := io.ReadAll(r.Body)
			*seen = string(b)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(payload))
	}))
	t.Cleanup(srv.Close)
	base := srv.URL + "/v1"
	ep, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{
		BaseURL:          base,
		DestinationLabel: "https://api.openai.com",
		BearerToken:      []byte("tok-secret-123456"),
		AllowedRoutes:    ResolveRoutes(ChatGPTPresetID, base).AllowedRoutes(),
		Journal:          noopJournal{},
	})
	if err != nil {
		t.Fatalf("NewModelEndpoint: %v", err)
	}
	t.Cleanup(func() { ep.Close() })
	return ep, base
}

func TestStepResponsesStreamsTextAndRedacts(t *testing.T) {
	payload := sse(
		`{"type":"response.created"}`,
		`{"type":"response.output_text.delta","delta":"Hello "}`,
		`{"type":"response.output_text.delta","delta":"tok-secret-123456!"}`,
		`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"Hello tok-secret-123456!"}]}],"usage":{"input_tokens":9,"output_tokens":3}}}`,
	)
	var seen string
	ep, base := responsesServer(t, payload, http.StatusOK, &seen)
	req := responsesReq()
	req.Stream = true
	var live strings.Builder
	out, err := NewClient().Step(context.Background(), ep, ChatGPTPresetID, base, testNative, req, func(s string) { live.WriteString(s) }, NewRedactor([][]byte{[]byte("tok-secret-123456")}, nil))
	if err != nil {
		t.Fatalf("Step: %v", err)
	}
	if strings.Contains(out.Text, "tok-secret") || strings.Contains(live.String(), "tok-secret") || !strings.HasPrefix(out.Text, "Hello ") {
		t.Fatalf("text = %q live = %q; want redacted text without duplication", out.Text, live.String())
	}
	if out.Usage.PromptTokens != 9 || out.Usage.OutputTokens != 3 || !strings.Contains(seen, `"stream":true`) {
		t.Fatalf("usage %+v, request %s", out.Usage, seen)
	}
}

func TestStepResponsesReadsFunctionCallFromCompletedOutput(t *testing.T) {
	payload := sse(
		`{"type":"response.output_item.added","item":{"type":"function_call","name":"get_balance"}}`,
		`{"type":"response.function_call_arguments.delta","delta":"{\"asset\""}`,
		`{"type":"response.completed","response":{"output":[{"type":"function_call","call_id":"call_9","name":"get_balance","arguments":"{\"asset\":\"ETH\"}"}],"usage":{"input_tokens":1,"output_tokens":1}}}`,
	)
	ep, base := responsesServer(t, payload, http.StatusOK, nil)
	out, err := NewClient().Step(context.Background(), ep, ChatGPTPresetID, base, testNative, responsesReq(), nil, NewRedactor(nil, nil))
	if err != nil {
		t.Fatalf("Step: %v", err)
	}
	if len(out.Calls) != 1 || out.Calls[0].Name != "get_balance" || string(out.Calls[0].Args) != `{"asset":"ETH"}` {
		t.Fatalf("calls = %+v", out.Calls)
	}
}

func TestStepResponsesFailures(t *testing.T) {
	cases := map[string]struct {
		payload string
		status  int
		want    error
	}{
		"usage limit mid-stream": {sse(`{"type":"response.failed","response":{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}}`), http.StatusOK, ErrMidStreamError},
		"stream ends early":      {sse(`{"type":"response.output_text.delta","delta":"Hi"}`), http.StatusOK, ErrIncompleteStream},
		"expired token":          {"", http.StatusUnauthorized, ErrAuthFailed},
		"max output tokens":      {sse(`{"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"}}}`), http.StatusOK, ErrOutputTooLarge},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ep, base := responsesServer(t, tc.payload, tc.status, nil)
			req := responsesReq()
			_, err := NewClient().Step(context.Background(), ep, ChatGPTPresetID, base, testNative, req, nil, NewRedactor(nil, nil))
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// The provider's error code and parameter name reach the caller; its free-text message
// does not, and values that are not identifier-like are dropped.
func TestStepResponsesKeepsProviderErrorCode(t *testing.T) {
	cases := map[string]struct {
		payload   string
		status    int
		wantCode  string
		wantParam string
	}{
		"response.failed":        {sse(`{"type":"response.failed","response":{"error":{"code":"subscription_sharing_usage_unavailable","message":"secret echo tok-secret-123456"}}}`), http.StatusOK, "subscription_sharing_usage_unavailable", ""},
		"error event, top level": {sse(`{"type":"error","code":"invalid_value","param":"tools[0].type","message":"x"}`), http.StatusOK, "invalid_value", "tools[0].type"},
		"error event, nested":    {sse(`{"type":"error","error":{"type":"invalid_request_error","param":"tools"}}`), http.StatusOK, "invalid_request_error", "tools"},
		"http 400 body":          {`{"error":{"code":"unsupported_parameter","param":"parallel_tool_calls","message":"m"}}`, http.StatusBadRequest, "unsupported_parameter", "parallel_tool_calls"},
		"free text code dropped": {sse(`{"type":"response.failed","response":{"error":{"code":"has spaces and tok-secret"}}}`), http.StatusOK, "", ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ep, base := responsesServer(t, tc.payload, tc.status, nil)
			req := responsesReq()
			_, err := NewClient().Step(context.Background(), ep, ChatGPTPresetID, base, testNative, req, nil, NewRedactor(nil, nil))
			code, param := ProviderDetail(err)
			if code != tc.wantCode || param != tc.wantParam {
				t.Fatalf("detail = %q, %q; want %q, %q (err %v)", code, param, tc.wantCode, tc.wantParam, err)
			}
			if strings.Contains(err.Error(), "tok-secret") || strings.Contains(err.Error(), "echo") {
				t.Fatalf("provider free text leaked into the error: %v", err)
			}
		})
	}
}
