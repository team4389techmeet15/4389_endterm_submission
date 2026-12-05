package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func openDiagStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func diagConversation(t *testing.T, s *Store, id string) {
	t.Helper()
	if err := s.CreateConversation(context.Background(), Conversation{ID: id, Name: id, DestinationFingerprint: "fp", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
}

func testHash(c byte) string { return strings.Repeat(string(c), 64) }

func testDiagnostics(model string) *NewTurnDiagnostics {
	ingress, screen := int64(0), int64(7)
	return &NewTurnDiagnostics{
		Turn: TurnDiagnostics{
			TriggerKind: "user", PrivacyMode: "hosted_strict", ProfileName: "hosted_native", BuildRevision: "rev",
			Stream: true, MaxModelSteps: 8, MaxToolCalls: 12, MaxCallsPerStep: 4, IngressMs: &ingress, ScreenMs: &screen,
		},
		Snapshot: ConfigSnapshot{SystemPrompt: "system", CatalogJSON: `[{"name":"t"}]`, Wire: "native", DestinationFingerprint: "fp", ModelID: model},
	}
}

// startDiagTurn records turn id in conv with the config hash and diagnostics given.
func startDiagTurn(t *testing.T, s *Store, conv, id, hash string, d *NewTurnDiagnostics) {
	t.Helper()
	if _, _, err := s.StartTurn(context.Background(), TurnStart{
		ConversationID: conv,
		User:           Message{Role: RoleUser, TurnID: id, Text: "hi", Status: StatusComplete, CreatedAtMs: 50, UpdatedAtMs: 50},
		Assistant:      Message{Role: RoleAssistant, TurnID: id, Status: StatusStreaming, CreatedAtMs: 50, UpdatedAtMs: 50},
		Turn:           &NewTurn{ConfigHash: hash, ScreenedUserText: "hi", Diagnostics: d},
	}); err != nil {
		t.Fatalf("StartTurn(%s): %v", id, err)
	}
}

func TestStartTurnRecordsDiagnosticsAndTheFirstSnapshotWins(t *testing.T) {
	ctx := context.Background()
	s := openDiagStore(t)
	diagConversation(t, s, "c")
	startDiagTurn(t, s, "c", "t1", testHash('a'), testDiagnostics("model-1"))
	// The hash fixes every column, so a second row for one hash is never written over.
	startDiagTurn(t, s, "c", "t2", testHash('a'), testDiagnostics("model-2"))

	snap, err := s.GetConfigSnapshot(ctx, testHash('a'))
	want := ConfigSnapshot{ConfigHash: testHash('a'), SystemPrompt: "system", CatalogJSON: `[{"name":"t"}]`, Wire: "native", DestinationFingerprint: "fp", ModelID: "model-1", CreatedAtMs: 50}
	if err != nil || snap != want {
		t.Fatalf("snapshot = %+v, %v; want %+v", snap, err, want)
	}
	got, err := s.GetTurnDiagnostics(ctx, "t1")
	if err != nil || !reflect.DeepEqual(got, testDiagnostics("model-1").Turn) {
		t.Fatalf("turn diagnostics = %+v, %v", got, err)
	}
	if _, err := s.GetTurnDiagnostics(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing turn diagnostics: %v", err)
	}
	if _, err := s.GetConfigSnapshot(ctx, testHash('b')); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing snapshot: %v", err)
	}
}

func TestConfigSnapshotSpecsRoundTripAndBackfill(t *testing.T) {
	ctx := context.Background()
	s := openDiagStore(t)
	diagConversation(t, s, "c")

	// A pre-migration-28 snapshot has no specs_json; a later turn with the same config hash
	// backfills specs_json without overwriting other columns, and a third turn never overwrites it.
	first := testDiagnostics("model-1")
	startDiagTurn(t, s, "c", "t1", testHash('a'), first)

	second := testDiagnostics("model-2")
	second.Snapshot.SpecsJSON = `{"t":{"reads":"nothing","ingests":false,"egress":"none","effect":"none","spends":"none","interactive":false}}`
	startDiagTurn(t, s, "c", "t2", testHash('a'), second)

	third := testDiagnostics("model-3")
	third.Snapshot.SpecsJSON = `{"t":{"reads":"private","ingests":true,"egress":"url","effect":"draft","spends":"none","interactive":false}}`
	startDiagTurn(t, s, "c", "t3", testHash('a'), third)

	snap, err := s.GetConfigSnapshot(ctx, testHash('a'))
	if err != nil {
		t.Fatalf("GetConfigSnapshot: %v", err)
	}
	if snap.ModelID != "model-1" {
		t.Fatalf("ModelID = %q, want model-1", snap.ModelID)
	}
	if snap.SpecsJSON != second.Snapshot.SpecsJSON {
		t.Fatalf("SpecsJSON = %q, want %q", snap.SpecsJSON, second.Snapshot.SpecsJSON)
	}
}

func TestGetConfigSnapshotReadsPreMigration28DatabaseReadOnly(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), dbFileName)
	raw, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	// Apply migrations 1 through 27 only so config_snapshots has no specs_json column.
	if _, err := raw.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at_ms INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range schemaMigrations {
		if m.version >= 28 {
			continue
		}
		sqlBytes, err := migrationsFS.ReadFile(m.file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(ctx, string(sqlBytes)); err != nil {
			t.Fatalf("apply %s: %v", m.file, err)
		}
		if _, err := raw.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (?, 1)`, m.version); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := raw.ExecContext(ctx, `
		INSERT INTO config_snapshots (config_hash, system_prompt, catalog_json, wire, destination_fingerprint, model_id, created_at_ms)
		VALUES (?, 'sys', '[{"name":"t"}]', 'native', 'fp', 'model-pre28', 100)
	`, testHash('e')); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	ro, err := OpenReadOnly(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = ro.Close() }()

	snap, err := ro.GetConfigSnapshot(ctx, testHash('e'))
	if err != nil {
		t.Fatalf("GetConfigSnapshot(pre-28): %v", err)
	}
	if snap.ModelID != "model-pre28" || snap.SpecsJSON != "" {
		t.Fatalf("pre-28 snapshot = %+v, want ModelID=model-pre28 and empty SpecsJSON", snap)
	}
}

// NULL is a value the app did not measure; 0 is a measured zero. Both survive a round trip.
func TestDiagnosticsKeepNullApartFromZero(t *testing.T) {
	ctx := context.Background()
	s := openDiagStore(t)
	diagConversation(t, s, "c")
	d := testDiagnostics("m")
	d.Turn.IngressMs, d.Turn.ScreenMs = nil, new(int64)
	startDiagTurn(t, s, "c", "t1", testHash('a'), d)
	got, err := s.GetTurnDiagnostics(ctx, "t1")
	if err != nil || got.IngressMs != nil || got.ScreenMs == nil || *got.ScreenMs != 0 || got.ProbeCountEnd != nil {
		t.Fatalf("turn diagnostics = %+v, %v", got, err)
	}

	zero, notice := 0, false
	steps := []StepDiagnostics{
		{},
		{RetryCount: &zero, CacheReadTokens: &zero, RequestBytes: &zero, PrefixReusedBytes: &zero, PrefixBreakIndex: &zero, BudgetNotice: &notice, TTFTMs: new(int64)},
		{FinishReason: "length", RequestDigest: testHash('d'), PolicyTraceJSON: `{"v":1}`},
	}
	for i, sd := range steps {
		n := i + 1
		if err := s.AppendStep(ctx, "t1", TurnStep{N: n, Kind: StepModel, StartedMs: 60}); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishStep(ctx, "t1", TurnStep{N: n, Kind: StepModel, Outcome: "reply", EndedMs: 61, Diag: &sd}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.ListStepDiagnostics(ctx, "t1")
	if err != nil || len(rows) != len(steps) {
		t.Fatalf("step diagnostics = %+v, %v", rows, err)
	}
	for i, sd := range steps {
		if !reflect.DeepEqual(rows[i+1], sd) {
			t.Errorf("step %d diagnostics = %+v, want %+v", i+1, rows[i+1], sd)
		}
	}
	var nulls int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM step_diagnostics WHERE n = 1 AND ttft_ms IS NULL AND retry_count IS NULL
		AND finish_reason IS NULL AND cache_read_tokens IS NULL AND request_bytes IS NULL AND request_digest IS NULL
		AND prefix_reused_bytes IS NULL AND prefix_break_index IS NULL AND budget_notice IS NULL AND policy_trace_json IS NULL`).Scan(&nulls); err != nil || nulls != 1 {
		t.Fatalf("an empty row is not all NULL: %d, %v", nulls, err)
	}
	// A step written without Diag has no row, and no read of the step returns diagnostics.
	if err := s.AppendStep(ctx, "t1", TurnStep{N: 4, Kind: StepTool, StartedMs: 62}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishStep(ctx, "t1", TurnStep{N: 4, Kind: StepTool, Outcome: "ok", EndedMs: 63}); err != nil {
		t.Fatal(err)
	}
	if rows, _ := s.ListStepDiagnostics(ctx, "t1"); len(rows) != 3 {
		t.Fatalf("a step without Diag got a row: %+v", rows)
	}
	listed, err := s.ListTurnSteps(ctx, "t1")
	if err != nil || len(listed) != 4 {
		t.Fatalf("steps = %+v, %v", listed, err)
	}
	for _, st := range listed {
		if st.Diag != nil {
			t.Fatalf("ListTurnSteps returned diagnostics for step %d", st.N)
		}
	}
}

// A diagnostics statement that fails does not fail StartTurn or FinishStep: the turn and the
// step commit as they would without it.
func TestFailedDiagnosticsLeaveTheTurnAndStepRecorded(t *testing.T) {
	ctx := context.Background()
	s := openDiagStore(t)
	diagConversation(t, s, "c")
	for _, table := range []string{"config_snapshots", "turn_diagnostics", "step_diagnostics"} {
		if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER fail_`+table+` BEFORE INSERT ON `+table+` BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
			t.Fatal(err)
		}
	}
	startDiagTurn(t, s, "c", "t1", testHash('a'), testDiagnostics("m"))
	// A row that breaks a CHECK fails the same way.
	bad := testDiagnostics("m")
	bad.Turn.PrivacyMode = "none"
	if _, err := s.db.ExecContext(ctx, `DROP TRIGGER fail_turn_diagnostics`); err != nil {
		t.Fatal(err)
	}
	startDiagTurn(t, s, "c", "t2", testHash('b'), bad)

	turns, err := s.ListTurns(ctx, "c")
	if err != nil || len(turns) != 2 || turns[0].ID != "t1" || turns[1].ID != "t2" || turns[0].State != TurnRunning {
		t.Fatalf("turns = %+v, %v", turns, err)
	}
	for _, id := range []string{"t1", "t2"} {
		if _, err := s.GetTurnDiagnostics(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("turn %s diagnostics: %v", id, err)
		}
	}
	if err := s.AppendStep(ctx, "t1", TurnStep{N: 1, Kind: StepModel, StartedMs: 60}); err != nil {
		t.Fatal(err)
	}
	digest := testHash('d')
	if err := s.FinishStep(ctx, "t1", TurnStep{N: 1, Kind: StepModel, Outcome: "reply", Code: "c", EndedMs: 61, Diag: &StepDiagnostics{RequestDigest: digest}}); err != nil {
		t.Fatalf("FinishStep with a failing diagnostics insert: %v", err)
	}
	steps, err := s.ListTurnSteps(ctx, "t1")
	if err != nil || len(steps) != 1 || steps[0].Outcome != "reply" || steps[0].Code != "c" || steps[0].EndedMs != 61 {
		t.Fatalf("steps = %+v, %v", steps, err)
	}
	if rows, err := s.ListStepDiagnostics(ctx, "t1"); err != nil || len(rows) != 0 {
		t.Fatalf("step diagnostics = %+v, %v", rows, err)
	}
	if err := s.FinishTurn(ctx, TurnFinish{TurnID: "t1", Text: "done", Status: StatusComplete, State: TurnAnswered, NowMs: 70}); err != nil {
		t.Fatal(err)
	}
}

