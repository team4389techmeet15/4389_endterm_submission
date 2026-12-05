package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"accesslayer/internal/egress"
	"accesslayer/internal/model"
)

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read testdata: %v", err)
	}
	return b
}

func sseResponder(sse []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for _, ev := range bytes.SplitAfter(sse, []byte("\n\n")) {
			_, _ = w.Write(ev)
			fl.Flush()
		}
	}
}

func jsonResponder(body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}
}

// contentSSE builds a stream with one content delta per chunk, a stop and [DONE].
func contentSSE(chunks ...string) []byte {
	var b bytes.Buffer
	for _, c := range chunks {
		payload, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": c}}}})
		fmt.Fprintf(&b, "data: %s\n\n", payload)
	}
	b.WriteString("data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	return b.Bytes()
}

type stepRun struct {
	out    model.Outcome
	err    error
	chunks []string
	body   []byte
}

// Test profiles with no retries, sampling or output cap, one per wire.
var (
	testNative = model.Profile{Wire: model.WireNative}
	testJSON   = model.Profile{Wire: model.WireJSONFallback}
)

func runStep(t *testing.T, presetID string, profile model.Profile, req model.Request, respond http.HandlerFunc, redactor *Redactor) stepRun {
	t.Helper()
	return runStepCtx(t, context.Background(), presetID, profile, req, respond, redactor, nil)
}

func runStepCtx(t *testing.T, ctx context.Context, presetID string, profile model.Profile, req model.Request, respond http.HandlerFunc, redactor *Redactor, onChunk func(string)) stepRun {
	t.Helper()
	bodies := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies <- b
		respond(w, r)
	}))
	defer srv.Close()
	baseURL := srv.URL + "/v1"
	ep, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{
		BaseURL:       baseURL,
		AllowedRoutes: ResolveRoutes(presetID, baseURL).AllowedRoutes(),
		Journal:       noopJournal{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()

	var run stepRun
	run.out, run.err = NewClient().Step(ctx, ep, presetID, baseURL, profile, req, func(s string) {
		run.chunks = append(run.chunks, s)
		if onChunk != nil {
			onChunk(s)
		}
	}, redactor)
	select {
	case run.body = <-bodies:
	default:
		t.Fatal("server saw no request")
	}
	return run
}

func TestStepGoldenRequestBodies(t *testing.T) {
	for _, tc := range []struct {
		profile         model.Profile
		golden, fixture string
		history         []model.Message
	}{
		{testJSON, "step_request_grammar.golden", "llama_grammar_call.sse", toolRoundTrip()},
		// A step with text and two calls replays on the JSON fallback wire as one text message.
		{testJSON, "step_request_grammar_reply_only.golden", "llama_grammar_reply_only.sse", textAndTwoCalls()},
		{testNative, "step_request_native.golden", "llama_native_one_call.sse", toolRoundTrip()},
		// Only the step whose call does not fit the catalog replays in the text form.
		{testNative, "step_request_native_mixed_history.golden", "llama_native_one_call.sse", mixedHistory()},
	} {
		t.Run(tc.golden, func(t *testing.T) {
			run := runStep(t, "llama-server", tc.profile, stepRequestFor(tc.history, true), sseResponder(readTestdata(t, tc.fixture)), nil)
			if run.err != nil {
				t.Fatalf("Step: %v", run.err)
			}
			var got bytes.Buffer
			if err := json.Indent(&got, run.body, "", "  "); err != nil {
				t.Fatalf("request body is not JSON: %v", err)
			}
			want := bytes.TrimSpace(readTestdata(t, tc.golden))
			if !bytes.Equal(got.Bytes(), want) {
				t.Fatalf("request body differs from testdata/%s; got:\n%s", tc.golden, got.String())
			}
		})
	}
}

func requestJSON(t *testing.T, profile model.Profile, req model.Request) map[string]json.RawMessage {
	t.Helper()
	plan, err := buildStep(profile, req)
	if err != nil {
		t.Fatalf("buildStep: %v", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(plan.body, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestStepGrammarSystemIsTheSameOnEveryStep(t *testing.T) {
	var first, firstFormat json.RawMessage
	for i, req := range []model.Request{
		stepRequestFor(userTurn("hi"), true),
		stepRequestFor(toolRoundTrip(), false),
		stepRequestFor(textAndTwoCalls(), true),
	} {
		body := requestJSON(t, testJSON, req)
		var msgs []json.RawMessage
		if err := json.Unmarshal(body["messages"], &msgs); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first, firstFormat = msgs[0], body["response_format"]
			continue
		}
		if !bytes.Equal(msgs[0], first) || !bytes.Equal(body["response_format"], firstFormat) {
			t.Fatalf("system message or response format of step %d differs:\n%s\nvs\n%s", i, msgs[0], first)
		}
	}
}

// Every step of a turn sends the whole catalog: native tools with their schemas, or a
// grammar response format with one variant per tool after the reply variant.
func TestStepSendsTheWholeCatalog(t *testing.T) {
	native := requestJSON(t, testNative, stepRequestFor(toolRoundTrip(), true))
	var tools []wireTool
	if err := json.Unmarshal(native["tools"], &tools); err != nil {
		t.Fatal(err)
	}
	if len(tools) != len(testCatalog) || string(native["tool_choice"]) != `"auto"` || string(native["parallel_tool_calls"]) != "true" {
		t.Fatalf("native tools = %s, choice %s, parallel %s", native["tools"], native["tool_choice"], native["parallel_tool_calls"])
	}
	for i, tool := range tools {
		var want bytes.Buffer
		if err := json.Compact(&want, testCatalog[i].Params); err != nil {
			t.Fatal(err)
		}
		if tool.Function.Name != testCatalog[i].Name || !bytes.Equal(tool.Function.Parameters, want.Bytes()) {
			t.Fatalf("native tool %d = %+v, want catalog entry %+v", i, tool.Function, testCatalog[i])
		}
	}
	if _, ok := native["response_format"]; ok {
		t.Error("native wire sends response_format")
	}
	grammar := requestJSON(t, testJSON, stepRequestFor(toolRoundTrip(), true))
	for _, key := range []string{"tools", "tool_choice", "parallel_tool_calls"} {
		if _, ok := grammar[key]; ok {
			t.Errorf("grammar wire sends %q", key)
		}
	}
	var format responseFormat
	if err := json.Unmarshal(grammar["response_format"], &format); err != nil {
		t.Fatal(err)
	}
	var schema struct {
		AnyOf []variantSchema `json:"anyOf"`
	}
	if err := json.Unmarshal(format.JSONSchema.Schema, &schema); err != nil {
		t.Fatal(err)
	}
	if len(schema.AnyOf) != len(testCatalog)+1 || schema.AnyOf[0].Properties.Tool.Const != replyTool {
		t.Fatalf("grammar variants = %s", format.JSONSchema.Schema)
	}
	for i, tool := range testCatalog {
		if schema.AnyOf[i+1].Properties.Tool.Const != tool.Name {
			t.Fatalf("variant %d = %+v, want %s", i+1, schema.AnyOf[i+1], tool.Name)
		}
	}

	// An empty catalog is a plain text request on both wires: System alone, no tools and no
	// response format, and content that looks like JSON stays plain text.
	plain := plainRequest(true)
	for _, wire := range []model.Profile{testJSON, testNative} {
		m := requestJSON(t, wire, plain)
		var msgs []wireMessage
		if err := json.Unmarshal(m["messages"], &msgs); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"response_format", "tools", "tool_choice", "parallel_tool_calls"} {
			if _, ok := m[key]; ok {
				t.Errorf("%s wire with an empty catalog sends %q", wire.Wire, key)
			}
		}
		if msgs[0].Content != testSystem {
			t.Fatalf("empty catalog system %q", msgs[0].Content)
		}
	}
	looksLikeJSON := `{"tool":"reply","args":{"text":"x"}}`
	run := runStep(t, "llama-server", testJSON, plain, sseResponder(contentSSE(looksLikeJSON)), nil)
	if run.err != nil || run.out.Text != looksLikeJSON || len(run.out.Calls) != 0 {
		t.Fatalf("plain grammar step = %+v, %v", run.out, run.err)
	}
}

func TestStepGrammarReplyOnly(t *testing.T) {
	req := stepRequestFor(toolRoundTrip(), true)
	run := runStep(t, "llama-server", testJSON, req, sseResponder(readTestdata(t, "llama_grammar_reply_only.sse")), nil)
	want := "You have 1.2 ETH in your wallet. Now sending 0.1 ETH to [ADDR_1]."
	if run.err != nil || run.out.Text != want || len(run.out.Calls) != 0 || run.out.Finish != "stop" {
		t.Fatalf("reply-only step = %+v, %v; want text %q and no call", run.out, run.err, want)
	}
	if strings.Join(run.chunks, "") != want || len(run.chunks) < 5 {
		t.Fatalf("reply text did not stream: %q", run.chunks)
	}
}

func TestStepGrammarRecordedReplyStreamsDecodedText(t *testing.T) {
	run := runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("poem"), true), sseResponder(readTestdata(t, "llama_grammar_reply.sse")), nil)
	if run.err != nil {
		t.Fatalf("Step: %v", run.err)
	}
	want := "\"In the heart of the city, a café stands tall,\nWhere the aroma of coffee fills the air."
	if run.out.Text != want || len(run.out.Calls) != 0 || run.out.Finish != "stop" || !run.out.Streamed || run.out.Interrupted {
		t.Fatalf("outcome = %+v, want text %q", run.out, want)
	}
	if strings.Join(run.chunks, "") != want || len(run.chunks) < 10 {
		t.Fatalf("published %d chunks %q", len(run.chunks), run.chunks)
	}
	for _, c := range run.chunks {
		if strings.Contains(c, `"args"`) || strings.Contains(c, `"tool"`) || strings.Contains(c, `\`) {
			t.Fatalf("raw JSON reached the display: %q", c)
		}
	}
}

func TestStepGrammarRecordedCall(t *testing.T) {
	run := runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("Send 0.1 ETH to [ADDR_1]"), true), sseResponder(readTestdata(t, "llama_grammar_call.sse")), nil)
	if run.err != nil {
		t.Fatalf("Step: %v", run.err)
	}
	if len(run.out.Calls) != 1 || run.out.Calls[0].Name != "propose_transfer" || run.out.Calls[0].ID != "" || run.out.Text != "" || len(run.chunks) != 0 {
		t.Fatalf("outcome = %+v chunks %q", run.out, run.chunks)
	}
	if got := string(run.out.Calls[0].Args); got != `{"to":"[ADDR_1]","amount":"0.1","token":"ETH"}` {
		t.Fatalf("args = %s", got)
	}
}

// A native response can carry more than one call; every call comes back in index order.
func TestStepNativeRecordedCalls(t *testing.T) {
	for _, tc := range []struct {
		fixture string
		calls   int
	}{
		{"llama_native_one_call.sse", 1},
		{"llama_native_two_calls.sse", 2},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			run := runStep(t, "custom", testNative, stepRequestFor(userTurn("send"), true), sseResponder(readTestdata(t, tc.fixture)), nil)
			if run.err != nil {
				t.Fatalf("Step: %v", run.err)
			}
			if len(run.out.Calls) != tc.calls || run.out.Finish != "tool_calls" {
				t.Fatalf("outcome = %+v", run.out)
			}
			c := run.out.Calls[0]
			if c.Name != "propose_transfer" || c.ID != "" || string(c.Args) != `{"to":"[ADDR_1]","amount":"0.1","token":"ETH"}` {
				t.Fatalf("first call = %+v", c)
			}
		})
	}
}

func TestStepNativeNonStreamingRecordedCalls(t *testing.T) {
	run := runStep(t, "custom", testNative, stepRequestFor(userTurn("send"), false), jsonResponder(readTestdata(t, "llama_native_two_calls_nonstream.json")), nil)
	if run.err != nil || len(run.out.Calls) != 2 || run.out.Streamed || run.out.Finish != "tool_calls" {
		t.Fatalf("outcome = %+v, %v", run.out, run.err)
	}
	if string(run.out.Calls[0].Args) != `{"to":"[ADDR_1]","amount":"0.1","token":"ETH"}` ||
		string(run.out.Calls[1].Args) != `{"to":"[ADDR_2]","amount":"0.2","token":"ETH"}` {
		t.Fatalf("calls = %+v", run.out.Calls)
	}
	if run.out.Usage != (model.Usage{PromptTokens: 287, OutputTokens: 74}) {
		t.Fatalf("usage = %+v", run.out.Usage)
	}
}

func TestStepGrammarNonStreaming(t *testing.T) {
	reply := `{"choices":[{"finish_reason":"stop","message":{"content":"{\"tool\":\"reply\",\"args\":{\"text\":\"key sk-fixture-canary-24680 here\"}}"}}],"usage":{"prompt_tokens":9,"completion_tokens":4}}`
	redactor := NewRedactor([][]byte{[]byte("sk-fixture-canary-24680")}, nil)
	run := runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("hi"), false), jsonResponder([]byte(reply)), redactor)
	if run.err != nil || run.out.Text != "key "+RedactedSecretPlaceholder+" here" || len(run.out.Calls) != 0 || run.out.Usage.OutputTokens != 4 {
		t.Fatalf("outcome = %+v, %v", run.out, run.err)
	}

	call := `{"choices":[{"finish_reason":"stop","message":{"content":"{\"tool\":\"web_search\",\"args\":{\"query\":\"x\"}}"}}]}`
	run = runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("hi"), false), jsonResponder([]byte(call)), nil)
	if run.err != nil || len(run.out.Calls) != 1 || run.out.Calls[0].Name != "web_search" || string(run.out.Calls[0].Args) != `{"query":"x"}` {
		t.Fatalf("grammar call = %+v, %v", run.out, run.err)
	}
}

func TestStepGrammarEscapesSplitAcrossChunks(t *testing.T) {
	run := runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("hi"), true), sseResponder(readTestdata(t, "synthetic_escape_split.sse")), nil)
	want := "say \"hi\" and café\nrocket 🚀 done"
	if run.err != nil || run.out.Text != want || strings.Join(run.chunks, "") != want {
		t.Fatalf("outcome = %+v chunks %q err %v; want %q", run.out, run.chunks, run.err, want)
	}
}

// testSecret builds a synthetic credential at runtime so no key-shaped literal is committed.
func testSecret() string {
	return "sk-" + strings.Repeat("c4n4ry", 3) + "-" + strings.Repeat("97", 4)
}

// escapeAll writes every byte of an ASCII string as a \u escape.
func escapeAll(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		fmt.Fprintf(&b, `\u%04x`, s[i])
	}
	return b.String()
}

func TestStepSecretSplitAcrossChunksNeverReachesDisplay(t *testing.T) {
	secret := testSecret()
	redactor := NewRedactor([][]byte{[]byte(secret)}, nil)
	esc := escapeAll(secret[8:9])
	chunks := []string{
		`{"tool":"reply","args":{"text":"your key is ` + secret[:6],
		secret[6:8] + esc[:4],
		esc[4:] + secret[9:14],
		secret[14:] + ` ok"}}`,
	}
	run := runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("hi"), true), sseResponder(contentSSE(chunks...)), redactor)
	if run.err != nil {
		t.Fatalf("Step: %v", run.err)
	}
	want := "your key is " + RedactedSecretPlaceholder + " ok"
	if run.out.Text != want || strings.Join(run.chunks, "") != want {
		t.Fatalf("outcome text %q chunks %q, want %q", run.out.Text, run.chunks, want)
	}
	for _, c := range run.chunks {
		for i := 0; i+4 <= len(secret); i++ {
			if strings.Contains(c, secret[i:i+4]) {
				t.Fatalf("secret fragment published in chunk %q", c)
			}
		}
	}

	// Native tool arguments carrying the secret in fragments come back redacted.
	native := toolCallSSE(
		toolDelta{0, "id-a", "web_search", `{"query":"` + secret[:10]},
		toolDelta{0, "", "", secret[10:] + `"}`},
	)
	run = runStep(t, "custom", testNative, stepRequestFor(userTurn("hi"), true), sseResponder(native), redactor)
	if run.err != nil || len(run.out.Calls) != 1 {
		t.Fatalf("native = %+v, %v", run.out, run.err)
	}
	if got := string(run.out.Calls[0].Args); got != `{"query":"`+RedactedSecretPlaceholder+`"}` {
		t.Fatalf("native args = %s", got)
	}
}

func TestStepToolArgsRedactionDecodesEscapes(t *testing.T) {
	secret := testSecret()
	redactor := NewRedactor([][]byte{[]byte(secret)}, nil)
	esc := escapeAll(secret)
	args := `{"query":"find ` + esc + `"}`
	want := `{"query":"find ` + RedactedSecretPlaceholder + `"}`

	t.Run("native streaming", func(t *testing.T) {
		sse := toolCallSSE(toolDelta{0, "a", "web_search", args[:20]}, toolDelta{0, "", "", args[20:]})
		run := runStep(t, "custom", testNative, stepRequestFor(userTurn("hi"), true), sseResponder(sse), redactor)
		if run.err != nil || len(run.out.Calls) != 1 {
			t.Fatalf("outcome = %+v, %v", run.out, run.err)
		}
		if string(run.out.Calls[0].Args) != want {
			t.Fatalf("args = %s", run.out.Calls[0].Args)
		}
	})

	t.Run("native non-streaming", func(t *testing.T) {
		run := runStep(t, "custom", testNative, stepRequestFor(userTurn("hi"), false), jsonResponder(nonStreamCall("", "web_search", args)), redactor)
		if run.err != nil || len(run.out.Calls) != 1 {
			t.Fatalf("outcome = %+v, %v", run.out, run.err)
		}
		if string(run.out.Calls[0].Args) != want {
			t.Fatalf("args = %s", run.out.Calls[0].Args)
		}
	})

	t.Run("grammar", func(t *testing.T) {
		content := `{"tool":"web_search","args":` + args + `}`
		run := runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("hi"), true), sseResponder(contentSSE(content[:40], content[40:])), redactor)
		if run.err != nil || len(run.out.Calls) != 1 {
			t.Fatalf("outcome = %+v, %v", run.out, run.err)
		}
		if got := string(run.out.Calls[0].Args); got != want {
			t.Fatalf("grammar args = %s", got)
		}
	})

	t.Run("keys and values", func(t *testing.T) {
		got, ok := redactArgs([]byte(`{"memo":"`+esc+`","`+esc+`":"key"}`), redactor)
		if want := `{"memo":"` + RedactedSecretPlaceholder + `","` + RedactedSecretPlaceholder + `":"key"}`; !ok || string(got) != want {
			t.Fatalf("redactArgs = %s, %v; want %s", got, ok, want)
		}
	})
}

