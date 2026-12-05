package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// chatRequest is the part of a Chat Completions request that the scripted model reads.
type chatRequest struct {
	Model    string `json:"model"`
	Stream   bool   `json:"stream"`
	Messages []struct {
		Role       string `json:"role"`
		Content    string `json:"content"`
		ToolCallID string `json:"tool_call_id"`
	} `json:"messages"`
	Tools []struct {
		Function struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"function"`
	} `json:"tools"`
}

// system is the system message of the request.
func (r chatRequest) system() string {
	if len(r.Messages) > 0 && r.Messages[0].Role == "system" {
		return r.Messages[0].Content
	}
	return ""
}

// afterTool reports whether the last message is a tool result.
func (r chatRequest) afterTool() bool {
	return len(r.Messages) > 0 && r.Messages[len(r.Messages)-1].Role == "tool"
}

func (r chatRequest) description(tool string) string {
	for _, t := range r.Tools {
		if t.Function.Name == tool {
			return t.Function.Description
		}
	}
	return ""
}

// chatReply is one scripted answer: text, calls, or both. A status other than zero is an
// HTTP error instead, and hold, when set, delays the answer until it closes or the client
// goes away.
type chatReply struct {
	text   string
	calls  [][2]string // tool name and arguments
	status int
	hold   chan struct{}
}

// modelServer is a loopback HTTP server that speaks the Chat Completions wire, streamed
// and not, with scripted replies. It counts the connections it accepts, so a test can show
// that a refused fork dialed nothing.
type modelServer struct {
	srv   *httptest.Server
	reply func(chatRequest) chatReply

	mu    sync.Mutex
	conns int
	reqs  []chatRequest
	auth  []string
}

func newModelServer(t *testing.T, reply func(chatRequest) chatReply) *modelServer {
	t.Helper()
	m := &modelServer{reply: reply}
	m.srv = httptest.NewUnstartedServer(http.HandlerFunc(m.serve))
	m.srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			m.mu.Lock()
			m.conns++
			m.mu.Unlock()
		}
	}
	m.srv.Start()
	t.Cleanup(m.srv.Close)
	return m
}

// endpoint is the base URL of the server, as the fork's --endpoint takes it.
func (m *modelServer) endpoint() string { return m.srv.URL + "/v1" }

func (m *modelServer) seen() (conns int, reqs []chatRequest, auth []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.conns, append([]chatRequest(nil), m.reqs...), append([]string(nil), m.auth...)
}

func (m *modelServer) serve(w http.ResponseWriter, r *http.Request) {
	var req chatRequest
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	m.reqs = append(m.reqs, req)
	m.auth = append(m.auth, r.Header.Get("Authorization"))
	m.mu.Unlock()
	rep := m.reply(req)
	if rep.hold != nil {
		select {
		case <-rep.hold:
		case <-r.Context().Done():
			return
		}
	}
	if rep.status != 0 {
		http.Error(w, "scripted failure", rep.status)
		return
	}
	finish := "stop"
	if len(rep.calls) > 0 {
		finish = "tool_calls"
	}
	usage := map[string]int{"prompt_tokens": 40 + 10*len(req.Messages), "completion_tokens": 7}
	if !req.Stream {
		var calls []any
		for i, c := range rep.calls {
			calls = append(calls, map[string]any{"id": fmt.Sprintf("srv_%d", i), "type": "function", "function": map[string]any{"name": c[0], "arguments": c[1]}})
		}
		msg := map[string]any{"role": "assistant", "content": rep.text}
		if len(calls) > 0 {
			msg["tool_calls"] = calls
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}}, "usage": usage})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	var b strings.Builder
	event := func(v any) {
		payload, _ := json.Marshal(v)
		fmt.Fprintf(&b, "data: %s\n\n", payload)
	}
	if rep.text != "" {
		event(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": rep.text}}}})
	}
	for i, c := range rep.calls {
		call := map[string]any{"index": i, "id": fmt.Sprintf("srv_%d", i), "type": "function", "function": map[string]any{"name": c[0], "arguments": c[1]}}
		event(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{call}}}}})
	}
	event(map[string]any{"choices": []any{}, "usage": usage})
	event(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}}})
	b.WriteString("data: [DONE]\n\n")
	_, _ = w.Write([]byte(b.String()))
}
