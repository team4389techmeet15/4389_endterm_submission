package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/secrets"
)

// setupStall is a secret store whose Get holds turn setup until release.
type setupStall interface {
	secrets.SecretStore
	held() <-chan struct{} // receives when a Get starts to wait
	release()              // lets a waiting Get and every later Get finish
}

// setupStalls names each kind of stall the tests below run with. On macOS the darwin test
// file adds the Darwin Keychain store with a native read that waits like a macOS prompt.
var setupStalls = map[string]func(t *testing.T, mem *secrets.MemoryStore) setupStall{
	"context-aware step": func(_ *testing.T, mem *secrets.MemoryStore) setupStall {
		b := &blockingSecrets{MemoryStore: mem, entered: make(chan struct{}, 1)}
		b.block.Store(true)
		return b
	},
}

// blockingSecrets stands in for a context-aware setup step, such as a SQLite read or the
// detector request: while block is set, Get waits until its context ends.
type blockingSecrets struct {
	*secrets.MemoryStore
	block   atomic.Bool
	entered chan struct{}
}

func (b *blockingSecrets) Get(ctx context.Context, id string) (*secrets.Secret, error) {
	if b.block.Load() {
		select {
		case b.entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return b.MemoryStore.Get(ctx, id)
}

func (b *blockingSecrets) held() <-chan struct{} { return b.entered }
func (b *blockingSecrets) release()              { b.block.Store(false) }

// keychainSetup is an API whose model needs a secret read, with that read stalled, and one
// SendChat already waiting on it. sent receives that SendChat's result.
type keychainSetup struct {
	h      *testHarness
	api    *API
	stall  setupStall
	llama  *fakeLlama
	convID string
	sent   chan error
}

func newKeychainSetup(t *testing.T, newStall func(*testing.T, *secrets.MemoryStore) setupStall) keychainSetup {
	t.Helper()
	ctx := t.Context()
	h := newTestHarness(t)
	llama := newFakeLlama(t, func(_ http.ResponseWriter, r *http.Request, _ string) { <-r.Context().Done() })

	h.prompter.secretBytes = []byte("sk-test-stop-during-setup")
	captured, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "model_api_key"})
	if err != nil {
		t.Fatal(err)
	}
	draft := ModelDraftRequest{
		Label: "Keyed", Preset: "llama-server", BaseURL: llama.srv.URL + "/v1", ModelID: "qwen-test",
		AuthKind: "api_key", APIKeySecretDraftID: captured.SecretDraftID, SetDefault: true,
	}
	tested, err := h.api.TestModelDraft(ctx, draft)
	if err != nil {
		t.Fatal(err)
	}
	draft.DraftID, draft.Revision = tested.DraftID, tested.Revision
	if _, err := h.api.ActivateModel(ctx, draft); err != nil {
		t.Fatal(err)
	}
	s := keychainSetup{h: h, llama: llama, convID: newConversation(t, h), sent: make(chan error, 1)}

	s.stall = newStall(t, h.secrets)
	s.api = New(Dependencies{Store: h.store, Secrets: s.stall, Notifier: h.notifier, InputGuard: h.guard, Clock: h.clock})
	t.Cleanup(func() { ShutdownAPI(s.api) })
	// Cleanups run last first: release a stalled read before ShutdownAPI waits for its turn.
	t.Cleanup(s.stall.release)

	go func() {
		_, err := s.api.SendChat(ctx, SendChatRequest{ConversationID: s.convID, Text: "Explain gas", RequestID: "stop-setup"})
		s.sent <- err
	}()
	select {
	case <-s.stall.held():
	case <-time.After(10 * time.Second):
		t.Fatal("SendChat never reached the stalled secret read")
	}
	return s
}

func (s keychainSetup) wantStopped(t *testing.T) {
	t.Helper()
	select {
	case err := <-s.sent:
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "turn_stopped" {
			t.Fatalf("SendChat after Stop = %v, want turn_stopped", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not end SendChat's setup")
	}
}

// Stop pressed while SendChat is still setting the turn up (here, waiting on a secret read,
// either a context-aware step or a Keychain read that waits on a macOS prompt) ends the send
// with turn_stopped, saves nothing, and frees the conversation for the next message.
func TestStopDuringTurnSetup(t *testing.T) {
	for name, newStall := range setupStalls {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s := newKeychainSetup(t, newStall)
			if res, err := s.api.StopChat(ctx, StopChatRequest{ConversationID: s.convID}); err != nil || !res.Stopped {
				t.Fatalf("StopChat = %+v, %v", res, err)
			}
			s.wantStopped(t)
			if got, err := s.api.GetConversation(ctx, GetConversationRequest{ConversationID: s.convID}); err != nil || len(got.Messages) != 0 {
				t.Fatalf("a stopped setup saved messages: %+v, %v", got.Messages, err)
			}

			// The slot is free: once the read can finish (the user answers the prompt), the
			// next send starts a turn.
			s.stall.release()
			if _, err := s.api.SendChat(ctx, SendChatRequest{ConversationID: s.convID, Text: "Explain gas", RequestID: "after-stop"}); err != nil {
				t.Fatalf("SendChat after a stopped setup = %v", err)
			}
			<-s.llama.arrived
			if res, err := s.api.StopChat(ctx, StopChatRequest{ConversationID: s.convID}); err != nil || !res.Stopped {
				t.Fatalf("StopChat of the running turn = %+v, %v", res, err)
			}
			if done := s.h.notifier.waitDone(t); done.Status != "stopped" || !strings.Contains(done.State, "stopped") {
				t.Fatalf("chat.done = %+v", done)
			}
		})
	}
}

// DeleteConversation stops the turn and waits for it. Before setup watched Stop, and before
// the Darwin Keychain read could be abandoned, that wait lasted until the secret read returned
// on its own, for a native prompt only once the user answered it.
func TestDeleteDuringTurnSetupDoesNotWaitForSetup(t *testing.T) {
	for name, newStall := range setupStalls {
		t.Run(name, func(t *testing.T) {
			s := newKeychainSetup(t, newStall)
			deleted := make(chan error, 1)
			go func() {
				_, err := s.api.DeleteConversation(t.Context(), DeleteConversationRequest{ConversationID: s.convID})
				deleted <- err
			}()
			select {
			case err := <-deleted:
				if err != nil {
					t.Fatalf("DeleteConversation = %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("DeleteConversation waited for a setup stalled on a secret read")
			}
			s.wantStopped(t)
		})
	}
}