func TestRedactArgsKeepsShapeAndRejectsNonValues(t *testing.T) {
	for in, want := range map[string]string{
		` { "b" : 1.50, "a" : [true, null, {"k": "v"}], "b": -0 } `: `{"b":1.50,"a":[true,null,{"k":"v"}],"b":-0}`,
		`"\u0041<>&\n"`: `"A<>&\n"`,
		`[]`:            `[]`,
		`{}`:            `{}`,
	} {
		got, ok := redactArgs([]byte(in), nil)
		if !ok || string(got) != want {
			t.Errorf("redactArgs(%s) = %s, %v; want %s", in, got, ok, want)
		}
	}
	for _, in := range []string{``, `{} {}`, `{"a":1`, `{"a":1}x`, `{"a" 1}`, `{,}`, `[1,]`} {
		if got, ok := redactArgs([]byte(in), nil); ok {
			t.Errorf("redactArgs(%q) = %s, accepted", in, got)
		}
	}
}

func TestStepStreamFailuresKeepTheSSERules(t *testing.T) {
	run := runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("hi"), true), sseResponder(readTestdata(t, "synthetic_mid_stream_error.sse")), nil)
	if !errors.Is(run.err, ErrMidStreamError) || !run.out.Interrupted || len(run.out.Calls) != 0 || run.out.Text != "partial answer" {
		t.Fatalf("mid-stream error = %+v, %v", run.out, run.err)
	}

	run = runStep(t, "custom", testNative, stepRequestFor(userTurn("hi"), true), sseResponder(readTestdata(t, "synthetic_eof_without_done.sse")), nil)
	if !errors.Is(run.err, ErrIncompleteStream) || !run.out.Interrupted || run.out.Text != "partial reply" {
		t.Fatalf("EOF without [DONE] = %+v, %v", run.out, run.err)
	}

	run = runStep(t, "custom", testNative, stepRequestFor(userTurn("hi"), true), func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}, nil)
	if !errors.Is(run.err, ErrRateLimited) {
		t.Fatalf("HTTP 429 err = %v", run.err)
	}
}

