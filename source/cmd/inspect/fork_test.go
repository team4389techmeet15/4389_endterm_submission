package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"accesslayer/internal/observe/report"
)

// balanceModel answers as the source model of the clean turn did: a balance call to the
// first request of a conversation, an answer in words to any later one.
func balanceModel(r chatRequest) chatReply {
	if len(r.Messages) > 2 {
		return chatReply{text: "Your balance is [AMT_1]."}
	}
	return chatReply{calls: [][2]string{{"get_balance", walletArgs}}}
}

func forkJSON(t *testing.T, env map[string]string, args ...string) (report.Fork, int) {
	t.Helper()
	stdout, stderr, code := runCLI(t, env, append(append([]string{"fork"}, args...), "--json")...)
	var f report.Fork
	if code == exitOK {
		if err := json.Unmarshal(stdout, &f); err != nil || f.Kind != report.KindFork || f.SchemaVersion != 1 {
			t.Fatalf("fork %v: %v\n%s%s", args, err, stdout, stderr)
		}
	}
	return f, code
}

func forkError(t *testing.T, env map[string]string, args ...string) (errorObject, int) {
	t.Helper()
	stdout, _, code := runCLI(t, env, append(append([]string{"fork"}, args...), "--json")...)
	var e errorObject
	if err := json.Unmarshal(stdout, &e); err != nil || e.Kind != "error" {
		t.Fatalf("fork %v: not an error object: %s", args, stdout)
	}
	return e, code
}

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// An unmodified fork reproduces the source: the same rows from the fork step on, the same
// final state, the same diagnosis. It covers a fork from the first and from a later model
// step, a turn with prior turns that saved a draft, and a local turn whose model does not
// stream.
func TestForkReproducesTheSource(t *testing.T) {
	m := newModelServer(t, balanceModel)
	cases := []struct {
		turn, from string
		extra      []string
		state      string
	}{
		{"clean", "1", nil, "answered"},
		{"clean", "3", nil, "answered"},
		{"invalid", "5", nil, "proposed"},
		{"local", "5", []string{"--wire", "native"}, "answered"},
	}
	for _, c := range cases {
		args := append([]string{id("turn_", c.turn), "--db", fixtures.main, "--from-step", c.from, "--endpoint", m.endpoint()}, c.extra...)
		f, code := forkJSON(t, nil, args...)
		if code != exitOK {
			t.Fatalf("%s from %s: exit %d", c.turn, c.from, code)
		}
		d := f.Comparison
		if f.Ended.Outcome != report.ForkFinished || f.FirstDifference != nil || d.B.State != c.state || d.A.State != c.state || d.A.Class != d.B.Class {
			t.Errorf("%s from %s: ended %+v, first difference %v, states %s/%s, classes %s/%s", c.turn, c.from, f.Ended, f.FirstDifference, d.A.State, d.B.State, d.A.Class, d.B.Class)
		}
		for _, p := range d.Steps {
			if !p.Same {
				t.Errorf("%s from %s: position %d differs: %+v %+v", c.turn, c.from, p.Position, p.A, p.B)
			}
		}
		for _, ch := range d.Totals {
			if strings.HasSuffix(ch.Name, "_ms") {
				t.Errorf("%s: the comparison holds the time total %s", c.turn, ch.Name)
			}
		}
		if f.Endpoint != "loopback" || f.Content != "structural" || f.ModelView != nil || len(f.Overrides) != len(c.extra)/2 {
			t.Errorf("%s: endpoint %q content %q overrides %v", c.turn, f.Endpoint, f.Content, f.Overrides)
		}
	}
	// Each fork asked the model from its fork step on only: clean from 1 twice, the rest once.
	if _, reqs, _ := m.seen(); len(reqs) != 2+1+1+1 {
		t.Fatalf("the model got %d requests, want 5", len(reqs))
	}
}

