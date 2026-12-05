package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

// A key that a keyed RPC URL carries in its path. Only the Keychain holds it.
const rpcKeyCanary = "rpckeycanary0123456789abcdef"

// egressScopes returns the purpose and scope of every egress row, in start order.
func egressScopes(t *testing.T, st *store.Store) [][2]string {
	t.Helper()
	rows, err := store.ExecutionDB(st).QueryContext(context.Background(),
		`SELECT purpose, COALESCE(scope, '') FROM egress_attempts ORDER BY started_at_ms, rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var row [2]string
		if err := rows.Scan(&row[0], &row[1]); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	return out
}

func partyOf(t *testing.T, rec ActionRecord, purpose string) PartyRecord {
	t.Helper()
	var found []PartyRecord
	for _, p := range rec.ReachedExternal {
		if p.Purpose == purpose {
			found = append(found, p)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d %s parties in %+v", len(found), purpose, rec.ReachedExternal)
	}
	return found[0]
}

func errCode(err error) string {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Code
	}
	return ""
}

// fixtureNode is a loopback Anvil-like RPC node that answers the reads of a balance turn
// and of opening a chain runtime.
func fixtureNode(t *testing.T) *httptest.Server {
	t.Helper()
	header := loadRPCFixtureJSON(t, "anvil-amsterdam-block.json")
	word := func(v int64) string {
		return "0x" + strings.Repeat("0", 64-len(big.NewInt(v).Text(16))) + big.NewInt(v).Text(16)
	}
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     uint64
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var result any
		switch req.Method {
		case "eth_chainId":
			result = "0x7a69"
		case "eth_getBlockByNumber":
			result = header
		case "eth_getCode":
			result = "0x6080"
		case "eth_call":
			var call struct{ Data string }
			_ = json.Unmarshal(req.Params[0], &call)
			if strings.HasPrefix(call.Data, "0x313ce567") {
				result = word(6)
			} else {
				result = word(250_120_000)
			}
		default:
			result = "0x0"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(node.Close)
	return node
}

// activateFixtureRPC saves an active Anvil profile whose Keychain URL carries a key in its path.
func activateFixtureRPC(t *testing.T, h *testHarness, node *httptest.Server) store.RPCProfile {
	t.Helper()
	return activateRPCURL(t, h, node.URL, node.URL+"/v3/"+rpcKeyCanary)
}

// activateRPCURL saves an active Anvil profile with a safe origin and a Keychain URL.
func activateRPCURL(t *testing.T, h *testHarness, origin, keychainURL string) store.RPCProfile {
	t.Helper()
	ctx := t.Context()
	rp := store.RPCProfile{ID: "record-anvil", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: origin, SecretRef: "00000000000000000000000000000001", CreatedAtMs: 100, UpdatedAtMs: 100}
	url := secrets.New([]byte(keychainURL))
	defer url.Zero()
	if err := h.secrets.Put(ctx, rp.SecretRef, url); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, rp, true); err != nil {
		t.Fatal(err)
	}
	return rp
}

// balanceTurn runs "What is my USDC balance?" against a scripted loopback model that
// calls the balance tool, and a loopback RPC whose URL carries a key in its path. Before
// the turn it tests the model connection, as the settings screen does.
func balanceTurn(t *testing.T) (*testHarness, ChatDoneNotice) {
	t.Helper()
	ctx := t.Context()
	h := newTestHarness(t)
	activateFixtureRPC(t, h, fixtureNode(t))
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: core.Address{0x32}.Checksum()}); err != nil {
		t.Fatal(err)
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"data":[{"id":"fixture"}]}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var got struct {
			Tools    []json.RawMessage
			Messages []struct{ Role, Content string }
		}
		if err := json.Unmarshal(raw, &got); err != nil || len(got.Messages) == 0 {
			t.Errorf("model request: %v", err)
			return
		}
		msg := map[string]any{"content": "Your USDC balance is shown above."}
		finish := "stop"
		if last := got.Messages[len(got.Messages)-1]; len(got.Tools) > 0 && last.Role == "user" && strings.HasPrefix(last.Content, "What is my USDC balance?") {
			msg["content"] = ""
			msg["tool_calls"] = []any{map[string]any{"id": "c", "type": "function", "function": map[string]string{
				"name": chainBalanceTool, "arguments": `{"account":"[MY_WALLET]","assets":["USDC"]}`,
			}}}
			finish = "tool_calls"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": finish, "message": msg}}})
	}))
	t.Cleanup(provider.Close)
	// The settings screen's connection test: a request outside any unit of work.
	if _, err := h.api.ProbeModelDraft(ctx, ModelDraftRequest{Preset: "llama-server", BaseURL: provider.URL + "/v1", ModelID: "fixture"}); err != nil {
		t.Fatalf("ProbeModelDraft: %v", err)
	}
	if err := h.store.UpsertModelConnection(ctx, store.ModelConnection{
		ID: "scripted", Label: "Scripted", Adapter: "openai", Preset: "custom", ModelID: "fixture",
		SafeOrigin: provider.URL, BaseURL: provider.URL + "/v1", AuthKind: store.AuthNone,
	}, true); err != nil {
		t.Fatal(err)
	}
	done := sendAndWait(t, h, newConversation(t, h), "What is my USDC balance?", "balance")
	if done.State != "answered" {
		t.Fatalf("balance turn = %+v", done)
	}
	return h, done
}

func TestTurnEgressIsFiledUnderTheTurnAndSettingsProbesUnderNone(t *testing.T) {
	h, done := balanceTurn(t)
	rows := egressScopes(t, h.store)
	if len(rows) < 3 || rows[0] != [2]string{"model", ""} {
		t.Fatalf("egress rows = %v, want the unscoped connection test first", rows)
	}
	purposes := map[string]int{}
	for _, row := range rows[1:] {
		if row[1] != done.TurnID {
			t.Fatalf("a request of the turn is filed under %q, want %s: %v", row[1], done.TurnID, rows)
		}
		purposes[row[0]]++
	}
	turnRow := turnsOf(t, h.store, done.ConversationID)[0]
	if purposes["model"] != turnRow.ModelCalls || purposes["model"] != 2 || purposes["rpc"] == 0 {
		t.Fatalf("turn requests by purpose = %v, model calls %d", purposes, turnRow.ModelCalls)
	}
}

func TestActionRecordOfATurnWithAReadTool(t *testing.T) {
	h, done := balanceTurn(t)
	rec, err := h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: done.TurnID})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := h.store.ListTurnSteps(t.Context(), done.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	turn := rec.Proposed.Turn
	if turn == nil || turn.State != "answered" || len(turn.Steps) != len(stored) || turn.ConversationID != done.ConversationID {
		t.Fatalf("proposed = %+v", rec.Proposed)
	}
	var tool *TurnStepRecord
	for i, st := range stored {
		if got := turn.Steps[i]; got.N != st.N || got.Kind != string(st.Kind) || got.Tool != st.Tool || got.ArgsJSON != st.ArgsJSON || got.Code != st.Code || got.Outcome != st.Outcome {
			t.Fatalf("step %d = %+v, stored %+v", i, got, st)
		}
		if st.Tool == chainBalanceTool {
			tool = &turn.Steps[i]
		}
	}
	if tool == nil || tool.ArgsJSON != `{"account":"[MY_WALLET]","assets":["USDC"]}` {
		t.Fatalf("balance tool step = %+v", tool)
	}
	if len(rec.Public) != 0 {
		t.Fatalf("a read turn made something public: %+v", rec.Public)
	}

	model := partyOf(t, rec, "model")
	if model.Class != partyLocal || model.Attempts != 2 || model.Outcomes["ok"] != 2 || model.RequestBytes == 0 ||
		model.Summary.Messages == 0 || model.Summary.Tools == 0 || model.Summary.Handles["MY_WALLET"] == 0 ||
		model.Summary.RawAddresses == nil || *model.Summary.RawAddresses != 0 || model.Sees != partySentences["model"][partyLocal] {
		t.Fatalf("model party = %+v", model)
	}
	rpc := partyOf(t, rec, "rpc")
	if rpc.Class != partyLocal || rpc.Summary.Methods["eth_call"] == 0 || rpc.Summary.Methods["eth_chainId"] == 0 ||
		rpc.Summary.Methods["other"] != 0 || rpc.Sees != partySentences["rpc"][partyLocal] || rpc.FirstAtMs == 0 || rpc.LastAtMs < rpc.FirstAtMs {
		t.Fatalf("rpc party = %+v", rpc)
	}
	for _, line := range []string{storedTurnText, storedStepsText, storedEgressText, storedPlainText} {
		if !slices.Contains(rec.StoredLocally, line) {
			t.Errorf("stored locally lacks %q: %q", line, rec.StoredLocally)
		}
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), rpcKeyCanary) || strings.Contains(string(raw), "/v3/") {
		t.Fatalf("the record holds the RPC key from the Keychain: %s", raw)
	}

	// Reading the record changes nothing and gives the same record again.
	again, err := h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: done.TurnID})
	if err != nil {
		t.Fatal(err)
	}
	if rawAgain, _ := json.Marshal(again); string(rawAgain) != string(raw) {
		t.Fatalf("two reads differ:\n%s\n%s", raw, rawAgain)
	}
}

// TestTripwireCountsARawAddressSentToAModel sends a raw address to a model endpoint on
// purpose. The record counts it and never holds it.
func TestTripwireCountsARawAddressSentToAModel(t *testing.T) {
	h := newTestHarness(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer srv.Close()
	ep, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{
		BaseURL: srv.URL + "/v1", Journal: h.api.journal,
		AllowedRoutes: []egress.Route{{Method: http.MethodPost, Path: "/chat/completions"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	raw := core.Address{0x5a, 0xae, 0xb6}.Checksum()
	ctx := core.WithScope(t.Context(), "turn_tripwire")
	for _, content := range []string{"Send 1 ETH to [ADDR_1].", "Send 1 ETH to " + raw + "."} {
		body, _ := json.Marshal(map[string]any{"messages": []any{map[string]string{"role": "user", "content": content}}})
		if _, err := ep.Do(ctx, http.MethodPost, "/chat/completions", body, "application/json"); err != nil {
			t.Fatal(err)
		}
	}
	rec, err := h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_tripwire"})
	if err != nil {
		t.Fatal(err)
	}
	model := partyOf(t, rec, "model")
	if model.Attempts != 2 || model.Summary.RawAddresses == nil || *model.Summary.RawAddresses != 1 || model.Summary.Handles["ADDR"] != 1 {
		t.Fatalf("model party = %+v", model)
	}
	if rec.Proposed.Turn != nil || !slices.Equal(rec.StoredLocally, []string{storedEgressText, storedPlainText}) {
		t.Fatalf("record of egress only = %+v", rec)
	}
	out, _ := json.Marshal(rec)
	if strings.Contains(strings.ToLower(string(out)), strings.ToLower(raw[2:])) {
		t.Fatalf("the record holds the raw address: %s", out)
	}
}

func TestGetActionRecordRefusesBadAndUnknownScopes(t *testing.T) {
	h := newTestHarness(t)
	for scope, code := range map[string]string{"": "invalid_params", "turn x": "invalid_params", strings.Repeat("t", 65): "invalid_params", "turn_unknown": "not_found"} {
		if _, err := h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: scope}); errCode(err) != code {
			t.Errorf("GetActionRecord(%q) = %v, want %s", scope, err, code)
		}
	}
	if _, err := New(Dependencies{}).GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_x"}); err == nil {
		t.Fatal("a record was read without a store")
	}
}

func TestPartySentencesFollowPurposeAndStoredClass(t *testing.T) {
	for _, tc := range []struct {
		purpose string
		party   store.EgressParty
		summary string
	}{
		{"model", store.EgressPartyRemote, `{"messages":2,"rawAddresses":0}`},
		{"model", store.EgressPartyLocal, `{"messages":2}`},
		{"model", store.EgressPartyForwarding, `{"messages":2}`},
		{"detect", store.EgressPartyLocal, `{}`},
		{"rpc", store.EgressPartyRemote, `{"methods":{"eth_call":1}}`},
		{"rpc", store.EgressPartyLocal, `{"methods":{"eth_call":1}}`},
		{"sim", store.EgressPartyLocal, `{"methods":{"anvil_reset":1}}`},
		{"sim", store.EgressPartyRemote, `{"methods":{"eth_getBalance":1}}`},
		{"broadcast", store.EgressPartyRemote, `{"methods":{"eth_sendRawTransaction":1}}`},
		{"broadcast", store.EgressPartyLocal, `{"methods":{"eth_sendRawTransaction":1}}`},
		{"search", store.EgressPartyRemote, `{"queryBytes":12}`},
		{"search", store.EgressPartyLocal, `{"queryBytes":12}`},
		{"fetch", store.EgressPartyRemote, `{}`},
	} {
		p := partyRecord(store.EgressGroup{Purpose: store.EgressPurpose(tc.purpose), Party: tc.party, DestinationLabel: "d", Attempts: 1, Summaries: []string{tc.summary}})
		if p.Class != string(tc.party) || p.Sees == "" || p.Sees == partyUnknownText || p.Sees != partySentences[tc.purpose][p.Class] {
			t.Errorf("%s %s: class %s, sees %q", tc.purpose, tc.party, p.Class, p.Sees)
		}
		if tc.party == store.EgressPartyRemote && !strings.HasSuffix(p.Sees, userAgentText) {
			t.Errorf("%s remote sentence does not name the User-Agent", tc.purpose)
		}
	}
	// A remote detector, a row without a stored class and a forwarding row of any purpose
	// but the model have no sentence of their own.
	for _, g := range []store.EgressGroup{
		{Purpose: "detect", Party: store.EgressPartyRemote},
		{Purpose: "model", Party: ""},
		{Purpose: "rpc", Party: store.EgressPartyForwarding},
	} {
		if p := partyRecord(g); p.Sees != partyUnknownText {
			t.Errorf("%s %q: sentence %q", g.Purpose, g.Party, p.Sees)
		}
	}
	if p := partyRecord(store.EgressGroup{Purpose: "model", Party: ""}); p.Class != partyUnknown {
		t.Errorf("a row without a stored class is %q", p.Class)
	}
	// A simulation that ran on the RPC provider sent it the unsigned transaction.
	simV1 := partyRecord(store.EgressGroup{Purpose: "sim", Party: store.EgressPartyRemote, Summaries: []string{`{"methods":{"eth_simulateV1":1}}`}})
	if !strings.Contains(simV1.Sees, simulateV1Text) {
		t.Errorf("eth_simulateV1 sentence = %q", simV1.Sees)
	}
	if p := partyRecord(store.EgressGroup{Purpose: "sim", Party: store.EgressPartyRemote, Summaries: []string{`{"methods":{"eth_getBalance":1}}`}}); strings.Contains(p.Sees, simulateV1Text) {
		t.Errorf("a relayed read names eth_simulateV1: %q", p.Sees)
	}
}

// Each model party class is filed as the connection is marked, and its sentence says what
// that class now receives: amount references for a hosted or forwarding model, and exact
// amounts for a local one.
func TestModelRecordNamesWhatEachPartyClassReceives(t *testing.T) {
	forwarding := string(store.EgressPartyForwarding)
	for _, tc := range []struct {
		class  string
		hosted bool
		wire   string
	}{
		{forwarding, true, "[AMT_"},
		{partyLocal, false, "0.0137 ETH"},
	} {
		t.Run(tc.class, func(t *testing.T) {
			f := newAmountFixture(t, tc.hosted)
			done := sendAndWait(t, f.h, f.conv, "Send 0.0137 ETH to "+typedPayee+" on Sepolia.", "party")
			if reqs := f.llama.requests(); len(reqs) == 0 || !strings.Contains(reqs[0], tc.wire) {
				t.Fatalf("model request lacks %q: %v", tc.wire, reqs)
			}
			rec, err := f.h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: done.TurnID})
			if err != nil {
				t.Fatal(err)
			}
			model := partyOf(t, rec, "model")
			if model.Class != tc.class || model.Sees == partyUnknownText || model.Sees != partySentences["model"][tc.class] {
				t.Fatalf("model party = %+v", model)
			}
			// The summary counts the amount references that the request carried.
			if refs := len(typedAmtRe.FindAllString(f.llama.requests()[0], -1)); model.Summary.Handles["AMT"] != refs {
				t.Fatalf("summary counts %d amount handles, the request carried %d", model.Summary.Handles["AMT"], refs)
			}
		})
	}
	remote := partyRecord(store.EgressGroup{Purpose: "model", Party: store.EgressPartyRemote, Attempts: 1, Summaries: []string{`{"messages":2}`}})
	if remote.Class != partyRemote || remote.Sees != partySentences["model"][partyRemote] {
		t.Fatalf("remote model party = %+v", remote)
	}
	for class, want := range map[string][]string{
		partyRemote: {"amount references", "no balance digits", "saved contact labels", "older conversation"},
		forwarding:  {"amount references", "no balance digits", "left this Mac", "older conversation"},
		partyLocal:  {"exact"},
	} {
		sees := partySentences["model"][class]
		for _, w := range want {
			if !strings.Contains(sees, w) {
				t.Errorf("%s sentence lacks %q: %q", class, w, sees)
			}
		}
		if class != partyLocal && strings.Contains(sees, "exactly") {
			t.Errorf("%s sentence says amounts are sent exactly: %q", class, sees)
		}
		if class == partyLocal && strings.Contains(sees, "same request as a hosted") {
			t.Errorf("local sentence claims the hosted request: %q", sees)
		}
	}
	if !strings.Contains(storedVaultText(2), "amounts") {
		t.Errorf("stored vault text leaves out amounts: %q", storedVaultText(2))
	}
}

// TestActionRecordOfAConfirmedPaymentListsWhatItStores covers the execution rows of a
// payment that was approved but not yet sent: nothing is public yet.
func TestActionRecordOfAConfirmedPaymentListsWhatItStores(t *testing.T) {
	h := newTestHarness(t)
	risk := [32]byte{0xfe, 0xed}
	if _, err := store.ExecutionDB(h.store).ExecContext(t.Context(), `
		INSERT INTO reviews (id, snapshot) VALUES ('rev-pay', x'7b7d');
		INSERT INTO records (id, review_id, snapshot) VALUES ('turn_payment', 'rev-pay', x'7b7d');
		INSERT INTO confirmations (review_id, risk_hash, confirmed_at_ms) VALUES ('rev-pay', ?, 4242);`, risk[:]); err != nil {
		t.Fatal(err)
	}
	rec, err := h.api.GetActionRecord(t.Context(), GetActionRecordRequest{Scope: "turn_payment"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Public) != 0 || !slices.Contains(rec.StoredLocally, storedPaymentText) || slices.Contains(rec.StoredLocally, storedNoteText) {
		t.Fatalf("record = %+v", rec)
	}
}