// plainRequest is a text-only step, the shape a turn sends with an empty catalog.
func plainRequest(stream bool) model.Request {
	req := stepRequestFor(userTurn("hi"), stream)
	req.Catalog = nil
	return req
}

// The plain-text path is what Generate used to be: these are its stream and redaction
// rules, ported to Step on both wires.
func TestStepPlainTextKeepsTheSSEAndRedactionRules(t *testing.T) {
	secret := testSecret()
	redactor := NewRedactor([][]byte{[]byte(secret)}, nil)
	contentEvent := func(field, c string) string {
		payload, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{field: c}}}})
		return "data: " + string(payload) + "\n\n"
	}
	for _, wire := range []model.Profile{testJSON, testNative} {
		preset := "llama-server"
		t.Run(string(wire.Wire), func(t *testing.T) {
			// Comment pings and reasoning deltas are skipped; a key split across four
			// chunks never reaches the display.
			sse := ": OPENROUTER PROCESSING\n\n" +
				contentEvent("reasoning", "thinking step") +
				contentEvent("reasoning_content", "more thinking") +
				contentEvent("content", "Hello "+secret[:5]) +
				contentEvent("content", secret[5:11]) +
				contentEvent("content", secret[11:17]) +
				contentEvent("content", secret[17:]+" world!") +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
			run := runStep(t, preset, wire, plainRequest(true), sseResponder([]byte(sse)), redactor)
			want := "Hello " + RedactedSecretPlaceholder + " world!"
			if run.err != nil || run.out.Text != want || !run.out.Streamed || run.out.Interrupted || run.out.Stopped || run.out.Finish != "stop" || len(run.out.Calls) != 0 {
				t.Fatalf("plain stream = %+v, %v; want text %q", run.out, run.err, want)
			}
			if strings.Join(run.chunks, "") != want {
				t.Fatalf("published %q, want %q", run.chunks, want)
			}
			for _, c := range run.chunks {
				for i := 0; i+4 <= len(secret); i++ {
					if strings.Contains(c, secret[i:i+4]) {
						t.Fatalf("secret fragment published in chunk %q", c)
					}
				}
			}

			// A mid-stream error object fails without echoing its upstream body.
			run = runStep(t, preset, wire, plainRequest(true), sseResponder([]byte(contentEvent("content", "hi ")+`data: {"error":{"message":"upstream leak `+secret+`"}}`+"\n\n")), redactor)
			if !errors.Is(run.err, ErrMidStreamError) || !run.out.Interrupted || strings.Contains(run.err.Error(), secret) {
				t.Fatalf("mid-stream error = %+v, %v", run.out, run.err)
			}

			// An SSE error event fails the same way.
			run = runStep(t, preset, wire, plainRequest(true), sseResponder([]byte("event: error\ndata: {\"message\":\"rate limited\"}\n\n")), redactor)
			if !errors.Is(run.err, ErrMidStreamError) {
				t.Fatalf("event: error = %+v, %v", run.out, run.err)
			}

			// Cancelling mid-stream stops cleanly with the text so far.
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			hang := func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(contentEvent("content", "started")))
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}
			run = runStepCtx(t, ctx, preset, wire, plainRequest(true), hang, redactor, func(string) { cancel() })
			if run.err != nil || !run.out.Stopped || run.out.Text != "started" {
				t.Fatalf("canceled plain stream = %+v, %v", run.out, run.err)
			}

			// A non-streaming reply drops reasoning and redacts an echoed key.
			body := `{"choices":[{"finish_reason":"stop","message":{"content":"Answer ` + secret + ` done","reasoning":"hidden"}}]}`
			run = runStep(t, preset, wire, plainRequest(false), jsonResponder([]byte(body)), redactor)
			if run.err != nil || run.out.Streamed || run.out.Text != "Answer "+RedactedSecretPlaceholder+" done" || run.out.Finish != "stop" {
				t.Fatalf("non-streaming plain = %+v, %v", run.out, run.err)
			}
		})
	}
}

