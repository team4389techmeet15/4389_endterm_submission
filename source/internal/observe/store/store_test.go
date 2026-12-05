package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	appstore "accesslayer/internal/store"
	"accesslayer/internal/turntrace"
)

var update = flag.Bool("update", false, "rewrite the golden files under testdata")

var _ turntrace.Source = (*Reader)(nil)

// TestReaderMethodsAreAFixedList pins the exported methods of Reader and their signatures.
func TestReaderMethodsAreAFixedList(t *testing.T) {
	typ := reflect.TypeFor[*Reader]()
	var b bytes.Buffer
	for i := range typ.NumMethod() {
		m := typ.Method(i)
		fmt.Fprintf(&b, "%s %s\n", m.Name, m.Type)
	}
	path := filepath.Join("testdata", "methods.golden")
	if *update {
		if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b.Bytes(), want) {
		t.Fatalf("the Reader methods changed; got:\n%s", b.Bytes())
	}
}

// readableTables are the only tables the reader's queries may name (spec Section 7.2), with
// the two catalog tables that report the schema.
var readableTables = map[string]bool{
	"turns": true, "turn_steps": true, "turn_diagnostics": true, "step_diagnostics": true, "config_snapshots": true,
	"egress_attempts": true, "mandate_entries": true, "messages": true, "conversation_events": true,
	"schema_migrations": true, "sqlite_master": true,
}

// localOnlyTables hold local-only data that nothing in internal/observe may read.
var localOnlyTables = []string{"vault_entries", "ens_lookups", "ens_names", "contacts", "turn_questions"}

// localOnlyEventColumns are the columns of conversation_events that only this Mac reads.
var localOnlyEventColumns = []string{"display_text", "payload_json", "subject_id"}

// schemaTables returns every table that a migration creates.
func schemaTables(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "..", "store", "migrations", "*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("migrations: %v %v", files, err)
	}
	create := regexp.MustCompile(`(?i)CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?(\w+)`)
	seen := map[string]bool{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range create.FindAllStringSubmatch(string(b), -1) {
			seen[strings.ToLower(m[1])] = true
		}
	}
	for _, name := range localOnlyTables {
		if !seen[name] {
			t.Fatalf("no migration creates %s; the scan would miss a renamed table", name)
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func parseDir(t *testing.T, dir string) []*ast.File {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []*ast.File
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, e.Name()), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, f)
	}
	return out
}

func stringLiterals(n ast.Node) []string {
	var out []string
	ast.Inspect(n, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if s, err := strconv.Unquote(lit.Value); err == nil {
				out = append(out, s)
			}
		}
		return true
	})
	return out
}

// delegatedMethods returns the internal/store functions that the Reader calls: each r.db.X
// method and each appstore.X function.
func delegatedMethods(t *testing.T) []string {
	t.Helper()
	seen := map[string]bool{}
	for _, f := range parseDir(t, ".") {
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch x := sel.X.(type) {
			case *ast.SelectorExpr:
				if id, ok := x.X.(*ast.Ident); ok && id.Name == "r" && x.Sel.Name == "db" {
					seen[sel.Sel.Name] = true
				}
			case *ast.Ident:
				if x.Name == "appstore" && ast.IsExported(sel.Sel.Name) {
					seen[sel.Sel.Name] = true
				}
			}
			return true
		})
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

var (
	tableRef   = regexp.MustCompile(`(?i)\b(?:FROM|JOIN|INTO|UPDATE|TABLE)\s+(\w+)`)
	sqlWrite   = regexp.MustCompile(`(?i)\b(?:INSERT|UPDATE|DELETE|REPLACE|CREATE|DROP|ALTER|ATTACH|VACUUM)\b`)
	looksLikeQ = regexp.MustCompile(`(?i)\b(?:SELECT|FROM)\b`)
)

