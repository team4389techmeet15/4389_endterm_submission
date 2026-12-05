package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"accesslayer/internal/model"
)

// cutCanary sits in the cut part of a call's args. The adapter cannot decode cut JSON, so
// the secret filter cannot check it, and no trace of it may come back.
const cutCanary = "cut-canary-0417"

const completeArgs = `{"to":"[ADDR_1]","amount":"0.1","token":"ETH"}`

// cutArgs are args the output limit stopped inside a string.
var cutArgs = `{"to":"[ADDR_2]","memo":"` + cutCanary

// truncatedSSE is a Chat Completions stream with optional text and tool-call deltas that
// ends with finish_reason length.
func truncatedSSE(content string, deltas ...toolDelta) []byte {
	var b bytes.Buffer
	if content != "" {
		b.Write(contentDelta(content))
	}
	for _, d := range deltas {
		fn := map[string]any{"arguments": d.args}
		if d.name != "" {
			fn["name"] = d.name
		}
		call := map[string]any{"index": d.index, "id": d.id, "type": "function", "function": fn}
		payload, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{call}}}}})
		fmt.Fprintf(&b, "data: %s\n\n", payload)
	}
	b.WriteString("data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n\n")
	return b.Bytes()
}

// truncatedJSON is a non-streaming Chat Completions reply with finish_reason length.
func truncatedJSON(content string, calls ...[2]string) []byte {
	var tc []any
	for i, c := range calls {
		tc = append(tc, map[string]any{"id": fmt.Sprint(i), "type": "function", "function": map[string]string{"name": c[0], "arguments": c[1]}})
	}
	msg := map[string]any{"content": content}
	if len(tc) > 0 {
		msg["tool_calls"] = tc
	}
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"finish_reason": "length", "message": msg}}})
	return b
}

// noCanary fails when any part of the outcome holds the cut text.
func noCanary(t *testing.T, out model.Outcome) {
	t.Helper()
	b, _ := json.Marshal(out)
	if strings.Contains(string(b), cutCanary) {
		t.Fatalf("cut args reached the outcome: %s", b)
	}
}

func wantCalls(t *testing.T, out model.Outcome, err error, text string, want ...[2]string) {
	t.Helper()
	if err != nil || out.Text != text || len(out.Calls) != len(want) {
		t.Fatalf("outcome %+v, %v; want text %q and %d calls", out, err, text, len(want))
	}
	for i, w := range want {
		if out.Calls[i].Name != w[0] || string(out.Calls[i].Args) != w[1] {
			t.Fatalf("call %d = %s %s, want %s %s", i, out.Calls[i].Name, out.Calls[i].Args, w[0], w[1])
		}
	}
	noCanary(t, out)
}

func TestChatCompletionsTruncationKeepsCompletedWorkAndNullsTheCutCall(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream bool
		body   []byte
		want   [][2]string
	}{
		{"stream, cut args", true, truncatedSSE("Checking. ", toolDelta{0, "a", "propose_transfer", completeArgs}, toolDelta{1, "b", "propose_transfer", cutArgs}),
			[][2]string{{"propose_transfer", completeArgs}, {"propose_transfer", "null"}}},
		{"stream, cut before the name", true, truncatedSSE("Checking. ", toolDelta{0, "a", "propose_transfer", completeArgs}, toolDelta{1, "b", "", ""}),
			[][2]string{{"propose_transfer", completeArgs}}},
		{"stream, cut inside a call's only name chunk", true, truncatedSSE("Checking. ", toolDelta{0, "a", "propose tra", ""}),
			nil},
		{"stream, text only", true, truncatedSSE("Checking. "), nil},
		{"json, cut args", false, truncatedJSON("Checking. ", [2]string{"propose_transfer", completeArgs}, [2]string{"propose_transfer", cutArgs}),
			[][2]string{{"propose_transfer", completeArgs}, {"propose_transfer", "null"}}},
		{"json, cut before the name", false, truncatedJSON("Checking. ", [2]string{"propose_transfer", completeArgs}, [2]string{"", `{"to`}),
			[][2]string{{"propose_transfer", completeArgs}}},
		// A last call whose args are complete was not cut, so it keeps them.
		{"json, complete last call", false, truncatedJSON("Checking. ", [2]string{"propose_transfer", completeArgs}),
			[][2]string{{"propose_transfer", completeArgs}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			respond := jsonResponder(tc.body)
			if tc.stream {
				respond = sseResponder(tc.body)
			}
			run := runStep(t, "custom", testNative, stepRequestFor(userTurn("send"), tc.stream), respond, nil)
			wantCalls(t, run.out, run.err, "Checking. ", tc.want...)
			if run.out.Finish != "length" {
				t.Fatalf("finish = %q", run.out.Finish)
			}
		})
	}
}