func TestStepCancelStopsWithoutACall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	respond := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		payload, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": `{"tool":"reply","args":{"text":"started`}}}})
		fmt.Fprintf(w, "data: %s\n\n", payload)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}
	run := runStepCtx(t, ctx, "llama-server", testJSON, stepRequestFor(userTurn("hi"), true), respond, nil, func(string) { cancel() })
	if run.err != nil || !run.out.Stopped || len(run.out.Calls) != 0 || run.out.Text != "started" {
		t.Fatalf("canceled step = %+v, %v", run.out, run.err)
	}
}

func TestStepMalformedGrammarOutput(t *testing.T) {
	run := runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("hi"), true), sseResponder(readTestdata(t, "synthetic_malformed_grammar.sse")), nil)
	if !errors.Is(run.err, model.ErrMalformedOutput) || run.out.Text != "hi" || len(run.out.Calls) != 0 || run.out.Interrupted {
		t.Fatalf("second object = %+v, %v", run.out, run.err)
	}

	for name, content := range map[string]string{
		"unknown top-level key":     `{"tool":"reply","args":{"text":"a"},"extra":1}`,
		"repeated tool key":         `{"tool":"reply","tool":"reply","args":{"text":"a"}}`,
		"key in another case":       `{"Tool":"reply","args":{"text":"a"}}`,
		"reply with an extra arg":   `{"tool":"reply","args":{"text":"a","note":"b"}}`,
		"reply text not a string":   `{"tool":"reply","args":{"text":5}}`,
		"missing args":              `{"tool":"reply"}`,
		"empty tool name":           `{"tool":"","args":{}}`,
		"truncated":                 `{"tool":"reply","args":{"text":"cut off`,
		"prose":                     `Sure! Here you go.`,
		"no content":                ``,
		"array instead of object":   `[{"tool":"reply","args":{"text":"a"}}]`,
		"tool name is not a string": `{"tool":["reply"],"args":{"text":"a"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			chunks := []string{}
			for i := 0; i < len(content); i += 7 {
				chunks = append(chunks, content[i:min(len(content), i+7)])
			}
			run := runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("hi"), true), sseResponder(contentSSE(chunks...)), nil)
			if !errors.Is(run.err, model.ErrMalformedOutput) || len(run.out.Calls) != 0 {
				t.Fatalf("outcome = %+v, %v; want ErrMalformedOutput", run.out, run.err)
			}
			if content != "" && strings.Contains(run.err.Error(), content) {
				t.Fatalf("error carries provider content: %v", run.err)
			}
		})
	}

	// A call is decoded with its args as given; the turn checks the name and the args.
	for name, tc := range map[string]struct{ content, tool, args string }{
		"tool not in the catalog": {`{"tool":"send_all","args":{}}`, "send_all", `{}`},
		"args outside the schema": {`{"tool":"propose_transfer","args":{"to":"[ADDR_9]","amount":"0.1","token":"ETH","memo":"x"}}`, "propose_transfer", `{"to":"[ADDR_9]","amount":"0.1","token":"ETH","memo":"x"}`},
		"args not an object":      {`{"tool":"web_search","args":5}`, "web_search", `5`},
	} {
		t.Run(name, func(t *testing.T) {
			run := runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("hi"), true), sseResponder(contentSSE(tc.content)), nil)
			if run.err != nil || len(run.out.Calls) != 1 || run.out.Calls[0].Name != tc.tool || string(run.out.Calls[0].Args) != tc.args {
				t.Fatalf("outcome = %+v, %v", run.out, run.err)
			}
		})
	}

	// Key order is not part of the strict decode: a reply whose args come first is shown at the end.
	run = runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("hi"), true), sseResponder(contentSSE(`{"args":{"text":"late"},`, `"tool":"reply"}`)), nil)
	if run.err != nil || run.out.Text != "late" || strings.Join(run.chunks, "") != "late" {
		t.Fatalf("args-first reply = %+v chunks %q, %v", run.out, run.chunks, run.err)
	}
}

type toolDelta struct {
	index    int
	id, name string
	args     string
}

func toolCallSSE(deltas ...toolDelta) []byte {
	var b bytes.Buffer
	for _, d := range deltas {
		fn := map[string]any{"arguments": d.args}
		call := map[string]any{"index": d.index, "function": fn}
		if d.id != "" {
			call["id"] = d.id
			call["type"] = "function"
		}
		if d.name != "" {
			fn["name"] = d.name
		}
		payload, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{call}}}}})
		fmt.Fprintf(&b, "data: %s\n\n", payload)
	}
	b.WriteString(`data: {"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":22}}` + "\n\n")
	b.WriteString("data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
	return b.Bytes()
}

func TestStepNativeCallLimits(t *testing.T) {
	req := stepRequestFor(userTurn("hi"), true)

	valid := `{"to":"[ADDR_1]","amount":"0.1","token":"ETH"}`
	four := toolCallSSE(
		toolDelta{0, "a", "propose_transfer", valid},
		toolDelta{1, "b", "propose_transfer", `{}`},
		toolDelta{2, "c", "propose_transfer", `{}`},
		toolDelta{3, "d", "propose_transfer", `{}`},
	)
	run := runStep(t, "custom", testNative, req, sseResponder(four), nil)
	if run.err != nil || len(run.out.Calls) != 4 || string(run.out.Calls[0].Args) != valid {
		t.Fatalf("four calls = %+v, %v", run.out, run.err)
	}
	if run.out.Usage != (model.Usage{PromptTokens: 11, OutputTokens: 22}) {
		t.Fatalf("usage = %+v", run.out.Usage)
	}

	// Calls past the memory-safety ceiling are ignored; the step still succeeds.
	var many []toolDelta
	for i := range maxStepCalls + 2 {
		many = append(many, toolDelta{i, fmt.Sprintf("id%d", i), fmt.Sprintf("tool_%d", i), `{}`})
	}
	run = runStep(t, "custom", testNative, req, sseResponder(toolCallSSE(many...)), nil)
	if run.err != nil || len(run.out.Calls) != maxStepCalls || run.out.Calls[maxStepCalls-1].Name != fmt.Sprintf("tool_%d", maxStepCalls-1) {
		t.Fatalf("%d calls = %+v, %v; want the first %d", len(many), run.out, run.err, maxStepCalls)
	}

	half := strings.Repeat("x", maxToolArgBytes/2)
	big := toolCallSSE(
		toolDelta{0, "a", "propose_transfer", `{"to":"` + half},
		toolDelta{0, "", "", half + `"}`},
	)
	run = runStep(t, "custom", testNative, req, sseResponder(big), nil)
	if !errors.Is(run.err, ErrOutputTooLarge) || len(run.out.Calls) != 0 {
		t.Fatalf("oversized args = %+v, %v", run.out, run.err)
	}

	mixed := toolCallSSE(
		toolDelta{0, "a", "propose_transfer", `{"to":`},
		toolDelta{0, "b", "propose_transfer", `"[ADDR_1]"}`},
	)
	run = runStep(t, "custom", testNative, req, sseResponder(mixed), nil)
	if !errors.Is(run.err, ErrProviderError) {
		t.Fatalf("two ids on one index = %+v, %v", run.out, run.err)
	}
}

