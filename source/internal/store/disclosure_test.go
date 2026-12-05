package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/core"
)

func egressRow(id, scope string, corr core.CorrelationID, startedAt int64, summary string) EgressAttempt {
	return EgressAttempt{
		AttemptID: id, Purpose: EgressPurposeRPC, DestinationLabel: "https://rpc.example", CorrelationID: corr,
		StartedAtMs: startedAt, Scope: scope, Party: EgressPartyRemote, RequestBytes: 10, Summary: summary,
	}
}

func scopesByID(t *testing.T, s *Store) map[string]string {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(), `SELECT attempt_id, COALESCE(scope, '') FROM egress_attempts`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, scope string
		if err := rows.Scan(&id, &scope); err != nil {
			t.Fatal(err)
		}
		out[id] = scope
	}
	return out
}

// TestEgressScopeIsStoredAndNeverInherited checks that a row keeps exactly the scope it
// was begun with. A row without a scope stays unscoped even when an earlier row with the
// same correlation id has one: two simulations can share a correlation id, so a guess by
// correlation id could file a row under the wrong turn.
func TestEgressScopeIsStoredAndNeverInherited(t *testing.T) {
	ctx := context.Background()
	s, _ := openTurnStore(t)
	rows := []EgressAttempt{
		egressRow("a1", "turn_one", "sim-corr", 100, `{"methods":{"anvil_reset":1}}`),
		egressRow("a2", "", "sim-corr", 101, `{"methods":{"eth_getBalance":1}}`),
		egressRow("a3", "turn_two", "sim-corr", 102, `{}`),
		egressRow("a4", "turn_one", "sim-corr", 103, `{"methods":{"eth_getCode":1}}`),
		// A writer that measures nothing stores neither a summary nor a size.
		{AttemptID: "a5", Purpose: EgressPurposeFetch, DestinationLabel: "https://site.example", CorrelationID: "other-corr", StartedAtMs: 105, Scope: "turn_one", RequestBytes: 99},
	}
	rows[0].Party = EgressPartyLocal
	for _, r := range rows {
		if err := s.RecordEgressStart(ctx, r); err != nil {
			t.Fatalf("RecordEgressStart(%s): %v", r.AttemptID, err)
		}
	}
	want := map[string]string{"a1": "turn_one", "a2": "", "a3": "turn_two", "a4": "turn_one", "a5": "turn_one"}
	if got := scopesByID(t, s); !maps.Equal(got, want) {
		t.Fatalf("scopes = %v, want %v", got, want)
	}
	if err := s.FinishEgressAttempt(ctx, "a4", EgressOutcomeOK, 150); err != nil {
		t.Fatal(err)
	}
	listed, err := s.ListEgressByScope(ctx, "turn_one")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range listed {
		ids = append(ids, r.AttemptID)
	}
	if !slices.Equal(ids, []string{"a1", "a4", "a5"}) {
		t.Fatalf("ListEgressByScope ids = %v", ids)
	}
	if a1 := listed[0]; a1.Party != EgressPartyLocal || a1.Summary != `{"methods":{"anvil_reset":1}}` || a1.RequestBytes != 10 {
		t.Fatalf("a1 = %+v", a1)
	}
	if a4 := listed[1]; a4.Party != EgressPartyRemote || a4.CompletedAtMs == nil || *a4.CompletedAtMs != 150 || a4.Outcome != EgressOutcomeOK {
		t.Fatalf("a4 = %+v", a4)
	}
	if a5 := listed[2]; a5.Summary != "" || a5.RequestBytes != 0 || a5.Party != "" {
		t.Fatalf("a5 = %+v", a5)
	}

	// Local and remote rows of one purpose and destination never merge into one group.
	groups := GroupEgressAttempts(listed)
	if len(groups) != 3 {
		t.Fatalf("groups = %+v", groups)
	}
	if g := groups[0]; g.Purpose != EgressPurposeRPC || g.Party != EgressPartyLocal || g.Attempts != 1 || len(g.Summaries) != 1 {
		t.Fatalf("local rpc group = %+v", g)
	}
	if g := groups[1]; g.Party != EgressPartyRemote || g.Attempts != 1 || g.RequestBytes != 10 || g.FirstAtMs != 103 || g.LastAtMs != 150 ||
		g.Outcomes[EgressOutcomeOK] != 1 {
		t.Fatalf("remote rpc group = %+v", g)
	}
	if g := groups[2]; g.Purpose != EgressPurposeFetch || g.Attempts != 1 || g.Summaries != nil {
		t.Fatalf("fetch group = %+v", g)
	}
	if _, err := s.ListEgressByScope(ctx, "bad scope"); err == nil {
		t.Fatal("an unsafe scope was listed")
	}
}

