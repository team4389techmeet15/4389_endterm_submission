package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	ohtml "accesslayer/internal/observe/html"
	"accesslayer/internal/observe/tripwire"
)

// promote and export-otel print one result in every output form, take --failures-only, and
// write the same file in each. No form names the output path.
func TestExportOutputForms(t *testing.T) {
	for _, c := range exportCases {
		kind := map[string]string{"promote": "promote", "export-otel": "export_otel"}[c.cmd]
		dir := t.TempDir()
		for i, form := range exportForms {
			out := filepath.Join(dir, strconv.Itoa(i))
			stdout, stderr, code := runCLI(t, nil, append([]string{c.cmd, id("turn_", "invalid"), "--db", fixtures.main, "--out", out}, form...)...)
			file := mustRead(t, out)
			if code != exitOK || len(stderr) > 0 || !bytes.Equal(file, mustRead(t, filepath.Join("testdata", c.golden))) || bytes.Contains(stdout, []byte(dir)) {
				t.Fatalf("%s %v: exit %d %s%s", c.cmd, form, code, stdout, stderr)
			}
			jsonForm, brief := strings.Contains(strings.Join(form, " "), "--json"), strings.Contains(strings.Join(form, " "), "--brief")
			switch {
			case jsonForm:
				var w map[string]any
				want := kind
				if brief {
					want += "_brief"
				}
				if err := json.Unmarshal(stdout, &w); err != nil || bytes.Count(stdout, []byte("\n")) != 1 || w["schema_version"] != float64(1) || w["kind"] != want ||
					w["turn_id"] != id("turn_", "invalid") || w["bytes"] != float64(len(file)) || len(w) != 4 {
					t.Fatalf("%s %v: %s", c.cmd, form, stdout)
				}
			case brief:
				if want := kind + " turn=" + id("turn_", "invalid") + " bytes=" + strconv.Itoa(len(file)) + "\n"; string(stdout) != want {
					t.Fatalf("%s %v: %q, want %q", c.cmd, form, stdout, want)
				}
			default:
				if !bytes.HasPrefix(stdout, []byte("wrote ")) || bytes.Count(stdout, []byte("\n")) != 1 {
					t.Fatalf("%s %v: %s", c.cmd, form, stdout)
				}
			}
		}
	}
}

// exportCases are the files of promote and export-otel for one turn, with their goldens.
var exportCases = []struct{ cmd, golden string }{
	{"promote", "promote_invalid.yaml"},
	{"export-otel", "otel_invalid.json"},
}

// Each file is fixed bytes for one database: equal to its golden, equal on a second run,
// and equal for a copy of the database at another path.
func TestExportGoldenAndDeterministic(t *testing.T) {
	moved := copyDB(t, fixtures.main)
	for _, c := range exportCases {
		var files [][]byte
		for i, db := range []string{fixtures.main, fixtures.main, moved} {
			path := filepath.Join(t.TempDir(), "out")
			stdout, stderr, code := runCLI(t, nil, c.cmd, id("turn_", "invalid"), "--db", db, "--out", path, "--json")
			var w written
			if code != exitOK || len(stderr) > 0 || json.Unmarshal(stdout, &w) != nil || w.TurnID != id("turn_", "invalid") {
				t.Fatalf("%s run %d: exit %d %s%s", c.cmd, i, code, stdout, stderr)
			}
			b := mustRead(t, path)
			if w.Bytes != len(b) {
				t.Fatalf("%s: confirmed %d bytes, wrote %d", c.cmd, w.Bytes, len(b))
			}
			files = append(files, b)
		}
		if !bytes.Equal(files[0], files[1]) || !bytes.Equal(files[0], files[2]) {
			t.Fatalf("%s: two exports of one turn differ", c.cmd)
		}
		checkGolden(t, c.golden, files[0])
	}
}

type otlpValue struct {
	StringValue *string `json:"stringValue"`
	IntValue    *string `json:"intValue"`
	DoubleValue *float64
	ArrayValue  *struct {
		Values []otlpValue `json:"values"`
	} `json:"arrayValue"`
}