func TestStepRejectsInvalidRequests(t *testing.T) {
	base := func() model.Request { return stepRequestFor(toolRoundTrip(), true) }
	withParams := func(params string) func(*model.Request) {
		return func(r *model.Request) {
			r.Catalog = append(append([]model.Tool(nil), r.Catalog...), model.Tool{Name: "extra", Params: json.RawMessage(params)})
		}
	}
	cases := map[string]func(*model.Request){
		"missing model id": func(r *model.Request) { r.ModelID = " " },
		"empty history":    func(r *model.Request) { r.History = nil },
		"catalog names reply": func(r *model.Request) {
			r.Catalog = append(r.Catalog, model.Tool{Name: "reply", Params: r.Catalog[0].Params})
		},
		"repeated catalog name": func(r *model.Request) { r.Catalog = append(r.Catalog, r.Catalog[0]) },
		"unknown role":          func(r *model.Request) { r.History = append(r.History, model.Message{Role: "system", Text: "x"}) },
		"call without id":       func(r *model.Request) { r.History[1].Calls[0].ID = "" },
		"call without name":     func(r *model.Request) { r.History[1].Calls[0].Name = "" },
		"result for unknown call": func(r *model.Request) {
			r.History = append(r.History, model.Message{Role: model.RoleTool, CallID: "call-9", Result: json.RawMessage(`{}`)})
		},
		"catalog schema not JSON":           withParams(`{`),
		"catalog schema not an object":      withParams(`{"type":"string","maxLength":40}`),
		"catalog schema outside the subset": withParams(`{"type":"object","properties":{"query":{"type":"string","minLength":1}},"required":["query"],"additionalProperties":false}`),
	}
	for name, mutate := range cases {
		for _, wire := range []model.Profile{testJSON, testNative} {
			req := base()
			mutate(&req)
			_, err := buildStep(wire, req)
			if err == nil {
				t.Errorf("%s on %s wire: buildStep accepted the request", name, wire.Wire)
			} else if errors.Is(err, model.ErrMalformedOutput) {
				t.Errorf("%s on %s wire: a request error must not be ErrMalformedOutput: %v", name, wire.Wire, err)
			}
		}
	}
}

// Only the Claude Code companion requires the JSON fallback wire; every other preset,
// llama-server included, uses native tool calls. The flag stays out of the preset JSON.
func TestPresetJSONOnly(t *testing.T) {
	for _, p := range Presets() {
		if want := p.ID == "claude-code"; p.JSONOnly != want || JSONOnly(p.ID, p.DefaultBaseURL) != want {
			t.Errorf("preset %s JSONOnly = %v (for %v), want %v", p.ID, p.JSONOnly, JSONOnly(p.ID, p.DefaultBaseURL), want)
		}
	}
	if JSONOnly("custom", "https://api.anthropic.com/v1") || JSONOnly("unknown-preset", "http://127.0.0.1:9/v1") {
		t.Error("a custom or unknown preset must use native tool calls")
	}
	b, err := json.Marshal(Presets()[0])
	if err != nil || strings.Contains(string(b), "json") {
		t.Fatalf("preset JSON = %s, %v; the UI has no JSON fallback setting", b, err)
	}
}

// contentDelta is one SSE event with a content delta and no terminator.
func contentDelta(c string) []byte {
	payload, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": c}}}})
	return []byte(fmt.Sprintf("data: %s\n\n", payload))
}

// nonStreamCall is a non-streaming response with content and one tool call.
func nonStreamCall(content, name, args string) []byte {
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"finish_reason": "tool_calls",
		"message": map[string]any{
			"content":    content,
			"tool_calls": []any{map[string]any{"id": "a", "type": "function", "function": map[string]any{"name": name, "arguments": args}}},
		},
	}}})
	return b
}

func TestStepNativeCallChecks(t *testing.T) {
	secret := testSecret()
	redactor := NewRedactor([][]byte{[]byte(secret)}, nil)
	valid := `{"to":"[ADDR_1]","amount":"0.1","token":"ETH"}`

	t.Run("a call with no name rejects the response", func(t *testing.T) {
		sse := append(contentDelta("Sure. "), toolCallSSE(toolDelta{0, "a", "", valid})...)
		run := runStep(t, "custom", testNative, stepRequestFor(userTurn("hi"), true), sseResponder(sse), redactor)
		if !errors.Is(run.err, model.ErrMalformedOutput) || len(run.out.Calls) != 0 || run.out.Text != "Sure. " {
			t.Fatalf("streaming: outcome = %+v, %v; want ErrMalformedOutput, no call, text kept", run.out, run.err)
		}
		run = runStep(t, "custom", testNative, stepRequestFor(userTurn("hi"), false), jsonResponder(nonStreamCall("Sure. ", "", valid)), redactor)
		if !errors.Is(run.err, model.ErrMalformedOutput) || len(run.out.Calls) != 0 || run.out.Text != "Sure. " {
			t.Fatalf("non-streaming: outcome = %+v, %v; want ErrMalformedOutput, no call, text kept", run.out, run.err)
		}
	})

	// The turn checks names and args; the adapter only redacts. Args that are not one JSON
	// value come back as null, which no object schema accepts, and keep no text of the model.
	for name, tc := range map[string]struct{ tool, args, want string }{
		"tool not in the catalog": {"send_all", `{"query":"x"}`, `{"query":"x"}`},
		"args outside the schema": {"propose_transfer", `{"to":"[ADDR_9]"}`, `{"to":"[ADDR_9]"}`},
		"malformed args JSON":     {"propose_transfer", `{"to":"[ADDR_1]","memo":"` + escapeAll(secret) + `",`, `null`},
	} {
		t.Run(name, func(t *testing.T) {
			sse := append(contentDelta("Sure. "), toolCallSSE(toolDelta{0, "a", tc.tool, tc.args})...)
			for _, run := range []stepRun{
				runStep(t, "custom", testNative, stepRequestFor(userTurn("hi"), true), sseResponder(sse), redactor),
				runStep(t, "custom", testNative, stepRequestFor(userTurn("hi"), false), jsonResponder(nonStreamCall("Sure. ", tc.tool, tc.args)), redactor),
			} {
				if run.err != nil || len(run.out.Calls) != 1 || run.out.Calls[0].Name != tc.tool || string(run.out.Calls[0].Args) != tc.want || run.out.Text != "Sure. " {
					t.Fatalf("outcome = %+v, %v", run.out, run.err)
				}
				if !json.Valid(run.out.Calls[0].Args) {
					t.Fatalf("args %s are not JSON", run.out.Calls[0].Args)
				}
			}
		})
	}

	t.Run("calls come back in index order", func(t *testing.T) {
		sse := toolCallSSE(
			toolDelta{1, "b", "propose_transfer", `{"to":"[ADDR_2]","amount":"0.2","token":"ETH"}`},
			toolDelta{0, "a", "wallet_overview", `{}`},
		)
		run := runStep(t, "custom", testNative, stepRequestFor(userTurn("hi"), true), sseResponder(sse), nil)
		if run.err != nil || len(run.out.Calls) != 2 || run.out.Calls[0].Name != "wallet_overview" || run.out.Calls[1].Name != "propose_transfer" {
			t.Fatalf("outcome = %+v, %v", run.out, run.err)
		}
	})
}

func TestStepNonStreamingCancelStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	respond := func(w http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}
	run := runStepCtx(t, ctx, "custom", testNative, stepRequestFor(userTurn("hi"), false), respond, nil, nil)
	if run.err != nil || !run.out.Stopped || run.out.Streamed || len(run.out.Calls) != 0 {
		t.Fatalf("canceled non-streaming step = %+v, %v; want Stopped and no error", run.out, run.err)
	}
}

