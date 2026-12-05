package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// migrationsBefore counts the registered migrations older than version. Versions can
// skip a number that another branch holds, so a count is not a version.
func migrationsBefore(version int) int {
	n := 0
	for _, m := range schemaMigrations {
		if m.version < version {
			n++
		}
	}
	return n
}

// TestMigration0012KeepsTurnsAndMigration0014RebuildsVault opens a database migrated to
// version 11 with a turn and verifies that opening applies 12..14 cleanly, keeps turns,
// and recreates vault_entries cleanly with the v14 schema.
func TestMigration0012KeepsVaultAndTurns(t *testing.T) {
	ctx := context.Background()
	rawDB, dataDir := openRawAtVersion(t, migrationsBefore(12))
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO conversations (id, name, destination_fingerprint, destination_label, created_at_ms, updated_at_ms, next_handle_seq)
		VALUES ('c11', 'before 12', 'fp', 'Local', 1, 1, 5);
		INSERT INTO messages (id, conversation_id, seq, role, turn_id, request_id, text, status, web_tainted, created_at_ms, updated_at_ms)
		VALUES (1, 'c11', 1, 'user', 't1', 'r1', 'pay bob', 'complete', 0, 20, 20),
		       (2, 'c11', 2, 'assistant', 't1', NULL, 'Which Bob?', 'complete', 0, 21, 22);
		INSERT INTO turns (id, conversation_id, user_message_id, assistant_message_id, turn_seq, state, config_hash,
			screened_user_text, tainted, outcome_json, outcome_code, model_calls, created_at_ms, updated_at_ms)
		VALUES ('t1', 'c11', 1, 2, 1, 'answered', 'cfg', 'pay [PERSON_3]', 0, '{"kind":"answer"}', 'OK', 1, 20, 22);`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dataDir, dbFileName), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	turns, err := s.ListTurns(ctx, "c11")
	if err != nil || len(turns) != 1 {
		t.Fatalf("turns after upgrade = %+v %v", turns, err)
	}
	wantTurn := TurnRecord{
		ID: "t1", ConversationID: "c11", UserMessageID: 1, AssistantMessageID: 2, TurnSeq: 1, State: TurnAnswered,
		ConfigHash: "cfg", ScreenedUserText: "pay [PERSON_3]", OutcomeJSON: `{"kind":"answer"}`, OutcomeCode: "OK",
		ModelCalls: 1, AssistantText: "Which Bob?", AssistantStatus: StatusComplete, CreatedAtMs: 20, UpdatedAtMs: 22,
	}
	if !reflect.DeepEqual(turns[0], wantTurn) {
		t.Fatalf("turn after upgrade = %+v, want %+v", turns[0], wantTurn)
	}
	var stored string
	if err := s.db.QueryRowContext(ctx, `SELECT alias_bindings FROM turns WHERE id = 't1'`).Scan(&stored); err != nil || stored != "[]" {
		t.Fatalf("alias_bindings of an old turn = %q %v, want []", stored, err)
	}
	var index int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_vault_entries_conv_trust_kind_val'`).Scan(&index); err != nil || index != 1 {
		t.Fatalf("vault lookup index after rebuild = %d %v", index, err)
	}

	amounts := []VaultEntry{
		{ConversationID: "c11", SeqNum: 5, Handle: "[AMT_5]", TrustClass: VaultTrustTrusted, Kind: VaultKindAmount, CanonicalValue: "0.0137", SourceOrigin: VaultOriginUser, TurnSeq: 3, CreatedAtMs: 30},
		{ConversationID: "c11", SeqNum: 6, Handle: "[AMT_6]", TrustClass: VaultTrustExternal, Kind: VaultKindAmount, CanonicalValue: "250.12 USDC", SourceOrigin: VaultOriginChainRead, TurnSeq: 3, CreatedAtMs: 30},
	}
	if err := s.SaveVaultState(ctx, "c11", 7, amounts); err != nil {
		t.Fatalf("save a trusted and an external amount: %v", err)
	}
	if _, got, err := s.LoadVaultEntries(ctx, "c11"); err != nil || !reflect.DeepEqual(got, amounts) {
		t.Fatalf("vault with amounts = %+v %v", got, err)
	}
	for name, insert := range map[string]string{
		"alias-class amount":   `INSERT INTO vault_entries VALUES ('c11', 7, '[AMT_7]', 'alias', 'amount', '5', '', '', 'user', '', 3, '', 30)`,
		"amount with no value": `INSERT INTO vault_entries VALUES ('c11', 8, '[AMT_8]', 'trusted', 'amount', '', '', '', 'user', '', 3, '', 30)`,
	} {
		if _, err := s.db.ExecContext(ctx, insert); err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
			t.Errorf("%s insert = %v, want a CHECK failure", name, err)
		}
	}
}

