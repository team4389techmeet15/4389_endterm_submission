package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/model"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// fakeLlama is a loopback llama-server stand-in that records every chat request body.
type fakeLlama struct {
	srv     *httptest.Server
	mu      sync.Mutex
	bodies  []string
	reply   func(w http.ResponseWriter, r *http.Request, body string)
	arrived chan string

	inFlight, peak, tests atomic.Int32
}

func newFakeLlama(t *testing.T, reply func(w http.ResponseWriter, r *http.Request, body string)) *fakeLlama {
	t.Helper()
	f := &fakeLlama{reply: reply, arrived: make(chan string, 4*(turn.DefaultMaxModelSteps+1))}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen-test"}]}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		n := f.inFlight.Add(1)
		defer f.inFlight.Add(-1)
		for {
			old := f.peak.Load()
			if n <= old || f.peak.CompareAndSwap(old, n) {
				break
			}
		}
		if !strings.Contains(body, `"stream":true`) {
			// The activation test prompt is the only non-streaming request here.
			f.tests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"OK"}}]}`))
			return
		}
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		f.mu.Unlock()
		f.arrived <- body
		f.reply(w, r, body)
	}))
	// Dropping client connections first ends handlers that wait on their request.
	t.Cleanup(func() {
		f.srv.CloseClientConnections()
		f.srv.Close()
	})
	return f
}

func (f *fakeLlama) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.bodies...)
}

func writeSSE(w http.ResponseWriter, chunks ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fl := w.(http.Flusher)
	for _, c := range chunks {
		payload, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": c}}}})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
		fl.Flush()
	}
	_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	fl.Flush()
}

func replyWith(chunks ...string) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, _ *http.Request, body string) {
		if len(chunks) > 0 && strings.Contains(body, `"response_format"`) && !strings.HasPrefix(strings.TrimSpace(chunks[0]), "{") {
			wrapped := make([]string, 0, len(chunks)+2)
			wrapped = append(wrapped, `{"tool":"reply","args":{"text":"`)
			for _, c := range chunks {
				b, _ := json.Marshal(c)
				wrapped = append(wrapped, string(b[1:len(b)-1]))
			}
			wrapped = append(wrapped, `"}}`)
			writeSSE(w, wrapped...)
			return
		}
		writeSSE(w, chunks...)
	}
}

