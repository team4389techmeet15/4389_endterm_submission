package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/observe/replay"
)

// runCLI runs the command with the environment env.
func runCLI(t *testing.T, env map[string]string, args ...string) (stdout, stderr []byte, code int) {
	t.Helper()
	return runCLIContext(context.Background(), env, args...)
}

// runCLIContext runs the command under ctx, whose end stands for an interrupt.
func runCLIContext(ctx context.Context, env map[string]string, args ...string) (stdout, stderr []byte, code int) {
	var out, errOut bytes.Buffer
	code = run(ctx, args, &out, &errOut, func(k string) string { return env[k] })
	return out.Bytes(), errOut.Bytes(), code
}

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, got, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run go test ./cmd/inspect -update to create it): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s differs from the golden file; got:\n%s", name, got)
	}
}

type golden struct {
	name string
	args []string
	exit int
}

func goldenCases() []golden {
	db, t2 := fixtures.main, fixtures.trial2
	turn := func(name string) string { return id("turn_", name) }
	forms := func(name string, args ...string) []golden {
		return []golden{
			{name + ".txt", args, exitOK},
			{name + ".json", append(append([]string{}, args...), "--json"), exitOK},
			{name + ".brief", append(append([]string{}, args...), "--brief"), exitOK},
			{name + ".brief.json", append(append([]string{}, args...), "--json", "--brief"), exitOK},
		}
	}
	var out []golden
	out = append(out, forms("list", "list", "--db", db)...)
	out = append(out, golden{"list_failures.brief", []string{"list", "--db", db, "--failures-only", "--brief"}, exitOK},
		golden{"list_conversation.txt", []string{"list", "--db", db, "--conversation", id("conv_", "b"), "--limit", "2"}, exitOK})
	out = append(out, forms("show_invalid", "show", turn("invalid"), "--db", db)...)
	out = append(out, forms("show_step", "show", turn("invalid"), "--db", db, "--step", "2")...)
	out = append(out,
		golden{"show_explain.txt", []string{"show", turn("explain"), "--db", db}, exitOK},
		golden{"show_repeat.brief", []string{"show", turn("repeat"), "--db", db, "--brief"}, exitOK},
		golden{"show_provider.brief", []string{"show", turn("provider"), "--db", db, "--brief"}, exitOK},
		golden{"show_provider.brief.json", []string{"show", turn("provider"), "--db", db, "--json", "--brief"}, exitOK},
		golden{"show_clean.brief.json", []string{"show", turn("clean"), "--db", db, "--json", "--brief"}, exitOK},
		golden{"show_budget.txt", []string{"show", turn("budget"), "--db", db}, exitOK},
		golden{"show_after_budget.brief", []string{"show", turn("after_budget"), "--db", db, "--brief"}, exitOK},
		golden{"show_after_page.txt", []string{"show", turn("after_page"), "--db", db}, exitOK},
		golden{"show_old.txt", []string{"show", turn("old"), "--db", db}, exitOK},
		golden{"show_unverified.brief", []string{"show", turn("unverified"), "--db", db, "--brief"}, exitOK},
		golden{"show_page_content.txt", []string{"show", turn("page"), "--db", db, "--with-content"}, exitOK},
		golden{"show_failures.txt", []string{"show", turn("local"), "--db", db, "--failures-only"}, exitOK},
	)
	out = append(out, forms("replay", "replay", "--all", "--db", db)...)
	out = append(out, golden{"replay_conversation.brief", []string{"replay", "--conversation", id("conv_", "b"), "--db", db, "--brief", "--failures-only"}, exitOK})
	out = append(out, forms("cluster", "cluster", fixtures.dir)...)
	out = append(out, golden{"cluster_failures.brief", []string{"cluster", db, t2, "--failures-only", "--brief"}, exitOK})
	out = append(out, forms("diff_turn", "diff", "turn:"+turn("clean"), "turn:"+turn("repeat"), "--db", db)...)
	out = append(out, forms("diff_cohort", "diff", "cohort:privacy_mode=hosted_strict", "cohort:privacy_mode=local_standard", "--db", db)...)
	out = append(out, golden{"diff_cohort_db_b.txt", []string{"diff", "cohort:model_id=test-model", "cohort:model_id=other-model", "--db", db, "--db-b", t2}, exitOK})
	return out
}