func openBindingStore(t *testing.T) *Store {
	t.Helper()
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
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
	return s
}

func startTurnWith(s *Store, turnID string, bindings []AliasBinding) error {
	_, _, err := s.StartTurn(context.Background(), TurnStart{
		ConversationID: "conv-1",
		Bind:           &ConversationBinding{ConnectionID: "m-local", Fingerprint: "fp-a", Label: "Local"},
		User:           Message{Role: RoleUser, TurnID: turnID, RequestID: "req-" + turnID, Text: "pay Bob", Status: StatusComplete, CreatedAtMs: 2, UpdatedAtMs: 2},
		Assistant:      Message{Role: RoleAssistant, TurnID: turnID, Status: StatusStreaming, CreatedAtMs: 2, UpdatedAtMs: 2},
		Turn:           &NewTurn{ConfigHash: "cfg", ScreenedUserText: "pay [PERSON_1]", AliasBindings: bindings},
	})
	return err
}

func TestAliasBindingsRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := openBindingStore(t)

	want := []AliasBinding{
		{Alias: "[PERSON_1]", Surface: "Bob", Bound: "[CONTACT_3]", Label: "Bob Smith"},
		{Alias: "[PERSON_2]", Surface: "Zoë", Bound: "", Label: ""},
	}
	if err := startTurnWith(s, "t1", want); err != nil {
		t.Fatalf("StartTurn with two records: %v", err)
	}
	if err := startTurnWith(s, "t2", nil); err != nil {
		t.Fatalf("StartTurn with no records: %v", err)
	}
	turns, err := s.ListTurns(ctx, "conv-1")
	if err != nil || len(turns) != 2 {
		t.Fatalf("ListTurns = %+v %v", turns, err)
	}
	if !reflect.DeepEqual(turns[0].AliasBindings, want) {
		t.Fatalf("records = %+v, want %+v", turns[0].AliasBindings, want)
	}
	if turns[1].AliasBindings != nil {
		t.Fatalf("a turn with no records read back %+v", turns[1].AliasBindings)
	}
	var stored string
	if err := s.db.QueryRowContext(ctx, `SELECT alias_bindings FROM turns WHERE id = 't2'`).Scan(&stored); err != nil || stored != "[]" {
		t.Fatalf("stored form of no records = %q %v, want []", stored, err)
	}

	good := want[0]
	long := strings.Repeat("x", 129)
	full := make([]AliasBinding, 33)
	for i := range full {
		full[i] = AliasBinding{Alias: "[PERSON_" + strings.Repeat("1", i+1) + "]"}
	}
	for name, bad := range map[string][]AliasBinding{
		"address handle as alias":       {{Alias: "[ADDR_1]", Surface: "Bob", Bound: "[CONTACT_3]", Label: "Bob"}},
		"legacy contact_alias rejected": {{Alias: "[CONTACT_ALIAS_1]", Surface: "Bob", Bound: "[CONTACT_3]", Label: "Bob"}},
		"legacy wallet_alias rejected":  {{Alias: "[WALLET_ALIAS_1]", Surface: "Main", Bound: "[MY_WALLET]", Label: "your wallet"}},
		"person bound to wallet":        {{Alias: "[PERSON_1]", Surface: "Bob", Bound: "[MY_WALLET]"}},
		"raw address as bound":          {{Alias: "[PERSON_1]", Surface: "Bob", Bound: "0xabc", Label: "Bob"}},
		"external address as bound":     {{Alias: "[PERSON_1]", Surface: "Bob", Bound: "[EXT_ADDR_3]", Label: "Bob"}},
		"email alias":                   {{Alias: "[EMAIL_1]", Surface: "a@b.c"}},
		"alias with a leading zero":     {{Alias: "[PERSON_01]"}},
		"alias with trailing text":      {{Alias: "[PERSON_1] "}},
		"empty alias":                   {{Surface: "Bob"}},
		"surface over 128 bytes":        {{Alias: "[PERSON_1]", Surface: long}},
		"label over 128 bytes":          {{Alias: "[PERSON_1]", Bound: "[ADDR_2]", Label: long}},
		"surface not UTF-8":             {{Alias: "[PERSON_1]", Surface: "Bo\xffb"}},
		"label not UTF-8":               {{Alias: "[PERSON_1]", Bound: "[ADDR_2]", Label: "\xc3"}},
		"one alias recorded twice":      {good, good},
		"more than 32 records":          full,
	} {
		err := startTurnWith(s, "bad", bad)
		if !errors.Is(err, ErrInvalidAliasBinding) {
			t.Errorf("%s: StartTurn = %v, want ErrInvalidAliasBinding", name, err)
		}
	}
	if turns, err := s.ListTurns(ctx, "conv-1"); err != nil || len(turns) != 2 {
		t.Fatalf("a refused record wrote a turn: %d turns, %v", len(turns), err)
	}
	if msgs, err := s.ListMessages(ctx, "conv-1"); err != nil || len(msgs) != 4 {
		t.Fatalf("a refused record wrote messages: %d messages, %v", len(msgs), err)
	}
	if err := startTurnWith(s, "t3", full[:32]); err != nil {
		t.Fatalf("32 records were refused: %v", err)
	}

	// A record changed on disk fails closed on read.
	for _, tampered := range []string{
		`[{"alias":"[ADDR_1]","surface":"Bob","bound":"","label":""}]`,
		`not json`,
	} {
		if _, err := s.db.ExecContext(ctx, `UPDATE turns SET alias_bindings = ? WHERE id = 't1'`, tampered); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ListTurns(ctx, "conv-1"); !errors.Is(err, ErrInvalidAliasBinding) {
			t.Errorf("ListTurns over %q = %v, want ErrInvalidAliasBinding", tampered, err)
		}
		if _, err := s.TurnRecordByID(ctx, "t1"); !errors.Is(err, ErrInvalidAliasBinding) {
			t.Errorf("TurnRecordByID over %q = %v, want ErrInvalidAliasBinding", tampered, err)
		}
	}
}