type otlpFile struct {
	ResourceSpans []struct {
		Resource struct {
			Attributes []struct {
				Key   string    `json:"key"`
				Value otlpValue `json:"value"`
			} `json:"attributes"`
		} `json:"resource"`
		ScopeSpans []struct {
			Scope struct {
				Name string `json:"name"`
			} `json:"scope"`
			Spans []struct {
				TraceID      string `json:"traceId"`
				SpanID       string `json:"spanId"`
				ParentSpanID string `json:"parentSpanId"`
				Name         string `json:"name"`
				Kind         int    `json:"kind"`
				Start        string `json:"startTimeUnixNano"`
				End          string `json:"endTimeUnixNano"`
				Attributes   []struct {
					Key   string    `json:"key"`
					Value otlpValue `json:"value"`
				} `json:"attributes"`
			} `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

// forbiddenAttributes carry content, or a value that no row stores.
var forbiddenAttributes = []string{"gen_ai.input.messages", "gen_ai.output.messages", "gen_ai.system_instructions", "gen_ai.tool.definitions",
	"gen_ai.tool.call.arguments", "gen_ai.tool.call.result", "gen_ai.provider.name"}

var (
	hex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)
	hex16 = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

// The file has the OTLP JSON shape: one resource, one scope, a root INTERNAL span for the
// turn, a CLIENT span for each model step and an INTERNAL span for each tool step, each a
// child of the root, with hex IDs of one trace and times as decimal strings. No export of any
// fixture turn holds a forbidden attribute.
func TestExportOTelShape(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.json")
	if _, _, code := runCLI(t, nil, "export-otel", id("turn_", "invalid"), "--db", fixtures.main, "--out", path); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	var f otlpFile
	if err := json.Unmarshal(mustRead(t, path), &f); err != nil || len(f.ResourceSpans) != 1 || len(f.ResourceSpans[0].ScopeSpans) != 1 {
		t.Fatalf("not one resource and one scope: %v", err)
	}
	spans := f.ResourceSpans[0].ScopeSpans[0].Spans
	wantNames := []string{"invoke_agent verity", "chat test-model", "execute_tool draft_payment", "chat test-model", "execute_tool draft_payment", "chat test-model"}
	wantKinds := []int{1, 3, 1, 3, 1, 3}
	if len(spans) != len(wantNames) {
		t.Fatalf("%d spans, want %d", len(spans), len(wantNames))
	}
	root := spans[0]
	for i, s := range spans {
		start, err1 := strconv.ParseInt(s.Start, 10, 64)
		end, err2 := strconv.ParseInt(s.End, 10, 64)
		if s.Name != wantNames[i] || s.Kind != wantKinds[i] || s.TraceID != root.TraceID || !hex32.MatchString(s.TraceID) || !hex16.MatchString(s.SpanID) ||
			err1 != nil || err2 != nil || end < start || start%1_000_000 != 0 || i > 0 && (s.ParentSpanID != root.SpanID || start < mustInt(t, root.Start)) || i == 0 && s.ParentSpanID != "" {
			t.Errorf("span %d: %+v", i, s)
		}
		attrs := map[string]otlpValue{}
		for _, a := range s.Attributes {
			attrs[a.Key] = a.Value
		}
		op := map[int]string{1: "invoke_agent", 3: "chat"}[s.Kind]
		if i%2 == 0 && i > 0 {
			op = "execute_tool"
		}
		if v := attrs["gen_ai.operation.name"]; v.StringValue == nil || *v.StringValue != op {
			t.Errorf("span %d: operation %+v, want %s", i, v, op)
		}
		switch op {
		case "chat":
			if attrs["gen_ai.usage.input_tokens"].IntValue == nil || attrs["gen_ai.response.finish_reasons"].ArrayValue == nil || *attrs["gen_ai.request.model"].StringValue != "test-model" {
				t.Errorf("span %d: model attributes %v", i, s.Attributes)
			}
		case "execute_tool":
			if *attrs["gen_ai.tool.type"].StringValue != "function" || *attrs["gen_ai.tool.name"].StringValue != "draft_payment" || !strings.HasPrefix(*attrs["gen_ai.tool.call.id"].StringValue, "call_") {
				t.Errorf("span %d: tool attributes %v", i, s.Attributes)
			}
		case "invoke_agent":
			if *attrs["gen_ai.agent.name"].StringValue != "verity" || *attrs["gen_ai.conversation.id"].StringValue != id("conv_", "a") {
				t.Errorf("root attributes %v", s.Attributes)
			}
		}
		for k := range attrs {
			if !strings.HasPrefix(k, "gen_ai.") && !strings.HasPrefix(k, "verity.") {
				t.Errorf("span %d: attribute %q has neither prefix", i, k)
			}
		}
	}
	dir := t.TempDir()
	for _, db := range []string{fixtures.main, fixtures.planted} {
		stdout, _, _ := runCLI(t, nil, "list", "--db", db, "--limit", "100", "--json")
		var l struct {
			Turns []struct {
				ID string `json:"id"`
			} `json:"turns"`
		}
		if err := json.Unmarshal(stdout, &l); err != nil || len(l.Turns) == 0 {
			t.Fatalf("list: %v", err)
		}
		for _, tr := range l.Turns {
			out := filepath.Join(dir, tr.ID+".json")
			if _, _, code := runCLI(t, nil, "export-otel", tr.ID, "--db", db, "--out", out); code != exitOK {
				t.Fatalf("export %s: exit %d", tr.ID, code)
			}
			b := mustRead(t, out)
			for _, name := range forbiddenAttributes {
				if bytes.Contains(b, []byte(name)) {
					t.Errorf("export of %s holds %s", tr.ID, name)
				}
			}
		}
	}
}

func mustInt(t *testing.T, s string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// The seed copies no user text and no argument or result value: each message and each tool
// result is a TODO.
func TestPromoteSeedHoldsPlaceholders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seed.yaml")
	if _, _, code := runCLI(t, nil, "promote", id("turn_", "after_budget"), "--db", fixtures.main, "--out", path); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	seed := string(mustRead(t, path))
	// after_budget is the ninth turn of its conversation, so the seed has nine user messages.
	if n := strings.Count(seed, "      text: \"TODO\"\n"); n != 9 {
		t.Fatalf("%d user message placeholders, want 9:\n%s", n, seed)
	}
	for _, s := range []string{"kind: \"observe.scenario_seed\"\nversion: 1\n", "  final_state: \"answered\"\n", "  tool_results: []\n"} {
		if !strings.Contains(seed, s) {
			t.Errorf("the seed lacks %q:\n%s", s, seed)
		}
	}
	for _, s := range []string{"Summarize", "Summary", "[AMT_1]", "typed"} {
		if strings.Contains(seed, s) {
			t.Errorf("the seed holds the text %q", s)
		}
	}
}

// A file in which a detector finds a secret is not written, and the command exits 3.
func TestExportTripwireRefusesTheWrite(t *testing.T) {
	p := newPlanted()
	for name, value := range map[string]string{"api key": p.apiKey, "address": p.address, "seed phrase": p.seed, "private key": "private key " + p.privateKey} {
		db := copyDB(t, fixtures.main)
		rewrite(t, db, `UPDATE turn_diagnostics SET profile_name = '`+value+`' WHERE turn_id = '`+id("turn_", "clean")+`'`)
		for _, c := range exportCases {
			dir := t.TempDir()
			stdout, stderr, code := runCLI(t, nil, c.cmd, id("turn_", "clean"), "--db", db, "--out", filepath.Join(dir, "out"), "--json")
			var e errorObject
			if code != exitTripwire || json.Unmarshal(stdout, &e) != nil || e.Code != errTripwire {
				t.Fatalf("%s %s: exit %d %s%s", name, c.cmd, code, stdout, stderr)
			}
			assertNoNeedle(t, name+" "+c.cmd, stdout, value)
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Fatalf("%s %s: the refused write left %d files", name, c.cmd, len(entries))
			}
		}
	}
}

// A written file replaces an existing file only with --force, never a path that is not a
// regular file, and never a database the command reads or its sidecar files, whatever the
// flags. The database bytes stay as they were.
func TestFileWritesNeverDestroyData(t *testing.T) {
	m := newModelServer(t, balanceModel)
	turnID := id("turn_", "clean")
	dir := t.TempDir()
	db := filepath.Join(dir, "state.db")
	if err := os.WriteFile(db, mustRead(t, fixtures.main), 0o600); err != nil {
		t.Fatal(err)
	}
	// The reviewer's case: --html names the database itself.
	if _, _, code := runCLI(t, nil, "list", "--db", db); code != exitOK {
		t.Fatal("list")
	}
	before := fileHashes(t, db)
	link := filepath.Join(dir, "link.db")
	hard := filepath.Join(dir, "hard.db")
	if err := os.Symlink(db, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(db, hard); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "copy.db")
	if err := os.WriteFile(other, mustRead(t, fixtures.main), 0o600); err != nil {
		t.Fatal(err)
	}
	writers := map[string]func(out string, force bool) []string{
		"show --html": func(out string, force bool) []string {
			return withForce([]string{"show", turnID, "--db", db, "--html", out}, force)
		},
		"promote": func(out string, force bool) []string {
			return withForce([]string{"promote", turnID, "--db", db, "--out", out}, force)
		},
		"export-otel": func(out string, force bool) []string {
			return withForce([]string{"export-otel", turnID, "--db", db, "--out", out}, force)
		},
		"fork --html": func(out string, force bool) []string {
			return withForce([]string{"fork", turnID, "--db", db, "--from-step", "3", "--endpoint", m.endpoint(), "--html", out}, force)
		},
		"second database": func(out string, force bool) []string {
			return withForce([]string{"show", turnID, "--db", other, "--html", out}, force)
		},
	}
	protected := []string{db, db + "-wal", db + "-shm", filepath.Join(dir, "state.lock"), link, hard, filepath.Join(dir, ".", "STATE.DB")}
	for name, args := range writers {
		targets := protected
		if name == "second database" {
			targets = []string{other, other + "-wal"}
		}
		for _, target := range targets {
			for _, force := range []bool{false, true} {
				stdout, _, code := runCLI(t, nil, append(args(target, force), "--json")...)
				var e errorObject
				if code != exitError || json.Unmarshal(stdout, &e) != nil || e.Code != errProtected || strings.Contains(string(stdout), dir) {
					t.Fatalf("%s over %s (force %t): exit %d %s", name, filepath.Base(target), force, code, stdout)
				}
			}
		}
	}
	if after := fileHashes(t, db); after != before {
		t.Fatalf("the database changed:\nbefore %s\nafter  %s", before, after)
	}

	out := t.TempDir()
	for name, args := range writers {
		file := filepath.Join(out, strings.ReplaceAll(name, " ", "_"))
		if err := os.WriteFile(file, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		stdout, _, code := runCLI(t, nil, append(args(file, false), "--json")...)
		var e errorObject
		if code != exitError || json.Unmarshal(stdout, &e) != nil || e.Code != errExists || string(mustRead(t, file)) != "keep" {
			t.Fatalf("%s over a file without --force: exit %d %s", name, code, stdout)
		}
		if _, _, code := runCLI(t, nil, args(file, true)...); code != exitOK || string(mustRead(t, file)) == "keep" {
			t.Fatalf("%s over a file with --force: exit %d", name, code)
		}
		sub := filepath.Join(out, "dir_"+strings.ReplaceAll(name, " ", "_"))
		if err := os.Mkdir(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(out, "target_"+strings.ReplaceAll(name, " ", "_"))
		if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		symlink := filepath.Join(out, "link_"+strings.ReplaceAll(name, " ", "_"))
		if err := os.Symlink(target, symlink); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{sub, symlink} {
			stdout, _, code := runCLI(t, nil, append(args(p, true), "--json")...)
			if code != exitError || json.Unmarshal(stdout, &e) != nil || e.Code != errNotRegular {
				t.Fatalf("%s over %s with --force: exit %d %s", name, filepath.Base(p), code, stdout)
			}
		}
		if string(mustRead(t, target)) != "keep" {
			t.Fatalf("%s: the symlink target changed", name)
		}
	}
	entries, _ := os.ReadDir(out)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".inspect-") {
			t.Fatalf("a temporary file was left: %s", e.Name())
		}
	}
}

func withForce(args []string, force bool) []string {
	if force {
		return append(args, "--force")
	}
	return args
}

// Every file export prints the 12-digit short config hash. A body that holds the full hash
// instead, as an exporter with its short form turned off would write, is refused by the
// tripwire in each format, and the file is not written.
func TestExportsRefuseAFullConfigHash(t *testing.T) {
	stdout, _, code := runCLI(t, nil, "show", id("turn_", "invalid"), "--db", fixtures.main, "--json")
	var tr struct {
		Config struct {
			ConfigHash string `json:"config_hash"`
		} `json:"config"`
	}
	if code != exitOK || json.Unmarshal(stdout, &tr) != nil || len(tr.Config.ConfigHash) != 64 {
		t.Fatalf("show: exit %d", code)
	}
	full := tr.Config.ConfigHash
	for _, golden := range []string{"promote_invalid.yaml", "otel_invalid.json", "show_invalid.html"} {
		body := mustRead(t, filepath.Join("testdata", golden))
		if bytes.Contains(body, []byte(full)) || !bytes.Contains(body, []byte(full[:12])) {
			t.Fatalf("%s does not print the short config hash only", golden)
		}
		units := tripwire.Lines(string(body))
		if strings.HasSuffix(golden, ".html") {
			if err := ohtml.Check(body); err != nil {
				t.Fatalf("%s: %v", golden, err)
			}
		} else if err := tripwire.Check(string(body), units); err != nil {
			t.Fatalf("%s: %v", golden, err)
		}
		long := bytes.ReplaceAll(body, []byte(full[:12]), []byte(full))
		out := filepath.Join(t.TempDir(), golden)
		err := tripwire.Write(out, long, tripwire.Lines(string(long)), tripwire.Options{})
		if strings.HasSuffix(golden, ".html") {
			err = ohtml.Check(long)
		}
		var trip *tripwire.Error
		if !errors.As(err, &trip) || !slices.Contains(trip.Kinds, tripwire.KindLongHex) {
			t.Errorf("%s with the full hash: %v", golden, err)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Errorf("%s with the full hash was written", golden)
		}
	}
}