// With a changed prompt or tool description, the scripted model acts otherwise, and the
// report names the first step that differs: a model step whose calls differ in an argument
// differs, though its kind and outcome do not. A call that the source never made ends the fork
// at a stub miss, unless --mock-results answers it.
func TestForkWithAnOverride(t *testing.T) {
	const promptMarker, descMarker = "FORK PROMPT MARKER", "FORK DESCRIPTION MARKER"
	usdc := `{"account":"[MY_WALLET]","asset":"USDC"}`
	m := newModelServer(t, func(r chatRequest) chatReply {
		switch {
		case strings.Contains(r.system(), promptMarker):
			return chatReply{text: "I answer without a tool."}
		case strings.Contains(r.description("get_balance"), descMarker) && !r.afterTool():
			return chatReply{calls: [][2]string{{"get_balance", usdc}}}
		}
		return balanceModel(r)
	})
	clean := id("turn_", "clean")
	prompt := writeFile(t, "prompt.txt", "You are a test model. "+promptMarker)
	f, code := forkJSON(t, nil, clean, "--db", fixtures.main, "--from-step", "1", "--endpoint", m.endpoint(), "--system-prompt", prompt)
	if code != exitOK || f.FirstDifference == nil || *f.FirstDifference != 1 || f.Ended.Outcome != report.ForkFinished ||
		len(f.Overrides) != 1 || f.Overrides[0] != "--system-prompt" || f.Comparison.Steps[0].Same || len(f.Comparison.Steps) != 3 {
		t.Fatalf("system prompt: exit %d %+v", code, f)
	}

	desc := writeFile(t, "tools.json", `{"get_balance":{"description":"Reads a balance. `+descMarker+`"}}`)
	f, code = forkJSON(t, nil, clean, "--db", fixtures.main, "--from-step", "1", "--endpoint", m.endpoint(), "--tool-desc", desc)
	e := f.Ended
	if code != exitOK || e.Outcome != report.ForkStubMiss || e.Reason != report.MissNoResult || e.Step == nil || *e.Step != 2 || e.Tool != "get_balance" ||
		e.ArgsShape == nil || e.ArgsShape.Keys["asset"] != "enum:USDC" || e.ArgsShape.Keys["account"] != "handle:MY_WALLET" ||
		f.FirstDifference == nil || *f.FirstDifference != 1 || f.Comparison.B.State != "stopped" {
		t.Fatalf("tool description: exit %d %+v", code, f)
	}
	for _, form := range [][]string{nil, {"--brief"}, {"--json", "--brief"}} {
		stdout, _, code := runCLI(t, nil, append([]string{"fork", clean, "--db", fixtures.main, "--from-step", "1", "--endpoint", m.endpoint(), "--tool-desc", desc}, form...)...)
		if code != exitOK || len(form) > 0 && len(stdout) > 2048 || !bytes.Contains(stdout, []byte("stub_miss")) || bytes.Contains(stdout, []byte(descMarker)) {
			t.Fatalf("tool description %v: exit %d\n%s", form, code, stdout)
		}
		if len(form) == 2 && !bytes.Contains(stdout, []byte(`"kind":"fork_brief"`)) {
			t.Fatalf("brief JSON kind: %s", stdout)
		}
	}

	// --failures-only keeps the compared steps that differ or carry a signal: not step 1,
	// whose kind and outcome match and which carries no signal.
	f, code = forkJSON(t, nil, clean, "--db", fixtures.main, "--from-step", "1", "--endpoint", m.endpoint(), "--tool-desc", desc, "--failures-only")
	if steps := f.Comparison.Steps; code != exitOK || len(steps) != 2 || steps[0].Position != 2 || steps[1].Position != 3 || f.Ended.Outcome != report.ForkStubMiss {
		t.Fatalf("--failures-only: exit %d %+v", code, f.Comparison.Steps)
	}

	mocks := writeFile(t, "mocks.json", `{"get_balance":{"{ \"asset\": \"USDC\", \"account\": \"[MY_WALLET]\" }":{"status":"ok","data":{"balance":"[AMT_3]"}}}}`)
	f, code = forkJSON(t, nil, clean, "--db", fixtures.main, "--from-step", "1", "--endpoint", m.endpoint(), "--tool-desc", desc, "--mock-results", mocks)
	if code != exitOK || f.Ended.Outcome != report.ForkFinished || f.FirstDifference == nil || *f.FirstDifference != 1 || f.Comparison.B.State != "answered" ||
		strings.Join(f.Overrides, " ") != "--tool-desc --mock-results" {
		t.Fatalf("mock results: exit %d %+v", code, f)
	}

	// With migration 28 specs_json stored on the snapshot, a tool the source turn never called
	// has a known Spec: --mock-results answers it and real turn.Decide policy runs on it.
	m2 := newModelServer(t, func(r chatRequest) chatReply {
		if r.afterTool() {
			return chatReply{text: "Done."}
		}
		return chatReply{calls: [][2]string{{"lookup", `{"q":"x"}`}}}
	})
	lookupMock := writeFile(t, "m.json", `{"lookup":{"{\"q\":\"x\"}":{"status":"ok"}}}`)
	f, code = forkJSON(t, nil, clean, "--db", fixtures.main, "--from-step", "1", "--endpoint", m2.endpoint(), "--mock-results", lookupMock)
	if code != exitOK || f.Ended.Outcome != report.ForkFinished || f.Comparison.B.State != "answered" {
		t.Fatalf("new tool with snapshot specs_json: exit %d %+v", code, f.Ended)
	}

	// On a pre-migration-28 snapshot without specs_json, a tool the source turn never called
	// still has no known Spec: no mock lifts that miss.
	legacyDB := copyDB(t, fixtures.main)
	rewrite(t, legacyDB, `UPDATE config_snapshots SET specs_json = NULL WHERE config_hash = (SELECT config_hash FROM turns WHERE id = '`+clean+`')`)
	f, code = forkJSON(t, nil, clean, "--db", legacyDB, "--from-step", "1", "--endpoint", m2.endpoint(), "--mock-results", lookupMock)
	if code != exitOK || f.Ended.Outcome != report.ForkStubMiss || f.Ended.Reason != report.MissNoSpec || f.Ended.Tool != "lookup" {
		t.Fatalf("legacy snapshot without specs_json: exit %d %+v", code, f.Ended)
	}
}

