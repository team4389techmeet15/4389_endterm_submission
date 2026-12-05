package openai

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/model"
)

// The cached-token fields of each wire are external facts, checked on 2026-11-29:
//   - Chat Completions: usage.prompt_tokens_details.cached_tokens
//     (https://developers.openai.com/api/reference/resources/chat).
//   - Messages API: usage.cache_read_input_tokens, in the response or, when streaming, in the
//     message_start event (https://platform.claude.com/docs/en/build-with-claude/prompt-caching).
//   - Responses: usage.input_tokens_details.cached_tokens
//     (https://developers.openai.com/api/docs/guides/prompt-caching).

func intValue(p *int) string {
	if p == nil {
		return "nil"
	}
	return strings.Repeat("|", *p)
}

func checkCached(t *testing.T, out model.Outcome, want *int) {
	t.Helper()
	if intValue(out.Diag.CachedTokens) != intValue(want) {
		t.Fatalf("cached tokens = %s, want %s", intValue(out.Diag.CachedTokens), intValue(want))
	}
}

func cachedPtr(n int) *int { return &n }

func TestAdaptersReadTheCachedTokenCount(t *testing.T) {
	chatJSON := func(usage string) []byte {
		return []byte(`{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}],"usage":` + usage + `}`)
	}
	chatStream := func(usage string) []byte {
		return []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n" +
			"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: {\"choices\":[],\"usage\":" + usage + "}\n\n" +
			"data: [DONE]\n\n")
	}
	anthropicJSON := func(usage string) []byte {
		return []byte(`{"type":"message","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":` + usage + `}`)
	}
	anthropicStream := func(usage string) string {
		return "data: {\"type\":\"message_start\",\"message\":{\"usage\":" + usage + "}}\n\n" +
			"data: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"text\"}}\n\n" +
			"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
			"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
			"data: {\"type\":\"message_stop\"}\n\n"
	}
	responses := func(usage string) string {
		return sse(`{"type":"response.output_text.delta","delta":"ok"}`,
			`{"type":"response.completed","response":{"output":[],"usage":`+usage+`}}`)
	}
	for _, tc := range []struct {
		name    string
		preset  string
		stream  bool
		respond http.HandlerFunc
		want    *int
		prompt  int
	}{
		{"chat json", "custom", false, jsonResponder(chatJSON(`{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":7}}`)), cachedPtr(7), 10},
		{"chat json zero", "custom", false, jsonResponder(chatJSON(`{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":0}}`)), cachedPtr(0), 10},
		{"chat json unreported", "custom", false, jsonResponder(chatJSON(`{"prompt_tokens":10,"completion_tokens":2}`)), nil, 10},
		// An unexpected shape costs only the count: the token usage is still read.
		{"chat json odd shape", "custom", false, jsonResponder(chatJSON(`{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":"x"}`)), nil, 10},
		{"chat stream", "custom", true, sseResponder(chatStream(`{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":5}}`)), cachedPtr(5), 10},
		{"chat stream no usage", "custom", true, sseResponder(contentSSE("ok")), nil, 0},
		{"anthropic json", "anthropic", false, jsonResponder(anthropicJSON(`{"input_tokens":9,"output_tokens":1,"cache_read_input_tokens":4}`)), cachedPtr(4), 13},
		{"anthropic json unreported", "anthropic", false, jsonResponder(anthropicJSON(`{"input_tokens":9,"output_tokens":1}`)), nil, 9},
		{"anthropic stream", "anthropic", true, rawResponder("text/event-stream", anthropicStream(`{"input_tokens":9,"cache_read_input_tokens":3}`)), cachedPtr(3), 12},
		{"anthropic stream odd shape", "anthropic", true, rawResponder("text/event-stream", anthropicStream(`{"input_tokens":9,"cache_read_input_tokens":"x"}`)), nil, 9},
		{"responses", ChatGPTPresetID, true, rawResponder("text/event-stream", responses(`{"input_tokens":8,"output_tokens":1,"input_tokens_details":{"cached_tokens":2}}`)), cachedPtr(2), 8},
		{"responses unreported", ChatGPTPresetID, false, rawResponder("text/event-stream", responses(`{"input_tokens":8,"output_tokens":1}`)), nil, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runStep(t, tc.preset, testNative, model.Request{ModelID: "m", History: userTurn("hi"), Stream: tc.stream}, tc.respond, NewRedactor(nil, nil))
			if run.err != nil || run.out.Text != "ok" {
				t.Fatalf("outcome %+v, %v", run.out, run.err)
			}
			checkCached(t, run.out, tc.want)
			if run.out.Usage.PromptTokens != tc.prompt {
				t.Fatalf("prompt tokens = %d, want %d", run.out.Usage.PromptTokens, tc.prompt)
			}
		})
	}
}

// Each adapter path reports the retries before the request that answered, and a first byte
// time only when the wire streams. The Responses route always streams on the wire.
func TestAdaptersReportRetriesAndFirstByte(t *testing.T) {
	profile := model.Profile{Wire: model.WireNative, Retries: model.Retries{Backoff: []time.Duration{time.Millisecond, time.Millisecond}}}
	streams := map[string]bool{"chat completions stream": true, "anthropic stream": true, "responses": true}
	for _, path := range adapterPaths() {
		t.Run(path.name, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				script  []http.HandlerFunc
				retries int
			}{
				{"first answer", []http.HandlerFunc{path.ok}, 0},
				{"503 then 200", []http.HandlerFunc{statusResponder(http.StatusServiceUnavailable), path.ok}, 1},
				{"two 5xx then 200", []http.HandlerFunc{statusResponder(500), statusResponder(502), path.ok}, 2},
			} {
				t.Run(tc.name, func(t *testing.T) {
					run := runRetries(t, t.Context(), path, profile, nil, tc.script...)
					if run.err != nil {
						t.Fatal(run.err)
					}
					if d := run.out.Diag; d.Retries == nil || *d.Retries != tc.retries {
						t.Fatalf("retries = %s, want %d", intValue(d.Retries), tc.retries)
					}
					if got := run.out.Diag.FirstByteMs != nil; got != streams[path.name] {
						t.Fatalf("first byte time recorded = %v, want %v", got, streams[path.name])
					}
				})
			}
			// A request that fails after its retries still reports them.
			run := runRetries(t, t.Context(), path, profile, nil, statusResponder(500))
			if run.err == nil || run.out.Diag.Retries == nil || *run.out.Diag.Retries != 2 {
				t.Fatalf("exhausted retries: %v, %s", run.err, intValue(run.out.Diag.Retries))
			}
		})
	}
}

// The first byte time runs from the start of the adapter call to the first stream event, so
// it covers a provider that waits before it answers.
func TestFirstByteTimeCoversTheWaitForTheFirstEvent(t *testing.T) {
	const wait = 40 * time.Millisecond
	respond := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(": ping\n\n"))
		w.(http.Flusher).Flush()
		time.Sleep(wait)
		sseResponder(contentSSE("ok"))(w, r)
	}
	run := runStep(t, "custom", testNative, plainRequest(true), respond, NewRedactor(nil, nil))
	if run.err != nil {
		t.Fatal(run.err)
	}
	if d := run.out.Diag.FirstByteMs; d == nil || *d < wait.Milliseconds() {
		t.Fatalf("first byte time = %v, want at least %d ms", d, wait.Milliseconds())
	}
}
