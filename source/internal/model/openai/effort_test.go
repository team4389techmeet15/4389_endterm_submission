package openai

import (
	"encoding/json"
	"testing"

	"accesslayer/internal/model"
)

func TestChatCompletionsReasoningEffortAndTokenCap(t *testing.T) {
	decode := func(modelID string, p model.Profile) map[string]json.RawMessage {
		t.Helper()
		req := model.Request{ModelID: modelID, History: userTurn("hi"), Catalog: testCatalog}
		return requestJSON(t, p, req)
	}

	// Direct OpenAI reasoning models receive reasoning_effort and max_completion_tokens (never max_tokens).
	for _, modelID := range []string{"o1", "o3", "o3-mini", "o4-mini", "gpt-5", "gpt-5-mini", "gpt-5.2"} {
		fast := decode(modelID, model.HostedNative().WithEffort(model.EffortFast))
		if string(fast["reasoning_effort"]) != `"low"` || string(fast["max_completion_tokens"]) != "2048" || fast["max_tokens"] != nil {
			t.Fatalf("%s fast: reasoning_effort=%s max_completion_tokens=%s max_tokens=%s",
				modelID, fast["reasoning_effort"], fast["max_completion_tokens"], fast["max_tokens"])
		}
		thorough := decode(modelID, model.HostedNative().WithEffort(model.EffortThorough))
		if string(thorough["reasoning_effort"]) != `"high"` || string(thorough["max_completion_tokens"]) != "8192" || thorough["max_tokens"] != nil {
			t.Fatalf("%s thorough: reasoning_effort=%s max_completion_tokens=%s max_tokens=%s",
				modelID, thorough["reasoning_effort"], thorough["max_completion_tokens"], thorough["max_tokens"])
		}
		balanced := decode(modelID, model.HostedNative().WithEffort(model.EffortBalanced))
		if balanced["reasoning_effort"] != nil || balanced["max_completion_tokens"] != nil || balanced["max_tokens"] != nil {
			t.Fatalf("%s balanced should omit reasoning_effort and token caps: %v", modelID, balanced)
		}
	}

	// Non-reasoning models, local GGUFs, and provider-prefixed OpenRouter models never receive
	// reasoning_effort or max_completion_tokens, avoiding 400 unsupported_parameter errors.
	for _, modelID := range []string{"gpt-4o-mini", "gpt-5-chat-latest", "qwen2.5-1.5b-instruct-q4_k_m.gguf", "openai/o3-mini", "openai/gpt-4o-mini", "llama-3.1-8b-instant"} {
		fast := decode(modelID, model.HostedNative().WithEffort(model.EffortFast))
		if fast["reasoning_effort"] != nil || fast["max_completion_tokens"] != nil || string(fast["max_tokens"]) != "2048" {
			t.Fatalf("%s fast: reasoning_effort=%s max_completion_tokens=%s max_tokens=%s",
				modelID, fast["reasoning_effort"], fast["max_completion_tokens"], fast["max_tokens"])
		}
		thorough := decode(modelID, model.HostedNative().WithEffort(model.EffortThorough))
		if thorough["reasoning_effort"] != nil || thorough["max_completion_tokens"] != nil || string(thorough["max_tokens"]) != "8192" {
			t.Fatalf("%s thorough: reasoning_effort=%s max_completion_tokens=%s max_tokens=%s",
				modelID, thorough["reasoning_effort"], thorough["max_completion_tokens"], thorough["max_tokens"])
		}
	}
}

