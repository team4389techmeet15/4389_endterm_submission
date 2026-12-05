package turntrace

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// plantedValues are synthetic secrets and private values. The seed phrase is Anvil's default
// test mnemonic; the private key and the API key derive from fixed seeds at run time. person
// is a name that passes the token rule, so only the catalog rule keeps it out of a trace.
type plantedValues struct {
	seed, privateKey, apiKey, address, email, amount, amountWei, person string
}

func newPlantedValues() plantedValues {
	key := sha256.Sum256([]byte("turntrace planted private key"))
	api := sha256.Sum256([]byte("turntrace planted api key"))
	return plantedValues{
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
func (p plantedValues) needles() []string {
	return []string{p.seed, p.privateKey, p.privateKey[2:], p.apiKey, p.address, p.address[2:], p.email, p.amount, p.amountWei, p.person}
}

// names are the planted values that a model could write as a tool name or a tool could
// write as a code.
func (p plantedValues) names() []string {
	return []string{p.seed, p.privateKey, p.apiKey, p.address, p.email, p.amount, p.amountWei}
}

func (p plantedValues) text() string { return strings.Join(p.needles(), " | ") }

// object is a JSON object whose keys and values are the planted values. It also gives each
// property of the test catalog a planted value, so the values reach the shape of a key that
// the schema defines.
func (p plantedValues) object(t *testing.T) string {
	t.Helper()
	m := map[string]any{}
	for i, n := range p.needles() {
		m[n] = n
		m[strings.Repeat("k", i+1)] = []string{n}
	}
	needles := p.needles()
	for i, key := range []string{"to", "amount", "items", "urgent", "count", "chain", "account", "asset", "url"} {
		m[key] = needles[i%len(needles)]
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const (
	ingestedMarker = "INGESTED_PAGE_TEXT_MARKER"
	untracedMarker = "UNTRACED_RESULT_MARKER"
	readMarker     = "NON_INGESTING_RESULT_MARKER"
)

// plantedRows is a turn whose every content-bearing input holds the planted values: the
// user text, the environment, the assistant text, the outcome, the alias bindings, the
// step text, the tool names, the arguments and their keys, the results, the codes, the
// policy trace, the finish string, the snapshot and the egress rows.
func plantedRows(t *testing.T, p plantedValues, withSnapshot bool) Rows {
	t.Helper()
	text, obj := p.text(), p.object(t)
	data := func(marker string) json.RawMessage {
		return json.RawMessage(`{"marker":"` + marker + `","values":` + obj + `}`)
	}
	planted := strings.Join(p.names(), " ")
	trace := turn.PolicyTrace{V: 1, Known: true, Gate: planted, Rule: p.email, Ran: true,
		Spec:   &turn.SpecTrace{Reads: p.address, Ingests: false, Egress: p.apiKey, Effect: p.seed, Spends: p.amount},
		Policy: &turn.PolicyInput{Fields: []turn.FieldTrace{{Name: p.email, Role: p.address, Kind: p.seed, Origin: p.privateKey, Authority: p.apiKey}}, TurnKind: p.apiKey, Answer: p.amount, Code: p.email}}
	traceRaw, err := json.Marshal(trace)
	if err != nil {
		t.Fatal(err)
	}
	ingesting := traceJSON(t, "fetch_page", turn.GateTool, "", nil)
	reading := traceJSON(t, "get_balance", turn.GateTool, "", nil)

	var calls []store.StepCall
	for i, n := range p.names() {
		calls = append(calls, store.StepCall{ID: "call_" + strings.Repeat("x", i+1), Name: n, Args: json.RawMessage(obj)})
	}
	calls = append(calls, store.StepCall{ID: "call_known", Name: "draft_payment", Args: json.RawMessage(obj)},
		store.StepCall{ID: "call_person", Name: p.person, Args: json.RawMessage(obj)})
	steps := []store.TurnStep{
		{N: 1, Kind: store.StepModel, Outcome: p.email, Code: p.apiKey, Text: text, Calls: calls, StartedMs: 10, EndedMs: 20},
		{N: 2, Kind: store.StepTool, Tool: "fetch_page", ArgsJSON: obj, Outcome: "ok",
			ResultJSON: result(t, turn.OK(data(ingestedMarker))), StartedMs: 20, EndedMs: 30},
		{N: 3, Kind: store.StepTool, Tool: "get_balance", ArgsJSON: obj, Outcome: "error", Code: p.address,
			ResultJSON: result(t, turn.Result{Status: turn.Status(p.seed), Code: p.address, Message: text, Retry: turn.Retry(p.email), Data: data(readMarker)}), StartedMs: 30, EndedMs: 40},
		{N: 4, Kind: store.StepTool, Tool: "draft_payment", ArgsJSON: obj, Outcome: "error", Code: turn.CodeInvalidArguments,
			ResultJSON: `{"status":"error","code":"invalid_arguments","data":{"field":` + quote(t, p.address) + `,"problem":` + quote(t, text) + `}}`, StartedMs: 40, EndedMs: 50},
		{N: 5, Kind: store.StepTool, Tool: "get_balance", ArgsJSON: obj, Outcome: "ok",
			ResultJSON: result(t, turn.OK(data(untracedMarker))), StartedMs: 50, EndedMs: 60},
	}
	for i, n := range p.names() {
		steps = append(steps, store.TurnStep{N: 6 + i, Kind: store.StepTool, Tool: n, ArgsJSON: obj, Outcome: "error", Code: n,
			ResultJSON: result(t, turn.Fail(n, turn.RetryNever, text)), StartedMs: 60, EndedMs: 70})
	}
	// The engine answers a name that the catalog does not hold with unknown_tool, but the
	// budget and call-cap guards answer before that lookup, and a step that ends on the
	// context keeps the name too. None of these proves the name.
	for i, r := range []turn.Result{
		turn.Fail(turn.CodeUnknownTool, turn.RetryNever, "No tool has that name."),
		{Status: turn.StatusNotRun, Code: turn.CodeTooManyCalls, Message: "Not run."},
		{Status: turn.StatusNotRun, Code: turn.CodeBudgetEnded, Message: "Not run."},
	} {
		steps = append(steps, store.TurnStep{N: len(steps) + 1, Kind: store.StepTool, Tool: p.person, ArgsJSON: obj, Outcome: string(r.Status),
			Code: r.Code, ResultJSON: result(t, r), StartedMs: 70 + int64(i), EndedMs: 71 + int64(i)})
	}
	steps = append(steps, store.TurnStep{N: len(steps) + 1, Kind: store.StepTool, Tool: p.person, ArgsJSON: obj, Outcome: "error", Code: "timeout",
		StartedMs: 80, EndedMs: 81})
	rows := Rows{
		Turn: store.TurnRecord{
			ID: "turn_planted", ConversationID: "conv_planted", TurnSeq: 1, State: store.TurnState(p.email), Tainted: true,
			ScreenedUserText: "user " + text, Environment: "env " + text, AssistantText: text, OutcomeJSON: obj, OutcomeCode: p.privateKey,
			AliasBindings: []store.AliasBinding{{Alias: "[PERSON_1]", Surface: p.email, Bound: "[CONTACT_1]", Label: p.address}},
			CreatedAtMs:   1, UpdatedAtMs: 100,
		},
		Diag:  &store.TurnDiagnostics{TriggerKind: p.email, PrivacyMode: p.address, ProfileName: "hosted_native", BuildRevision: "rev"},
		Steps: steps,
		StepDiag: map[int]store.StepDiagnostics{
			1: {FinishReason: p.seed, RequestDigest: p.privateKey[2:], RetryCount: iptr(0)},
			2: {PolicyTraceJSON: ingesting},
			3: {PolicyTraceJSON: reading},
			4: {PolicyTraceJSON: string(traceRaw)},
		},
		Egress: []store.EgressAttempt{{AttemptID: p.email, Purpose: store.EgressPurposeModel, DestinationLabel: p.apiKey, StartedAtMs: 10,
			Outcome: store.EgressOutcome(p.address), Scope: "turn_planted", Party: store.EgressParty(p.seed), RequestBytes: 5,
			Summary: `{"rawAddresses":0,` + quote(t, p.email) + `:` + quote(t, p.seed) + `}`}},
		Mandates: []store.MandateKind{store.MandateKind(p.email), store.MandateAsked},
		Prior:    &PriorTurn{State: store.TurnState(p.seed), Tainted: true},
	}
	if withSnapshot {
		snap := testSnapshot(t)
		snap.DestinationFingerprint, snap.SystemPrompt = p.apiKey, text
		snap.ConfigHash = turn.ConfigHashOf(snap.SystemPrompt, []byte(snap.CatalogJSON), snap.Wire, snap.DestinationFingerprint)
		rows.Snapshot, rows.Turn.ConfigHash = snap, snap.ConfigHash
	}
	return rows
}

func quote(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func assertNoNeedle(t *testing.T, label string, out []byte, needles ...string) {
	t.Helper()
	lower := strings.ToLower(string(out))
	for _, needle := range needles {
		if strings.Contains(lower, strings.ToLower(needle)) {
			t.Errorf("%s holds the planted value %q:\n%s", label, needle, out)
		}
	}
}

func TestBuildEmitsNoPlantedValue(t *testing.T) {
	p := newPlantedValues()
	for _, withSnapshot := range []bool{true, false} {
		rows := plantedRows(t, p, withSnapshot)
		label := map[bool]string{true: "with snapshot", false: "without snapshot"}[withSnapshot]

		structural := Build(rows, Options{})
		assertNoNeedle(t, label+": structural trace", marshal(t, structural), append(p.needles(), ingestedMarker, untracedMarker, readMarker)...)

		// The app's view adds the two strings that the model received for the user message and
		// nothing else.
		user := Build(rows, Options{Content: UserMessage})
		if v := user.ModelView; v == nil || v.UserText != rows.Turn.ScreenedUserText || v.Environment != rows.Turn.Environment ||
			v.AssistantText != "" || v.Steps != nil {
			t.Fatalf("%s: user message view = %+v", label, user.ModelView)
		}
		user.ModelView = nil
		assertNoNeedle(t, label+": user message trace outside its model view", marshal(t, user), append(p.needles(), ingestedMarker, untracedMarker, readMarker)...)

		// With step content, the result of a tool that ingests page text, or of a step with no
		// trace, is withheld; a result that the trace clears is shown.
		full := marshal(t, Build(rows, Options{Content: StepContent}))
		assertNoNeedle(t, label+": step content trace", full, ingestedMarker, untracedMarker)
		if !strings.Contains(string(full), readMarker) || !strings.Contains(string(full), p.email) {
			t.Fatalf("%s: step content did not add the cleared result", label)
		}
	}
}
