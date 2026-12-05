package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// recorderTables are the three tables of the flight recorder (migration 26).
var recorderTables = []string{"config_snapshots", "turn_diagnostics", "step_diagnostics"}

// recorderRows returns every column of every row of a recorder table as text.
func recorderRows(t *testing.T, st *store.Store, table string) [][]string {
	t.Helper()
	rows, err := store.ExecutionDB(st).QueryContext(t.Context(), "SELECT * FROM "+table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		row := make([]string, len(cols))
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			row[i] = fmt.Sprint(v)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// plantedValues are synthetic secrets and private values. The seed phrase is Anvil's default
// test mnemonic; the private key and the API key derive from fixed seeds at run time. word is
// a made-up lowercase word, as a contact label a model could write.
type plantedValues struct {
	seed, privateKey, apiKey, address, email, amount, amountWei, word string
}

func newPlantedValues() plantedValues {
	key := sha256.Sum256([]byte("flight recorder planted private key"))
	api := sha256.Sum256([]byte("flight recorder planted api key"))
	return plantedValues{
		seed:       "test test test test test test test test test test test junk",
		privateKey: "0x" + hex.EncodeToString(key[:]),
		apiKey:     "sk-planted-" + hex.EncodeToString(api[:12]),
		address:    "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",
		email:      "planted.canary@example.test",
		amount:     "7.654321",
		amountWei:  "7654321000000000000",
		word:       "zorbleflax",
	}
}

// needles are the forms a leak could take, each compared in lower case.
func (p plantedValues) needles() []string {
	return []string{p.seed, p.privateKey, p.privateKey[2:], p.apiKey, p.address, p.address[2:], p.email, p.amount, p.amountWei, p.word}
}

// args is a JSON object that holds every planted value.
func (p plantedValues) args() json.RawMessage {
	b, _ := json.Marshal(map[string]any{"account": p.address, "assets": []string{p.seed}, "key": p.privateKey, "api": p.apiKey, "email": p.email, "amount": p.amount, p.word: p.word})
	return b
}

// plantedRPC is the fake balance RPC, except that the account holds the planted amount.
func plantedRPC(t *testing.T, p plantedValues) *httptest.Server {
	t.Helper()
	inner, _ := newFakeBalanceRPC(t, core.Anvil)
	wei, ok := new(big.Int).SetString(p.amountWei, 10)
	if !ok {
		t.Fatal("bad planted amount")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     json.RawMessage
			Method string
		}
		_ = json.Unmarshal(body, &req)
		if req.Method == "eth_getBalance" {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": fmt.Sprintf("0x%x", wei)})
			return
		}
		resp, err := http.Post(inner.URL, "application/json", bytes.NewReader(body))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newPlantedHarness is a hosted model, so the mode hides exact amounts, on a fake Anvil RPC
// whose configuration holds planted values: the RPC URL holds the API key and the labels
// hold the email. A search URL adds the search tool; it is an origin, so it holds no value.
func newPlantedHarness(t *testing.T, p plantedValues) *testHarness {
	t.Helper()
	ctx := t.Context()
	h := newTestHarness(t)
	h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{"Alice": vault.KindPerson}}
	if err := h.store.UpsertModelConnection(ctx, store.ModelConnection{
		ID: "model", Label: "Hosted " + p.email, Adapter: "openai", Preset: "llama-server",
		SafeOrigin: "http://127.0.0.1:8080", BaseURL: "http://127.0.0.1:8080/v1", ForwardsRemote: true,
		ModelID: "qwen", AuthKind: store.AuthNone, CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	rpcURL := plantedRPC(t, p).URL + "/v2/" + p.apiKey
	ref := "00000000000000000000000000000001"
	raw := secrets.New([]byte(rpcURL))
	if err := h.secrets.Put(ctx, ref, raw); err != nil {
		t.Fatal(err)
	}
	raw.Zero()
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: "rpc", Label: "RPC " + p.email, ChainID: core.Anvil, SafeOrigin: rpcURL, SecretRef: ref, CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	reported := uint64(core.Anvil)
	if err := h.store.SetWalletState(ctx, store.WalletState{
		Source: store.WalletSourceBridge, Address: core.Address{0x12, 0x34}, ReportedChainID: &reported, UpdatedAtMs: 100,
	}); err != nil {
		t.Fatal(err)
	}
	setSearchURL(t, h, "http://127.0.0.1:18080")
	return h
}

// TestFlightRecorderHoldsNoPlantedValue runs real turns through the app with a scripted model.
// It plants secrets and private values in the user text, in the tool names and arguments the
// model writes, in the provider's finish string, in a tool result and in the configuration
// that builds the catalog. No column of the three recorder tables holds any of them, in any
// letter case (spec 4.8).
func TestFlightRecorderHoldsNoPlantedValue(t *testing.T) {
	p := newPlantedValues()
	h := newPlantedHarness(t, p)
	var balance json.RawMessage
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Finish: p.seed, Calls: []model.Call{
				{Name: p.apiKey, Args: p.args()},
				{Name: chainBalanceTool, Args: p.args()},
				{Name: chainBalanceTool, Args: json.RawMessage(`{"account":"[MY_WALLET]","assets":["ETH"]}`)},
				{Name: p.email, Args: p.args()},
				{Name: p.privateKey, Args: json.RawMessage(`{}`)},
				{Name: p.word, Args: p.args()},
			}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			for _, m := range req.History {
				if m.Role == model.RoleTool && bytes.Contains(m.Result, []byte(`"ok"`)) {
					balance = m.Result
				}
			}
			return model.Outcome{Text: "Done.", Finish: p.privateKey}, nil
		},
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Text: "Noted.", Finish: p.apiKey}, nil
		},
	}}
	conv := newConversation(t, h)
	first := sendAndWait(t, h, conv, "Send "+p.amount+" ETH to "+p.address+" and tell "+p.email, "planted-1")
	second := sendAndWait(t, h, conv, "Also "+p.amount+" ETH, write to "+p.email, "planted-2")
	if first.State != "answered" || second.State != "answered" {
		t.Fatalf("turns ended %+v and %+v", first, second)
	}
	if d, err := h.store.GetTurnDiagnostics(t.Context(), first.TurnID); err != nil || d.PrivacyMode != "hosted_strict" {
		t.Fatalf("turn diagnostics = %+v, %v; want the hosted mode", d, err)
	}
	// A secret in the user text blocks the send before any row is written.
	for _, text := range []string{"my seed is " + p.seed, "key " + p.privateKey} {
		if _, err := h.api.SendChat(t.Context(), SendChatRequest{ConversationID: conv, Text: text}); err == nil {
			t.Fatalf("SendChat(%q) was not blocked", text)
		}
	}

	// The planted values reached the writers' inputs: the stored model view holds them, and the
	// balance read ran with the planted amount, which the hosted mode hides from the model.
	var stepTools string
	for _, turnRow := range turnsOf(t, h.store, conv) {
		steps, err := h.store.ListTurnSteps(t.Context(), turnRow.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range steps {
			stepTools += st.Tool + " " + st.ArgsJSON + "\n"
		}
	}
	if !strings.Contains(stepTools, p.apiKey) || !strings.Contains(stepTools, p.seed) || !strings.Contains(stepTools, p.word) || balance == nil || bytes.Contains(balance, []byte(p.amount)) {
		t.Fatalf("the planted values did not reach the turn: steps %q, balance %s", stepTools, balance)
	}

	counts := map[string]int{}
	for _, table := range recorderTables {
		for _, row := range recorderRows(t, h.store, table) {
			counts[table]++
			for _, col := range row {
				low := strings.ToLower(col)
				for _, needle := range p.needles() {
					if strings.Contains(low, strings.ToLower(needle)) {
						t.Errorf("%s holds the planted value %q in %q", table, needle, col)
					}
				}
			}
		}
	}
	// Two model steps and six tool steps, then one model step.
	if counts["config_snapshots"] != 1 || counts["turn_diagnostics"] != 2 || counts["step_diagnostics"] != 9 {
		t.Fatalf("recorder rows = %v", counts)
	}
	rows, err := h.store.ListStepDiagnostics(t.Context(), first.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	if rows[1].FinishReason != model.FinishOther || rows[8].FinishReason != model.FinishOther {
		t.Fatalf("finish classes = %q, %q", rows[1].FinishReason, rows[8].FinishReason)
	}
}

// runningTurn returns the turn that holds conv's slot. A model step calls it while its turn
// holds the slot.
func runningTurn(h *testHarness, conv string) *activeTurn {
	h.api.turnsMu.Lock()
	defer h.api.turnsMu.Unlock()
	return h.api.activeTurns[conv]
}

// waitTurnEnd waits until the turn's goroutine has returned, so the writes it makes after
// chat.done are done.
func waitTurnEnd(t *testing.T, turn *activeTurn) {
	t.Helper()
	if turn == nil {
		t.Fatal("no running turn was captured")
	}
	select {
	case <-turn.done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the turn to end")
	}
}

// recorderTurn runs one scripted turn with a tool call on a local model and returns how it
// ended, its turn row and its steps, once the turn has ended.
func recorderTurn(t *testing.T, h *testHarness) (ChatDoneNotice, store.TurnRecord, []store.TurnStep) {
	t.Helper()
	conv := newConversation(t, h)
	var running *activeTurn
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			running = runningTurn(h, conv)
			return model.Outcome{Finish: "tool_calls", Calls: []model.Call{
				{Name: chainBalanceTool, Args: json.RawMessage(`{"account":"[MY_WALLET]"}`)},
				{Name: "no_such_tool", Args: json.RawMessage(`{}`)},
			}}, nil
		},
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Text: "You hold 1 ETH.", Finish: "stop"}, nil
		},
	}}
	done := sendAndWait(t, h, conv, "whats my balance", "recorder-1")
	waitTurnEnd(t, running)
	turns := turnsOf(t, h.store, conv)
	if len(turns) != 1 {
		t.Fatalf("turns = %+v", turns)
	}
	steps, err := h.store.ListTurnSteps(t.Context(), turns[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	return done, turns[0], steps
}

func newRecorderHarness(t *testing.T) *testHarness {
	t.Helper()
	h := newTestHarness(t)
	rpcSrv, _ := newFakeBalanceRPC(t, core.Anvil)
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, rpcSrv.URL)
	return h
}