func TestJSONFallbackTruncation(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		want          *[2]string
	}{
		{"cut args", `{"tool":"propose_transfer","args":` + cutArgs, &[2]string{"propose_transfer", "null"}},
		{"cut right after the name", `{"tool":"propose_transfer"`, &[2]string{"propose_transfer", "null"}},
		{"complete args, object not closed", `{"tool":"web_search","args":{"query":"gas"}`, &[2]string{"web_search", `{"query":"gas"}`}},
		{"args first, cut before the name", `{"args":` + cutArgs, nil},
		{"cut inside the name", `{"tool":"propose_tra`, nil},
		{"cut reply", `{"tool":"reply","args":{"text":"cut`, nil},
		{"name not plain", `{"tool":"send all","args":` + cutArgs, nil},
		{"unknown key", `{"tool":"web_search","note":` + cutArgs, nil},
		{"not an object", `["tool"`, nil},
	} {
		for _, stream := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s stream=%v", tc.name, stream), func(t *testing.T) {
				respond := jsonResponder(truncatedJSON(tc.content))
				if stream {
					respond = sseResponder(truncatedSSE(tc.content))
				}
				run := runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("send"), stream), respond, nil)
				noCanary(t, run.out)
				if tc.want == nil {
					if !errors.Is(run.err, model.ErrMalformedOutput) || len(run.out.Calls) != 0 {
						t.Fatalf("outcome %+v, %v; want ErrMalformedOutput", run.out, run.err)
					}
					return
				}
				if run.err != nil || len(run.out.Calls) != 1 || run.out.Calls[0].Name != tc.want[0] || string(run.out.Calls[0].Args) != tc.want[1] || run.out.Text != "" {
					t.Fatalf("outcome %+v, %v; want call %v", run.out, run.err, *tc.want)
				}
			})
		}
	}
	// Without truncation a cut object stays malformed.
	run := runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("send"), true), sseResponder(contentSSE(`{"tool":"propose_transfer","args":`+cutArgs)), nil)
	if !errors.Is(run.err, model.ErrMalformedOutput) || len(run.out.Calls) != 0 {
		t.Fatalf("cut object with finish stop = %+v, %v; want ErrMalformedOutput", run.out, run.err)
	}
}

func TestAnthropicTruncationKeepsCompletedWorkAndNullsTheCutCall(t *testing.T) {
	block := func(name, input string) string {
		return fmt.Sprintf(`{"type":"tool_use","id":"tu","name":%q,"input":%s}`, name, input)
	}
	nonStream := func(blocks ...string) []byte {
		return []byte(`{"type":"message","content":[{"type":"text","text":"Checking. "},` + strings.Join(blocks, ",") + `],"stop_reason":"max_tokens"}`)
	}
	streamed := func(lastInput string, more string) string {
		return "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\n\n" +
			"data: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"text\"}}\n\n" +
			"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"Checking. \"}}\n\n" +
			"data: {\"type\":\"content_block_stop\"}\n\n" +
			"data: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"tool_use\",\"name\":\"propose_transfer\"}}\n\n" +
			"data: " + mustJSON(map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "input_json_delta", "partial_json": completeArgs}}) + "\n\n" +
			"data: {\"type\":\"content_block_stop\"}\n\n" +
			"data: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"tool_use\",\"name\":\"propose_transfer\"}}\n\n" +
			lastInput +
			"data: {\"type\":\"content_block_stop\"}\n\n" +
			more +
			"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":9}}\n\n" +
			"data: {\"type\":\"message_stop\"}\n\n"
	}
	cutDelta := "data: " + mustJSON(map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "input_json_delta", "partial_json": cutArgs}}) + "\n\n"
	textAfter := "data: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"text\"}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"More\"}}\n\n"
	for _, tc := range []struct {
		name   string
		stream bool
		body   string
		text   string
		want   [][2]string
	}{
		// The API parses a cut block's input itself, so the last block loses its input
		// whatever it shows.
		{"json, last block cut", false, string(nonStream(block("propose_transfer", completeArgs), block("propose_transfer", `{"to":"[ADDR_2]","memo":"`+cutCanary+`"}`))), "Checking. ",
			[][2]string{{"propose_transfer", completeArgs}, {"propose_transfer", "null"}}},
		{"json, text after the calls", false, `{"type":"message","content":[` + block("propose_transfer", completeArgs) + `,{"type":"text","text":"Checking. "}],"stop_reason":"max_tokens"}`, "Checking. ",
			[][2]string{{"propose_transfer", completeArgs}}},
		{"json, cut name", false, string(nonStream(block("propose_transfer", completeArgs), block("", `{}`))), "Checking. ",
			[][2]string{{"propose_transfer", completeArgs}}},
		{"stream, cut input", true, streamed(cutDelta, ""), "Checking. ",
			[][2]string{{"propose_transfer", completeArgs}, {"propose_transfer", "null"}}},
		{"stream, cut before any input", true, streamed("", ""), "Checking. ",
			[][2]string{{"propose_transfer", completeArgs}, {"propose_transfer", "null"}}},
		{"stream, text after the calls", true, streamed(cutDelta, textAfter), "Checking. More",
			[][2]string{{"propose_transfer", completeArgs}, {"propose_transfer", "null"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			respond := jsonResponder([]byte(tc.body))
			if tc.stream {
				respond = rawResponder("text/event-stream", tc.body)
			}
			out, err := stepAt(t, "anthropic", testNative, model.Request{ModelID: "claude", History: userTurn("send"), Catalog: testCatalog, Stream: tc.stream}, respond, nil)
			wantCalls(t, out, err, tc.text, tc.want...)
			if out.Finish != anthropicStopMaxTokens {
				t.Fatalf("finish = %q", out.Finish)
			}
		})
	}
}