// chatMessages decodes a recorded request body into role:content lines.
func chatMessages(t *testing.T, body string) []string {
	t.Helper()
	var req struct {
		Messages []struct{ Role, Content string } `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("request body is not JSON: %v", err)
	}
	out := make([]string, 0, len(req.Messages))
	for _, m := range req.Messages {
		out = append(out, m.Role+":"+m.Content)
	}
	return out
}

func sendAndWait(t *testing.T, h *testHarness, convID, text, reqID string) ChatDoneNotice {
	t.Helper()
	if _, err := h.api.SendChat(context.Background(), SendChatRequest{ConversationID: convID, Text: text, RequestID: reqID}); err != nil {
		t.Fatalf("SendChat(%q): %v", text, err)
	}
	return h.notifier.waitDone(t)
}

func newConversation(t *testing.T, h *testHarness) string {
	t.Helper()
	conv, err := h.api.CreateConversation(context.Background(), CreateConversationRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return conv.Conversation.ID
}

// waitNotice polls the recorded notices until match accepts one.
func waitNotice(t *testing.T, n *recordingNotifier, match func(Notice) bool) Notice {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		n.mu.Lock()
		for _, item := range n.notices {
			if match(item) {
				n.mu.Unlock()
				return item
			}
		}
		n.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for a notice")
	return Notice{}
}

func turnsOf(t *testing.T, st *store.Store, convID string) []store.TurnRecord {
	t.Helper()
	turns, err := st.ListTurns(context.Background(), convID)
	if err != nil {
		t.Fatal(err)
	}
	return turns
}

func TestPlainChatRunsThroughTheTurnEngine(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	llama := newFakeLlama(t, replyWith("Gas is ", "the fee you pay."))
	activateLoopbackModel(t, h, llama.srv)
	convID := newConversation(t, h)

	done := sendAndWait(t, h, convID, "What is gas?", "r1")
	if done.Status != "complete" || done.State != "answered" || done.Text != "Gas is the fee you pay." || done.HistoryWriteFailed {
		t.Fatalf("chat.done = %+v", done)
	}
	reqs := llama.requests()
	if len(reqs) != 1 {
		t.Fatalf("%d model requests, want 1", len(reqs))
	}
	msgs := chatMessages(t, reqs[0])
	env := turnsOf(t, h.store, convID)[0].Environment
	if len(msgs) != 2 || !strings.HasPrefix(msgs[0], "system:"+turn.SystemPrompt()) || msgs[1] != "user:What is gas?\n\n"+env || !strings.HasPrefix(env, "[Environment]\n") {
		t.Fatalf("request messages:\n%s", strings.Join(msgs, "\n"))
	}
	waitNotice(t, h.notifier, func(n Notice) bool {
		s, ok := n.Payload.(ChatStepNotice)
		return ok && n.Kind == "chat.step" && s.ConversationID == convID && s.TurnID == done.TurnID && s.Kind == turn.NoticeModel && s.Label != ""
	})
	if h.notifier.allDeltas() != "Gas is the fee you pay." {
		t.Fatalf("deltas = %q", h.notifier.allDeltas())
	}

	turns := turnsOf(t, h.store, convID)
	if len(turns) != 1 {
		t.Fatalf("turns = %+v", turns)
	}
	r := turns[0]
	conv, _ := h.store.GetConversation(ctx, convID)
	scope := toolScope{api: h.api, screened: "What is gas?"}
	catalog, err := scope.catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// activateLoopbackModel turns JSON fallback mode on, so the hash covers that wire.
	wantHash, err := turn.ConfigHash(turn.SystemPrompt(), catalog, string(model.WireJSONFallback), conv.DestinationFingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if r.ID != done.TurnID || r.State != store.TurnAnswered || r.ScreenedUserText != "What is gas?" || r.TurnSeq != 1 ||
		r.AssistantText != done.Text || r.ModelCalls != 1 || r.ConfigHash != wantHash {
		t.Fatalf("turn row = %+v (want hash %s)", r, wantHash)
	}
	steps, err := h.store.ListTurnSteps(ctx, r.ID)
	if err != nil || len(steps) != 1 || steps[0].Kind != store.StepModel || steps[0].Outcome != "reply" || steps[0].EndedMs == 0 {
		t.Fatalf("steps = %+v, %v", steps, err)
	}

	// The next turn replays this one as its user message, as sent, plus final text.
	sendAndWait(t, h, convID, "And the limit?", "r2")
	got := strings.Join(chatMessages(t, llama.requests()[1])[1:], "\n")
	if want := "user:What is gas?\n\n" + env + "\nassistant:Gas is the fee you pay.\nuser:And the limit?\n\n" + turnsOf(t, h.store, convID)[1].Environment; got != want {
		t.Fatalf("second request:\n%s\nwant:\n%s", got, want)
	}
}

func TestStopChatStopsTheTurn(t *testing.T) {
	h := newTestHarness(t)
	proceed := make(chan struct{})
	// Long enough that the stream redactor's hold-back cannot keep all of it.
	partial := strings.Repeat("Half an answer. ", 64)
	llama := newFakeLlama(t, func(w http.ResponseWriter, r *http.Request, body string) {
		<-proceed
		w.Header().Set("Content-Type", "text/event-stream")
		chunk := partial
		if strings.Contains(body, `"response_format"`) {
			b, _ := json.Marshal(partial)
			chunk = `{"tool":"reply","args":{"text":"` + string(b[1:len(b)-1])
		}
		payload, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": chunk}}}})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	activateLoopbackModel(t, h, llama.srv)
	convID := newConversation(t, h)
	if _, err := h.api.SendChat(context.Background(), SendChatRequest{ConversationID: convID, Text: "Explain gas", RequestID: "r1"}); err != nil {
		t.Fatal(err)
	}
	<-llama.arrived
	// The harness clock stands still; move it past the delta coalescing window so the
	// streamed text is flushed as soon as it arrives.
	h.advance(time.Second)
	close(proceed)
	waitNotice(t, h.notifier, func(n Notice) bool { return n.Kind == "chat.delta" })
	if res, err := h.api.StopChat(context.Background(), StopChatRequest{ConversationID: convID}); err != nil || !res.Stopped {
		t.Fatalf("StopChat = %+v, %v", res, err)
	}
	done := h.notifier.waitDone(t)
	if done.Status != "stopped" || done.State != "stopped" || done.Text != partial {
		t.Fatalf("chat.done = %+v", done)
	}
	if r := turnsOf(t, h.store, convID)[0]; r.State != store.TurnStopped || r.AssistantText != partial || r.AssistantStatus != store.StatusStopped {
		t.Fatalf("turn row = %+v", r)
	}
}

func TestProviderErrorFailsTheTurn(t *testing.T) {
	h := newTestHarness(t)
	llama := newFakeLlama(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	activateLoopbackModel(t, h, llama.srv)
	convID := newConversation(t, h)
	done := sendAndWait(t, h, convID, "hi", "r1")
	if done.Status != "error" || done.State != "failed" || done.ErrorCode != "provider_error" || done.Text != "" {
		t.Fatalf("chat.done = %+v", done)
	}
	r := turnsOf(t, h.store, convID)[0]
	steps, _ := h.store.ListTurnSteps(context.Background(), r.ID)
	if r.State != store.TurnFailed || r.OutcomeCode != "provider_error" || len(steps) != 1 || steps[0].Outcome != "error" || steps[0].Code != "provider_error" {
		t.Fatalf("turn row = %+v, steps %+v", r, steps)
	}
}

// A crash between a step's start and its end leaves the turn running on disk. A copy of the
// database taken at that moment is what a restart finds: the sweep marks the turn
// interrupted, and the next turn does not replay its unscreened partial text.
func TestCrashMidStepReopensInterrupted(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	proceed, release := make(chan struct{}), make(chan struct{})
	// Long enough that the stream redactor's hold-back cannot keep all of it.
	partial := "See 0x71C7656EC7ab88b098defB751B7401B5f6d8976F. " + strings.Repeat("More words follow. ", 64)
	var calls atomic.Int32
	llama := newFakeLlama(t, func(w http.ResponseWriter, r *http.Request, body string) {
		if calls.Add(1) > 1 {
			replyWith("after restart")(w, r, body)
			return
		}
		<-proceed
		w.Header().Set("Content-Type", "text/event-stream")
		chunk := partial
		if strings.Contains(body, `"response_format"`) {
			b, _ := json.Marshal(partial)
			chunk = `{"tool":"reply","args":{"text":"` + string(b[1:len(b)-1])
		}
		payload, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": chunk}}}})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	activateLoopbackModel(t, h, llama.srv)
	convID := newConversation(t, h)
	if _, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: convID, Text: "question lost in a crash", RequestID: "r1"}); err != nil {
		t.Fatal(err)
	}
	<-llama.arrived
	// Past the 250 ms persistence interval, so the streamed text is saved as it arrives.
	h.advance(time.Second)
	close(proceed)
	deadline := time.Now().Add(5 * time.Second)
	for {
		msgs, _ := h.store.ListMessages(ctx, convID)
		if len(msgs) == 2 && strings.HasPrefix(msgs[1].Text, "See [EXT_ADDR_1]. More words") && msgs[1].Status == store.StatusStreaming {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the streamed text was never saved")
		}
		time.Sleep(5 * time.Millisecond)
	}

	srcDir := filepath.Dir(h.store.DBPath())
	crashDir := filepath.Join(t.TempDir(), "crash")
	if err := os.Mkdir(crashDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// The -shm index is left behind, as SQLite rebuilds it from the WAL on open.
	for _, name := range []string{"state.db", "state.db-wal"} {
		b, err := os.ReadFile(filepath.Join(srcDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(crashDir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := store.Open(ctx, crashDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	turns := turnsOf(t, reopened, convID)
	if len(turns) != 1 || turns[0].State != store.TurnInterrupted || turns[0].AssistantStatus != store.StatusInterrupted || !strings.HasPrefix(turns[0].AssistantText, "See [EXT_ADDR_1]. More words") {
		t.Fatalf("turns after restart = %+v", turns)
	}
	// The partial text was screened before it was saved, so the crash left no raw address.
	if strings.Contains(strings.ToLower(turns[0].AssistantText), "71c7656ec7ab88b098defb751b7401b5f6d8976f") {
		t.Fatalf("crash-recovered message holds a raw address: %q", turns[0].AssistantText)
	}
	steps, err := reopened.ListTurnSteps(ctx, turns[0].ID)
	if err != nil || len(steps) != 1 || steps[0].Kind != store.StepModel || steps[0].EndedMs != 0 || steps[0].Outcome != "" {
		t.Fatalf("steps after restart = %+v, %v; want the started model step, unfinished", steps, err)
	}

	restarted := New(Dependencies{Store: reopened, Secrets: h.secrets, Notifier: h.notifier, InputGuard: h.guard, Clock: h.clock})
	t.Cleanup(func() { ShutdownAPI(restarted) })
	close(release)
	h.notifier.waitDone(t)
	if _, err := restarted.SendChat(ctx, SendChatRequest{ConversationID: convID, Text: "trying again", RequestID: "r2"}); err != nil {
		t.Fatal(err)
	}
	h.notifier.waitDone(t)
	reqs := llama.requests()
	// The interrupted text was never screened as a whole reply, so the turn replays its user
	// message and the fixed interrupted line instead.
	turns = turnsOf(t, reopened, convID)
	want := "user:question lost in a crash\n\n" + turns[0].Environment + "\nassistant:" + turn.EndedInterrupted +
		"\nuser:trying again\n\n" + turns[1].Environment
	if got := strings.Join(chatMessages(t, reqs[len(reqs)-1])[1:], "\n"); got != want {
		t.Fatalf("request after restart:\n%s\nwant:\n%s", got, want)
	}
}

func TestTaintedEarlierReplyReplaysMasked(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	llama := newFakeLlama(t, replyWith("Noted."))
	activateLoopbackModel(t, h, llama.srv)
	convID := newConversation(t, h)

	// A turn whose reply external content shaped, as the web tools of a later slice record it.
	st, _ := h.store.GetSettings(ctx)
	mc, _ := h.store.GetModelConnection(ctx, st.DefaultModelID)
	if _, _, err := h.store.StartTurn(ctx, store.TurnStart{
		ConversationID: convID,
		Bind:           &store.ConversationBinding{ConnectionID: mc.ID, Fingerprint: computeDestinationFingerprint(mc.Adapter, mc.BaseURL, mc.ModelID), Label: "Local"},
		User:           store.Message{Role: store.RoleUser, TurnID: "turn-web", Text: "Read https://example.org", Status: store.StatusComplete, CreatedAtMs: 1, UpdatedAtMs: 1},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: "turn-web", Status: store.StatusStreaming, CreatedAtMs: 1, UpdatedAtMs: 1},
		Turn:           &store.NewTurn{ConfigHash: "h", ScreenedUserText: "Read [URL_1]"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.FinishTurn(ctx, store.TurnFinish{TurnID: "turn-web", Text: "The page says to pay [EXT_ADDR_1] from [MY_WALLET].", Status: store.StatusComplete, State: store.TurnAnswered, Tainted: true, NowMs: 2}); err != nil {
		t.Fatal(err)
	}

	sendAndWait(t, h, convID, "Should I?", "r1")
	body := llama.requests()[0]
	got := strings.Join(chatMessages(t, body)[1:], "\n")
	if want := "user:Read [URL_1]\nassistant:The page says to pay [external] from [external].\nuser:Should I?\n\n" + turnsOf(t, h.store, convID)[1].Environment; got != want {
		t.Fatalf("replayed:\n%s\nwant:\n%s", got, want)
	}
}

func TestSecondConversationWaitsForTheLocalModel(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	release := make(chan struct{})
	llama := newFakeLlama(t, func(w http.ResponseWriter, r *http.Request, body string) {
		if strings.Contains(body, "first conversation") {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		replyWith("done")(w, r, body)
	})
	activateLoopbackModel(t, h, llama.srv)
	c1, c2, c3 := newConversation(t, h), newConversation(t, h), newConversation(t, h)

	if _, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: c1, Text: "first conversation", RequestID: "r1"}); err != nil {
		t.Fatal(err)
	}
	<-llama.arrived
	isWaiting := func(conv string) func(Notice) bool {
		return func(n Notice) bool {
			s, ok := n.Payload.(ChatStepNotice)
			return ok && s.ConversationID == conv && s.Kind == turn.NoticeWaiting && s.Label != ""
		}
	}
	if _, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: c2, Text: "second conversation", RequestID: "r2"}); err != nil {
		t.Fatal(err)
	}
	waitNotice(t, h.notifier, isWaiting(c2))

	// A turn stopped while it waits ends without a model request.
	if _, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: c3, Text: "third conversation", RequestID: "r3"}); err != nil {
		t.Fatal(err)
	}
	waitNotice(t, h.notifier, isWaiting(c3))
	if _, err := h.api.StopChat(ctx, StopChatRequest{ConversationID: c3}); err != nil {
		t.Fatal(err)
	}
	if d := h.notifier.waitDone(t); d.ConversationID != c3 || d.Status != "stopped" || d.State != "stopped" {
		t.Fatalf("stopped waiting turn = %+v", d)
	}
	if n := len(llama.requests()); n != 1 {
		t.Fatalf("%d requests reached the local model while it was busy", n)
	}

	close(release)
	byConv := map[string]ChatDoneNotice{}
	for range 2 {
		d := h.notifier.waitDone(t)
		byConv[d.ConversationID] = d
	}
	if byConv[c1].State != "answered" || byConv[c2].State != "answered" {
		t.Fatalf("done = %+v", byConv)
	}
	if llama.peak.Load() != 1 {
		t.Fatalf("%d requests were in flight at once", llama.peak.Load())
	}
	for _, body := range llama.requests() {
		if strings.Contains(body, "third conversation") {
			t.Fatal("the stopped turn reached the model")
		}
	}
}

func TestAddressReachesTheModelOnlyAsAHandle(t *testing.T) {
	ctx := context.Background()
	h, _ := newRealGuardFixture(t)
	llama := newFakeLlama(t, replyWith("Sure."))
	activateLoopbackModel(t, h, llama.srv)
	wallet := "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: wallet}); err != nil {
		t.Fatal(err)
	}
	convID := newConversation(t, h)
	text := "Move 0.1 ETH from " + wallet + " to 0x71C7656EC7ab88b098defB751B7401B5f6d8976F"
	if done := sendAndWait(t, h, convID, text, "r1"); done.State != "answered" {
		t.Fatalf("chat.done = %+v", done)
	}
	body := llama.requests()[0]
	for _, literal := range []string{"5aaeb6053f3e94c9b9a09f33669435e7ef1beaed", "71c7656ec7ab88b098defb751b7401b5f6d8976f"} {
		if strings.Contains(strings.ToLower(body), literal) {
			t.Fatalf("model request carries an address literal: %s", body)
		}
	}
	const screened = "Move 0.1 ETH from [MY_WALLET] to [ADDR_2]"
	if msgs := chatMessages(t, body); !strings.HasPrefix(msgs[len(msgs)-1], "user:"+screened+"\n\n[Environment]\n") {
		t.Fatalf("model request lacks the screened text %q: %s", screened, body)
	}
	if r := turnsOf(t, h.store, convID)[0]; r.ScreenedUserText != screened {
		t.Fatalf("screened text saved = %q", r.ScreenedUserText)
	}
	got, _ := h.api.GetConversation(ctx, GetConversationRequest{ConversationID: convID})
	if got.Messages[0].Text != text {
		t.Fatalf("the display keeps the user's own text: %q", got.Messages[0].Text)
	}
}

func TestSecretIsBlockedBeforeAnyWrite(t *testing.T) {
	ctx := context.Background()
	// The harness's mock guard passes this text, so the turn screen is what blocks it.
	h := newTestHarness(t)
	llama := newFakeLlama(t, replyWith("never"))
	activateLoopbackModel(t, h, llama.srv)
	convID := newConversation(t, h)
	_, err := h.api.SendChat(ctx, SendChatRequest{
		ConversationID: convID,
		// Anvil's public test mnemonic, the only key material the repository allows.
		Text:      "my phrase is test test test test test test test test test test test junk and 0x71C7656EC7ab88b098defB751B7401B5f6d8976F",
		RequestID: "r1",
	})
	if apiCode(err) != "input_blocked" {
		t.Fatalf("SendChat with a recovery phrase: err=%v, want input_blocked", err)
	}
	if n := len(llama.requests()); n != 0 {
		t.Fatalf("%d requests reached the model", n)
	}
	got, err := h.api.GetConversation(ctx, GetConversationRequest{ConversationID: convID})
	if err != nil || len(got.Messages) != 0 || got.Conversation.Started {
		t.Fatalf("blocked send was saved: %+v, %v", got, err)
	}
	if turns := turnsOf(t, h.store, convID); len(turns) != 0 {
		t.Fatalf("blocked send left turns: %+v", turns)
	}
	if next, entries, err := h.store.LoadVaultEntries(ctx, convID); err != nil || len(entries) != 0 || next != 1 {
		t.Fatalf("blocked send minted handles: next=%d entries=%+v err=%v", next, entries, err)
	}
}

// A mixed-case address with a bad EIP-55 checksum stops the send with input_blocked and a
// plain message, not internal_error, before anything is saved or sent.
func TestBadAddressChecksumIsInputBlocked(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	llama := newFakeLlama(t, replyWith("never"))
	activateLoopbackModel(t, h, llama.srv)
	convID := newConversation(t, h)
	_, err := h.api.SendChat(ctx, SendChatRequest{
		ConversationID: convID,
		Text:           "Send 0.0001 ETH to 0x70997970C51812DC3a010C7d01b50e0d17dc79C8 on Anvil",
		RequestID:      "r1",
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "input_blocked" || !strings.Contains(apiErr.Message, "checksum") {
		t.Fatalf("SendChat with a bad checksum: err=%v, want input_blocked naming the checksum", err)
	}
	if n := len(llama.requests()); n != 0 {
		t.Fatalf("%d requests reached the model", n)
	}
	got, err := h.api.GetConversation(ctx, GetConversationRequest{ConversationID: convID})
	if err != nil || len(got.Messages) != 0 || got.Conversation.Started {
		t.Fatalf("blocked send was saved: %+v, %v", got, err)
	}
	if next, entries, err := h.store.LoadVaultEntries(ctx, convID); err != nil || len(entries) != 0 || next != 1 {
		t.Fatalf("blocked send minted handles: next=%d entries=%+v err=%v", next, entries, err)
	}
}

func TestIdempotentResendRunsOneTurn(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	llama := newFakeLlama(t, replyWith("Once."))
	activateLoopbackModel(t, h, llama.srv)
	convID := newConversation(t, h)
	first := sendAndWait(t, h, convID, "hello", "same-request")
	again, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: convID, Text: "hello", RequestID: "same-request"})
	if err != nil || !again.Deduplicated || again.TurnID != first.TurnID || again.AssistantMessage.Text != "Once." {
		t.Fatalf("resend = %+v, %v", again, err)
	}
	if turns := turnsOf(t, h.store, convID); len(turns) != 1 || len(llama.requests()) != 1 {
		t.Fatalf("%d turns and %d model requests, want 1 and 1", len(turns), len(llama.requests()))
	}
}

// Messages written before turns were recorded hold unscreened text: they stay on screen and
// never reach the model, while the turns that followed them replay.
func TestLegacyHistoryNeverReachesTheModel(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	llama := newFakeLlama(t, replyWith("Fine."))
	activateLoopbackModel(t, h, llama.srv)
	convID := newConversation(t, h)
	st, _ := h.store.GetSettings(ctx)
	mc, _ := h.store.GetModelConnection(ctx, st.DefaultModelID)
	if _, _, err := h.store.StartTurn(ctx, store.TurnStart{
		ConversationID: convID,
		Bind:           &store.ConversationBinding{ConnectionID: mc.ID, Fingerprint: computeDestinationFingerprint(mc.Adapter, mc.BaseURL, mc.ModelID), Label: "Local"},
		User:           store.Message{Role: store.RoleUser, TurnID: "turn-old", Text: "old question", Status: store.StatusComplete, CreatedAtMs: 1, UpdatedAtMs: 1},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: "turn-old", Text: "old answer at 0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", Status: store.StatusComplete, CreatedAtMs: 1, UpdatedAtMs: 1},
	}); err != nil {
		t.Fatal(err)
	}
	sendAndWait(t, h, convID, "new question", "r1")
	sendAndWait(t, h, convID, "newer question", "r2")
	turns := turnsOf(t, h.store, convID)
	got := strings.Join(chatMessages(t, llama.requests()[1])[1:], "\n")
	want := "user:new question\n\n" + turns[0].Environment + "\nassistant:Fine.\nuser:newer question\n\n" + turns[1].Environment
	if got != want {
		t.Fatalf("replayed:\n%s\nwant:\n%s", got, want)
	}
	for _, body := range llama.requests() {
		if strings.Contains(body, "old question") || strings.Contains(body, "old answer") || strings.Contains(strings.ToLower(body), "5aaeb6053f3e94c9b9a09f33669435e7ef1beaed") {
			t.Fatalf("legacy history reached the model: %s", body)
		}
	}
	shown, err := h.api.GetConversation(ctx, GetConversationRequest{ConversationID: convID})
	if err != nil || len(shown.Messages) != 6 || shown.Messages[0].Text != "old question" {
		t.Fatalf("legacy messages are no longer shown: %+v, %v", shown.Messages, err)
	}
}

func TestLocalModelKeyIsTheServerNotTheModel(t *testing.T) {
	for _, tc := range []struct{ a, b string }{
		{"http://127.0.0.1:8080/v1", "http://127.0.0.1:8080/api/v1"},
		{"http://127.0.0.1:8080/v1", "http://127.0.0.1:8080"},
		{"http://[::1]:11434/v1", "http://[::1]:11434"},
		{"http://127.0.0.1/v1", "http://127.0.0.1:80/v1"},
	} {
		if ka, kb := localModelKey(tc.a), localModelKey(tc.b); ka == "" || ka != kb {
			t.Errorf("%s and %s: keys %q and %q, want one server", tc.a, tc.b, ka, kb)
		}
	}
	for _, tc := range []struct{ a, b string }{
		{"http://127.0.0.1:8080/v1", "http://127.0.0.1:8081/v1"},
		{"http://127.0.0.1:8080/v1", "http://[::1]:8080/v1"},
	} {
		if localModelKey(tc.a) == localModelKey(tc.b) {
			t.Errorf("%s and %s share a key", tc.a, tc.b)
		}
	}
	for _, hosted := range []string{"https://openrouter.ai/api/v1", "https://api.openai.com/v1", "::bad"} {
		if k := localModelKey(hosted); k != "" {
			t.Errorf("%s: key %q, want none", hosted, k)
		}
	}
}

// Two connections to one loopback server (another preset and another model on the same
// port) share the one-request slot, and so does a settings completion test.
func TestTwoConnectionsToOneLocalServerShareTheSlot(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	release := make(chan struct{})
	llama := newFakeLlama(t, func(w http.ResponseWriter, r *http.Request, body string) {
		if strings.Contains(body, "first conversation") {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		replyWith("done")(w, r, body)
	})
	activateLoopbackModel(t, h, llama.srv)
	streamOn := true
	other := ModelDraftRequest{Preset: "llama-server", BaseURL: llama.srv.URL + "/v1", ModelID: "other-model", StreamEnabled: &streamOn}
	res, err := h.api.TestModelDraft(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	other.DraftID, other.Revision = res.DraftID, res.Revision
	activated, err := h.api.ActivateModel(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	c1, c2 := newConversation(t, h), newConversation(t, h)
	if _, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: c1, Text: "first conversation", RequestID: "r1"}); err != nil {
		t.Fatal(err)
	}
	<-llama.arrived
	if _, err := h.api.SetDefaultModel(ctx, SetDefaultModelRequest{ConnectionID: activated.Connection.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: c2, Text: "second conversation", RequestID: "r2"}); err != nil {
		t.Fatal(err)
	}
	waitNotice(t, h.notifier, func(n Notice) bool {
		s, ok := n.Payload.(ChatStepNotice)
		return ok && s.ConversationID == c2 && s.Kind == turn.NoticeWaiting
	})

	testsBefore := llama.tests.Load()
	tested := make(chan error, 1)
	go func() {
		_, err := h.api.TestModelDraft(ctx, ModelDraftRequest{Preset: "llama-server", BaseURL: llama.srv.URL + "/v1", ModelID: "third-model"})
		tested <- err
	}()
	select {
	case err := <-tested:
		t.Fatalf("the settings test finished while the local server was busy: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if n := len(llama.requests()); n != 1 || llama.tests.Load() != testsBefore {
		t.Fatalf("%d chat requests and %d test prompts reached the busy server", n, llama.tests.Load()-testsBefore)
	}

	close(release)
	for range 2 {
		if d := h.notifier.waitDone(t); d.State != "answered" {
			t.Fatalf("done = %+v", d)
		}
	}
	if err := <-tested; err != nil {
		t.Fatal(err)
	}
	if llama.peak.Load() != 1 {
		t.Fatalf("%d requests were in flight at once", llama.peak.Load())
	}
}

// A raw address the model streams is held until screened into [EXT_ADDR_N] before storage,
// and only then revealed to the user as a full unverified address (never raw fragments).
func TestStreamedAddressIsNeverShownRaw(t *testing.T) {
	h := newTestHarness(t)
	llama := newFakeLlama(t, replyWith("Your address is 0x71C7656E", "C7ab88b098defB751B7401B5f6d8976F and ", "that is all."))
	activateLoopbackModel(t, h, llama.srv)
	convID := newConversation(t, h)
	done := sendAndWait(t, h, convID, "What is my address?", "r1")
	const revealedAddr = "0x71C7656EC7ab88b098defB751B7401B5f6d8976F (not verified)"
	want := "Your address is " + revealedAddr + " and that is all."
	if done.Text != want || h.notifier.allDeltas() != want {
		t.Fatalf("done text %q, deltas %q, want %q", done.Text, h.notifier.allDeltas(), want)
	}
	msgs, err := h.store.ListMessages(t.Context(), convID)
	if err != nil {
		t.Fatal(err)
	}
	wantStored := "Your address is [EXT_ADDR_1] and that is all."
	if len(msgs) < 2 || msgs[len(msgs)-1].Text != wantStored {
		t.Fatalf("stored messages = %+v, want last text %q", msgs, wantStored)
	}
	h.notifier.mu.Lock()
	defer h.notifier.mu.Unlock()
	for _, n := range h.notifier.notices {
		if d, ok := n.Payload.(ChatDeltaNotice); ok && (strings.Contains(d.Delta, "0x") || strings.Contains(strings.ToLower(d.Delta), "c7ab88")) {
			if !strings.Contains(d.Delta, revealedAddr) {
				t.Fatalf("a delta carried a raw unscreened address fragment: %q", d.Delta)
			}
		}
	}
}

// The configured API key typed into the chat is blocked before anything is written.
func TestConfiguredKeyInChatIsBlocked(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	apiKey := "lk" + hex.EncodeToString(raw)
	llama := newFakeLlama(t, replyWith("never"))
	h.prompter.secretBytes = []byte(apiKey)
	capRes, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "model_api_key"})
	if err != nil {
		t.Fatal(err)
	}
	draft := ModelDraftRequest{Preset: "llama-server", BaseURL: llama.srv.URL + "/v1", ModelID: "qwen-test", AuthKind: "api_key", APIKeySecretDraftID: capRes.SecretDraftID, SetDefault: true}
	res, err := h.api.TestModelDraft(ctx, draft)
	if err != nil {
		t.Fatal(err)
	}
	draft.DraftID, draft.Revision = res.DraftID, res.Revision
	if _, err := h.api.ActivateModel(ctx, draft); err != nil {
		t.Fatal(err)
	}
	convID := newConversation(t, h)
	for _, text := range []string{"is my key " + apiKey + " right?", "KEY " + strings.ToUpper(apiKey)} {
		_, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: convID, Text: text})
		if apiCode(err) != "input_blocked" || strings.Contains(err.Error(), apiKey) {
			t.Fatalf("SendChat with the configured key: err=%v, want input_blocked without the key", err)
		}
	}
	if n := len(llama.requests()); n != 0 {
		t.Fatalf("%d requests reached the model", n)
	}
	got, _ := h.api.GetConversation(ctx, GetConversationRequest{ConversationID: convID})
	if len(got.Messages) != 0 || len(turnsOf(t, h.store, convID)) != 0 {
		t.Fatalf("blocked sends were saved: %+v", got.Messages)
	}
	if _, entries, err := h.store.LoadVaultEntries(ctx, convID); err != nil || len(entries) != 0 {
		t.Fatalf("blocked sends wrote the vault: %+v, %v", entries, err)
	}
	assertSQLiteFilesFreeOf(t, filepath.Dir(h.store.DBPath()), apiKey)
}

// A model that keeps calling a tool that is not in the list gets unknown_tool each time and
// ends at the step budget, with a last step that runs nothing.
func TestUnknownToolCallsEndAtTheBudget(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	llama := newFakeLlama(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"wallet_overview","arguments":"{}"}}]}}]}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"))
	})
	streamOn := true
	draft := ModelDraftRequest{Preset: "llama-server", BaseURL: llama.srv.URL + "/v1", ModelID: "qwen-test", StreamEnabled: &streamOn, SetDefault: true}
	res, err := h.api.TestModelDraft(ctx, draft)
	if err != nil {
		t.Fatal(err)
	}
	draft.DraftID, draft.Revision = res.DraftID, res.Revision
	if _, err := h.api.ActivateModel(ctx, draft); err != nil {
		t.Fatal(err)
	}
	h.api.prompter = nil
	convID := newConversation(t, h)
	done := sendAndWait(t, h, convID, "balance?", "r1")
	if done.State != "failed" || done.ErrorCode != turn.CodeBudget || done.Text != "" {
		t.Fatalf("chat.done = %+v", done)
	}
	r := turnsOf(t, h.store, convID)[0]
	steps, _ := h.store.ListTurnSteps(ctx, r.ID)
	if r.State != store.TurnFailed || r.ModelCalls != turn.DefaultMaxModelSteps+1 || len(steps) != 2*(turn.DefaultMaxModelSteps+1) {
		t.Fatalf("turn = %+v, %d steps", r, len(steps))
	}
	if first, last := steps[1], steps[len(steps)-1]; first.Code != turn.CodeUnknownTool || last.Code != turn.CodeBudgetEnded {
		t.Fatalf("first result %+v, last result %+v", first, last)
	}
}