// With a Budgets function, StartTurn calls it once, after the start claimed its follow-ups,
// with the claimed events in the order Go recorded them, and records the budgets it returns
// in place of the turn's own. Without one, the row keeps the turn's budgets. A start that
// claims nothing calls it with no event, and a start that fails calls it not at all.
func TestStartTurnRecordsTheBudgetsOfTheClaimedFollowUps(t *testing.T) {
	ctx := context.Background()
	s := draftStore(t, "c")
	draftTurn(t, s, "c", "t1")
	finishDraftTurn(t, s, "t1", TurnAnswered, false)
	insertEvent(t, s, storedEvent("c", "ok", EventConfirmed, "r1/0xaa", FollowUpPending))
	insertEvent(t, s, storedEvent("c", "bad", EventReverted, "r2/0xbb", FollowUpPending))
	insertEvent(t, s, storedEvent("c", "sub", EventSubmitted, "r2/0xbb", FollowUpNone))

	var calls [][]string
	budgets := func(claimed []Event) (int, int) {
		ids := []string{}
		for _, e := range claimed {
			ids = append(ids, e.ID)
		}
		calls = append(calls, ids)
		return 10 + len(claimed), len(claimed)
	}
	start := func(id string, claim bool, withBudgets bool) error {
		ts := followUpStart("c", id, "")
		if !claim {
			ts.FollowUp = nil
		}
		ts.Turn.Diagnostics = testDiagnostics("m")
		if withBudgets {
			ts.Turn.Diagnostics.Budgets = budgets
		}
		_, err := s.StartTurnEvents(ctx, ts)
		return err
	}
	if err := start("f1", true, true); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(calls, [][]string{{"ok", "bad"}}) {
		t.Fatalf("Budgets calls = %v", calls)
	}
	finishDraftTurn(t, s, "f1", TurnAnswered, false)
	if err := start("u1", false, true); err != nil {
		t.Fatal(err)
	}
	finishDraftTurn(t, s, "u1", TurnAnswered, false)
	if err := start("u2", false, false); err != nil {
		t.Fatal(err)
	}
	finishDraftTurn(t, s, "u2", TurnAnswered, false)
	if err := start("f2", true, true); !errors.Is(err, ErrNoFollowUp) {
		t.Fatalf("a follow-up turn with nothing pending: %v", err)
	}
	if !reflect.DeepEqual(calls, [][]string{{"ok", "bad"}, {}}) {
		t.Fatalf("Budgets calls = %v", calls)
	}
	for id, want := range map[string][2]int{"f1": {12, 2}, "u1": {10, 0}, "u2": {8, 12}} {
		d, err := s.GetTurnDiagnostics(ctx, id)
		if err != nil || d.MaxModelSteps != want[0] || d.MaxToolCalls != want[1] || d.MaxCallsPerStep != 4 || d.PrivacyMode != "hosted_strict" {
			t.Errorf("turn %s diagnostics = %+v, %v; want budgets %v", id, d, err, want)
		}
	}
}

