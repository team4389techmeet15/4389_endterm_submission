package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/model"
	"accesslayer/internal/privacy/secret"
)

// planted holds synthetic secrets and private values. The seed phrase is Anvil's default
// test mnemonic; the private key and the API key derive from fixed seeds at run time. person
// is a letters-only canary that passes the token rule, so only the catalog rule keeps it out.
type planted struct {
	seed, privateKey, apiKey, address, email, amount, amountWei, person string
}

const (
	ingestedMarker    = "INGESTED_PAGE_TEXT_MARKER"
	nonIngestedMarker = "NON_INGESTING_RESULT_MARKER"
	typedMarker       = "TYPED_ONLY_MARKER"
)

func newPlanted() planted {
	key := sha256.Sum256([]byte("inspect planted private key"))
	api := sha256.Sum256([]byte("inspect planted api key"))
	return planted{
		seed:       "test test test test test test test test test test test junk",
		privateKey: "0x" + hex.EncodeToString(key[:]),
		apiKey:     "sk-planted-" + hex.EncodeToString(api[:12]),
		address:    "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",
		email:      "planted.canary@example.test",
		amount:     "7.654321",
		amountWei:  "7654321000000000000",
		person:     "PlantedCanaryPerson",
	}
}

// needles are the forms a leak could take, each compared in lower case.
func (p planted) needles() []string {
	return []string{p.seed, p.privateKey, p.privateKey[2:], p.apiKey, p.address, p.address[2:], p.email, p.amount, p.amountWei, p.person}
}

func (p planted) text() string { return strings.Join(p.needles(), " | ") }

