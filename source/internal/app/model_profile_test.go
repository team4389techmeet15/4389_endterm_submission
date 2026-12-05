package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/model"
	"accesslayer/internal/model/openai"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

func TestProfileForConnection(t *testing.T) {
	companion := "http://" + openai.ClaudeCodeCompanionHostPort
	for _, tc := range []struct {
		name string
		mc   store.ModelConnection
		want string
	}{
		{"local server defaults to native", store.ModelConnection{Preset: "llama-server", SafeOrigin: "http://127.0.0.1:8080"}, model.ProfileLocalNative},
		{"ollama defaults to native", store.ModelConnection{Preset: "ollama", SafeOrigin: "http://127.0.0.1:11434"}, model.ProfileLocalNative},
		{"hosted defaults to native", store.ModelConnection{Preset: "openrouter", SafeOrigin: "https://openrouter.ai"}, model.ProfileHostedNative},
		{"claude-code always takes the JSON wire", store.ModelConnection{Preset: "claude-code", SafeOrigin: companion}, model.ProfileJSONFallback},
		{"a loopback relay to a hosted provider is hosted", store.ModelConnection{Preset: "custom", SafeOrigin: companion}, model.ProfileHostedNative},
		{"a forwarding local endpoint is hosted", store.ModelConnection{Preset: "llama-server", SafeOrigin: "http://127.0.0.1:4000", ForwardsRemote: true}, model.ProfileHostedNative},
		// The adapters of these have no JSON wire.
		{"anthropic is native", store.ModelConnection{Preset: "anthropic", SafeOrigin: "https://api.anthropic.com"}, model.ProfileHostedNative},
		{"a custom preset at Anthropic is native", store.ModelConnection{Preset: "custom", SafeOrigin: "https://api.anthropic.com"}, model.ProfileHostedNative},
		{"chatgpt is native", store.ModelConnection{Preset: openai.ChatGPTPresetID, SafeOrigin: "https://api.openai.com"}, model.ProfileHostedNative},
	} {
		if got := profileForConnection(tc.mc); got.Name != tc.want {
			t.Errorf("%s: profile %s, want %s", tc.name, got.Name, tc.want)
		}
	}
}

// chatRouteCounter is a model server that counts POSTs to the chat route and answers the
// models route and the settings test prompt.
type chatRouteCounter struct {
	srv   *httptest.Server
	mu    sync.Mutex
	posts []string
}

func newChatRouteCounter(t *testing.T) *chatRouteCounter {
	c := &chatRouteCounter{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions" {
			body, _ := io.ReadAll(r.Body)
			c.mu.Lock()
			c.posts = append(c.posts, string(body))
			c.mu.Unlock()
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"OK"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"qwen-test"}]}`))
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *chatRouteCounter) chatPosts() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.posts...)
}

// Checking and adding a connection send nothing to the chat route but the person's own
// text-only test prompt, which offers no tools.
func TestAddingAModelSendsOnlyTheTestPrompt(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	server := newChatRouteCounter(t)
	draft := ModelDraftRequest{Preset: "llama-server", BaseURL: server.srv.URL + "/v1", ModelID: "qwen-test", SetDefault: true}
	if _, err := h.api.ProbeModelDraft(ctx, draft); err != nil {
		t.Fatal(err)
	}
	if n := len(server.chatPosts()); n != 0 {
		t.Fatalf("checking the server sent %d chat requests", n)
	}
	res, err := h.api.TestModelDraft(ctx, draft)
	if err != nil {
		t.Fatal(err)
	}
	posts := server.chatPosts()
	if len(posts) != 1 {
		t.Fatalf("the test prompt sent %d chat requests", len(posts))
	}
	for _, key := range []string{`"tools"`, `"response_format"`, `"parallel_tool_calls"`, `"tool_choice"`} {
		if strings.Contains(posts[0], key) {
			t.Fatalf("the test prompt carries %s: %s", key, posts[0])
		}
	}
	draft.DraftID, draft.Revision = res.DraftID, res.Revision
	out, err := h.api.ActivateModel(ctx, draft)
	if err != nil || !out.Activated {
		t.Fatalf("ActivateModel = %+v, %v", out, err)
	}
	if _, err := h.api.UpdateModelOptions(ctx, UpdateModelOptionsRequest{ConnectionID: out.Connection.ID, Label: "Local", StreamEnabled: false}); err != nil {
		t.Fatal(err)
	}
	if n := len(server.chatPosts()); n != 1 {
		t.Fatalf("activation and options sent %d more chat requests", n-1)
	}
}

// The settings test prompt is sent once, also when the server answers 500: the approval
// dialog names one request, so no retry follows it.
func TestModelTestPromptIsSentOnce(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	var mu sync.Mutex
	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions" {
			mu.Lock()
			posts++
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"qwen-test"}]}`))
	}))
	t.Cleanup(srv.Close)
	_, err := h.api.TestModelDraft(ctx, ModelDraftRequest{Preset: "llama-server", BaseURL: srv.URL + "/v1", ModelID: "qwen-test"})
	mu.Lock()
	defer mu.Unlock()
	if apiCode(err) != "provider_error" || posts != 1 {
		t.Fatalf("test prompt against a 500: err %v, %d requests; want provider_error after one request", err, posts)
	}
}

