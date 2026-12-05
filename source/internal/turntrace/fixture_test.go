package turntrace

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"accesslayer/internal/model"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

var update = flag.Bool("update", false, "rewrite the golden files under testdata")

// checkGolden compares got with testdata/name, or rewrites the file under -update.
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
		t.Fatalf("read golden (run go test ./internal/turntrace -update to create it): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s differs from the golden file; got:\n%s", name, got)
	}
}

func marshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(b, '\n')
}

// fakeTool is a catalog entry; only its name, description, params and spec matter here.
type fakeTool struct {
	name   string
	params string
	spec   turn.Spec
}

func (f fakeTool) Name() string            { return f.name }
func (f fakeTool) Description() string     { return "Test tool " + f.name + "." }
func (f fakeTool) Params() json.RawMessage { return json.RawMessage(f.params) }
func (f fakeTool) Spec() turn.Spec         { return f.spec }
func (f fakeTool) Exec(context.Context, model.Call) (turn.Result, error) {
	return turn.OK(nil), nil
}

const (
	balanceParams = `{"type":"object","properties":{"account":{"type":"string"},"asset":{"type":"string","enum":["ETH","USDC"]}},"required":["account"],"additionalProperties":false}`
	fetchParams   = `{"type":"object","properties":{"url":{"type":"string"}},"required":["url"],"additionalProperties":false}`
	draftParams   = `{"type":"object","properties":{"to":{"type":"string"},"amount":{"type":"string"},` +
		`"items":{"type":"array","items":{"type":"object","properties":{"to":{"type":"string"}},"additionalProperties":false},"maxItems":4},` +
		`"urgent":{"type":"boolean"},"count":{"type":"integer"},"chain":{"const":"sepolia"}},"required":["to","amount"],"additionalProperties":false}`
)

var testSpecs = map[string]turn.Spec{
	"get_balance":   {Reads: turn.ReadsPrivate, Egress: turn.EgressResolved},
	"fetch_page":    {Ingests: true, Egress: turn.EgressURL},
	"draft_payment": {Reads: turn.ReadsPrivate, Effect: turn.EffectDraft},
}

func testCatalog() turn.Catalog {
	return turn.Catalog{
		fakeTool{"get_balance", balanceParams, testSpecs["get_balance"]},
		fakeTool{"fetch_page", fetchParams, testSpecs["fetch_page"]},
		fakeTool{"draft_payment", draftParams, testSpecs["draft_payment"]},
	}
}

// testSnapshot is a snapshot of testCatalog whose key is its real hash.
func testSnapshot(t *testing.T) *store.ConfigSnapshot {
	t.Helper()
	b, err := testCatalog().Bytes()
	if err != nil {
		t.Fatal(err)
	}
	s := &store.ConfigSnapshot{SystemPrompt: "system prompt", CatalogJSON: string(b), Wire: "native", DestinationFingerprint: "fingerprint", ModelID: "test-model", CreatedAtMs: 1000}
	s.ConfigHash = turn.ConfigHashOf(s.SystemPrompt, b, s.Wire, s.DestinationFingerprint)
	return s
}