func TestGoldenOutputs(t *testing.T) {
	for _, g := range goldenCases() {
		stdout, stderr, code := runCLI(t, nil, g.args...)
		if code != g.exit {
			t.Fatalf("%s: exit %d, want %d: %s%s", g.name, code, g.exit, stdout, stderr)
		}
		if len(stderr) > 0 {
			t.Errorf("%s: stderr %s", g.name, stderr)
		}
		checkGolden(t, g.name, stdout)
		if strings.HasSuffix(g.name, ".json") {
			var v map[string]any
			if err := json.Unmarshal(stdout, &v); err != nil || v["schema_version"] != float64(1) || v["kind"] == "" || bytes.Count(stdout, []byte("\n")) != 1 {
				t.Errorf("%s is not one JSON object with schema_version 1 and a kind: %v", g.name, err)
			}
			kind, _ := v["kind"].(string)
			if brief := strings.HasSuffix(g.name, ".brief.json"); brief != strings.HasSuffix(kind, "_brief") || brief && len(stdout) > briefCap(g.args) {
				t.Errorf("%s: kind %q, %d bytes", g.name, kind, len(stdout))
			}
		}
		if bytes.Contains(stdout, []byte("\x1b[")) {
			t.Errorf("%s holds a color code", g.name)
		}
	}
	page := filepath.Join(t.TempDir(), "trace.html")
	if _, _, code := runCLI(t, nil, "show", id("turn_", "invalid"), "--db", fixtures.main, "--html", page); code != exitOK {
		t.Fatalf("show --html: exit %d", code)
	}
	checkGolden(t, "show_invalid.html", mustRead(t, page))
}

// Two runs give the same bytes, and the output does not depend on the path of the database.
func TestOutputIsDeterministic(t *testing.T) {
	moved := copyDB(t, fixtures.main)
	for _, g := range goldenCases() {
		a, _, _ := runCLI(t, nil, g.args...)
		b, _, _ := runCLI(t, nil, g.args...)
		if !bytes.Equal(a, b) {
			t.Errorf("%s: two runs differ", g.name)
		}
		args := append([]string{}, g.args...)
		for i, arg := range args {
			if arg == fixtures.main {
				args[i] = moved
			}
		}
		if c, _, _ := runCLI(t, nil, args...); !bytes.Equal(a, c) {
			t.Errorf("%s: a copy of the database at another path gives other bytes", g.name)
		}
	}
	// INSPECT_DB names the database when --db does not.
	a, _, _ := runCLI(t, nil, "list", "--db", fixtures.main, "--json")
	b, _, code := runCLI(t, map[string]string{"INSPECT_DB": fixtures.main}, "list", "--json")
	if code != exitOK || !bytes.Equal(a, b) {
		t.Fatalf("INSPECT_DB: exit %d, output differs", code)
	}
}

// briefCap is the byte cap of the brief form of a command.
func briefCap(args []string) int {
	if args[0] == "list" || args[0] == "cluster" {
		return 4096
	}
	return 2048
}

var truncatedLine = regexp.MustCompile(`(?m)^truncated=([1-9][0-9]*)\n\z`)