func TestGroupEgressAttemptsAddsUpOneGroup(t *testing.T) {
	done := int64(40)
	rows := []EgressAttempt{
		{Purpose: EgressPurposeModel, DestinationLabel: "d", Party: EgressPartyRemote, StartedAtMs: 20, RequestBytes: 5, Outcome: EgressOutcomeOK, Summary: `{"messages":2}`},
		{Purpose: EgressPurposeModel, DestinationLabel: "d", Party: EgressPartyRemote, StartedAtMs: 10, RequestBytes: 7, Outcome: EgressOutcomeFailed, CompletedAtMs: &done},
	}
	groups := GroupEgressAttempts(rows)
	if len(groups) != 1 {
		t.Fatalf("groups = %+v", groups)
	}
	g := groups[0]
	if g.Attempts != 2 || g.RequestBytes != 12 || g.FirstAtMs != 10 || g.LastAtMs != 40 || g.Outcomes[EgressOutcomeOK] != 1 ||
		g.Outcomes[EgressOutcomeFailed] != 1 || !slices.Equal(g.Summaries, []string{`{"messages":2}`}) {
		t.Fatalf("group = %+v", g)
	}
}

func TestRecordEgressStartRefusesUnsafeDisclosureFields(t *testing.T) {
	ctx := context.Background()
	s, _ := openTurnStore(t)
	badParty := egressRow("b7", "turn_x", "c", 1, `{}`)
	badParty.Party = "elsewhere"
	for name, r := range map[string]EgressAttempt{
		"scope with a space":   egressRow("b1", "turn one", "c", 1, `{}`),
		"long scope":           egressRow("b2", strings.Repeat("t", 65), "c", 1, `{}`),
		"summary not json":     egressRow("b3", "turn_x", "c", 1, `methods eth_call`),
		"summary not object":   egressRow("b4", "turn_x", "c", 1, `["eth_call"]`),
		"summary too long":     egressRow("b5", "turn_x", "c", 1, `{"x":"`+strings.Repeat("a", 4100)+`"}`),
		"negative byte length": {AttemptID: "b6", Purpose: EgressPurposeRPC, DestinationLabel: "x", CorrelationID: "c", Summary: `{}`, RequestBytes: -1},
		"unknown party":        badParty,
	} {
		if err := s.RecordEgressStart(ctx, r); err == nil {
			t.Errorf("%s: row accepted", name)
		}
	}
	if got := scopesByID(t, s); len(got) != 0 {
		t.Fatalf("refused rows were written: %v", got)
	}
	// The table refuses the same values from any writer.
	for _, stmt := range []string{
		`INSERT INTO egress_attempts (attempt_id, purpose, destination_label, correlation_id, started_at_ms, outcome, summary) VALUES ('r1', 'rpc', 'x', 'c', 1, 'started', 'not json')`,
		`INSERT INTO egress_attempts (attempt_id, purpose, destination_label, correlation_id, started_at_ms, outcome, request_bytes) VALUES ('r2', 'rpc', 'x', 'c', 1, 'started', -5)`,
		`INSERT INTO egress_attempts (attempt_id, purpose, destination_label, correlation_id, started_at_ms, outcome, scope) VALUES ('r3', 'rpc', 'x', 'c', 1, 'started', '')`,
		`INSERT INTO egress_attempts (attempt_id, purpose, destination_label, correlation_id, started_at_ms, outcome, party) VALUES ('r4', 'rpc', 'x', 'c', 1, 'started', 'elsewhere')`,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err == nil {
			t.Errorf("table accepted: %s", stmt)
		}
	}
	// The forwarding class is reserved for the configuration change: the table and the
	// store accept it today, although no writer sets it.
	fwd := egressRow("f1", "turn_x", "c", 1, `{}`)
	fwd.Party = EgressPartyForwarding
	if err := s.RecordEgressStart(ctx, fwd); err != nil {
		t.Fatalf("forwarding row: %v", err)
	}
}

