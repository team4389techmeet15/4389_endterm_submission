//go:build live

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/app"
)

// liveShell is a headless shell: real data dir, auto-approved prompts, recorded notices.
type liveShell struct {
	dir string

	mu       sync.Mutex
	confirms []app.ConfirmRequest
	notices  []app.Notice
	deltas   map[string]int
	done     chan app.ChatDoneNotice
}

func newLiveShell(dir string) *liveShell {
	return &liveShell{dir: dir, deltas: map[string]int{}, done: make(chan app.ChatDoneNotice, 8)}
}

func (s *liveShell) DataDir() (string, error) { return s.dir, nil }
func (s *liveShell) Platform() string         { return "darwin" }
func (s *liveShell) AppVersion() string       { return "live-test" }
func (s *liveShell) Confirm(_ context.Context, req app.ConfirmRequest) (bool, error) {
	s.mu.Lock()
	s.confirms = append(s.confirms, req)
	s.mu.Unlock()
	return true, nil
}
func (s *liveShell) ReadSecret(context.Context, app.SecretPromptRequest) ([]byte, bool, error) {
	return nil, false, nil
}
func (s *liveShell) ListBrowsers(context.Context) ([]app.BrowserInfo, error) { return nil, nil }
func (s *liveShell) OpenExternalURL(context.Context, string) error           { return nil }
func (s *liveShell) OpenBridgeURL(context.Context, string, string) error     { return nil }
func (s *liveShell) Notify(n app.Notice) {
	s.mu.Lock()
	s.notices = append(s.notices, n)
	if d, ok := n.Payload.(app.ChatDeltaNotice); ok {
		s.deltas[d.TurnID]++
	}
	s.mu.Unlock()
	if d, ok := n.Payload.(app.ChatDoneNotice); ok {
		s.done <- d
	}
}

func (s *liveShell) waitDone(t *testing.T) app.ChatDoneNotice {
	t.Helper()
	select {
	case d := <-s.done:
		return d
	case <-time.After(2 * time.Minute):
		t.Fatal("timed out waiting for chat.done")
		return app.ChatDoneNotice{}
	}
}

func (s *liveShell) waitDeltas(t *testing.T, turnID string, n int) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		got := s.deltas[turnID]
		s.mu.Unlock()
		if got >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("turn %s: fewer than %d deltas", turnID, n)
}