// The brief form stays within its byte cap on a large database and ends with the count of
// what it left out.
func TestBriefByteCaps(t *testing.T) {
	db := fixtures.large
	cases := []struct {
		name string
		cap  int
		args []string
	}{
		{"list", 4096, []string{"list", "--db", db, "--limit", "1000", "--brief"}},
		{"list failures", 4096, []string{"list", "--db", db, "--limit", "1000", "--failures-only", "--brief"}},
		{"cluster", 4096, []string{"cluster", db, "--brief"}},
		{"show", 2048, []string{"show", id("turn_", "many_calls"), "--db", db, "--brief"}},
		{"replay", 2048, []string{"replay", "--all", "--db", db, "--brief"}},
		{"diff cohort", 2048, []string{"diff", "cohort:profile_name=profile_a", "cohort:profile_name=profile_b", "--db", db, "--brief"}},
		{"diff turn", 2048, []string{"diff", "turn:" + id("turn_", "many_calls"), "turn:" + id("turn_", "large_0"), "--db", db, "--brief"}},
	}
	for _, c := range cases {
		stdout, stderr, code := runCLI(t, nil, c.args...)
		if code != exitOK {
			t.Fatalf("%s: exit %d: %s", c.name, code, stderr)
		}
		if len(stdout) > c.cap {
			t.Errorf("%s: %d bytes, cap %d", c.name, len(stdout), c.cap)
		}
		if !truncatedLine.Match(stdout) {
			t.Errorf("%s: no truncated count at the end:\n%s", c.name, stdout)
		}
		if len(stdout) < c.cap-400 {
			t.Errorf("%s: %d bytes leaves the cap of %d mostly unused", c.name, len(stdout), c.cap)
		}

		// The brief JSON form keeps the same cap and counts what it cut.
		stdout, stderr, code = runCLI(t, nil, append(c.args, "--json")...)
		var v struct {
			SchemaVersion int    `json:"schema_version"`
			Kind          string `json:"kind"`
			Truncated     int    `json:"truncated"`
		}
		if code != exitOK || json.Unmarshal(stdout, &v) != nil || v.SchemaVersion != 1 || !strings.HasSuffix(v.Kind, "_brief") {
			t.Fatalf("%s --json: exit %d: %s%s", c.name, code, stdout, stderr)
		}
		if len(stdout) > c.cap || v.Truncated == 0 || len(stdout) < c.cap-400 {
			t.Errorf("%s --json: %d bytes of cap %d, truncated %d", c.name, len(stdout), c.cap, v.Truncated)
		}
	}
	// A full list prints every turn: 121 turns, the truncated count and the kept lines add up.
	stdout, _, _ := runCLI(t, nil, "list", "--db", db, "--limit", "1000", "--brief")
	m := truncatedLine.FindSubmatch(stdout)
	left, _ := strconv.Atoi(string(m[1]))
	if kept := bytes.Count(stdout, []byte("\n")) - 2; kept+left != 121 {
		t.Fatalf("kept %d and truncated %d of 121 turns", kept, left)
	}
}