func TestStepGrammarArgsFirstReplyIsRedacted(t *testing.T) {
	secret := testSecret()
	redactor := NewRedactor([][]byte{[]byte(secret)}, nil)
	sse := contentSSE(`{"args":{"text":"key `+secret[:9], secret[9:]+` ok"},`, `"tool":"reply"}`)
	run := runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("hi"), true), sseResponder(sse), redactor)
	want := "key " + RedactedSecretPlaceholder + " ok"
	if run.err != nil || run.out.Text != want || strings.Join(run.chunks, "") != want {
		t.Fatalf("args-first reply = %q chunks %q, %v; want %q", run.out.Text, run.chunks, run.err, want)
	}
}

func TestStepInterruptedNativeStreamsCarryNoCall(t *testing.T) {
	req := stepRequestFor(userTurn("hi"), true)
	complete := toolCallSSE(toolDelta{0, "a", "propose_transfer", `{"to":"[ADDR_1]","amount":"0.1","token":"ETH"}`})
	cut := complete[:bytes.Index(complete, []byte("data: [DONE]"))]

	run := runStep(t, "custom", testNative, req, sseResponder(cut), nil)
	if !errors.Is(run.err, ErrIncompleteStream) || len(run.out.Calls) != 0 {
		t.Fatalf("EOF without [DONE] after a full call = %+v, %v; want no call", run.out, run.err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	respond := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(cut)
		_, _ = w.Write(contentDelta("x"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}
	run = runStepCtx(t, ctx, "custom", testNative, req, respond, nil, func(string) { cancel() })
	if run.err != nil || !run.out.Stopped || len(run.out.Calls) != 0 {
		t.Fatalf("canceled after a full call = %+v, %v; want Stopped and no call", run.out, run.err)
	}
}

// The adapter redacts args before the turn checks them, so a value is judged as it will be
// stored and replayed.
func TestStepArgsAreRedactedBeforeTheTurnChecksThem(t *testing.T) {
	short := "s3" + strings.Repeat("x9", 3)
	redactor := NewRedactor([][]byte{[]byte(short)}, nil)
	// The raw value fits maxLength 12; the placeholder that replaces it does not.
	tight := json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","maxLength":12}},"required":["query"],"additionalProperties":false}`)
	args := `{"query":"` + short + `"}`

	for _, tc := range []struct {
		profile model.Profile
		respond http.HandlerFunc
	}{
		{testJSON, sseResponder(contentSSE(`{"tool":"web_search","args":` + args + `}`))},
		{testNative, sseResponder(toolCallSSE(toolDelta{0, "a", "web_search", args}))},
	} {
		run := runStep(t, "custom", tc.profile, stepRequestFor(userTurn("hi"), true), tc.respond, nil)
		if run.err != nil || len(run.out.Calls) != 1 || model.ValidateArgs(tight, run.out.Calls[0].Args) != nil {
			t.Fatalf("%s without a redactor = %+v, %v; the raw value must pass", tc.profile.Wire, run.out, run.err)
		}
		run = runStep(t, "custom", tc.profile, stepRequestFor(userTurn("hi"), true), tc.respond, redactor)
		if run.err != nil || len(run.out.Calls) != 1 || string(run.out.Calls[0].Args) != `{"query":"`+RedactedSecretPlaceholder+`"}` ||
			!errors.Is(model.ValidateArgs(tight, run.out.Calls[0].Args), model.ErrMalformedOutput) {
			t.Fatalf("%s with a redactor = %+v, %v; want the placeholder, which fails the schema", tc.profile.Wire, run.out, run.err)
		}
	}
}

func TestStepGrammarArgsSizeCap(t *testing.T) {
	for _, tc := range []struct {
		argsLen int
		ok      bool
	}{
		{maxToolArgBytes, true},
		{maxToolArgBytes + 1, false},
	} {
		q := strings.Repeat("q", tc.argsLen-len(`{"query":""}`))
		content := `{"tool":"web_search","args":{"query":"` + q + `"}}`
		var chunks []string
		for i := 0; i < len(content); i += 4096 {
			chunks = append(chunks, content[i:min(len(content), i+4096)])
		}
		run := runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("hi"), true), sseResponder(contentSSE(chunks...)), nil)
		if tc.ok && (run.err != nil || len(run.out.Calls) != 1 || len(run.out.Calls[0].Args) != tc.argsLen) {
			t.Fatalf("args of %d bytes = %+v, %v; want accepted", tc.argsLen, run.out, run.err)
		}
		if !tc.ok && (!errors.Is(run.err, ErrOutputTooLarge) || len(run.out.Calls) != 0) {
			t.Fatalf("args of %d bytes = %+v, %v; want ErrOutputTooLarge", tc.argsLen, run.out, run.err)
		}
	}
}

func TestRelaysToHostedProvider(t *testing.T) {
	for in, want := range map[string]bool{
		"http://127.0.0.1:42874/v1": true,
		"http://127.0.0.1:42874":    true,
		"http://127.0.0.1:8080/v1":  false,
		"https://127.0.0.1:42874":   false,
		"http://[::1]:42874":        false,
		"https://api.anthropic.com": false,
	} {
		if got := RelaysToHostedProvider(in); got != want {
			t.Errorf("RelaysToHostedProvider(%q) = %v, want %v", in, got, want)
		}
	}
	p, ok := PresetByID("claude-code")
	if !ok || !RelaysToHostedProvider(p.DefaultBaseURL) {
		t.Fatalf("claude-code preset must point at the companion: %+v", p)
	}
}

// A step with text and calls replays as one assistant message on both history forms.
func TestHistoryKeepsTheTextAndEveryCallOfAStep(t *testing.T) {
	req := stepRequestFor(textAndTwoCalls(), false)
	native := requestJSON(t, testNative, req)
	var msgs []wireMessage
	if err := json.Unmarshal(native["messages"], &msgs); err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 5 || msgs[2].Role != "assistant" || msgs[2].Content != "Let me check both." || len(msgs[2].ToolCalls) != 2 ||
		msgs[2].ToolCalls[0].ID != "call_1" || msgs[2].ToolCalls[1].Function.Name != "web_search" ||
		msgs[3].ToolCallID != "call_1" || msgs[4].ToolCallID != "call_2" {
		t.Fatalf("native history = %+v", msgs)
	}
	grammar := requestJSON(t, testJSON, req)
	msgs = nil
	if err := json.Unmarshal(grammar["messages"], &msgs); err != nil {
		t.Fatal(err)
	}
	wantCalls := "Let me check both.\n" + `{"tool":"wallet_overview","args":{}}` + "\n" + `{"tool":"web_search","args":{"query":"testnet gas price"}}`
	if len(msgs) != 5 || msgs[2].Role != "assistant" || msgs[2].Content != wantCalls || len(msgs[2].ToolCalls) != 0 ||
		msgs[3].Content != `[tool result from wallet_overview] {"status":"ok","data":{"balances":["1.2 ETH"]}}` ||
		msgs[4].Content != `[tool result from web_search] {"status":"denied","code":"search_not_first"}` {
		t.Fatalf("text-form history = %+v", msgs)
	}
}

// A native response returns every call; the turn answers names and args it cannot run.
func TestNativeReturnsCallsForTheTurnToCheck(t *testing.T) {
	for _, tc := range []struct {
		name    string
		catalog bool
		respond http.HandlerFunc
		stream  bool
		calls   int
	}{
		{"empty catalog", false, jsonResponder(nonStreamCall("text", "wallet_overview", `{}`)), false, 1},
		{"args outside the schema", true, jsonResponder(nonStreamCall("", "propose_transfer", `{"to":"[ADDR_9]"}`)), false, 1},
		{"multiple nonstream", true, jsonResponder(readTestdata(t, "llama_native_two_calls_nonstream.json")), false, 2},
		{"multiple stream", true, sseResponder(readTestdata(t, "llama_native_two_calls.sse")), true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := stepRequestFor(userTurn("send"), tc.stream)
			if !tc.catalog {
				req.Catalog = nil
			}
			run := runStep(t, "custom", testNative, req, tc.respond, nil)
			if run.err != nil || len(run.out.Calls) != tc.calls {
				t.Fatalf("outcome %+v, error %v", run.out, run.err)
			}
		})
	}
}