// TestLiveLocalChatPath drives the real service wiring against a running llama-server:
// configure, send, stream, stop, quit, relaunch, history intact, send again.
// Run: AL_LIVE_LLAMA_URL=http://127.0.0.1:8080/v1 go test -tags live -run TestLiveLocalChatPath -v ./cmd/desktop
func TestLiveLocalChatPath(t *testing.T) {
	baseURL := os.Getenv("AL_LIVE_LLAMA_URL")
	if baseURL == "" {
		t.Skip("set AL_LIVE_LLAMA_URL to a running llama-server /v1 URL")
	}
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	shell := newLiveShell(dir)

	lifetime, end := context.WithCancel(ctx)
	svc := openServices(lifetime, shell)
	api := svc.api

	probe, err := api.ProbeModelDraft(ctx, app.ModelDraftRequest{Preset: "llama-server", BaseURL: baseURL})
	if err != nil || !probe.OK || len(probe.DiscoveredModels) == 0 {
		t.Fatalf("probe: %+v %v", probe, err)
	}
	modelID := probe.DiscoveredModels[0]
	if home, _ := os.UserHomeDir(); home != "" && strings.Contains(strings.Join(probe.DiscoveredModels, " "), home) {
		t.Fatal("discovered model IDs contain the home directory")
	}
	t.Logf("probe: origin=%s models=%v status=%q", probe.SafeOrigin, probe.DiscoveredModels, probe.SafeStatus)

	draft := app.ModelDraftRequest{Preset: "llama-server", BaseURL: baseURL, ModelID: modelID, DraftID: probe.DraftID}
	test, err := api.TestModelDraft(ctx, draft)
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	draft.DraftID, draft.Revision = test.DraftID, test.Revision
	act, err := api.ActivateModel(ctx, draft)
	if err != nil || !act.Activated {
		t.Fatalf("activate: %+v %v", act, err)
	}
	t.Logf("activated: %s · %s streamEnabled=%v default=%v", act.Connection.SafeOrigin, act.Connection.ModelID, act.Connection.StreamEnabled, act.Connection.IsDefault)

	conv, err := api.CreateConversation(ctx, app.CreateConversationRequest{Name: "Live path"})
	if err != nil {
		t.Fatal(err)
	}
	convID := conv.Conversation.ID

	first, err := api.SendChat(ctx, app.SendChatRequest{ConversationID: convID, Text: "Count from 1 to 5, separated by commas.", RequestID: "req-1"})
	if err != nil {
		t.Fatalf("send 1: %v", err)
	}
	done := shell.waitDone(t)
	shell.mu.Lock()
	deltas1 := shell.deltas[first.TurnID]
	shell.mu.Unlock()
	if done.Status != "complete" || deltas1 < 1 {
		t.Fatalf("turn 1: %+v deltas=%d (want complete with delta)", done, deltas1)
	}
	t.Logf("turn 1: status=%s delta notices=%d", done.Status, deltas1)

	second, err := api.SendChat(ctx, app.SendChatRequest{ConversationID: convID, Text: "Write a 400 word essay about the history of bridges.", RequestID: "req-2"})
	if err != nil {
		t.Fatalf("send 2: %v", err)
	}
	shell.waitDeltas(t, second.TurnID, 3)
	stop, err := api.StopChat(ctx, app.StopChatRequest{ConversationID: convID})
	if err != nil || !stop.Stopped {
		t.Fatalf("stop: %+v %v", stop, err)
	}
	done = shell.waitDone(t)
	if done.Status != "stopped" || done.ErrorCode != "" {
		t.Fatalf("turn 2 after Stop: %+v", done)
	}
	t.Logf("turn 2: status=%s after Stop", done.Status)

	// Quit.
	end()
	svc.close()

	// Relaunch on the same data directory.
	shell2 := newLiveShell(dir)
	lifetime2, end2 := context.WithCancel(ctx)
	defer end2()
	svc2 := openServices(lifetime2, shell2)
	defer svc2.close()
	list, err := svc2.api.ListConversations(ctx, app.ListConversationsRequest{})
	if err != nil || len(list.Conversations) != 1 || list.Conversations[0].ID != convID {
		t.Fatalf("after relaunch: %+v %v", list, err)
	}
	got, err := svc2.api.GetConversation(ctx, app.GetConversationRequest{ConversationID: convID})
	if err != nil {
		t.Fatal(err)
	}
	var shape []string
	for _, m := range got.Messages {
		shape = append(shape, m.Role+":"+m.Status)
		if strings.TrimSpace(m.Text) == "" {
			t.Fatalf("empty %s message %d after relaunch", m.Role, m.Seq)
		}
	}
	if strings.Join(shape, ",") != "user:complete,assistant:complete,user:complete,assistant:stopped" {
		t.Fatalf("history after relaunch = %v", shape)
	}
	t.Logf("after relaunch: %d conversation, messages %v, destination %q", len(list.Conversations), shape, got.Conversation.DestinationLabel)
	t.Logf("turn 1 reply: %q", got.Messages[1].Text)

	third, err := svc2.api.SendChat(ctx, app.SendChatRequest{ConversationID: convID, Text: "Say done.", RequestID: "req-3"})
	if err != nil {
		t.Fatalf("send after relaunch: %v", err)
	}
	if d := shell2.waitDone(t); d.Status != "complete" || d.TurnID != third.TurnID {
		t.Fatalf("turn 3: %+v", d)
	}
	t.Logf("turn 3 after relaunch: complete")

	// Nothing the WebView can read may contain the home directory.
	home, _ := os.UserHomeDir()
	settings, _ := svc2.api.GetSettings(ctx, app.GetSettingsRequest{})
	list2, _ := svc2.api.ListConversations(ctx, app.ListConversationsRequest{})
	conv2, _ := svc2.api.GetConversation(ctx, app.GetConversationRequest{ConversationID: convID})
	for name, v := range map[string]any{"settings": settings, "conversations": list2, "conversation": conv2} {
		raw, _ := json.Marshal(v)
		if home != "" && strings.Contains(string(raw), home) {
			t.Fatalf("%s view contains the home directory", name)
		}
	}
}