func TestExitCodes(t *testing.T) {
	db := fixtures.main
	dir := t.TempDir()
	cases := []struct {
		name string
		env  map[string]string
		args []string
		exit int
		code string // the JSON error code, when --json is set
	}{
		{"help", nil, []string{"help"}, exitOK, ""},
		{"no arguments", nil, nil, exitError, ""},
		{"unknown command", nil, []string{"frobnicate", "--json"}, exitError, errUsage},
		{"unknown flag", nil, []string{"list", "--db", db, "--bogus", "--json"}, exitError, errUsage},
		{"no database", nil, []string{"list", "--json"}, exitError, errUsage},
		{"missing database", nil, []string{"list", "--db", filepath.Join(dir, "missing.db"), "--json"}, exitError, errOpen},
		{"junk database", nil, []string{"list", "--db", filepath.Join(fixtures.dir, "junk.db"), "--json"}, exitError, errOpen},
		{"show without a turn", nil, []string{"show", "--db", db, "--json"}, exitError, errUsage},
		{"show a missing turn", nil, []string{"show", "turn_missing", "--db", db, "--json"}, exitError, errNotFound},
		{"show a missing step", nil, []string{"show", id("turn_", "clean"), "--db", db, "--step", "99", "--json"}, exitError, errNotFound},
		{"html with content", nil, []string{"show", id("turn_", "clean"), "--db", db, "--with-content", "--html", filepath.Join(dir, "x.html"), "--json"}, exitError, errUsage},
		{"html to a directory", nil, []string{"show", id("turn_", "clean"), "--db", db, "--html", dir, "--json"}, exitError, errNotRegular},
		{"replay two targets", nil, []string{"replay", id("turn_", "clean"), "--all", "--db", db, "--json"}, exitError, errUsage},
		{"replay a missing turn", nil, []string{"replay", "turn_missing", "--db", db, "--json"}, exitError, errNotFound},
		{"replay all", nil, []string{"replay", "--all", "--db", db}, exitOK, ""},
		{"cluster without paths", nil, []string{"cluster", "--json"}, exitError, errUsage},
		{"cluster of missing paths", nil, []string{"cluster", filepath.Join(dir, "none.db")}, exitOK, ""},
		{"diff of two kinds", nil, []string{"diff", "turn:" + id("turn_", "clean"), "cohort:model_id=x", "--db", db, "--json"}, exitError, errUsage},
		{"diff of a bad target", nil, []string{"diff", "turn:", "cohort:color=red", "--db", db, "--json"}, exitError, errUsage},
		{"diff of a missing turn", nil, []string{"diff", "turn:" + id("turn_", "clean"), "turn:turn_missing", "--db", db, "--json"}, exitError, errNotFound},
		{"diff of an empty cohort A", nil, []string{"diff", "cohort:model_id=no-such-model", "cohort:model_id=test-model", "--db", db, "--json"}, exitError, errNotFound},
		{"diff of an empty cohort B", nil, []string{"diff", "cohort:model_id=test-model", "cohort:profile_name=none", "--db", db, "--json"}, exitError, errNotFound},
		{"show with content and brief", nil, []string{"show", id("turn_", "clean"), "--db", db, "--with-content", "--brief", "--json"}, exitError, errUsage},
		{"show with content and brief text", nil, []string{"show", id("turn_", "clean"), "--db", db, "--with-content", "--brief"}, exitError, ""},
		{"show force without html", nil, []string{"show", id("turn_", "clean"), "--db", db, "--force", "--json"}, exitError, errUsage},
		{"fork with content and brief", nil, []string{"fork", id("turn_", "clean"), "--db", db, "--from-step", "3", "--endpoint", "http://127.0.0.1:9/v1", "--with-content", "--brief", "--json"}, exitError, errUsage},
		{"fork without a step", nil, []string{"fork", id("turn_", "clean"), "--db", db, "--endpoint", "http://127.0.0.1:9/v1", "--json"}, exitError, errUsage},
		{"fork without an endpoint", nil, []string{"fork", id("turn_", "clean"), "--db", db, "--from-step", "3", "--json"}, exitError, errUsage},
		{"fork to a bad endpoint", nil, []string{"fork", id("turn_", "clean"), "--db", db, "--from-step", "3", "--endpoint", "http://localhost:9/v1", "--json"}, exitError, errUsage},
		{"fork of a bad wire", nil, []string{"fork", id("turn_", "clean"), "--db", db, "--from-step", "3", "--endpoint", "http://127.0.0.1:9/v1", "--wire", "xml", "--json"}, exitError, errUsage},
		{"fork of a bad profile", nil, []string{"fork", id("turn_", "clean"), "--db", db, "--from-step", "3", "--endpoint", "http://127.0.0.1:9/v1", "--profile", "fast", "--json"}, exitError, errUsage},
		{"fork of a missing turn", nil, []string{"fork", "turn_missing", "--db", db, "--from-step", "3", "--endpoint", "http://127.0.0.1:9/v1", "--json"}, exitError, errNotFound},
		{"fork with a missing prompt file", nil, []string{"fork", id("turn_", "clean"), "--db", db, "--from-step", "3", "--endpoint", "http://127.0.0.1:9/v1", "--system-prompt", filepath.Join(dir, "none.txt"), "--json"}, exitError, errRead},
		{"fork with a bad tool file", nil, []string{"fork", id("turn_", "clean"), "--db", db, "--from-step", "3", "--endpoint", "http://127.0.0.1:9/v1", "--tool-desc", filepath.Join(fixtures.dir, "notes.txt"), "--json"}, exitError, errUsage},
		{"promote without out", nil, []string{"promote", id("turn_", "clean"), "--db", db, "--json"}, exitError, errUsage},
		{"promote of a missing turn", nil, []string{"promote", "turn_missing", "--db", db, "--out", filepath.Join(dir, "s.yaml"), "--json"}, exitError, errNotFound},
		{"export-otel brief", nil, []string{"export-otel", id("turn_", "clean"), "--db", db, "--out", filepath.Join(dir, "o.json"), "--brief", "--json"}, exitOK, ""},
		{"promote failures only", nil, []string{"promote", id("turn_", "clean"), "--db", db, "--out", filepath.Join(dir, "p.yaml"), "--failures-only"}, exitOK, ""},
		{"fork with failures only and content and brief", nil, []string{"fork", id("turn_", "clean"), "--db", db, "--from-step", "3", "--endpoint", "http://127.0.0.1:9/v1", "--failures-only", "--with-content", "--brief", "--json"}, exitError, errUsage},
	}
	for _, c := range cases {
		stdout, stderr, code := runCLI(t, c.env, c.args...)
		if code != c.exit {
			t.Errorf("%s: exit %d, want %d: %s%s", c.name, code, c.exit, stdout, stderr)
			continue
		}
		if c.code == "" {
			continue
		}
		var e errorObject
		if err := json.Unmarshal(stdout, &e); err != nil || e.SchemaVersion != 1 || e.Kind != "error" || e.Code != c.code || e.Message == "" {
			t.Errorf("%s: error object %s (%v), want code %s", c.name, stdout, err, c.code)
		}
		if strings.Contains(string(stdout), dir) || strings.Contains(string(stdout), fixtures.dir) {
			t.Errorf("%s: the error names a path: %s", c.name, stdout)
		}
		if strings.HasPrefix(c.name, "diff of an empty cohort") && !strings.Contains(e.Message, "side "+c.name[len(c.name)-1:]+",") {
			t.Errorf("%s: the error does not name the side: %s", c.name, e.Message)
		}
	}
	if stdout, _, _ := runCLI(t, nil, "help"); !bytes.HasPrefix(stdout, []byte("usage: inspect")) {
		t.Fatalf("help: %s", stdout)
	}
	if _, stderr, _ := runCLI(t, nil, "list", "--db", db, "--bogus"); !bytes.Contains(stderr, []byte("run inspect help")) {
		t.Fatalf("a usage error without --json: %s", stderr)
	}
	if _, stderr, _ := runCLI(t, nil, "show", id("turn_", "clean"), "--db", db, "--with-content", "--brief"); !bytes.Contains(stderr, []byte("does not take --with-content")) {
		t.Fatalf("--with-content with --brief: %s", stderr)
	}
}