// Deleting a conversation deletes each snapshot that no remaining turn names, and keeps a
// snapshot that a turn of another conversation still names.
func TestDeleteConversationDropsOrphanSnapshots(t *testing.T) {
	ctx := context.Background()
	s := openDiagStore(t)
	diagConversation(t, s, "a")
	diagConversation(t, s, "b")
	startDiagTurn(t, s, "a", "a1", testHash('1'), testDiagnostics("shared"))
	startDiagTurn(t, s, "a", "a2", testHash('2'), testDiagnostics("only-a"))
	startDiagTurn(t, s, "b", "b1", testHash('1'), testDiagnostics("shared"))
	if err := s.AppendStep(ctx, "a1", TurnStep{N: 1, Kind: StepModel, StartedMs: 60}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishStep(ctx, "a1", TurnStep{N: 1, Kind: StepModel, Outcome: "reply", EndedMs: 61, Diag: &StepDiagnostics{FinishReason: "stop"}}); err != nil {
		t.Fatal(err)
	}

	if err := s.DeleteConversation(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetConfigSnapshot(ctx, testHash('2')); !errors.Is(err, ErrNotFound) {
		t.Fatalf("orphan snapshot survived: %v", err)
	}
	if snap, err := s.GetConfigSnapshot(ctx, testHash('1')); err != nil || snap.ModelID != "shared" {
		t.Fatalf("shared snapshot = %+v, %v", snap, err)
	}
	for _, table := range []string{"turn_diagnostics", "step_diagnostics"} {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE turn_id LIKE 'a%'`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s kept %d rows of the deleted conversation, %v", table, n, err)
		}
	}
	if err := s.DeleteConversation(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM config_snapshots`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d snapshots left, %v", left, err)
	}
	if err := s.DeleteConversation(ctx, "b"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}

// The sweep checks only the hashes that the deleted conversation's turns named. An orphan
// snapshot of another hash stays, also when the conversation to delete does not exist.
func TestDeleteConversationLeavesOtherOrphanSnapshots(t *testing.T) {
	ctx := context.Background()
	s := openDiagStore(t)
	diagConversation(t, s, "a")
	startDiagTurn(t, s, "a", "a1", testHash('1'), testDiagnostics("only-a"))
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO config_snapshots (config_hash, system_prompt, catalog_json, wire, destination_fingerprint, model_id, created_at_ms)
		VALUES (?, 'system', '[]', 'native', 'fp', 'orphan', 1)
	`, testHash('9')); err != nil {
		t.Fatal(err)
	}

	if err := s.DeleteConversation(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete of a missing conversation: %v", err)
	}
	if err := s.DeleteConversation(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetConfigSnapshot(ctx, testHash('1')); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the deleted conversation's snapshot survived: %v", err)
	}
	if snap, err := s.GetConfigSnapshot(ctx, testHash('9')); err != nil || snap.ModelID != "orphan" {
		t.Fatalf("another orphan snapshot = %+v, %v", snap, err)
	}
}

func TestProbeCountEnd(t *testing.T) {
	ctx := context.Background()
	s := openDiagStore(t)
	diagConversation(t, s, "c")
	startDiagTurn(t, s, "c", "t1", testHash('a'), testDiagnostics("m"))
	if n, err := s.ProbeCount(ctx, "c"); err != nil || n != 0 {
		t.Fatalf("probe count of a conversation without probes = %d, %v", n, err)
	}
	if err := s.SetProbeCountEnd(ctx, "t1", 0); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.GetTurnDiagnostics(ctx, "t1"); d.ProbeCountEnd == nil || *d.ProbeCountEnd != 0 {
		t.Fatalf("probe_count_end = %v, want a measured 0", d.ProbeCountEnd)
	}
	for range 2 {
		if ok, err := s.ChargeProbe(ctx, "c", 5); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	n, err := s.ProbeCount(ctx, "c")
	if err != nil || n != 2 {
		t.Fatalf("probe count = %d, %v", n, err)
	}
	if err := s.SetProbeCountEnd(ctx, "t1", n); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.GetTurnDiagnostics(ctx, "t1"); d.ProbeCountEnd == nil || *d.ProbeCountEnd != 2 {
		t.Fatalf("probe_count_end = %v", d.ProbeCountEnd)
	}
	if err := s.SetProbeCountEnd(ctx, "no-row", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("turn without diagnostics: %v", err)
	}
}