// The SQL of every internal/store function the Reader calls names only readable tables,
// writes nothing, reads messages only through the assistant row, reads only the kind of a
// mandate entry, and reads no local-only column of an event.
func TestReaderQueriesTouchOnlyTheReadableTables(t *testing.T) {
	all := schemaTables(t)
	funcs := map[string]*ast.FuncDecl{}
	for _, f := range parseDir(t, filepath.Join("..", "..", "store")) {
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok {
				funcs[fn.Name.Name] = fn
			}
		}
	}
	delegated := delegatedMethods(t)
	for _, want := range []string{"TurnRecordByID", "ListTurns", "ListTurnSteps", "ListEgressByScope", "ListMandateKindsForTurn", "ListReplayEvents", "OpenReadOnly"} {
		if !slices.Contains(delegated, want) {
			t.Fatalf("the scan found no call of %s; delegated = %v", want, delegated)
		}
	}
	queries := 0
	for _, name := range delegated {
		fn, ok := funcs[name]
		if !ok {
			if name == "ErrNotFound" || name == "OldestReadableMigration" || name == "LatestMigration" {
				continue
			}
			if _, isType := map[string]bool{"TurnRecord": true, "TurnStep": true, "TurnDiagnostics": true, "StepDiagnostics": true,
				"ConfigSnapshot": true, "EgressAttempt": true, "MandateEntry": true, "TurnRef": true, "Event": true, "Store": true}[name]; isType {
				continue
			}
			t.Fatalf("no internal/store function %s", name)
		}
		for _, lit := range stringLiterals(fn.Body) {
			if !looksLikeQ.MatchString(lit) {
				continue
			}
			queries++
			if sqlWrite.MatchString(lit) {
				t.Errorf("%s runs a statement that writes: %s", name, lit)
			}
			for _, m := range tableRef.FindAllStringSubmatch(lit, -1) {
				if !readableTables[strings.ToLower(m[1])] {
					t.Errorf("%s names the table %s: %s", name, m[1], lit)
				}
			}
			for _, table := range all {
				if !readableTables[table] && regexp.MustCompile(`(?i)\b`+table+`\b`).MatchString(lit) {
					t.Errorf("%s names the table %s: %s", name, table, lit)
				}
			}
			if strings.Contains(lit, "messages") && !strings.Contains(lit, "JOIN messages m ON m.id = t.assistant_message_id") {
				t.Errorf("%s reads messages other than the assistant row: %s", name, lit)
			}
			if strings.Contains(lit, "mandate_entries") && !strings.Contains(lit, "SELECT kind FROM mandate_entries") {
				t.Errorf("%s reads more than the kind of a mandate entry: %s", name, lit)
			}
			for _, col := range localOnlyEventColumns {
				if strings.Contains(lit, "conversation_events") && strings.Contains(lit, col) {
					t.Errorf("%s reads the local-only column %s of an event: %s", name, col, lit)
				}
			}
			if strings.Contains(lit, "FROM conversation_events") && !strings.Contains(lit, "SELECT id, kind, model_text, after_turn_seq, COALESCE(follow_up_turn_id, '') FROM conversation_events") {
				t.Errorf("%s reads other columns of an event: %s", name, lit)
			}
		}
	}
	if queries < 10 {
		t.Fatalf("the scan found %d queries; it is not reading the store source", queries)
	}
}