// traceJSON is the stored policy trace of a call to tool that gate decided.
func traceJSON(t *testing.T, tool, gate, rule string, policy *turn.PolicyInput) string {
	t.Helper()
	tr := turn.PolicyTrace{V: 1, Gate: gate, Rule: rule, Ran: gate == turn.GateTool, Policy: policy}
	if spec, ok := testSpecs[tool]; ok {
		tr.Known = true
		tr.Spec = &turn.SpecTrace{Reads: "nothing", Ingests: spec.Ingests, Egress: "none", Effect: "none", Spends: "none"}
		if spec.Reads == turn.ReadsPrivate {
			tr.Spec.Reads = "private"
		}
		if spec.Effect == turn.EffectDraft {
			tr.Spec.Effect = "draft"
		}
	}
	b, err := json.Marshal(tr)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func result(t *testing.T, r turn.Result) string {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func iptr(v int) *int       { return &v }
func i64ptr(v int64) *int64 { return &v }
func bptr(v bool) *bool     { return &v }

// goldenRows is one answered hosted turn: a balance read and a page fetch, a draft with
// invalid arguments, a draft the policy refused, and a reply. Its egress rows overlap and
// fall before and after the steps.
func goldenRows(t *testing.T) Rows {
	t.Helper()
	snap := testSnapshot(t)
	denied := &turn.PolicyInput{Fields: []turn.FieldTrace{}, FlagsBefore: turn.FlagsTrace{PageText: true, WebCall: true, PrivateRead: true},
		TurnKind: "user", Answer: "deny", Code: turn.CodePageTextInTurn}
	allowed := &turn.PolicyInput{Fields: []turn.FieldTrace{}, TurnKind: "user", Answer: "allow"}
	invalid := turn.InvalidArguments(&model.ArgsError{Path: "args.items[0].to", Detail: "not a string"})
	return Rows{
		Turn: store.TurnRecord{
			ID: "turn_golden", ConversationID: "conv_golden", TurnSeq: 3, State: store.TurnAnswered, ConfigHash: snap.ConfigHash,
			ScreenedUserText: "What is the balance of [MY_WALLET]?", Environment: "[Environment]\nchain: anvil",
			AssistantText: "Your balance is [AMT_1].", CreatedAtMs: 1000, UpdatedAtMs: 4000,
		},
		Diag: &store.TurnDiagnostics{
			TriggerKind: "user", PrivacyMode: "hosted_strict", ProfileName: "hosted_native", BuildRevision: "rev1", Stream: true,
			MaxModelSteps: 8, MaxToolCalls: 12, MaxCallsPerStep: 4, IngressMs: i64ptr(3), ScreenMs: i64ptr(5), ProbeCountEnd: iptr(0),
		},
		Snapshot: snap,
		Steps: []store.TurnStep{
			{N: 1, Kind: store.StepModel, Outcome: "call", PromptTokens: 900, OutputTokens: 40, StartedMs: 1010, EndedMs: 1500,
				Text: "Reading the balance and the page.", Calls: []store.StepCall{
					{ID: "call_1", Name: "get_balance", Args: json.RawMessage(`{"account":"[MY_WALLET]","asset":"ETH"}`)},
					{ID: "call_2", Name: "fetch_page", Args: json.RawMessage(`{"url":"[URL_1]"}`)},
				}},
			{N: 2, Kind: store.StepTool, Tool: "get_balance", CallID: "call_1", ArgsJSON: `{"account":"[MY_WALLET]","asset":"ETH"}`,
				ResultJSON: result(t, turn.OK(json.RawMessage(`{"balance":"[AMT_1]"}`))), Outcome: "ok", StartedMs: 1500, EndedMs: 1700},
			{N: 3, Kind: store.StepTool, Tool: "fetch_page", CallID: "call_2", ArgsJSON: `{"url":"[URL_1]"}`,
				ResultJSON: result(t, turn.OK(json.RawMessage(`{"text":"page words"}`))), Outcome: "ok", StartedMs: 1700, EndedMs: 2300},
			{N: 4, Kind: store.StepModel, Outcome: "call", PromptTokens: 1500, OutputTokens: 60, StartedMs: 2300, EndedMs: 2800,
				Calls: []store.StepCall{{ID: "call_3", Name: "draft_payment", Args: json.RawMessage(`{"to":"[CONTACT_1]","amount":"0.5 ETH","items":[{"to":5}],"chain":"sepolia","extra":1}`)}}},
			{N: 5, Kind: store.StepTool, Tool: "draft_payment", CallID: "call_3", ArgsJSON: `{"to":"[CONTACT_1]","amount":"0.5 ETH","items":[{"to":5}],"chain":"sepolia","extra":1}`,
				ResultJSON: result(t, invalid), Outcome: "error", Code: turn.CodeInvalidArguments, StartedMs: 2800, EndedMs: 2801},
			{N: 6, Kind: store.StepModel, Outcome: "call", PromptTokens: 1700, OutputTokens: 30, StartedMs: 2801, EndedMs: 3300,
				Calls: []store.StepCall{{ID: "call_4", Name: "draft_payment", Args: json.RawMessage(`{"to":"[CONTACT_1]","amount":"[AMT_2]","urgent":true,"count":2}`)}}},
			{N: 7, Kind: store.StepTool, Tool: "draft_payment", CallID: "call_4", ArgsJSON: `{"to":"[CONTACT_1]","amount":"[AMT_2]","urgent":true,"count":2}`,
				ResultJSON: result(t, turn.Denied(turn.CodePageTextInTurn, "Page text entered this turn.")), Outcome: "denied", Code: turn.CodePageTextInTurn,
				StartedMs: 3300, EndedMs: 3301},
			{N: 8, Kind: store.StepModel, Outcome: "reply", PromptTokens: 1800, OutputTokens: 20, StartedMs: 3500, EndedMs: 3900},
		},
		StepDiag: map[int]store.StepDiagnostics{
			1: {TTFTMs: i64ptr(120), RetryCount: iptr(0), FinishReason: "tool_calls", CacheReadTokens: iptr(512), RequestBytes: iptr(4000),
				RequestDigest: "d1", BudgetNotice: bptr(false)},
			2: {PolicyTraceJSON: traceJSON(t, "get_balance", turn.GateTool, "", allowed)},
			3: {PolicyTraceJSON: traceJSON(t, "fetch_page", turn.GateTool, "", allowed)},
			4: {TTFTMs: i64ptr(200), RetryCount: iptr(1), FinishReason: "tool_calls", RequestBytes: iptr(6000), PrefixReusedBytes: iptr(4000),
				RequestDigest: "d2", BudgetNotice: bptr(false)},
			5: {PolicyTraceJSON: traceJSON(t, "draft_payment", turn.GateSchema, turn.CodeInvalidArguments, nil)},
			6: {TTFTMs: i64ptr(90), RetryCount: iptr(0), FinishReason: "tool_calls", CacheReadTokens: iptr(0), RequestBytes: iptr(6500),
				PrefixReusedBytes: iptr(6000), RequestDigest: "d3", BudgetNotice: bptr(false)},
			7: {PolicyTraceJSON: traceJSON(t, "draft_payment", turn.GatePolicy, turn.CodePageTextInTurn, denied)},
			8: {TTFTMs: i64ptr(150), RetryCount: iptr(0), FinishReason: "stop", CacheReadTokens: iptr(2048), RequestBytes: iptr(7000),
				PrefixReusedBytes: iptr(6500), RequestDigest: "d4", BudgetNotice: bptr(false)},
		},
		Egress: []store.EgressAttempt{
			egressRow("e1", store.EgressPurposeDetect, store.EgressPartyLocal, 1002, 1008, `{}`),
			egressRow("e2", store.EgressPurposeModel, store.EgressPartyRemote, 1020, 1490, `{"messages":2,"tools":3,"rawAddresses":0,"rawHex64":0}`),
			egressRow("e3", store.EgressPurposeRPC, store.EgressPartyRemote, 1510, 1600, `{"methods":{"eth_getBalance":1}}`),
			egressRow("e4", store.EgressPurposeRPC, store.EgressPartyRemote, 1550, 1650, `{"methods":{"eth_call":1},"nameLookups":1}`),
			egressRow("e5", store.EgressPurposeFetch, store.EgressPartyRemote, 1710, 2200, `{}`),
			egressRow("e6", store.EgressPurposeDetect, store.EgressPartyLocal, 2150, 2250, `{}`),
			egressRow("e7", store.EgressPurposeModel, store.EgressPartyRemote, 2310, 2790, `{"messages":5,"tools":3,"rawAddresses":0,"rawHex64":1}`),
			{AttemptID: "e8", Purpose: store.EgressPurposeRPC, DestinationLabel: "rpc.test", StartedAtMs: 2900, Outcome: store.EgressOutcomeStarted,
				Scope: "turn_golden", Party: store.EgressPartyRemote},
			egressRow("e9", store.EgressPurposeModel, store.EgressPartyRemote, 3510, 3890, `{"messages":7,"tools":3,"rawAddresses":0,"rawHex64":0}`),
			egressRow("e10", store.EgressPurposeSim, store.EgressPartyRemote, 3950, 4100, `{"methods":{"eth_simulateV1":1}}`),
		},
		Mandates: []store.MandateKind{store.MandateAsked},
	}
}

func egressRow(id string, purpose store.EgressPurpose, party store.EgressParty, start, end int64, summary string) store.EgressAttempt {
	return store.EgressAttempt{
		AttemptID: id, Purpose: purpose, DestinationLabel: "dest.test", StartedAtMs: start, CompletedAtMs: &end,
		Outcome: store.EgressOutcomeOK, Scope: "turn_golden", Party: party, RequestBytes: 100, Summary: summary,
	}
}