// TestMigration0011AddsDisclosureToExistingDatabases opens databases that a build already
// migrated to version 9, one with a version 10 row from another branch's migration, each
// with an egress row. Version 11 applies to both, and the old row has no disclosure fields.
func TestMigration0011AddsDisclosureToExistingDatabases(t *testing.T) {
	for _, withV10 := range []bool{false, true} {
		ctx := context.Background()
		dataDir := filepath.Join(t.TempDir(), "data")
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(dataDir, dbFileName)
		rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at_ms INTEGER NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		for _, m := range schemaMigrations {
			if m.version > 9 {
				continue
			}
			sqlBytes, err := migrationsFS.ReadFile(m.file)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := rawDB.ExecContext(ctx, string(sqlBytes)); err != nil {
				t.Fatalf("apply %s: %v", m.file, err)
			}
			if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (?, 1)`, m.version); err != nil {
				t.Fatal(err)
			}
		}
		if withV10 {
			if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (10, 1)`); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO egress_attempts (attempt_id, purpose, destination_label, correlation_id, started_at_ms, outcome)
			VALUES ('old', 'model', 'https://api.example', 'corr-old', 1, 'ok')`); err != nil {
			t.Fatal(err)
		}
		if err := rawDB.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dbPath, 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := Open(ctx, dataDir)
		if err != nil {
			t.Fatalf("Open (v10 row %v): %v", withV10, err)
		}
		var applied int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 11`).Scan(&applied); err != nil || applied != 1 {
			t.Fatalf("migration 11 applied %d times (v10 row %v): %v", applied, withV10, err)
		}
		var scope, party, summary sql.NullString
		var size sql.NullInt64
		if err := s.db.QueryRowContext(ctx, `SELECT scope, party, request_bytes, summary FROM egress_attempts WHERE attempt_id = 'old'`).
			Scan(&scope, &party, &size, &summary); err != nil || scope.Valid || party.Valid || size.Valid || summary.Valid {
			t.Fatalf("old row disclosure = %v %v %v %v, %v", scope, party, size, summary, err)
		}
		if err := s.RecordEgressStart(ctx, egressRow("new", "turn_new", "corr-old", 2, `{"methods":{"eth_call":1}}`)); err != nil {
			t.Fatal(err)
		}
		if listed, err := s.ListEgressByScope(ctx, "turn_new"); err != nil || len(listed) != 1 || listed[0].AttemptID != "new" {
			t.Fatalf("new row = %+v, %v", listed, err)
		}
		if _, err := s.db.ExecContext(ctx, `SELECT seq, turn_id, grant_operation_id, kind, action_id, hash, body, created_at_ms FROM mandate_entries`); err != nil {
			t.Fatalf("mandate_entries after upgrade: %v", err)
		}
		_ = s.Close()
	}
}

func TestTurnRecordByIDAndPaymentLinkForRecord(t *testing.T) {
	ctx := context.Background()
	s, _ := openTurnStore(t)
	startTestTurn(t, s, "turn_pay", true)
	got, err := s.TurnRecordByID(ctx, "turn_pay")
	if err != nil || got.ID != "turn_pay" || got.ConversationID != "conv-1" || got.ScreenedUserText != "screened turn_pay" || got.State != TurnRunning {
		t.Fatalf("TurnRecordByID = %+v, %v", got, err)
	}
	if _, err := s.TurnRecordByID(ctx, "turn_none"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing turn: %v", err)
	}
	if _, err := s.PaymentLinkForRecord(ctx, "turn_pay"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("payment link before a review: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO reviews (id, snapshot) VALUES ('rev-1', x'7b7d');
		INSERT INTO records (id, review_id, snapshot) VALUES ('turn_pay', 'rev-1', x'7b7d');`); err != nil {
		t.Fatal(err)
	}
	link, err := s.PaymentLinkForRecord(ctx, "turn_pay")
	if err != nil || link.ReviewID != "rev-1" || link.Confirmed {
		t.Fatalf("unconfirmed link = %+v, %v", link, err)
	}
	risk := [32]byte{1, 2, 3}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO confirmations (review_id, risk_hash, confirmed_at_ms) VALUES ('rev-1', ?, 77)`, risk[:]); err != nil {
		t.Fatal(err)
	}
	link, err = s.PaymentLinkForRecord(ctx, "turn_pay")
	if err != nil || !link.Confirmed || link.RiskHash != risk || link.ConfirmedAtMs != 77 {
		t.Fatalf("confirmed link = %+v, %v", link, err)
	}
}