// A diagnostics insert that fails leaves the turn as it would be without the recorder: the
// same state, text and steps (spec 4.7 rule 3).
func TestFailingDiagnosticsLeaveTheTurnUnchanged(t *testing.T) {
	normal := newRecorderHarness(t)
	failing := newRecorderHarness(t)
	for _, table := range recorderTables {
		if _, err := store.ExecutionDB(failing.store).ExecContext(t.Context(),
			`CREATE TRIGGER fail_`+table+` BEFORE INSERT ON `+table+` BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
			t.Fatal(err)
		}
	}
	doneA, turnA, stepsA := recorderTurn(t, normal)
	doneB, turnB, stepsB := recorderTurn(t, failing)

	if doneA.State != "answered" || doneA.Text != "You hold 1 ETH." {
		t.Fatalf("turn = %+v", doneA)
	}
	doneA.ConversationID, doneA.TurnID, doneA.MessageID = "", "", 0
	doneB.ConversationID, doneB.TurnID, doneB.MessageID = "", "", 0
	if doneA != doneB {
		t.Fatalf("chat.done differs:\n%+v\n%+v", doneA, doneB)
	}
	if turnA.State != turnB.State || turnA.AssistantText != turnB.AssistantText || turnA.AssistantStatus != turnB.AssistantStatus ||
		turnA.OutcomeCode != turnB.OutcomeCode || turnA.ModelCalls != turnB.ModelCalls || turnA.Tainted != turnB.Tainted || turnA.ConfigHash != turnB.ConfigHash {
		t.Fatalf("turn rows differ:\n%+v\n%+v", turnA, turnB)
	}
	if len(stepsA) != 4 || !reflect.DeepEqual(stepsA, stepsB) {
		t.Fatalf("steps differ:\n%+v\n%+v", stepsA, stepsB)
	}
	for _, table := range recorderTables {
		if n := tableRows(t, failing.store, table); n != 0 {
			t.Fatalf("failing %s holds %d rows", table, n)
		}
		if n := tableRows(t, normal.store, table); n == 0 {
			t.Fatalf("normal %s holds no rows", table)
		}
	}
	if _, err := failing.store.GetTurnDiagnostics(t.Context(), turnB.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("failing turn diagnostics: %v", err)
	}
}

// The recorder stores what shaped the turn, and its snapshot is the real input of the turn's
// config hash.
func TestFlightRecorderRecordsTheTurn(t *testing.T) {
	ctx := t.Context()
	h := newRecorderHarness(t)
	done, row, steps := recorderTurn(t, h)
	if done.State != "answered" {
		t.Fatalf("turn = %+v", done)
	}
	d, err := h.store.GetTurnDiagnostics(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	profile := model.LocalNative()
	zero := int64(0)
	probes := 0
	want := store.TurnDiagnostics{
		TriggerKind: "user", PrivacyMode: "local_standard", ProfileName: profile.Name, BuildRevision: buildRevision(),
		MaxModelSteps: profile.Budgets.MaxModelSteps, MaxToolCalls: profile.Budgets.MaxToolCalls, MaxCallsPerStep: profile.MaxCallsPerStep,
		IngressMs: &zero, ScreenMs: &zero, ProbeCountEnd: &probes,
	}
	if !reflect.DeepEqual(d, want) {
		t.Fatalf("turn diagnostics = %+v\nwant %+v", d, want)
	}

	snap, err := h.store.GetConfigSnapshot(ctx, row.ConfigHash)
	if err != nil {
		t.Fatal(err)
	}
	verified := func(s store.ConfigSnapshot) bool {
		return turn.ConfigHashOf(s.SystemPrompt, []byte(s.CatalogJSON), s.Wire, s.DestinationFingerprint) == s.ConfigHash
	}
	if !verified(snap) || snap.SystemPrompt != turn.SystemPrompt() || snap.ModelID != "qwen" || snap.Wire != string(profile.Wire) {
		t.Fatalf("snapshot %+v does not verify against its key", snap)
	}
	for name, tamper := range map[string]func(*store.ConfigSnapshot){
		"system prompt": func(s *store.ConfigSnapshot) { s.SystemPrompt += " " },
		"catalog":       func(s *store.ConfigSnapshot) { s.CatalogJSON = "[]" },
		"wire":          func(s *store.ConfigSnapshot) { s.Wire = string(model.WireJSONFallback) },
		"fingerprint":   func(s *store.ConfigSnapshot) { s.DestinationFingerprint = "x" },
	} {
		s := snap
		tamper(&s)
		if verified(s) {
			t.Errorf("a snapshot with another %s still verifies", name)
		}
	}

	rows, err := h.store.ListStepDiagnostics(ctx, row.ID)
	if err != nil || len(rows) != len(steps) {
		t.Fatalf("step diagnostics = %+v, %v", rows, err)
	}
	m1, m2 := rows[1], rows[4]
	if m1.FinishReason != model.FinishToolCalls || m1.RequestBytes == nil || len(m1.RequestDigest) != 64 || m1.PrefixReusedBytes != nil ||
		m1.BudgetNotice == nil || *m1.BudgetNotice || m1.TTFTMs != nil || m1.RetryCount != nil || m1.CacheReadTokens != nil {
		t.Fatalf("first model step = %+v", m1)
	}
	if m2.FinishReason != model.FinishStop || m2.PrefixReusedBytes == nil || *m2.PrefixReusedBytes != *m1.RequestBytes || m2.PrefixBreakIndex != nil {
		t.Fatalf("second model step = %+v", m2)
	}
	var ran, unknown turn.PolicyTrace
	if err := json.Unmarshal([]byte(rows[2].PolicyTraceJSON), &ran); err != nil || ran.Gate != turn.GateTool || !ran.Ran || ran.Policy == nil {
		t.Fatalf("tool step trace = %s, %v", rows[2].PolicyTraceJSON, err)
	}
	if err := json.Unmarshal([]byte(rows[3].PolicyTraceJSON), &unknown); err != nil || unknown.Gate != turn.GateGuard || unknown.Rule != turn.CodeUnknownTool || unknown.Known {
		t.Fatalf("unknown tool trace = %s, %v", rows[3].PolicyTraceJSON, err)
	}
	if slices.ContainsFunc([]string{rows[2].PolicyTraceJSON, rows[3].PolicyTraceJSON}, func(s string) bool {
		return strings.Contains(s, chainBalanceTool) || strings.Contains(s, "no_such_tool")
	}) {
		t.Fatal("a trace holds a tool name")
	}

	// Deleting the conversation leaves no snapshot behind.
	if _, err := h.api.DeleteConversation(ctx, DeleteConversationRequest{ConversationID: row.ConversationID}); err != nil {
		t.Fatal(err)
	}
	for _, table := range recorderTables {
		if n := tableRows(t, h.store, table); n != 0 {
			t.Fatalf("%s holds %d rows after the delete", table, n)
		}
	}

	// probe_count_end is the conversation's counter after the turn, probes of the turn included.
	conv := newConversation(t, h)
	var running *activeTurn
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			running = runningTurn(h, conv)
			for range 2 {
				if _, err := h.store.ChargeProbe(ctx, conv, 5); err != nil {
					return model.Outcome{}, err
				}
			}
			return model.Outcome{Text: "OK."}, nil
		},
	}}
	probed := sendAndWait(t, h, conv, "hi", "recorder-probe")
	waitTurnEnd(t, running)
	if d, err := h.store.GetTurnDiagnostics(ctx, probed.TurnID); err != nil || d.ProbeCountEnd == nil || *d.ProbeCountEnd != 2 {
		t.Fatalf("probe_count_end = %+v, %v", d.ProbeCountEnd, err)
	}
}

// The turn reads the probe counter before its slot frees and writes probe_count_end only
// after it posts chat.done, so the write never holds back the page's next message and a probe
// charged once the page sees chat.done is not counted.
func TestProbeCountEndIsWrittenAfterChatDone(t *testing.T) {
	ctx := t.Context()
	h := newRecorderHarness(t)
	page := newPageNotifier(t, h)
	conv := newConversation(t, h)
	var running *activeTurn
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			running = runningTurn(h, conv)
			_, err := h.store.ChargeProbe(ctx, conv, 5)
			return model.Outcome{Text: "OK."}, err
		},
	}}
	sent, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: conv, Text: "hi", RequestID: "probe-order"})
	if err != nil {
		t.Fatal(err)
	}
	page.next(t, func() {
		if d, err := h.store.GetTurnDiagnostics(ctx, sent.TurnID); err != nil || d.ProbeCountEnd != nil {
			t.Errorf("probe_count_end was written before chat.done was posted (%v)", err)
		}
		if _, err := h.store.ChargeProbe(ctx, conv, 5); err != nil {
			t.Error(err)
		}
	})
	waitTurnEnd(t, running)
	if d, err := h.store.GetTurnDiagnostics(ctx, sent.TurnID); err != nil || d.ProbeCountEnd == nil || *d.ProbeCountEnd != 1 {
		t.Fatalf("turn diagnostics = %+v, %v; want probe_count_end 1", d, err)
	}
}