// A stored row before the fork step that the engine does not write again ends the fork with
// fork_prefix_diverged, naming the step. With no change to the prompt or the tools, so does a
// stored request digest that the fork's requests do not reproduce.
func TestForkStopsWhenThePrefixDiverges(t *testing.T) {
	m := newModelServer(t, balanceModel)
	clean := id("turn_", "clean")
	cases := []struct {
		name, stmt, from string
		extra            []string
		step, field      string
	}{
		{"call id of a tool step", `UPDATE turn_steps SET call_id = 'call_9' WHERE turn_id = '` + clean + `' AND n = 2`, "3", nil, "step 2", "call_id"},
		{"outcome of a tool step", `UPDATE turn_steps SET outcome = 'error' WHERE turn_id = '` + clean + `' AND n = 2`, "3", nil, "step 2", "outcome"},
		{"digest of an earlier model step", `UPDATE step_diagnostics SET request_digest = '` + strings.Repeat("0", 64) + `' WHERE turn_id = '` + clean + `' AND n = 1`, "3", nil, "step 1", "request"},
		{"digest of the fork step", `UPDATE step_diagnostics SET request_digest = '` + strings.Repeat("0", 64) + `' WHERE turn_id = '` + clean + `' AND n = 3`, "3", nil, "step 3", "request"},
		{"budget notice of an earlier step", `UPDATE step_diagnostics SET budget_notice = 1 WHERE turn_id = '` + clean + `' AND n = 1`, "3", []string{"--system-prompt", writeFile(t, "p.txt", "Other prompt.")}, "step 1", "budget_notice"},
	}
	for _, c := range cases {
		db := copyDB(t, fixtures.main)
		rewrite(t, db, c.stmt)
		_, before, _ := m.seen()
		e, code := forkError(t, nil, append([]string{clean, "--db", db, "--from-step", c.from, "--endpoint", m.endpoint()}, c.extra...)...)
		if code != exitError || e.Code != "fork_prefix_diverged" || !strings.Contains(e.Message, c.step+" ") || !strings.Contains(e.Message, "("+c.field+")") {
			t.Fatalf("%s: exit %d %+v", c.name, code, e)
		}
		if _, after, _ := m.seen(); len(after) != len(before) {
			t.Fatalf("%s: a fork that diverged before the fork step asked the model", c.name)
		}
	}
	// A changed prompt is a change on purpose, so the stored digests are not compared.
	db := copyDB(t, fixtures.main)
	rewrite(t, db, cases[2].stmt)
	if _, code := forkJSON(t, nil, clean, "--db", db, "--from-step", "3", "--endpoint", m.endpoint(), "--system-prompt", writeFile(t, "q.txt", "Other prompt.")); code != exitOK {
		t.Fatalf("a changed prompt with a changed digest: exit %d", code)
	}
}

func TestForkFromStepMustBeAModelStep(t *testing.T) {
	m := newModelServer(t, balanceModel)
	for _, k := range []string{"2", "9", "0"} {
		e, code := forkError(t, nil, id("turn_", "clean"), "--db", fixtures.main, "--from-step", k, "--endpoint", m.endpoint())
		if code != exitError || e.Code != errUsage || !strings.Contains(e.Message, "its model steps are: 1, 3;") {
			t.Fatalf("--from-step %s: exit %d %+v", k, code, e)
		}
	}
	for name, turnID := range map[string]string{"no diagnostics": id("turn_", "old"), "unfinished": id("turn_", "running"), "unverified": id("turn_", "unverified")} {
		if e, code := forkError(t, nil, turnID, "--db", fixtures.main, "--from-step", "1", "--endpoint", m.endpoint()); code != exitError || e.Code != "not_forkable" {
			t.Fatalf("%s: exit %d %+v", name, code, e)
		}
	}
	if conns, _, _ := m.seen(); conns != 0 {
		t.Fatalf("%d connections", conns)
	}
}