// The reader's own source names no table outside the readable list in a string, and no
// source file of internal/observe names a local-only table anywhere, comments included.
func TestObserveSourceNamesNoOtherTable(t *testing.T) {
	all := schemaTables(t)
	files := 0
	err := filepath.WalkDir("..", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == "testdata" {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		files++
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, table := range localOnlyTables {
			if regexp.MustCompile(`(?i)\b` + table + `\b`).Match(src) {
				t.Errorf("%s names the local-only table %s", path, table)
			}
		}
		if filepath.Dir(path) != filepath.Join("..", "store") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, src, 0)
		if err != nil {
			return err
		}
		for _, lit := range stringLiterals(f) {
			for _, table := range all {
				if !readableTables[table] && regexp.MustCompile(`\b`+table+`\b`).MatchString(lit) {
					t.Errorf("%s holds the table name %s in %.80q", path, table, lit)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 6 {
		t.Fatalf("scanned %d files; the walk missed the observe packages", files)
	}
}

func newAppStore(t *testing.T) *appstore.Store {
	t.Helper()
	s, err := appstore.Open(context.Background(), filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.CreateConversation(context.Background(), appstore.Conversation{ID: "conv_a", Name: "a", DestinationFingerprint: "fp", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	return s
}

func startTurn(t *testing.T, s *appstore.Store, id string, diag *appstore.NewTurnDiagnostics) {
	t.Helper()
	ctx := context.Background()
	if _, _, err := s.StartTurn(ctx, appstore.TurnStart{
		ConversationID: "conv_a",
		User:           appstore.Message{Role: appstore.RoleUser, TurnID: id, Text: "TYPED_ONLY_MARKER", Status: appstore.StatusComplete, CreatedAtMs: 10, UpdatedAtMs: 10},
		Assistant:      appstore.Message{Role: appstore.RoleAssistant, TurnID: id, Status: appstore.StatusStreaming, CreatedAtMs: 10, UpdatedAtMs: 10},
		Turn: &appstore.NewTurn{ConfigHash: strings.Repeat("a", 64), ScreenedUserText: "screened", Diagnostics: diag,
			AliasBindings: []appstore.AliasBinding{{Alias: "[PERSON_1]", Surface: "Surface Name", Bound: "[CONTACT_1]", Label: "Label"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendStep(ctx, id, appstore.TurnStep{N: 1, Kind: appstore.StepModel, StartedMs: 11}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishStep(ctx, id, appstore.TurnStep{N: 1, Kind: appstore.StepModel, Outcome: "reply", StartedMs: 11, EndedMs: 20,
		Diag: &appstore.StepDiagnostics{RetryCount: new(int)}}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishTurn(ctx, appstore.TurnFinish{TurnID: id, Text: "reply", Status: appstore.StatusComplete, State: appstore.TurnAnswered, NowMs: 30}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendMandateEntries(ctx, []appstore.MandateEntry{{TurnID: id, Kind: appstore.MandateAsked, ActionID: id, Body: `{"kind":"asked","secret":"BODY_MARKER"}`, CreatedAtMs: 25}}); err != nil {
		t.Fatal(err)
	}
}

// The Reader reads a live database: it drops alias bindings and mandate bodies, and never
// returns the typed user text.
func TestReaderReadsALiveDatabase(t *testing.T) {
	ctx := context.Background()
	s := newAppStore(t)
	snap := appstore.ConfigSnapshot{SystemPrompt: "sys", CatalogJSON: "[]", Wire: "native", DestinationFingerprint: "fp", ModelID: "m"}
	startTurn(t, s, "turn_1", &appstore.NewTurnDiagnostics{Turn: appstore.TurnDiagnostics{TriggerKind: "user", PrivacyMode: "hosted_strict", ProfileName: "p"}, Snapshot: snap})

	r, err := Open(ctx, s.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Migration() != appstore.LatestMigration() || r.Newer() || !r.Diagnostics() {
		t.Fatalf("migration %d newer %v diagnostics %v", r.Migration(), r.Newer(), r.Diagnostics())
	}
	rec, err := r.TurnRecordByID(ctx, "turn_1")
	if err != nil || rec.AliasBindings != nil || rec.AssistantText != "reply" {
		t.Fatalf("TurnRecordByID = %+v, %v", rec, err)
	}
	turns, err := r.ListTurns(ctx, "conv_a")
	if err != nil || len(turns) != 1 || turns[0].AliasBindings != nil {
		t.Fatalf("ListTurns = %+v, %v", turns, err)
	}
	entries, err := r.ListMandateEntriesForTurn(ctx, "turn_1")
	if err != nil || len(entries) != 1 || entries[0] != (appstore.MandateEntry{Kind: appstore.MandateAsked}) {
		t.Fatalf("ListMandateEntriesForTurn = %+v, %v", entries, err)
	}
	if _, err := r.GetTurnDiagnostics(ctx, "turn_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.TurnRecordByID(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing turn: %v", err)
	}
	rows, err := turntrace.Load(ctx, r, "turn_1")
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%+v", rows); strings.Contains(got, "TYPED_ONLY_MARKER") || strings.Contains(got, "BODY_MARKER") || strings.Contains(got, "Surface Name") {
		t.Fatalf("the rows hold local-only data: %s", got)
	}
}

// ListEvents reads the five columns that a replay and a trace need: never the subject, the
// payload or the display text of an event.
func TestReaderListsEventsWithoutLocalOnlyColumns(t *testing.T) {
	ctx := context.Background()
	s := newAppStore(t)
	startTurn(t, s, "turn_1", nil)
	for _, e := range []appstore.Event{
		{ID: "ev_1", ConversationID: "conv_a", Kind: appstore.EventDraftCreated, SubjectID: "SUBJECT_MARKER", PayloadJSON: `{"m":"PAYLOAD_MARKER"}`,
			ModelText: "[EVENT]one[/EVENT]", DisplayText: "DISPLAY_MARKER", CreatedAtMs: 40},
		{ID: "ev_2", ConversationID: "conv_a", Kind: appstore.EventReverted, SubjectID: "SUBJECT_MARKER", ModelText: "[EVENT]two[/EVENT]",
			DisplayText: "DISPLAY_MARKER", FollowUpState: appstore.FollowUpPending, CreatedAtMs: 41},
	} {
		if _, err := s.InsertEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	r, err := Open(ctx, s.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, err := r.ListEvents(ctx, "conv_a")
	want := []appstore.Event{
		{ID: "ev_1", ConversationID: "conv_a", Kind: appstore.EventDraftCreated, ModelText: "[EVENT]one[/EVENT]", AfterTurnSeq: 1},
		{ID: "ev_2", ConversationID: "conv_a", Kind: appstore.EventReverted, ModelText: "[EVENT]two[/EVENT]", AfterTurnSeq: 1},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ListEvents = %+v, %v; want %+v", got, err, want)
	}
	if none, err := r.ListEvents(ctx, "conv_missing"); err != nil || none != nil {
		t.Fatalf("events of a missing conversation = %+v, %v", none, err)
	}
}

// rewrite runs statements on the database file through a writable handle, as a test sets up
// an older or newer schema.
func rewrite(t *testing.T, path string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// A database at migration 25 has no diagnostics tables: it opens, its diagnostics reads
// return nothing, and its turns trace with diagnostics false.
func TestReaderReadsAMigration25Database(t *testing.T) {
	ctx := context.Background()
	s := newAppStore(t)
	startTurn(t, s, "turn_1", nil)
	path := s.DBPath()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	rewrite(t, path, `DROP TABLE step_diagnostics`, `DROP TABLE turn_diagnostics`, `DROP TABLE config_snapshots`,
		`DROP TABLE conversation_events`, `DELETE FROM schema_migrations WHERE version >= 26`)

	r, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Migration() != 25 || r.Diagnostics() || r.Newer() {
		t.Fatalf("migration %d diagnostics %v newer %v", r.Migration(), r.Diagnostics(), r.Newer())
	}
	if _, err := r.GetTurnDiagnostics(ctx, "turn_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetTurnDiagnostics = %v", err)
	}
	if _, err := r.GetConfigSnapshot(ctx, strings.Repeat("a", 64)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetConfigSnapshot = %v", err)
	}
	if d, err := r.ListStepDiagnostics(ctx, "turn_1"); err != nil || len(d) != 0 {
		t.Fatalf("ListStepDiagnostics = %v, %v", d, err)
	}
	if e, err := r.ListEvents(ctx, "conv_a"); err != nil || e != nil {
		t.Fatalf("ListEvents = %v, %v", e, err)
	}
	rows, err := turntrace.Load(ctx, r, "turn_1")
	if err != nil {
		t.Fatal(err)
	}
	if tr := turntrace.Build(rows, turntrace.Options{}); tr.Turn.Diagnostics || len(tr.Steps) != 1 || tr.Steps[0].Outcome != "reply" {
		t.Fatalf("trace = %+v", tr)
	}
}

func TestReaderReportsANewerOrTooOldDatabase(t *testing.T) {
	ctx := context.Background()
	s := newAppStore(t)
	path := s.DBPath()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	next := appstore.LatestMigration() + 1
	rewrite(t, path, fmt.Sprintf(`INSERT INTO schema_migrations (version, applied_at_ms) VALUES (%d, 1)`, next))
	r, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if r.Migration() != next || !r.Newer() {
		t.Fatalf("migration %d newer %v", r.Migration(), r.Newer())
	}
	_ = r.Close()

	rewrite(t, path, fmt.Sprintf(`DELETE FROM schema_migrations WHERE version >= %d`, appstore.OldestReadableMigration))
	if _, err := Open(ctx, path); !errors.Is(err, ErrTooOld) {
		t.Fatalf("a migration 21 database: %v", err)
	}
	empty := filepath.Join(t.TempDir(), "empty.db")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, empty); !errors.Is(err, ErrTooOld) {
		t.Fatalf("an empty file: %v", err)
	}
}