func TestResponsesTruncationKeepsCompletedWorkAndNullsTheCutCall(t *testing.T) {
	incomplete := func(output string) string {
		return sse(`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[` + output + `],"usage":{"input_tokens":3,"output_tokens":5}}}`)
	}
	message := `{"type":"message","content":[{"type":"output_text","text":"Checking. "}]}`
	call := func(name, args string) string {
		return fmt.Sprintf(`{"type":"function_call","call_id":"c","name":%q,"arguments":%q}`, name, args)
	}
	for _, tc := range []struct {
		name, body, text string
		want             [][2]string
	}{
		{"cut args", incomplete(message + "," + call("propose_transfer", completeArgs) + "," + call("propose_transfer", cutArgs)), "Checking. ",
			[][2]string{{"propose_transfer", completeArgs}, {"propose_transfer", "null"}}},
		{"cut before any args", incomplete(message + "," + call("propose_transfer", "")), "Checking. ",
			[][2]string{{"propose_transfer", "null"}}},
		{"cut name", incomplete(message + "," + call("propose_transfer", completeArgs) + "," + call("", "")), "Checking. ",
			[][2]string{{"propose_transfer", completeArgs}}},
		{"cut text after a call", incomplete(call("propose_transfer", completeArgs) + "," + message), "Checking. ",
			[][2]string{{"propose_transfer", completeArgs}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := stepAt(t, ChatGPTPresetID, testNative, responsesReq(), rawResponder("text/event-stream", tc.body), nil)
			wantCalls(t, out, err, tc.text, tc.want...)
			if out.Usage.OutputTokens != 5 || out.Interrupted {
				t.Fatalf("outcome %+v", out)
			}
		})
	}
	// A cut reply with nothing usable stays ErrOutputTooLarge.
	out, err := stepAt(t, ChatGPTPresetID, testNative, responsesReq(), rawResponder("text/event-stream", incomplete(call("", ""))), nil)
	if !errors.Is(err, ErrOutputTooLarge) || len(out.Calls) != 0 {
		t.Fatalf("empty cut reply = %+v, %v; want ErrOutputTooLarge", out, err)
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// A cut JSON fallback object whose args are complete returns them through the same
// redaction as any call's args, so a secret in them never comes back.
func TestJSONFallbackCutCallArgsAreRedacted(t *testing.T) {
	secret := testSecret()
	redactor := NewRedactor([][]byte{[]byte(secret)}, nil)
	content := `{"tool":"web_search","args":{"query":"key ` + secret + `"}`
	want := `{"query":"key ` + RedactedSecretPlaceholder + `"}`
	for _, stream := range []bool{true, false} {
		respond := jsonResponder(truncatedJSON(content))
		if stream {
			respond = sseResponder(truncatedSSE(content))
		}
		run := runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("send"), stream), respond, redactor)
		if run.err != nil || len(run.out.Calls) != 1 || run.out.Calls[0].Name != "web_search" || string(run.out.Calls[0].Args) != want {
			t.Fatalf("stream=%v: outcome %+v, %v; want web_search with %s", stream, run.out, run.err, want)
		}
		if b, _ := json.Marshal(run.out); strings.Contains(string(b), secret) {
			t.Fatalf("stream=%v: the secret came back: %s", stream, b)
		}
	}
}