// A database in a directory the reader cannot write, with no -shm file next to it, does not
// open: SQLite must create that file. The error says what to do and names no path.
func TestReaderNeedsAWritableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	dir := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "state.db")
	if err := os.WriteFile(db, mustRead(t, fixtures.main), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	stdout, _, code := runCLI(t, nil, "list", "--db", db, "--json")
	var e errorObject
	if code != exitError || json.Unmarshal(stdout, &e) != nil || e.Code != errSidecar || !strings.Contains(e.Message, "copy the database and its -wal file to a writable directory") ||
		strings.Contains(e.Message, dir) {
		t.Fatalf("exit %d %s", code, stdout)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("the directory holds %d entries", len(entries))
	}
}

// rewrite runs statements on a copied database through a writable handle.
func rewrite(t *testing.T, path string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range stmts {
		res, err := db.Exec(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatalf("%s changed %d rows, want 1", q, n)
		}
	}
}

func replayJSON(t *testing.T, args ...string) (replay.Report, int) {
	t.Helper()
	stdout, stderr, code := runCLI(t, nil, append(args, "--json")...)
	var r replay.Report
	if err := json.Unmarshal(stdout, &r); err != nil {
		t.Fatalf("%v: %s%s", err, stdout, stderr)
	}
	return r, code
}