// writeNativeSSE streams text, then one native call per name/args pair, then finish.
func writeNativeSSE(w http.ResponseWriter, text, finish string, calls ...[2]string) {
	w.Header().Set("Content-Type", "text/event-stream")
	if text != "" {
		payload, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": text}}}})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
	}
	for i, c := range calls {
		call := map[string]any{"index": i, "id": fmt.Sprintf("c%d", i), "type": "function", "function": map[string]string{"name": c[0], "arguments": c[1]}}
		payload, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{call}}}}})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
	}
	_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", finish)
}

// activateNativeLlama activates a llama-server connection without JSON fallback mode, so it
// uses the local_native profile.
func activateNativeLlama(t *testing.T, h *testHarness, llama *fakeLlama) ModelConnectionView {
	t.Helper()
	streamOn := true
	return activateDraft(t, h, ModelDraftRequest{Preset: "llama-server", BaseURL: llama.srv.URL + "/v1", ModelID: "qwen-test", StreamEnabled: &streamOn, SetDefault: true})
}

// SendChat gives the turn the profile's per-step cap: local_native runs four calls of a step
// and answers the fifth with too_many_calls, and the turn goes on.
func TestSendChatCapsTheCallsOfAStep(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	var mu sync.Mutex
	n := 0
	llama := newFakeLlama(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		mu.Lock()
		n++
		first := n == 1
		mu.Unlock()
		if first {
			writeNativeSSE(w, "", "tool_calls", [2]string{"u1", "{}"}, [2]string{"u2", "{}"}, [2]string{"u3", "{}"}, [2]string{"u4", "{}"}, [2]string{"u5", "{}"})
			return
		}
		writeNativeSSE(w, "Done.", "stop")
	})
	activateNativeLlama(t, h, llama)
	conv := newConversation(t, h)
	done := sendAndWait(t, h, conv, "hi", "r1")
	if done.State != "answered" || done.Text != "Done." {
		t.Fatalf("chat.done = %+v", done)
	}
	steps, err := h.store.ListTurnSteps(ctx, turnsOf(t, h.store, conv)[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	var codes []string
	for _, st := range steps {
		if st.Kind == store.StepTool {
			codes = append(codes, st.Tool+":"+st.Code)
		}
	}
	want := []string{"u1:unknown_tool", "u2:unknown_tool", "u3:unknown_tool", "u4:unknown_tool", "u5:" + turn.CodeTooManyCalls}
	if strings.Join(codes, ",") != strings.Join(want, ",") {
		t.Fatalf("tool results %v, want %v", codes, want)
	}
}

// A call that the output limit cut, end to end: the adapter returns it with null args, the
// engine answers invalid_arguments, the turn goes on, and the cut text is stored nowhere.
func TestTruncatedCallIsAnsweredWithInvalidArguments(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	activateFixtureRPC(t, h, fixtureNode(t))
	const canary = "cut-canary-0417"
	var mu sync.Mutex
	n := 0
	llama := newFakeLlama(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		mu.Lock()
		n++
		first := n == 1
		mu.Unlock()
		if first {
			writeNativeSSE(w, "Checking. ", "length", [2]string{chainBalanceTool, `{"account":"[MY_WALLET]","note":"` + canary})
			return
		}
		writeNativeSSE(w, "I could not read it.", "stop")
	})
	activateNativeLlama(t, h, llama)
	conv := newConversation(t, h)
	done := sendAndWait(t, h, conv, "What is my balance?", "r1")
	if done.State != "answered" || !strings.HasSuffix(done.Text, "I could not read it.") {
		t.Fatalf("chat.done = %+v", done)
	}
	reqs := llama.requests()
	if len(reqs) != 2 || !strings.Contains(reqs[1], turn.CodeInvalidArguments) || strings.Contains(reqs[1], canary) {
		t.Fatalf("model requests %d; second = %s", len(reqs), reqs[len(reqs)-1])
	}
	steps, err := h.store.ListTurnSteps(ctx, turnsOf(t, h.store, conv)[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	var tool *store.TurnStep
	for i := range steps {
		if steps[i].Kind == store.StepTool {
			tool = &steps[i]
		}
	}
	if tool == nil || tool.Tool != chainBalanceTool || tool.ArgsJSON != "null" || tool.Code != turn.CodeInvalidArguments {
		t.Fatalf("tool step = %+v", tool)
	}
	assertSQLiteFilesFreeOf(t, filepath.Dir(h.store.DBPath()), canary)
}