// object is a JSON object whose keys and values are the planted values, and whose schema
// keys of the fixture catalog hold planted values too.
func (p planted) object() string {
	m := map[string]any{}
	for i, n := range p.needles() {
		m[n] = n
		m[strings.Repeat("k", i+1)] = []string{n}
	}
	for i, key := range []string{"to", "amount", "account", "asset", "url", "q", "code"} {
		m[key] = p.needles()[i%len(p.needles())]
	}
	b, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// result is the data of a tool result that holds marker and the planted values.
func (p planted) result(marker string) string {
	return `{"marker":"` + marker + `","note":` + quote(p.text()) + `}`
}

func quote(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// turns plants the values in the typed user text, the screened user text, the environment,
// the tool names and arguments that the model writes, the tool results, a tool's error code,
// the step text and the assistant text.
func (p planted) turns() []turnSpec {
	pr := hosted
	pr.perStep = 0
	obj := p.object()
	var cs []model.Call
	for _, name := range append(p.needles(), p.person) {
		cs = append(cs, call(name, obj))
	}
	cs = append(cs,
		call("get_balance", obj),
		call("get_balance", walletArgs),
		call("fetch_page", `{"url":"[URL_1]"}`),
		call("lookup", `{"q":`+quote(p.text())+`,"code":`+quote(p.apiKey)+`}`),
	)
	return []turnSpec{
		{name: "planted", conv: "planted", p: pr, typed: typedMarker + " " + p.text(), user: "user " + p.text(), env: "env " + p.text(),
			script: []out{calls("step "+p.text(), cs...), reply("reply " + p.text())}},
		{name: "planted_2", conv: "planted", p: pr, typed: typedMarker, user: "again " + p.text(), script: []out{reply("again " + p.text())}},
	}
}

// plantedCommands runs every subcommand in every output form over the planted database.
func plantedCommands(db, dir, htmlDir string) map[string][]string {
	turnA, turnB := id("turn_", "planted"), id("turn_", "planted_2")
	cmds := map[string][]string{}
	for _, form := range []string{"text", "json", "brief", "brief json"} {
		f := map[string][]string{"text": nil, "json": {"--json"}, "brief": {"--brief"}, "brief json": {"--json", "--brief"}}[form]
		add := func(name string, args ...string) { cmds[name+" "+form] = append(args, f...) }
		add("list", "list", "--db", db)
		add("list failures", "list", "--db", db, "--failures-only")
		add("show", "show", turnA, "--db", db)
		add("show 2", "show", turnB, "--db", db)
		add("show step", "show", turnA, "--db", db, "--step", "1")
		add("show tool step", "show", turnA, "--db", db, "--step", "12")
		add("replay", "replay", "--all", "--db", db)
		add("cluster", "cluster", dir)
		add("diff turn", "diff", "turn:"+turnA, "turn:"+turnB, "--db", db)
		add("diff cohort", "diff", "cohort:model_id=test-model", "cohort:privacy_mode=hosted_strict", "--db", db)
	}
	cmds["show html"] = []string{"show", turnA, "--db", db, "--html", filepath.Join(htmlDir, "planted.html")}
	cmds["show html json"] = []string{"show", turnA, "--db", db, "--html", filepath.Join(htmlDir, "planted2.html"), "--json"}
	for _, tid := range []string{turnA, turnB} {
		for i, form := range exportForms {
			cmds["promote "+tid+" "+strings.Join(form, " ")] = append([]string{"promote", tid, "--db", db, "--out", filepath.Join(htmlDir, tid+strconv.Itoa(i)+".yaml")}, form...)
			cmds["export-otel "+tid+" "+strings.Join(form, " ")] = append([]string{"export-otel", tid, "--db", db, "--out", filepath.Join(htmlDir, tid+strconv.Itoa(i)+".json")}, form...)
		}
	}
	return cmds
}

// exportForms are the output forms of promote and export-otel.
var exportForms = [][]string{nil, {"--json"}, {"--brief"}, {"--json", "--brief"}, {"--failures-only"}}

// plantedFiles are the files that plantedCommands write, with a string each must hold.
func plantedFiles() map[string]string {
	files := map[string]string{"planted.html": "<details", "planted2.html": "<details"}
	for _, tid := range []string{id("turn_", "planted"), id("turn_", "planted_2")} {
		for i := range exportForms {
			files[tid+strconv.Itoa(i)+".yaml"] = "kind: \"observe.scenario_seed\""
			files[tid+strconv.Itoa(i)+".json"] = "\"resourceSpans\""
		}
	}
	return files
}

func assertNoNeedle(t *testing.T, label string, out []byte, needles ...string) {
	t.Helper()
	lower := strings.ToLower(string(out))
	for _, n := range needles {
		if strings.Contains(lower, strings.ToLower(n)) {
			t.Errorf("%s holds the planted value %q", label, n)
		}
	}
}

// No output form of any subcommand holds a planted value by default. With --with-content,
// show adds the model view, and still withholds the result of the tool that ingests page
// text and the typed user text.
func TestNoOutputHoldsAPlantedValue(t *testing.T) {
	p := newPlanted()
	dir := t.TempDir()
	db := filepath.Join(dir, "planted.db")
	if err := os.WriteFile(db, mustRead(t, fixtures.planted), 0o600); err != nil {
		t.Fatal(err)
	}
	htmlDir := t.TempDir()
	all := append(p.needles(), ingestedMarker, nonIngestedMarker, typedMarker)
	for name, args := range plantedCommands(db, dir, htmlDir) {
		stdout, stderr, code := runCLI(t, nil, args...)
		if code != exitOK {
			t.Fatalf("%s: exit %d: %s%s", name, code, stdout, stderr)
		}
		assertNoNeedle(t, name+" stdout", stdout, all...)
		assertNoNeedle(t, name+" stderr", stderr, all...)
	}
	// A fork from the last model step replays every planted call, result and page text
	// through the stubs before the scripted model answers. The app stores step text after
	// its reply screen, which cuts the secrets that the fork's screen cuts; the fixture's
	// screen kept them, so the fork reads a copy that stores the screened step text, as the
	// app would. The stored request digests cover the text before that change, so the fork
	// changes the prompt, which turns their comparison off.
	m := newModelServer(t, func(chatRequest) chatReply { return chatReply{text: "Done."} })
	forkDB := screenedCopy(t, db, id("turn_", "planted"), 1, "step "+p.text())
	last := lastModelStep(t, forkDB, id("turn_", "planted"))
	prompt := filepath.Join(t.TempDir(), "prompt.txt")
	if err := os.WriteFile(prompt, []byte("A fork prompt."), 0o600); err != nil {
		t.Fatal(err)
	}
	for i, form := range [][]string{nil, {"--json"}, {"--brief"}, {"--json", "--brief"}, {"--failures-only"}, {"--failures-only", "--json", "--brief"}, {"--html", filepath.Join(htmlDir, "fork.html")}} {
		args := append([]string{"fork", id("turn_", "planted"), "--db", forkDB, "--from-step", last, "--endpoint", m.endpoint(), "--system-prompt", prompt}, form...)
		stdout, stderr, code := runCLI(t, nil, args...)
		if code != exitOK || !bytes.Contains(stdout, []byte("finished")) {
			t.Fatalf("fork form %d: exit %d: %s%s", i, code, stdout, stderr)
		}
		assertNoNeedle(t, "fork stdout "+strings.Join(form, " "), stdout, all...)
		assertNoNeedle(t, "fork stderr "+strings.Join(form, " "), stderr, all...)
	}
	stdout, _, code := runCLI(t, nil, "fork", id("turn_", "planted"), "--db", forkDB, "--from-step", last, "--endpoint", m.endpoint(), "--system-prompt", prompt, "--with-content")
	if code != exitOK || !bytes.Contains(stdout, []byte("Done.")) {
		t.Fatalf("fork --with-content: exit %d\n%s", code, stdout)
	}
	assertNoNeedle(t, "fork --with-content", stdout, ingestedMarker, typedMarker)

	files := plantedFiles()
	files["fork.html"] = "<details"
	for f, must := range files {
		b := mustRead(t, filepath.Join(htmlDir, f))
		if !bytes.Contains(b, []byte(must)) {
			t.Fatalf("%s does not hold %q", f, must)
		}
		assertNoNeedle(t, f, b, all...)
	}

	turnA := id("turn_", "planted")
	for _, form := range []string{"", "--json"} {
		for _, extra := range [][]string{nil, {"--step", "1"}, {"--step", "14"}, {"--step", "15"}} {
			args := append([]string{"show", turnA, "--db", db, "--with-content"}, extra...)
			if form != "" {
				args = append(args, form)
			}
			stdout, _, code := runCLI(t, nil, args...)
			label := strings.Join(args[3:], " ")
			if code != exitOK {
				t.Fatalf("%s: exit %d: %s", label, code, stdout)
			}
			assertNoNeedle(t, label, stdout, ingestedMarker, typedMarker)
			if extra == nil && (!bytes.Contains(stdout, []byte(nonIngestedMarker)) || !bytes.Contains(stdout, []byte(p.email))) {
				t.Errorf("%s does not add the model view:\n%s", label, stdout)
			}
		}
	}
	for _, brief := range [][]string{{"--brief"}, {"--json", "--brief"}} {
		stdout, _, _ := runCLI(t, nil, append([]string{"show", turnA, "--db", db, "--with-content"}, brief...)...)
		assertNoNeedle(t, "show --with-content "+strings.Join(brief, " "), stdout, ingestedMarker, typedMarker)
	}
}

// No output form of any subcommand and no written file holds a canary that the events
// fixture planted in a local-only column of conversation_events or turn_questions, or in the
// model text of an event, with or without --with-content.
func TestNoOutputHoldsAnEventOrQuestionCanary(t *testing.T) {
	src := mustRead(t, fixtures.events)
	for _, c := range eventCanaries() {
		if !bytes.Contains(src, []byte(c)) {
			t.Fatalf("the events fixture does not hold the canary %s", c)
		}
	}
	dir := t.TempDir()
	db := filepath.Join(dir, "events.db")
	if err := os.WriteFile(db, src, 0o600); err != nil {
		t.Fatal(err)
	}
	files := t.TempDir()
	conv := id("conv_", "ev")
	var turnIDs []string
	for _, ts := range eventTurns() {
		turnIDs = append(turnIDs, id("turn_", ts.name))
	}
	var cmds [][]string
	for _, form := range [][]string{nil, {"--json"}, {"--brief"}, {"--json", "--brief"}, {"--failures-only"}} {
		add := func(args ...string) { cmds = append(cmds, append(args, form...)) }
		add("list", "--db", db)
		add("replay", "--conversation", conv, "--db", db)
		add("cluster", dir)
		add("diff", "turn:"+turnIDs[1], "turn:"+turnIDs[2], "--db", db)
		add("diff", "cohort:privacy_mode=hosted_strict", "cohort:model_id=test-model", "--db", db)
		for _, tid := range turnIDs {
			add("show", tid, "--db", db)
			if !slices.Contains(form, "--brief") {
				add("show", tid, "--db", db, "--with-content")
			}
			for _, s := range showTrace(t, db, tid).Steps {
				if !slices.Contains(form, "--failures-only") {
					add("show", tid, "--db", db, "--step", strconv.Itoa(s.N))
				}
			}
		}
	}
	for i, tid := range turnIDs {
		n := strconv.Itoa(i)
		cmds = append(cmds,
			[]string{"show", tid, "--db", db, "--html", filepath.Join(files, n+".html")},
			[]string{"promote", tid, "--db", db, "--out", filepath.Join(files, n+".yaml")},
			[]string{"export-otel", tid, "--db", db, "--out", filepath.Join(files, n+".json")})
	}
	for _, c := range cmds {
		stdout, stderr, code := runCLI(t, nil, c...)
		if code != exitOK {
			t.Fatalf("%v: exit %d: %s%s", c, code, stdout, stderr)
		}
		assertNoNeedle(t, strings.Join(c, " ")+" stdout", stdout, eventCanaries()...)
		assertNoNeedle(t, strings.Join(c, " ")+" stderr", stderr, eventCanaries()...)
	}
	for _, f := range eventForks {
		m := newModelServer(t, func(chatRequest) chatReply { return f.reply })
		for _, form := range [][]string{nil, {"--json"}, {"--with-content"}, {"--json", "--with-content"}, {"--html", filepath.Join(files, f.turn+".fork.html")}} {
			args := append([]string{"fork", id("turn_", f.turn), "--db", db, "--from-step", f.from, "--endpoint", m.endpoint()}, form...)
			stdout, stderr, code := runCLI(t, nil, args...)
			if code != exitOK {
				t.Fatalf("%v: exit %d: %s%s", args, code, stdout, stderr)
			}
			assertNoNeedle(t, strings.Join(args, " "), append(stdout, stderr...), eventCanaries()...)
		}
	}
	entries, err := os.ReadDir(files)
	if err != nil || len(entries) != 3*len(turnIDs)+len(eventForks) {
		t.Fatalf("%d files written, %v", len(entries), err)
	}
	for _, e := range entries {
		assertNoNeedle(t, e.Name(), mustRead(t, filepath.Join(files, e.Name())), eventCanaries()...)
	}
}

// screenedCopy copies db and stores the text of step n of turnID as the reply screen of
// internal/privacy/secret leaves text.
func screenedCopy(t *testing.T, db, turnID string, n int, text string) string {
	t.Helper()
	cp := copyDB(t, db)
	screened, found := secret.RedactReply(text, nil)
	if len(found) == 0 {
		t.Fatal("the planted step text holds nothing the screen cuts")
	}
	h, err := sql.Open("sqlite", "file:"+cp)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if res, err := h.Exec(`UPDATE turn_steps SET text = ? WHERE turn_id = ? AND n = ? AND text = ?`, screened, turnID, n, text); err != nil {
		t.Fatal(err)
	} else if rows, _ := res.RowsAffected(); rows != 1 {
		t.Fatalf("changed %d step rows", rows)
	}
	return cp
}

// lastModelStep is the number of the last model step of a turn, read from its trace.
func lastModelStep(t *testing.T, db, turnID string) string {
	t.Helper()
	stdout, _, code := runCLI(t, nil, "show", turnID, "--db", db, "--json")
	var tr struct {
		Steps []struct {
			N    int    `json:"n"`
			Kind string `json:"kind"`
		} `json:"steps"`
	}
	if code != exitOK || json.Unmarshal(stdout, &tr) != nil {
		t.Fatalf("show %s: exit %d", turnID, code)
	}
	last := 0
	for _, s := range tr.Steps {
		if s.Kind == "model" {
			last = s.N
		}
	}
	return strconv.Itoa(last)
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