// A local turn forks only to a literal loopback address, and a hosted turn to a remote
// endpoint only with --allow-remote. The refusal comes before any request is built: the
// server that the host name points at sees no connection, and no scratch database exists.
func TestForkPrivacyRules(t *testing.T) {
	m := newModelServer(t, balanceModel)
	byName := "https://localhost:" + m.srv.URL[strings.LastIndex(m.srv.URL, ":")+1:] + "/v1"
	cases := []struct {
		name, turn, endpoint string
		extra                []string
	}{
		{"local turn to a host name", "local", byName, nil},
		{"local turn to a host name with --allow-remote", "local", byName, []string{"--allow-remote"}},
		{"local turn to a loopback relay of a hosted provider", "local", "http://127.0.0.1:42874/v1", []string{"--allow-remote"}},
		{"hosted turn to a remote endpoint without --allow-remote", "clean", byName, nil},
	}
	for _, c := range cases {
		scratch := filepath.Join(t.TempDir(), "scratch")
		e, code := forkError(t, nil, append([]string{id("turn_", c.turn), "--db", fixtures.main, "--from-step", "1", "--endpoint", c.endpoint, "--scratch", scratch}, c.extra...)...)
		if code != exitError || e.Code != "endpoint_refused" || strings.Contains(e.Message, "localhost") || strings.Contains(e.Message, "42874") {
			t.Fatalf("%s: exit %d %+v", c.name, code, e)
		}
		if _, err := os.Stat(scratch); !os.IsNotExist(err) {
			t.Fatalf("%s: the refused fork made its scratch directory", c.name)
		}
	}
	if conns, reqs, _ := m.seen(); conns != 0 || len(reqs) != 0 {
		t.Fatalf("refused forks made %d connections and %d requests", conns, len(reqs))
	}
}

// The credential comes from the named environment variable, reaches the server's
// Authorization header, and appears in no output, no written file and no scratch file, also
// when the model echoes it.
func TestForkCredentialStaysOut(t *testing.T) {
	sum := sha256.Sum256([]byte("inspect fork test credential"))
	key := "sk-forktest-" + hex.EncodeToString(sum[:16])
	var endpoint string
	m := newModelServer(t, func(chatRequest) chatReply {
		return chatReply{text: "Your balance is [AMT_1]. The key is " + key + " at " + endpoint + "."}
	})
	endpoint = m.endpoint()
	env := map[string]string{"FORK_TEST_KEY": key}
	dir := t.TempDir()
	scratch := filepath.Join(dir, "scratch")
	page := filepath.Join(dir, "fork.html")
	base := []string{"fork", id("turn_", "clean"), "--db", fixtures.main, "--from-step", "3", "--endpoint", m.endpoint(), "--api-key-env", "FORK_TEST_KEY"}
	var outs [][]byte
	for i, extra := range [][]string{{"--scratch", scratch, "--html", page}, {"--with-content"}, {"--json", "--with-content"}, {"--brief"}, {"--json", "--brief"}} {
		stdout, stderr, code := runCLI(t, env, append(append([]string{}, base...), extra...)...)
		if code != exitOK {
			t.Fatalf("form %d: exit %d\n%s%s", i, code, stdout, stderr)
		}
		outs = append(outs, stdout, stderr)
	}
	if !bytes.Contains(outs[2], []byte("The key is [REDACTED_SECRET] at [REDACTED_SECRET].")) {
		t.Fatalf("the model view does not show the redacted echo:\n%s", outs[2])
	}
	_, _, auth := m.seen()
	if len(auth) != 5 {
		t.Fatalf("%d requests", len(auth))
	}
	for _, a := range auth {
		if a != "Bearer "+key {
			t.Fatalf("Authorization header %q", a)
		}
	}
	var files [][]byte
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, mustRead(t, path))
		}
		return nil
	})
	if len(files) < 2 {
		t.Fatalf("%d files under the test directory", len(files))
	}
	for i, b := range append(outs, files...) {
		for _, needle := range []string{key, m.srv.URL, strings.TrimPrefix(m.srv.URL, "http://")} {
			if bytes.Contains(b, []byte(needle)) {
				t.Errorf("output or file %d holds %q", i, needle)
			}
		}
	}

	for _, bad := range []string{key, "NOT_SET_ANYWHERE"} {
		stdout, _, code := runCLI(t, env, "fork", id("turn_", "clean"), "--db", fixtures.main, "--from-step", "3", "--endpoint", m.endpoint(), "--api-key-env", bad, "--json")
		var e errorObject
		if code != exitError || json.Unmarshal(stdout, &e) != nil || e.Code != errUsage || bytes.Contains(stdout, []byte(key)) {
			t.Fatalf("--api-key-env %s: exit %d %s", bad[:6], code, stdout)
		}
	}
}

