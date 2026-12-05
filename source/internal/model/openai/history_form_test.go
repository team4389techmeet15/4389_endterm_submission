package openai

import (
	"bytes"
	"encoding/json"
	"regexp"
	"testing"

	"accesslayer/internal/model"
)

// strayHistory is mixedHistory followed by a step that called a tool no longer in the
// catalog, and then a step that fits again.
func strayHistory() []model.Message {
	return append(mixedHistory(),
		model.Message{Role: model.RoleAssistant, Text: "Checking the old way.", Calls: []model.Call{{ID: "call_4", Name: "propose_transfer_v0", Args: json.RawMessage(`{"to":"[ADDR_1]"}`)}}},
		model.Message{Role: model.RoleTool, CallID: "call_4", Result: json.RawMessage(`{"status":"error","code":"unknown_tool"}`)},
		model.Message{Role: model.RoleAssistant, Calls: []model.Call{{ID: "call_5", Name: "wallet_overview", Args: json.RawMessage(`{}`)}}},
		model.Message{Role: model.RoleTool, CallID: "call_5", Result: json.RawMessage(`{"status":"ok"}`)},
	)
}

const (
	cutCallText    = `{"tool":"propose_transfer","args":null}`
	cutResultText  = `[tool result from propose_transfer] {"status":"error","code":"invalid_arguments","retry":"fix_arguments"}`
	strayCallText  = "Checking the old way.\n" + `{"tool":"propose_transfer_v0","args":{"to":"[ADDR_1]"}}`
	strayResultTxt = `[tool result from propose_transfer_v0] {"status":"error","code":"unknown_tool"}`
)

// laterRequest extends a history with a reply and a new user message, as the next request
// of the conversation does.
func laterRequest(h []model.Message) []model.Message {
	return append(append([]model.Message(nil), h...),
		model.Message{Role: model.RoleAssistant, Text: "The draft is ready."},
		model.Message{Role: model.RoleUser, Text: "Thanks."})
}

// stableMessages checks that a body renders the same bytes twice, and that a later request
// renders every earlier message byte for byte as before.
func stableMessages(t *testing.T, key string, build func(h []model.Message) []byte) {
	t.Helper()
	first, again := build(strayHistory()), build(strayHistory())
	if !bytes.Equal(first, again) {
		t.Fatalf("two builds differ:\n%s\n%s", first, again)
	}
	split := func(body []byte) []json.RawMessage {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatal(err)
		}
		var items []json.RawMessage
		if err := json.Unmarshal(m[key], &items); err != nil {
			t.Fatal(err)
		}
		return items
	}
	earlier, later := split(first), split(build(laterRequest(strayHistory())))
	// A cache breakpoint marks where the cached prefix ends and moves to the newest block on
	// each step; it is not part of the prompt the provider caches.
	strip := regexp.MustCompile(`,"cache_control":\{"type":"ephemeral"\}`)
	for i := range earlier {
		earlier[i], later[i] = strip.ReplaceAll(earlier[i], nil), strip.ReplaceAll(later[i], nil)
		if !bytes.Equal(earlier[i], later[i]) {
			t.Fatalf("%s item %d changed on a later request:\n%s\n%s", key, i, earlier[i], later[i])
		}
	}
}

func TestChatCompletionsHistoryFormIsPerStep(t *testing.T) {
	req := stepRequestFor(strayHistory(), false)
	var msgs []wireMessage
	if err := json.Unmarshal(requestJSON(t, testNative, req)["messages"], &msgs); err != nil {
		t.Fatal(err)
	}
	// System, then the history.
	want := []struct {
		role, content, callID string
		calls                 int
	}{
		{"system", testSystem, "", 0},
		{"user", "Send 0.1 ETH to [ADDR_1].", "", 0},
		{"assistant", cutCallText, "", 0},
		{"user", cutResultText, "", 0},
		{"assistant", "Let me check first.", "", 2},
		{"tool", "", "call_2", 0},
		{"tool", "", "call_3", 0},
		{"assistant", strayCallText, "", 0},
		{"user", strayResultTxt, "", 0},
		{"assistant", "", "", 1},
		{"tool", "", "call_5", 0},
	}
	if len(msgs) != len(want) {
		t.Fatalf("messages = %+v", msgs)
	}
	for i, w := range want {
		m := msgs[i]
		if m.Role != w.role || len(m.ToolCalls) != w.calls || m.ToolCallID != w.callID || (w.role != "tool" && m.Content != w.content) {
			t.Fatalf("message %d = %+v, want %+v", i, m, w)
		}
	}
	stableMessages(t, "messages", func(h []model.Message) []byte {
		plan, err := buildStep(testNative, stepRequestFor(h, false))
		if err != nil {
			t.Fatal(err)
		}
		return plan.body
	})
}