func TestResponsesReasoningEffort(t *testing.T) {
	decode := func(modelID string, p model.Profile) map[string]json.RawMessage {
		t.Helper()
		req := responsesReq()
		req.ModelID = modelID
		_, body, err := buildResponsesStep(p, req)
		if err != nil {
			t.Fatalf("buildResponsesStep(%s): %v", modelID, err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	for _, modelID := range []string{"gpt-5", "gpt-5.2-codex", "o1", "o3", "o4-mini", "codex-mini-latest"} {
		fast := decode(modelID, model.HostedNative().WithEffort(model.EffortFast))
		if string(fast["reasoning"]) != `{"effort":"low"}` || string(fast["max_output_tokens"]) != "2048" {
			t.Fatalf("%s fast: reasoning=%s max_output_tokens=%s", modelID, fast["reasoning"], fast["max_output_tokens"])
		}
		thorough := decode(modelID, model.HostedNative().WithEffort(model.EffortThorough))
		if string(thorough["reasoning"]) != `{"effort":"high"}` || string(thorough["max_output_tokens"]) != "8192" {
			t.Fatalf("%s thorough: reasoning=%s max_output_tokens=%s", modelID, thorough["reasoning"], thorough["max_output_tokens"])
		}
		balanced := decode(modelID, model.HostedNative().WithEffort(model.EffortBalanced))
		if balanced["reasoning"] != nil || balanced["max_output_tokens"] != nil {
			t.Fatalf("%s balanced: reasoning=%s max_output_tokens=%s", modelID, balanced["reasoning"], balanced["max_output_tokens"])
		}
	}

	for _, modelID := range []string{"gpt-4o", "gpt-test", "gpt-5-chat-latest"} {
		thorough := decode(modelID, model.HostedNative().WithEffort(model.EffortThorough))
		if thorough["reasoning"] != nil || string(thorough["max_output_tokens"]) != "8192" {
			t.Fatalf("%s thorough should omit reasoning: reasoning=%s max_output_tokens=%s", modelID, thorough["reasoning"], thorough["max_output_tokens"])
		}
	}
}

func TestAnthropicOutputConfigEffort(t *testing.T) {
	decode := func(modelID string, p model.Profile) map[string]json.RawMessage {
		t.Helper()
		req := model.Request{ModelID: modelID, History: userTurn("hi"), Catalog: testCatalog}
		_, body, err := buildAnthropicStep(p, req)
		if err != nil {
			t.Fatalf("buildAnthropicStep(%s): %v", modelID, err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	// Claude 4.6 and Claude 5+ natively accept output_config.effort without a beta header.
	for _, modelID := range []string{"claude-sonnet-5-5", "claude-opus-5-5", "claude-haiku-5-5", "claude-sonnet-4-6", "claude-opus-4-6-20260205"} {
		fast := decode(modelID, model.HostedNative().WithEffort(model.EffortFast))
		if string(fast["output_config"]) != `{"effort":"low"}` || string(fast["max_tokens"]) != "2048" {
			t.Fatalf("%s fast: output_config=%s max_tokens=%s", modelID, fast["output_config"], fast["max_tokens"])
		}
		balanced := decode(modelID, model.HostedNative().WithEffort(model.EffortBalanced))
		if balanced["output_config"] != nil || string(balanced["max_tokens"]) != "4096" {
			t.Fatalf("%s balanced: output_config=%s max_tokens=%s", modelID, balanced["output_config"], balanced["max_tokens"])
		}
		thorough := decode(modelID, model.HostedNative().WithEffort(model.EffortThorough))
		if string(thorough["output_config"]) != `{"effort":"high"}` || string(thorough["max_tokens"]) != "8192" {
			t.Fatalf("%s thorough: output_config=%s max_tokens=%s", modelID, thorough["output_config"], thorough["max_tokens"])
		}
	}

	// Older Claude models (3.x, 4.0, 4.5) omit output_config and only scale max_tokens.
	for _, modelID := range []string{"claude-sonnet-4-20250514", "claude-opus-4-5-20251101", "claude-sonnet-4-5", "claude-3-5-sonnet-20241022", "claude"} {
		fast := decode(modelID, model.HostedNative().WithEffort(model.EffortFast))
		if fast["output_config"] != nil || string(fast["max_tokens"]) != "2048" {
			t.Fatalf("%s fast should omit output_config: output_config=%s max_tokens=%s", modelID, fast["output_config"], fast["max_tokens"])
		}
		thorough := decode(modelID, model.HostedNative().WithEffort(model.EffortThorough))
		if thorough["output_config"] != nil || string(thorough["max_tokens"]) != "8192" {
			t.Fatalf("%s thorough should omit output_config: output_config=%s max_tokens=%s", modelID, thorough["output_config"], thorough["max_tokens"])
		}
	}
}