// A turn also records the [NAME_N] handles of the conversation's ENS names, so the screen
// can show each name. A name record holds only a normalized name, and the 32 name records
// count apart from the 32 alias records.
func TestNameRecordsRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := openBindingStore(t)
	aliases := make([]AliasBinding, 32)
	names := make([]AliasBinding, 32)
	for i := range aliases {
		aliases[i] = AliasBinding{Alias: "[PERSON_" + strings.Repeat("1", i+1) + "]"}
		names[i] = AliasBinding{Alias: "[NAME_" + strings.Repeat("2", i+1) + "]", Surface: "n" + strings.Repeat("a", i+1) + ".eth"}
	}
	want := append(slices.Clone(aliases), names...)
	if err := startTurnWith(s, "t1", want); err != nil {
		t.Fatalf("StartTurn with 32 alias and 32 name records: %v", err)
	}
	turns, err := s.ListTurns(ctx, "conv-1")
	if err != nil || len(turns) != 1 || !reflect.DeepEqual(turns[0].AliasBindings, want) {
		t.Fatalf("ListTurns = %+v %v", turns, err)
	}

	name := names[0]
	for label, bad := range map[string][]AliasBinding{
		"name with a bound handle": {{Alias: name.Alias, Surface: name.Surface, Bound: "[ADDR_1]"}},
		"name with a label":        {{Alias: name.Alias, Surface: name.Surface, Label: "Alice"}},
		"name not normalized":      {{Alias: name.Alias, Surface: "Alice.eth"}},
		"name not .eth":            {{Alias: name.Alias, Surface: "alice.com"}},
		"name with no surface":     {{Alias: name.Alias}},
		"name over 255 bytes":      {{Alias: name.Alias, Surface: strings.Repeat(strings.Repeat("a", 63)+".", 4) + "eth"}},
		"name handle with a zero":  {{Alias: "[NAME_0]", Surface: name.Surface}},
		"one name recorded twice":  {name, name},
		"33 name records":          append(slices.Clone(names), AliasBinding{Alias: "[NAME_9]", Surface: "z.eth"}),
		"33 alias records":         append(slices.Clone(aliases), AliasBinding{Alias: "[PERSON_9]"}),
	} {
		if err := startTurnWith(s, "bad", bad); !errors.Is(err, ErrInvalidAliasBinding) {
			t.Errorf("%s: StartTurn = %v, want ErrInvalidAliasBinding", label, err)
		}
	}
}