// The current projection reproduces every recorded digest, byte count, policy answer and
// prefix of the untouched fixture, across every turn of each conversation.
func TestReplayReproducesEveryRecordedTurn(t *testing.T) {
	r, code := replayJSON(t, "replay", "--all", "--db", fixtures.main)
	if code != exitOK || r.Summary != (replay.Summary{Turns: 13, Passed: 10, Differ: 0, Skipped: 3}) {
		t.Fatalf("exit %d, summary %+v", code, r.Summary)
	}
	var checks replay.Checks
	skips := map[string]string{}
	for _, tr := range r.Turns {
		checks.Projection += tr.Checks.Projection
		checks.Policy += tr.Checks.Policy
		checks.Prefix += tr.Checks.Prefix
		if tr.Result == replay.ResultSkip {
			skips[tr.TurnID] = tr.SkipReason
		}
		if tr.Result == replay.ResultPass && tr.Checks.Projection == 0 {
			t.Errorf("turn %s passed with no projection check", tr.TurnID)
		}
	}
	// Each model step with a digest is a projection check, each call that reached Decide a
	// policy check, and each model step with a rebuilt earlier request a prefix check.
	if checks.Projection < 20 || checks.Policy < 8 || checks.Prefix < 15 {
		t.Fatalf("checks %+v are fewer than the fixture's steps", checks)
	}
	want := map[string]string{id("turn_", "old"): replay.SkipNoDiagnostics, id("turn_", "running"): replay.SkipNotFinished, id("turn_", "unverified"): replay.SkipSnapshotUnverified}
	for tid, reason := range want {
		if skips[tid] != reason {
			t.Errorf("turn %s: skip %q, want %q", tid, skips[tid], reason)
		}
		one, code := replayJSON(t, "replay", tid, "--db", fixtures.main)
		if code != exitOK || len(one.Turns) != 1 || one.Turns[0].Result != replay.ResultSkip || one.Turns[0].SkipReason != reason {
			t.Errorf("replay %s alone: exit %d %+v", tid, code, one.Turns)
		}
	}
	for _, name := range []string{"after_page", "after_budget", "provider", "budget"} {
		one, code := replayJSON(t, "replay", id("turn_", name), "--db", fixtures.main)
		if code != exitOK || one.Turns[0].Result != replay.ResultPass || one.Turns[0].Checks.Prefix == 0 {
			t.Errorf("replay %s alone: exit %d %+v", name, code, one.Turns)
		}
	}
}

func TestReplayReportsEachDrift(t *testing.T) {
	cases := []struct {
		name, turn string
		stmt       string
		want       replay.Difference
	}{
		{"step text", "invalid", `UPDATE turn_steps SET text = 'Drafting the payment now.' WHERE turn_id = '` + id("turn_", "invalid") + `' AND n = 1`,
			replay.Difference{Step: 3, Test: replay.TestProjection}},
		{"policy answer", "explain", `UPDATE step_diagnostics SET policy_trace_json = replace(policy_trace_json, '"answer":"deny"', '"answer":"allow"') WHERE turn_id = '` + id("turn_", "explain") + `' AND n = 2`,
			replay.Difference{Step: 2, Test: replay.TestPolicy, Recorded: "allow explain_only", Replay: "deny explain_only"}},
		{"prefix value", "clean", `UPDATE step_diagnostics SET prefix_reused_bytes = prefix_reused_bytes + 1 WHERE turn_id = '` + id("turn_", "clean") + `' AND n = 3`,
			replay.Difference{Step: 3, Test: replay.TestPrefix}},
		{"request bytes", "repeat", `UPDATE step_diagnostics SET request_bytes = request_bytes + 10 WHERE turn_id = '` + id("turn_", "repeat") + `' AND n = 5`,
			replay.Difference{Step: 5, Test: replay.TestProjection}},
	}
	for _, c := range cases {
		db := copyDB(t, fixtures.main)
		rewrite(t, db, c.stmt)
		r, code := replayJSON(t, "replay", id("turn_", c.turn), "--db", db)
		if code != exitDiffer || len(r.Turns) != 1 || r.Turns[0].Result != replay.ResultDiffer {
			t.Fatalf("%s: exit %d %+v", c.name, code, r.Turns)
		}
		d := r.Turns[0].Differences
		if len(d) == 0 || d[0].Step != c.want.Step || d[0].Test != c.want.Test || d[0].Recorded == d[0].Replay ||
			c.want.Recorded != "" && (d[0].Recorded != c.want.Recorded || d[0].Replay != c.want.Replay) {
			t.Fatalf("%s: differences %+v, want first %+v", c.name, d, c.want)
		}
		if c.want.Test == replay.TestProjection && (!strings.HasSuffix(d[0].Recorded, " bytes") || strings.Contains(d[0].Replay, "digest ")) {
			t.Fatalf("%s: a projection difference shows the two byte counts: %+v", c.name, d[0])
		}
		// The text and brief forms say it too, and the whole database replay exits 2.
		stdout, _, code := runCLI(t, nil, "replay", "--all", "--db", db, "--brief", "--failures-only")
		if code != exitDiffer || !bytes.Contains(stdout, []byte("differ "+id("turn_", c.turn)+" ")) || bytes.Contains(stdout, []byte("\npass ")) {
			t.Fatalf("%s: replay --all --brief --failures-only: exit %d\n%s", c.name, code, stdout)
		}
	}
}