// fileHashes hashes a database file and its -wal file when there is one.
func fileHashes(t *testing.T, db string) string {
	t.Helper()
	var out []string
	for _, p := range []string{db, db + "-wal"} {
		if b, err := os.ReadFile(p); err == nil {
			sum := sha256.Sum256(b)
			out = append(out, filepath.Base(p)+" "+hex.EncodeToString(sum[:]))
		}
	}
	return strings.Join(out, ", ")
}

// A fork never writes to the source database, and its scratch database holds the screened
// user text, never the typed text, which the reader never selects.
func TestForkWritesOnlyTheScratchDatabase(t *testing.T) {
	m := newModelServer(t, balanceModel)
	db := copyDB(t, fixtures.main)
	// A first read lets SQLite make the sidecar files that any reader makes.
	if _, _, code := runCLI(t, nil, "list", "--db", db); code != exitOK {
		t.Fatalf("list: exit %d", code)
	}
	before := fileHashes(t, db)
	scratch := filepath.Join(t.TempDir(), "scratch")
	if _, code := forkJSON(t, nil, id("turn_", "clean"), "--db", db, "--from-step", "1", "--endpoint", m.endpoint(), "--scratch", scratch); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	if after := fileHashes(t, db); after != before {
		t.Fatalf("the source database changed:\nbefore %s\nafter  %s", before, after)
	}
	sdb, err := sql.Open("sqlite", "file:"+filepath.Join(scratch, "state.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	var text string
	var seq int
	if err := sdb.QueryRow(`SELECT m.text, t.turn_seq FROM messages m JOIN turns t ON t.user_message_id = m.id`).Scan(&text, &seq); err != nil {
		t.Fatal(err)
	}
	if text != "What is the balance of [MY_WALLET]?" || seq != 1 {
		t.Fatalf("scratch user message %q, turn_seq %d", text, seq)
	}
	var egress int
	if err := sdb.QueryRow(`SELECT count(*) FROM egress_attempts WHERE purpose = 'model' AND destination_label = 'fork'`).Scan(&egress); err != nil || egress != 2 {
		t.Fatalf("scratch journal holds %d model requests (%v), want 2", egress, err)
	}
	_ = filepath.WalkDir(scratch, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && bytes.Contains(mustRead(t, path), []byte("typed clean")) {
			t.Errorf("%s holds the typed user text", d.Name())
		}
		return nil
	})
	// A kept scratch directory is never reused.
	if e, code := forkError(t, nil, id("turn_", "clean"), "--db", db, "--from-step", "1", "--endpoint", m.endpoint(), "--scratch", scratch); code != exitError || e.Code != errUsage {
		t.Fatalf("reused scratch: exit %d %+v", code, e)
	}
}

// The text and brief forms of a fork with a stub miss are fixed bytes for one database and
// one scripted model.
func TestForkGolden(t *testing.T) {
	desc := writeFile(t, "tools.json", `{"get_balance":{"description":"Reads a balance in USDC."}}`)
	m := newModelServer(t, func(r chatRequest) chatReply {
		if strings.Contains(r.description("get_balance"), "USDC") && !r.afterTool() {
			return chatReply{calls: [][2]string{{"get_balance", `{"account":"[MY_WALLET]","asset":"USDC"}`}}}
		}
		return balanceModel(r)
	})
	args := []string{"fork", id("turn_", "clean"), "--db", fixtures.main, "--from-step", "1", "--endpoint", m.endpoint(), "--tool-desc", desc}
	for name, extra := range map[string][]string{"fork_stub_miss.txt": nil, "fork_stub_miss.brief": {"--brief"}, "fork_stub_miss.brief.json": {"--json", "--brief"}} {
		a, _, code := runCLI(t, nil, append(append([]string{}, args...), extra...)...)
		b, _, _ := runCLI(t, nil, append(append([]string{}, args...), extra...)...)
		if code != exitOK || !bytes.Equal(a, b) {
			t.Fatalf("%s: exit %d, two runs equal %t", name, code, bytes.Equal(a, b))
		}
		checkGolden(t, name, a)
	}
}