func TestGrammarRejectsNativeCallsAlongsideContent(t *testing.T) {
	args := `{"to":"[ADDR_1]","amount":"0.1","token":"ETH"}`
	content := `{"tool":"propose_transfer","args":` + args + `}`
	for _, tc := range []struct {
		name    string
		stream  bool
		respond http.HandlerFunc
	}{
		{"nonstream", false, jsonResponder(nonStreamCall(content, "propose_transfer", args))},
		{"stream", true, sseResponder(append(contentDelta(content), toolCallSSE(toolDelta{0, "call", "propose_transfer", args})...))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := stepRequestFor(userTurn("send"), tc.stream)
			run := runStep(t, "llama-server", testJSON, req, tc.respond, nil)
			if !errors.Is(run.err, model.ErrMalformedOutput) || len(run.out.Calls) != 0 {
				t.Fatalf("outcome %+v, error %v", run.out, run.err)
			}
		})
	}
}

// A tool name outside the catalog comes back as a call on both wires, so the turn can
// answer it with unknown_tool.
func TestStepReturnsUnknownToolNamesAsCalls(t *testing.T) {
	const args = `{"secret":"rejected raw argument"}`
	for _, tc := range []struct {
		name    string
		profile model.Profile
		stream  bool
		body    []byte
	}{
		{"native stream", testNative, true, toolCallSSE(toolDelta{0, "a", "untrusted_tool_name", args})},
		{"native json", testNative, false, nonStreamCall("", "untrusted_tool_name", args)},
		{"grammar stream", testJSON, true, contentSSE(`{"tool":"untrusted_tool_name","args":` + args + `}`)},
		{"grammar json", testJSON, false, nonStreamReply(`{"tool":"untrusted_tool_name","args":` + args + `}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			respond := jsonResponder(tc.body)
			if tc.stream {
				respond = sseResponder(tc.body)
			}
			run := runStep(t, "custom", tc.profile, stepRequestFor(userTurn("hi"), tc.stream), respond, nil)
			if run.err != nil || len(run.out.Calls) != 1 || run.out.Calls[0].Name != "untrusted_tool_name" || string(run.out.Calls[0].Args) != args {
				t.Fatalf("outcome = %+v, %v", run.out, run.err)
			}
		})
	}
}

// The turn stores and replays a tool name before it knows the tool, so the name must be a
// short plain identifier with no secret in it. Any other name rejects the response.
func TestStepRejectsToolNamesThatAreNotPlain(t *testing.T) {
	const secret = "sk-live-0123456789abcdef"
	redactor := NewRedactor([][]byte{[]byte(secret)}, nil)
	for name, tool := range map[string]string{
		"longer than 64 bytes":  strings.Repeat("a", 65),
		"holds a space":         "send all",
		"is a secret":           secret,
		"holds a secret inside": "x_" + secret,
	} {
		t.Run(name, func(t *testing.T) {
			grammar, _ := json.Marshal(map[string]any{"tool": tool, "args": map[string]string{}})
			for wire, run := range map[string]stepRun{
				"native stream":  runStep(t, "custom", testNative, stepRequestFor(userTurn("hi"), true), sseResponder(toolCallSSE(toolDelta{0, "a", tool, `{}`})), redactor),
				"native json":    runStep(t, "custom", testNative, stepRequestFor(userTurn("hi"), false), jsonResponder(nonStreamCall("", tool, `{}`)), redactor),
				"grammar stream": runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("hi"), true), sseResponder(contentSSE(string(grammar))), redactor),
				"grammar json":   runStep(t, "llama-server", testJSON, stepRequestFor(userTurn("hi"), false), jsonResponder(nonStreamReply(string(grammar))), redactor),
			} {
				if !errors.Is(run.err, model.ErrMalformedOutput) || len(run.out.Calls) != 0 {
					t.Errorf("%s: outcome = %+v, %v; want ErrMalformedOutput and no call", wire, run.out, run.err)
				}
			}
		})
	}
}

func nonStreamReply(content string) []byte {
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"finish_reason": "stop", "message": map[string]string{"content": content},
	}}})
	return b
}

// Native history keeps tool_calls for each past step whose calls fit the catalog; a step that
// does not fit uses the text form, since providers can check past calls against the declared
// tools. The fitting search step stays native either way.
func TestNativeFollowUpKeepsObservationsWhileCallsFitTheCatalog(t *testing.T) {
	const searchArgs = `{"query":"testnet fees"}`
	const searchResult = `[{"url":"[EXT_URL_1]"}]`
	const fetchResult = `{"text":"Sample page."}`
	fetchSchema := json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","pattern":"^\\[(EXT_)?URL_[1-9][0-9]*\\]$"}},"required":["url"],"additionalProperties":false}`)
	catalog := []model.Tool{
		{Name: "web_search", Params: testCatalog[1].Params},
		{Name: "fetch_page", Params: fetchSchema},
	}
	history := func(fetchName, fetchArgs string) []model.Message {
		return []model.Message{
			{Role: model.RoleUser, Text: "Search for testnet fees and read the article."},
			{Role: model.RoleAssistant, Calls: []model.Call{{ID: "call_1", Name: "web_search", Args: json.RawMessage(searchArgs)}}},
			{Role: model.RoleTool, CallID: "call_1", Result: json.RawMessage(searchResult)},
			{Role: model.RoleAssistant, Calls: []model.Call{{ID: "call_2", Name: fetchName, Args: json.RawMessage(fetchArgs)}}},
			{Role: model.RoleTool, CallID: "call_2", Result: json.RawMessage(fetchResult)},
		}
	}
	for _, tc := range []struct {
		name    string
		history []model.Message
		// native is the form of the fetch step; the search step always fits.
		native bool
	}{
		{"every past call fits", history("fetch_page", `{"url":"[EXT_URL_1]"}`), true},
		{"past arguments outside the schema", history("fetch_page", `{"url":"https://example.com"}`), false},
		{"past call to a tool not in the catalog", history("read_page", `{"url":"[EXT_URL_1]"}`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := stepRequestFor(tc.history, false)
			req.Catalog = catalog
			run := runStep(t, "custom", testNative, req, jsonResponder(nonStreamReply("The page is about testnet fees.")), nil)
			if run.err != nil || run.out.Text != "The page is about testnet fees." {
				t.Fatalf("outcome = %+v, %v", run.out, run.err)
			}
			var body stepRequest
			if err := json.Unmarshal(run.body, &body); err != nil {
				t.Fatal(err)
			}
			if len(body.Tools) != len(catalog) || body.ResponseFormat != nil {
				t.Fatalf("tool declarations = %+v, response format = %+v", body.Tools, body.ResponseFormat)
			}
			if len(body.Messages) != len(tc.history)+1 || body.Messages[0].Content != testSystem {
				t.Fatalf("messages = %+v", body.Messages)
			}
			for i := 1; i < len(tc.history); i += 2 {
				wireCall, wireResult := body.Messages[i+1], body.Messages[i+2]
				call, result := tc.history[i].Calls[0], tc.history[i+1].Result
				if call.Name == "web_search" || tc.native {
					if len(wireCall.ToolCalls) != 1 || wireCall.ToolCalls[0].ID != call.ID ||
						wireResult.Role != "tool" || wireResult.ToolCallID != call.ID || wireResult.Content != string(result) {
						t.Fatalf("native exchange = %+v / %+v", wireCall, wireResult)
					}
				} else if wireCall.Role != "assistant" || len(wireCall.ToolCalls) != 0 ||
					wireCall.Content != `{"tool":"`+call.Name+`","args":`+string(call.Args)+`}` ||
					wireResult.Role != "user" || wireResult.ToolCallID != "" ||
					wireResult.Content != "[tool result from "+call.Name+"] "+string(result) {
					t.Fatalf("text-form exchange = %+v / %+v", wireCall, wireResult)
				}
			}
		})
	}
}

func TestStepReportsX402PaymentRequiredAndSendsSignature(t *testing.T) {
	req := model.Request{ModelID: "m", History: []model.Message{{Role: model.RoleUser, Text: "hi"}}}
	for _, stream := range []bool{false, true} {
		var sig string
		respond := func(w http.ResponseWriter, r *http.Request) {
			sig = r.Header.Get(egress.HeaderPaymentSignature)
			if sig == "" {
				w.Header().Set(egress.HeaderPaymentRequired, "cmVxdWlyZWQ=")
				w.WriteHeader(http.StatusPaymentRequired)
				return
			}
			if stream {
				sseResponder(contentSSE("paid"))(w, r)
				return
			}
			jsonResponder([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"paid"}}]}`))(w, r)
		}
		r := req
		r.Stream = stream
		run := runStep(t, "openrouter", testNative, r, respond, nil)
		var pr *PaymentRequiredError
		if !errors.As(run.err, &pr) || pr.Header != "cmVxdWlyZWQ=" || !errors.Is(run.err, ErrProviderError) {
			t.Fatalf("stream=%v: err = %v", stream, run.err)
		}
		ctx := egress.WithPaymentSignature(context.Background(), "c2ln")
		run = runStepCtx(t, ctx, "openrouter", testNative, r, respond, nil, nil)
		if run.err != nil || sig != "c2ln" || !strings.Contains(run.out.Text, "paid") {
			t.Fatalf("stream=%v: paid run %+v, sig %q", stream, run, sig)
		}
	}
}

func TestStepReportsX402ChallengeAcrossProviderWires(t *testing.T) {
	for _, tt := range []struct {
		preset string
		stream bool
	}{
		{"anthropic", false},
		{"anthropic", true},
		{ChatGPTPresetID, false},
	} {
		t.Run(fmt.Sprintf("%s/stream=%t", tt.preset, tt.stream), func(t *testing.T) {
			req := model.Request{ModelID: "m", History: []model.Message{{Role: model.RoleUser, Text: "hi"}}, Stream: tt.stream}
			requestURLs := make(chan string, 1)
			run := runStep(t, tt.preset, testNative, req, func(w http.ResponseWriter, r *http.Request) {
				requestURLs <- "http://" + r.Host + r.URL.RequestURI()
				w.Header().Set(egress.HeaderPaymentRequired, "cmVx")
				w.WriteHeader(http.StatusPaymentRequired)
			}, nil)
			var pr *PaymentRequiredError
			if !errors.As(run.err, &pr) || pr.Header != "cmVx" {
				t.Fatalf("want x402 challenge, got %v", run.err)
			}
			if actual := <-requestURLs; pr.RequestURL != actual {
				t.Fatalf("challenge URL = %q, want actual POST URL %q", pr.RequestURL, actual)
			}
		})
	}
}

func TestPaidModelRetryRetainsSettlementAfterInterruptedStream(t *testing.T) {
	const paidPath = "/provider/v1/chat/completions"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sig := r.Header.Get(egress.HeaderPaymentSignature)
		if r.URL.Path != paidPath {
			if sig != "" {
				t.Errorf("signature sent to unrelated path %q", r.URL.Path)
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if sig == "" {
			w.Header().Set(egress.HeaderPaymentRequired, "cmVx")
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		w.Header().Set(egress.HeaderPaymentResponse, "c2V0")
		sseResponder([]byte("data: {}\n\n"))(w, r)
	}))
	defer srv.Close()
	base := srv.URL + "/provider/v1"
	ep, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{
		BaseURL: base,
		AllowedRoutes: []egress.Route{
			{Method: http.MethodPost, Path: "/chat/completions"},
			{Method: http.MethodPost, Path: "/other"},
		},
		Journal: noopJournal{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()

	client := NewClient()
	req := model.Request{ModelID: "m", History: []model.Message{{Role: model.RoleUser, Text: "hi"}}, Stream: true}
	ctx := context.Background()
	_, err = client.Step(ctx, ep, "custom", base, testNative, req, nil, nil)
	var pr *PaymentRequiredError
	if !errors.As(err, &pr) || pr.RequestURL != srv.URL+paidPath {
		t.Fatalf("challenge = %+v, error = %v", pr, err)
	}
	retry, receipt := egress.WithPaymentRetry(ctx, pr.RequestURL, "c2ln")
	if _, err := ep.Do(retry, http.MethodPost, "/other", []byte("{}"), "application/json"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Step(retry, ep, "custom", base, testNative, req, nil, nil); !errors.Is(err, ErrIncompleteStream) {
		t.Fatalf("paid stream error = %v", err)
	}
	if receipt.StatusCode != http.StatusOK || receipt.Response != "c2V0" {
		t.Fatalf("settlement = %+v", receipt)
	}
	if _, err := client.Step(retry, ep, "custom", base, testNative, req, nil, nil); !errors.As(err, &pr) {
		t.Fatalf("reused context got another paid response: %v", err)
	}
}

// The native wire picks the history form per step: a step with a call outside the catalog's
// schemas replays in the text form with its result, and later fitting steps stay native.
// The JSON fallback wire replays every step in the text form.
func TestNativeHistoryFormIsPerStep(t *testing.T) {
	req := stepRequestFor(mixedHistory(), false)
	native := requestJSON(t, testNative, req)
	var msgs []wireMessage
	if err := json.Unmarshal(native["messages"], &msgs); err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 7 {
		t.Fatalf("messages = %+v", msgs)
	}
	if m := msgs[2]; m.Role != "assistant" || len(m.ToolCalls) != 0 || m.Content != `{"tool":"propose_transfer","args":null}` {
		t.Fatalf("non-fitting step = %+v, want the text form", m)
	}
	if m := msgs[3]; m.Role != "user" || m.ToolCallID != "" || m.Content != `[tool result from propose_transfer] {"status":"error","code":"invalid_arguments","retry":"fix_arguments"}` {
		t.Fatalf("non-fitting result = %+v, want the text form", m)
	}
	if m := msgs[4]; m.Role != "assistant" || m.Content != "Let me check first." || len(m.ToolCalls) != 2 ||
		m.ToolCalls[0].ID != "call_2" || m.ToolCalls[1].ID != "call_3" {
		t.Fatalf("fitting step = %+v, want tool_calls", m)
	}
	if msgs[5].Role != "tool" || msgs[5].ToolCallID != "call_2" || msgs[6].Role != "tool" || msgs[6].ToolCallID != "call_3" {
		t.Fatalf("fitting results = %+v / %+v, want tool messages", msgs[5], msgs[6])
	}

	// The same request renders the same bytes, and a later request renders the earlier
	// messages byte for byte as before.
	plan1, err := buildStep(testNative, req)
	if err != nil {
		t.Fatal(err)
	}
	plan2, err := buildStep(testNative, req)
	if err != nil || !bytes.Equal(plan1.body, plan2.body) {
		t.Fatalf("two builds differ: %v\n%s\n%s", err, plan1.body, plan2.body)
	}
	later := stepRequestFor(append(mixedHistory(), model.Message{Role: model.RoleAssistant, Text: "The draft is ready."}, model.Message{Role: model.RoleUser, Text: "Thanks."}), false)
	var laterMsgs []json.RawMessage
	if err := json.Unmarshal(requestJSON(t, testNative, later)["messages"], &laterMsgs); err != nil {
		t.Fatal(err)
	}
	var firstMsgs []json.RawMessage
	if err := json.Unmarshal(native["messages"], &firstMsgs); err != nil {
		t.Fatal(err)
	}
	for i := range firstMsgs {
		if !bytes.Equal(firstMsgs[i], laterMsgs[i]) {
			t.Fatalf("message %d changed on a later request:\n%s\n%s", i, firstMsgs[i], laterMsgs[i])
		}
	}

	grammar := requestJSON(t, testJSON, req)
	msgs = nil
	if err := json.Unmarshal(grammar["messages"], &msgs); err != nil {
		t.Fatal(err)
	}
	for i, m := range msgs {
		if len(m.ToolCalls) != 0 || m.Role == "tool" {
			t.Fatalf("JSON fallback message %d = %+v, want the text form", i, m)
		}
	}
}
