package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestMigration0004KeepsV3HistoryAndAddsTurnTables(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dataDir, dbFileName)

	// Seed a real Layer 2 (migrations 1 to 3) database before opening it with Store.
	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"migrations/0001_init.sql", "migrations/0002_layer1_egress_tor.sql", "migrations/0003_layer2_privacy_vault.sql"} {
		sqlBytes, err := migrationsFS.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.ExecContext(ctx, string(sqlBytes)); err != nil {
			t.Fatalf("apply %s: %v", f, err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `
		CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at_ms INTEGER NOT NULL);
		INSERT INTO schema_migrations (version, applied_at_ms) VALUES (1, 1), (2, 2), (3, 3);
		INSERT INTO conversations (id, name, destination_fingerprint, destination_label, created_at_ms, updated_at_ms)
		VALUES ('conv-v3', 'Legacy Chat', 'fp-1', 'Local', 10, 20);
		INSERT INTO messages (conversation_id, seq, role, turn_id, request_id, text, status, web_tainted, created_at_ms, updated_at_ms)
		VALUES
			('conv-v3', 1, 'user', 'turn-1', 'req-1', 'hello from v3', 'complete', 0, 11, 11),
			('conv-v3', 2, 'assistant', 'turn-1', NULL, 'hi back', 'complete', 0, 12, 12);
	`); err != nil {
		t.Fatalf("seed v3 state: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dbPath, 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open v3 db: %v", err)
	}
	defer s.Close()

	msgs, err := s.ListMessages(ctx, "conv-v3")
	if err != nil || len(msgs) != 2 || msgs[0].Text != "hello from v3" || msgs[1].Text != "hi back" {
		t.Fatalf("v3 messages after migration 4 = %+v, %v", msgs, err)
	}
	if turns, err := s.ListTurns(ctx, "conv-v3"); err != nil || len(turns) != 0 {
		t.Fatalf("v3 messages must have no turns rows: %+v, %v", turns, err)
	}

	// A new turn on the migrated conversation gets its row next to its messages.
	u, a, err := s.StartTurn(ctx, TurnStart{
		ConversationID: "conv-v3",
		User:           Message{Role: RoleUser, TurnID: "turn-2", Text: "send to 0xabc", Status: StatusComplete, CreatedAtMs: 30, UpdatedAtMs: 30},
		Assistant:      Message{Role: RoleAssistant, TurnID: "turn-2", Status: StatusStreaming, CreatedAtMs: 30, UpdatedAtMs: 30},
		Turn:           &NewTurn{ConfigHash: "hash-1", ScreenedUserText: "send to [ADDR_1]"},
	})
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	turns, err := s.ListTurns(ctx, "conv-v3")
	if err != nil || len(turns) != 1 {
		t.Fatalf("ListTurns = %+v, %v", turns, err)
	}
	got := turns[0]
	if got.ID != "turn-2" || got.TurnSeq != u.Seq || got.UserMessageID != u.ID || got.AssistantMessageID != a.ID ||
		got.State != TurnRunning || got.ConfigHash != "hash-1" || got.ScreenedUserText != "send to [ADDR_1]" ||
		got.AssistantStatus != StatusStreaming || got.ModelCalls != 0 {
		t.Fatalf("turn row = %+v", got)
	}

	// The CHECK constraints refuse unknown states and step kinds.
	if _, err := s.db.ExecContext(ctx, `UPDATE turns SET state = 'done' WHERE id = 'turn-2'`); err == nil {
		t.Fatal("turns.state accepted an unknown state")
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO turn_steps (turn_id, n, kind, started_ms) VALUES ('turn-2', 1, 'think', 1)`); err == nil {
		t.Fatal("turn_steps.kind accepted an unknown kind")
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO turn_steps (turn_id, n, kind, dropped, started_ms) VALUES ('turn-2', 1, 'model', -1, 1)`); err == nil {
		t.Fatal("turn_steps.dropped accepted a negative count")
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO turn_steps (turn_id, n, kind, started_ms) VALUES ('turn-missing', 1, 'model', 1)`); err == nil {
		t.Fatal("turn_steps accepted a step for a missing turn")
	}
	var idx string
	if err := s.db.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'idx_turns_conversation_seq'`,
	).Scan(&idx); err != nil {
		t.Fatalf("missing idx_turns_conversation_seq: %v", err)
	}

	// Deleting the conversation removes its turns and their steps.
	if err := s.AppendStep(ctx, "turn-2", TurnStep{N: 1, Kind: StepModel, StartedMs: 31}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteConversation(ctx, "conv-v3"); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM turns) + (SELECT COUNT(*) FROM turn_steps)`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("rows left after delete = %d, %v", left, err)
	}
}

func openTurnStore(t *testing.T) (*Store, string) {
	t.Helper()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.CreateConversation(ctx, Conversation{ID: "conv-1", Name: "Chat", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertModelConnection(ctx, ModelConnection{
		ID: "m-local", Label: "Local", Adapter: "openai", Preset: "llama-server",
		SafeOrigin: "http://127.0.0.1:8080", BaseURL: "http://127.0.0.1:8080/v1", ModelID: "qwen",
		AuthKind: AuthNone, StreamEnabled: true, CreatedAtMs: 1, UpdatedAtMs: 1,
	}, true); err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func startTestTurn(t *testing.T, s *Store, turnID string, bind bool) (Message, Message) {
	t.Helper()
	start := TurnStart{
		ConversationID: "conv-1",
		User:           Message{Role: RoleUser, TurnID: turnID, Text: "raw " + turnID, Status: StatusComplete, CreatedAtMs: 5, UpdatedAtMs: 5},
		Assistant:      Message{Role: RoleAssistant, TurnID: turnID, Status: StatusStreaming, CreatedAtMs: 5, UpdatedAtMs: 5},
		Turn:           &NewTurn{ConfigHash: "h", ScreenedUserText: "screened " + turnID},
	}
	if bind {
		start.Bind = &ConversationBinding{ConnectionID: "m-local", Fingerprint: "fp", Label: "Local"}
	}
	u, a, err := s.StartTurn(context.Background(), start)
	if err != nil {
		t.Fatalf("StartTurn(%s): %v", turnID, err)
	}
	return u, a
}

func TestTurnStepsAndFinishTurnWriteTogether(t *testing.T) {
	ctx := context.Background()
	s, _ := openTurnStore(t)

	// A failing turns insert rolls back both messages and the binding.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO turns (id, conversation_id, user_message_id, assistant_message_id, turn_seq, state, config_hash, screened_user_text, created_at_ms, updated_at_ms)
		VALUES ('turn-dup', 'conv-1', 0, 0, 1, 'answered', '', '', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.StartTurn(ctx, TurnStart{
		ConversationID: "conv-1",
		Bind:           &ConversationBinding{ConnectionID: "m-local", Fingerprint: "fp", Label: "Local"},
		User:           Message{Role: RoleUser, TurnID: "turn-dup", Text: "x", Status: StatusComplete},
		Assistant:      Message{Role: RoleAssistant, TurnID: "turn-dup", Status: StatusStreaming},
		Turn:           &NewTurn{ScreenedUserText: "x"},
	}); err == nil {
		t.Fatal("StartTurn with a duplicate turn id succeeded")
	}
	if msgs, _ := s.ListMessages(ctx, "conv-1"); len(msgs) != 0 {
		t.Fatalf("failed turn left %d messages", len(msgs))
	}
	if c, _ := s.GetConversation(ctx, "conv-1"); c.DestinationFingerprint != "" {
		t.Fatalf("failed turn left the binding %q", c.DestinationFingerprint)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM turns WHERE id = 'turn-dup'`); err != nil {
		t.Fatal(err)
	}

	_, a := startTestTurn(t, s, "turn-1", true)
	if err := s.AppendStep(ctx, "turn-1", TurnStep{N: 1, Kind: StepModel, StartedMs: 10}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendStep(ctx, "turn-1", TurnStep{N: 1, Kind: StepModel, StartedMs: 11}); err == nil {
		t.Fatal("AppendStep reused step number 1")
	}
	finished := TurnStep{N: 1, Kind: StepModel, Text: "Let me check both.", Calls: []StepCall{
		{ID: "call_1", Name: "wallet_overview", Args: json.RawMessage(`{}`)},
		{ID: "call_2", Name: "web_search", Args: json.RawMessage(`{"query":"gas"}`)},
	}, Outcome: "call", PromptTokens: 7, OutputTokens: 3, StartedMs: 10, EndedMs: 12}
	if err := s.FinishStep(ctx, "turn-1", finished); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishStep(ctx, "turn-1", finished); !errors.Is(err, ErrNotFound) {
		t.Fatalf("finishing a step twice: err=%v, want ErrNotFound", err)
	}
	if err := s.AppendStep(ctx, "turn-1", TurnStep{N: 2, Kind: StepTool, Tool: "wallet_overview", CallID: "call_1", ArgsJSON: `{}`, StartedMs: 13}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishStep(ctx, "turn-1", TurnStep{N: 2, Kind: StepTool, Tool: "wallet_overview", CallID: "call_1", ArgsJSON: `{}`, ResultJSON: `{"account":"[MY_WALLET]"}`, Outcome: "ok", StartedMs: 13, EndedMs: 14}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendStep(ctx, "turn-1", TurnStep{N: 3, Kind: StepRepair, StartedMs: 15}); err != nil {
		t.Fatal(err)
	}
	// A model step of an older turn holds its one call in the call columns.
	legacy := TurnStep{N: 4, Kind: StepModel, Tool: "wallet_overview", CallID: "call_3", ArgsJSON: `{}`, Outcome: "call", StartedMs: 16, EndedMs: 17}
	if err := s.AppendStep(ctx, "turn-1", TurnStep{N: 4, Kind: StepModel, StartedMs: 16}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishStep(ctx, "turn-1", legacy); err != nil {
		t.Fatal(err)
	}
	steps, err := s.ListTurnSteps(ctx, "turn-1")
	if err != nil || len(steps) != 4 {
		t.Fatalf("steps = %+v, %v", steps, err)
	}
	if !reflect.DeepEqual(steps[0], finished) || steps[1].ResultJSON != `{"account":"[MY_WALLET]"}` || len(steps[1].Calls) != 0 ||
		steps[2].EndedMs != 0 || steps[2].Kind != StepRepair {
		t.Fatalf("steps = %+v", steps)
	}
	if c := steps[3].Calls; len(c) != 1 || c[0].ID != "call_3" || c[0].Name != "wallet_overview" || string(c[0].Args) != `{}` {
		t.Fatalf("older model step = %+v", steps[3])
	}

	if err := s.FinishTurn(ctx, TurnFinish{TurnID: "turn-1", State: TurnInterrupted, Status: StatusInterrupted}); err == nil {
		t.Fatal("FinishTurn accepted interrupted, which only the startup sweep writes")
	}
	if err := s.FinishTurn(ctx, TurnFinish{TurnID: "turn-1", Text: "final", Status: StatusComplete, State: TurnAnswered, Tainted: true, NowMs: 20}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishTurn(ctx, TurnFinish{TurnID: "turn-1", Text: "again", Status: StatusComplete, State: TurnAnswered, NowMs: 21}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("finishing a finished turn: err=%v, want ErrNotFound", err)
	}
	if err := s.AppendStep(ctx, "turn-1", TurnStep{N: 5, Kind: StepModel, StartedMs: 22}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a step on a finished turn: err=%v, want ErrNotFound", err)
	}
	turns, err := s.ListTurns(ctx, "conv-1")
	if err != nil || len(turns) != 1 {
		t.Fatalf("turns = %+v, %v", turns, err)
	}
	if r := turns[0]; r.State != TurnAnswered || !r.Tainted || r.AssistantText != "final" || r.AssistantStatus != StatusComplete || r.ModelCalls != 3 {
		t.Fatalf("finished turn = %+v", r)
	}
	msgs, _ := s.ListMessages(ctx, "conv-1")
	if m := msgs[1]; m.ID != a.ID || m.Text != "final" || !m.WebTainted || m.Status != StatusComplete {
		t.Fatalf("assistant message = %+v", m)
	}
}

func TestStartupSweepInterruptsRunningTurnsOnly(t *testing.T) {
	ctx := context.Background()
	s, dir := openTurnStore(t)
	startTestTurn(t, s, "turn-done", true)
	if err := s.FinishTurn(ctx, TurnFinish{TurnID: "turn-done", Text: "ok", Status: StatusComplete, State: TurnAnswered, NowMs: 6}); err != nil {
		t.Fatal(err)
	}
	startTestTurn(t, s, "turn-waiting", false)
	if _, err := s.db.ExecContext(ctx, `UPDATE turns SET state = 'awaiting_user' WHERE id = 'turn-waiting'`); err != nil {
		t.Fatal(err)
	}
	startTestTurn(t, s, "turn-running", false)
	if err := s.AppendStep(ctx, "turn-running", TurnStep{N: 1, Kind: StepModel, StartedMs: 7}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	turns, err := reopened.ListTurns(ctx, "conv-1")
	if err != nil || len(turns) != 3 {
		t.Fatalf("turns = %+v, %v", turns, err)
	}
	want := map[string]TurnState{"turn-done": TurnAnswered, "turn-waiting": TurnAwaitingUser, "turn-running": TurnInterrupted}
	for _, r := range turns {
		if r.State != want[r.ID] {
			t.Errorf("%s state = %s, want %s", r.ID, r.State, want[r.ID])
		}
	}
	if turns[2].AssistantStatus != StatusInterrupted {
		t.Errorf("running turn's message status = %s, want interrupted", turns[2].AssistantStatus)
	}
	if turns[1].AssistantStatus != StatusInterrupted {
		t.Errorf("a streaming message is interrupted whatever its turn state: %s", turns[1].AssistantStatus)
	}
}