// rewriteAny runs statements that may change any number of rows.
func rewriteAny(t *testing.T, path string, stmts ...string) {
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

// A database at migration 25 has no diagnostics tables. Every command reads it, its turns
// show diagnostics false, and replay skips them with no_diagnostics.
func TestCommandsReadAMigration25Database(t *testing.T) {
	db := copyDB(t, fixtures.main)
	rewriteAny(t, db, `DROP TABLE step_diagnostics`, `DROP TABLE turn_diagnostics`, `DROP TABLE config_snapshots`, `DELETE FROM schema_migrations WHERE version >= 26`)
	stdout, stderr, code := runCLI(t, nil, "list", "--db", db, "--brief")
	if code != exitOK || !bytes.HasPrefix(stdout, []byte("turns=13 migration=25 diagnostics=false\n")) || len(stderr) > 0 {
		t.Fatalf("list: exit %d\n%s%s", code, stdout, stderr)
	}
	stdout, _, code = runCLI(t, nil, "show", id("turn_", "invalid"), "--db", db)
	if code != exitOK || !bytes.Contains(stdout, []byte("No diagnostics were recorded for this turn.")) || !bytes.Contains(stdout, []byte("invalid_arguments")) {
		t.Fatalf("show: exit %d\n%s", code, stdout)
	}
	r, code := replayJSON(t, "replay", "--all", "--db", db)
	if code != exitOK || r.Summary.Skipped != 13 || r.Summary.Passed != 0 {
		t.Fatalf("replay: exit %d %+v", code, r.Summary)
	}
	for _, tr := range r.Turns {
		if tr.SkipReason != replay.SkipNoDiagnostics {
			t.Fatalf("turn %s: %+v", tr.TurnID, tr)
		}
	}
	if _, _, code := runCLI(t, nil, "cluster", db, "--brief"); code != exitOK {
		t.Fatalf("cluster: exit %d", code)
	}
	path := filepath.Join(t.TempDir(), "old.html")
	if _, _, code := runCLI(t, nil, "show", id("turn_", "invalid"), "--db", db, "--html", path); code != exitOK {
		t.Fatalf("show --html: exit %d", code)
	}
}

// A database with a migration newer than this build knows is read, with a warning on stderr.
func TestNewerMigrationWarns(t *testing.T) {
	db := copyDB(t, fixtures.main)
	rewriteAny(t, db, `INSERT INTO schema_migrations (version, applied_at_ms) VALUES (999, 1)`)
	stdout, stderr, code := runCLI(t, nil, "list", "--db", db, "--json")
	var l map[string]any
	if code != exitOK || json.Unmarshal(stdout, &l) != nil || !bytes.Contains(stderr, []byte("warning: the database has migration 999, newer than")) {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	_, stderr, _ = runCLI(t, nil, "cluster", db, "--brief")
	if !bytes.Contains(stderr, []byte("newer than this build knows")) {
		t.Fatalf("cluster stderr %s", stderr)
	}
}