func TestAnthropicHistoryFormIsPerStep(t *testing.T) {
	build := func(h []model.Message) []byte {
		_, body, err := buildAnthropicStep(testNative, model.Request{ModelID: "claude", System: testSystem, History: h, Catalog: testCatalog})
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	var parsed struct {
		Messages []struct {
			Role    string           `json:"role"`
			Content []anthropicBlock `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(build(strayHistory()), &parsed); err != nil {
		t.Fatal(err)
	}
	// Each turn as "type:detail" per block.
	want := [][]string{
		{"text:Send 0.1 ETH to [ADDR_1]."},
		{"text:" + cutCallText},
		{"text:" + cutResultText},
		{"text:Let me check first.", "tool_use:call_2", "tool_use:call_3"},
		{"tool_result:call_2", "tool_result:call_3"},
		{"text:" + strayCallText},
		{"text:" + strayResultTxt},
		{"tool_use:call_5"},
		{"tool_result:call_5"},
	}
	if len(parsed.Messages) != len(want) {
		t.Fatalf("turns = %+v", parsed.Messages)
	}
	for i, w := range want {
		m := parsed.Messages[i]
		if wantRole := []string{"user", "assistant"}[i%2]; m.Role != wantRole || len(m.Content) != len(w) {
			t.Fatalf("turn %d = %+v, want %s %v", i, m, wantRole, w)
		}
		for j, b := range m.Content {
			var got string
			switch b.Type {
			case "text":
				got = "text:" + b.Text
			case "tool_use":
				got = "tool_use:" + b.ID
			case "tool_result":
				got = "tool_result:" + b.ToolUseID
			}
			if got != w[j] {
				t.Fatalf("turn %d block %d = %q, want %q", i, j, got, w[j])
			}
		}
	}
	// A fitting call keeps the input the model wrote; nothing is replaced with {}.
	if in := string(parsed.Messages[3].Content[2].Input); in != `{"to":"[ADDR_1]","amount":"0.1","token":"ETH"}` {
		t.Fatalf("native input = %s", in)
	}
	stableMessages(t, "messages", build)
}

func TestResponsesHistoryFormIsPerStep(t *testing.T) {
	build := func(h []model.Message) []byte {
		_, body, err := buildResponsesStep(testNative, model.Request{ModelID: "gpt", System: testSystem, History: h, Catalog: testCatalog})
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	var parsed struct {
		Input []map[string]string `json:"input"`
	}
	if err := json.Unmarshal(build(strayHistory()), &parsed); err != nil {
		t.Fatal(err)
	}
	item := func(i int) string {
		it := parsed.Input[i]
		if it["type"] != "" {
			return it["type"] + ":" + it["call_id"]
		}
		return it["role"] + ":" + it["content"]
	}
	want := []string{
		"user:Send 0.1 ETH to [ADDR_1].",
		"assistant:" + cutCallText,
		"user:" + cutResultText,
		"assistant:Let me check first.",
		"function_call:call_2",
		"function_call:call_3",
		"function_call_output:call_2",
		"function_call_output:call_3",
		"assistant:" + strayCallText,
		"user:" + strayResultTxt,
		"function_call:call_5",
		"function_call_output:call_5",
	}
	if len(parsed.Input) != len(want) {
		t.Fatalf("input = %+v", parsed.Input)
	}
	for i, w := range want {
		if got := item(i); got != w {
			t.Fatalf("input %d = %q, want %q", i, got, w)
		}
	}
	if args := parsed.Input[5]["arguments"]; args != `{"to":"[ADDR_1]","amount":"0.1","token":"ETH"}` {
		t.Fatalf("native arguments = %s", args)
	}
	stableMessages(t, "input", build)
}
