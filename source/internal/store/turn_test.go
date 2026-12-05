package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestStartTurnIsAtomic(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	now := int64(1760000000000)
	if err := s.CreateConversation(ctx, Conversation{ID: "conv-1", Name: "Chat", CreatedAtMs: now, UpdatedAtMs: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertModelConnection(ctx, ModelConnection{
		ID: "m-local", Label: "Local", Adapter: "openai", Preset: "llama-server",
		SafeOrigin: "http://127.0.0.1:8080", BaseURL: "http://127.0.0.1:8080/v1", ModelID: "qwen",
		AuthKind: AuthNone, StreamEnabled: true, CreatedAtMs: now, UpdatedAtMs: now,
	}, true); err != nil {
		t.Fatal(err)
	}
	user := Message{Role: RoleUser, TurnID: "turn-1", RequestID: "req-1", Text: "hi", Status: StatusComplete, CreatedAtMs: now, UpdatedAtMs: now}
	bind := &ConversationBinding{ConnectionID: "m-local", Fingerprint: "fp-a", Label: "Local"}

	// The assistant insert violates the status CHECK, so the whole turn must roll back:
	// no user row, no binding.
	badAssistant := Message{Role: RoleAssistant, TurnID: "turn-1", Status: MessageStatus("bogus"), CreatedAtMs: now, UpdatedAtMs: now}
	if _, _, err := s.StartTurn(ctx, TurnStart{ConversationID: "conv-1", Bind: bind, User: user, Assistant: badAssistant}); err == nil {
		t.Fatal("StartTurn with invalid assistant status succeeded")
	}
	if msgs, err := s.ListMessages(ctx, "conv-1"); err != nil || len(msgs) != 0 {
		t.Fatalf("after failed turn: %d messages, err=%v; want 0", len(msgs), err)
	}
	if _, err := s.FindMessageByRequestID(ctx, "conv-1", "req-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("user row survived a failed turn: err=%v", err)
	}
	if c, _ := s.GetConversation(ctx, "conv-1"); c.DestinationFingerprint != "" {
		t.Fatalf("binding survived a failed turn: %q", c.DestinationFingerprint)
	}

	assistant := Message{Role: RoleAssistant, TurnID: "turn-1", Status: StatusStreaming, CreatedAtMs: now, UpdatedAtMs: now}
	u, a, err := s.StartTurn(ctx, TurnStart{ConversationID: "conv-1", Bind: bind, User: user, Assistant: assistant})
	if err != nil || u.Seq != 1 || a.Seq != 2 {
		t.Fatalf("StartTurn = %+v %+v %v", u, a, err)
	}
	if c, _ := s.GetConversation(ctx, "conv-1"); c.DestinationFingerprint != "fp-a" {
		t.Fatalf("binding = %q, want fp-a", c.DestinationFingerprint)
	}

	// Same request again: duplicate, nothing written.
	if _, _, err := s.StartTurn(ctx, TurnStart{ConversationID: "conv-1", User: user, Assistant: assistant}); !errors.Is(err, ErrDuplicateRequest) {
		t.Fatalf("duplicate request err = %v", err)
	}
	// A different destination on a pinned conversation is refused.
	user2 := user
	user2.RequestID = "req-2"
	if _, _, err := s.StartTurn(ctx, TurnStart{ConversationID: "conv-1", Bind: &ConversationBinding{ConnectionID: "m-local", Fingerprint: "fp-b"}, User: user2, Assistant: assistant}); !errors.Is(err, ErrDestinationChanged) {
		t.Fatalf("rebind err = %v, want ErrDestinationChanged", err)
	}
	if msgs, _ := s.ListMessages(ctx, "conv-1"); len(msgs) != 2 {
		t.Fatalf("messages = %d, want 2", len(msgs))
	}
	if _, _, err := s.StartTurn(ctx, TurnStart{ConversationID: "missing", Bind: bind, User: user2, Assistant: assistant}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing conversation err = %v", err)
	}
}

// The environment block is written with the turns row and read back with the same bytes;
// a turn without one reads back empty and stores NULL.
func TestStartTurnStoresTheEnvironmentBlock(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.CreateConversation(ctx, Conversation{ID: "c", Name: "Chat", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertModelConnection(ctx, ModelConnection{
		ID: "m-local", Label: "Local", Adapter: "openai", Preset: "llama-server",
		SafeOrigin: "http://127.0.0.1:8080", BaseURL: "http://127.0.0.1:8080/v1", ModelID: "qwen",
		AuthKind: AuthNone, CreatedAtMs: 1, UpdatedAtMs: 1,
	}, true); err != nil {
		t.Fatal(err)
	}
	const env = "[Environment]\ndate: 2026-11-28 (UTC+05:30)\nwallet: [MY_WALLET]"
	for i, e := range []string{env, ""} {
		id := []string{"turn-env", "turn-none"}[i]
		start := TurnStart{
			ConversationID: "c",
			User:           Message{Role: RoleUser, TurnID: id, Text: "hi", Status: StatusComplete, CreatedAtMs: 1, UpdatedAtMs: 1},
			Assistant:      Message{Role: RoleAssistant, TurnID: id, Status: StatusStreaming, CreatedAtMs: 1, UpdatedAtMs: 1},
			Turn:           &NewTurn{ConfigHash: "h", ScreenedUserText: "hi", Environment: e},
		}
		if i == 0 {
			start.Bind = &ConversationBinding{ConnectionID: "m-local", Fingerprint: "fp", Label: "Local"}
		}
		if _, _, err := s.StartTurn(ctx, start); err != nil {
			t.Fatal(err)
		}
	}
	turns, err := s.ListTurns(ctx, "c")
	if err != nil || len(turns) != 2 || turns[0].Environment != env || turns[1].Environment != "" {
		t.Fatalf("turns = %+v, %v", turns, err)
	}
	if r, err := s.TurnRecordByID(ctx, "turn-env"); err != nil || r.Environment != env {
		t.Fatalf("TurnRecordByID = %+v, %v", r, err)
	}
	var nulls int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM turns WHERE environment IS NULL`).Scan(&nulls); err != nil || nulls != 1 {
		t.Fatalf("%d turns store NULL, %v; want the one without a block", nulls, err)
	}
}
