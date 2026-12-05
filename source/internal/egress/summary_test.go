package egress

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/core"
)

// Canaries planted in request bodies. None of them may reach a stored summary.
const (
	canarySeed    = "abandon ability able about above absent absorb abstract absurd abuse access accident"
	canaryAddress = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	canaryAPIKey  = "sk-canary-0123456789abcdefCANARY"
	canaryURL     = "https://wallet.example/private?token=canarytoken&account=7"
	canaryHash    = "0x" + "ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12"
)

var canaries = []string{canarySeed, "abandon", canaryAddress, strings.ToLower(canaryAddress[2:]), canaryAPIKey, "sk-canary", canaryURL, "canarytoken", "?", canaryHash, "ab12cd34"}

// summaryKeys are the only object keys a summary may hold: its field names, the JSON-RPC
// method names, "other" and the handle kinds.
func summaryKeys() map[string]bool {
	keys := map[string]bool{
		"methods": true, "unparsed": true, "messages": true, "tools": true, "handles": true,
		"rawAddresses": true, "rawHex64": true, "queryBytes": true, "nameLookups": true, otherMethod: true, myWalletHandle: true,
	}
	maps.Copy(keys, rpcMethodNames)
	maps.Copy(keys, handleKinds)
	return keys
}

// checkContentFree fails unless summary is a JSON object whose keys come from the fixed
// lists and whose values are numbers, booleans or such objects, and holds no canary.
func checkContentFree(t *testing.T, summary string) {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(summary), &doc); err != nil {
		t.Fatalf("summary %q is not a JSON object: %v", summary, err)
	}
	keys := summaryKeys()
	var walk func(map[string]any)
	walk = func(obj map[string]any) {
		for k, v := range obj {
			if !keys[k] {
				t.Errorf("summary key %q is not a fixed name: %s", k, summary)
			}
			switch val := v.(type) {
			case float64, bool:
			case map[string]any:
				walk(val)
			default:
				t.Errorf("summary value %v of %q is not a count or flag: %s", v, k, summary)
			}
		}
	}
	walk(doc)
	for _, c := range canaries {
		if strings.Contains(summary, c) {
			t.Errorf("summary holds canary %q: %s", c, summary)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func parsed(t *testing.T, summary string) RequestSummary {
	t.Helper()
	s, err := ParseSummary(summary)
	if err != nil {
		t.Fatalf("ParseSummary(%q): %v", summary, err)
	}
	return s
}

func TestRPCSummaryCountsMethodsOfSingleAndBatchRequests(t *testing.T) {
	remote, _ := url.Parse("https://rpc.example/v3/" + canaryAPIKey)
	local, _ := url.Parse("http://127.0.0.1:8545")
	batch := mustJSON(t, []map[string]any{
		{"jsonrpc": "2.0", "id": 1, "method": "eth_call", "params": []any{map[string]any{"to": canaryAddress, "data": "0x70a08231"}, "latest"}},
		{"jsonrpc": "2.0", "id": 2, "method": "eth_call", "params": []any{}},
		{"jsonrpc": "2.0", "id": 3, "method": "eth_getBalance", "params": []any{canaryAddress, "latest"}},
		{"jsonrpc": "2.0", "id": 4, "method": "eth_" + strings.ReplaceAll(canarySeed, " ", "_")},
		{"jsonrpc": "2.0", "id": 5, "method": 7},
		{"jsonrpc": "2.0", "id": 6},
	})
	for _, tc := range []struct {
		name     string
		purpose  Purpose
		target   *url.URL
		body     []byte
		methods  map[string]int
		unparsed int
	}{
		{"single", PurposeRPC, remote, []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + canaryHash + `"]}`), map[string]int{"eth_sendRawTransaction": 1}, 0},
		{"batch", PurposeSim, local, batch, map[string]int{"eth_call": 2, "eth_getBalance": 1, otherMethod: 1}, 2},
		{"broadcast", PurposeBroadcast, remote, []byte(` [{"method":"eth_sendRawTransaction","params":["0x02f8"]}]`), map[string]int{"eth_sendRawTransaction": 1}, 0},
		{"not json", PurposeRPC, remote, []byte(canarySeed + " " + canaryAddress), nil, 1},
		{"empty", PurposeRPC, remote, nil, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			summary := summarizeRequest(tc.purpose, tc.target, tc.body)
			checkContentFree(t, summary)
			s := parsed(t, summary)
			if !maps.Equal(s.Methods, tc.methods) || s.Unparsed != tc.unparsed {
				t.Fatalf("summary = %s, want methods %v unparsed %d", summary, tc.methods, tc.unparsed)
			}
			if s.RawAddresses != nil || s.RawHex64 != nil || s.Handles != nil {
				t.Fatalf("an RPC summary carries model counts: %s", summary)
			}
		})
	}
}

func modelBody(t *testing.T, user string, tools int) []byte {
	t.Helper()
	req := map[string]any{
		"model": "hosted-model",
		"messages": []map[string]any{
			{"role": "system", "content": "You are a wallet assistant."},
			{"role": "user", "content": user},
			{"role": "tool", "content": `{"balances":["~3.48 ETH"],"account":"[MY_WALLET]","to":"[EXT_ADDR_12]"}`},
		},
	}
	var list []any
	for i := range tools {
		list = append(list, map[string]any{"type": "function", "function": map[string]any{
			"name": fmt.Sprintf("tool_%d", i), "parameters": map[string]any{"enum": []string{"[ADDR_1]"}},
		}})
	}
	if tools > 0 {
		req["tools"] = list
	}
	return mustJSON(t, req)
}

func TestModelSummaryCountsHandlesAndRawHexTripwire(t *testing.T) {
	hosted, _ := url.Parse("https://api.example/v1/chat/completions")
	// An amount reference counts like any other handle.
	clean := summarizeRequest(PurposeModel, hosted, modelBody(t, "Send [AMT_5] USDC to [ADDR_1] and [CONTACT_3] ([NAME_1]), see [URL_2], [TX_4]. Not a handle: [ADDR_X] [FOO_1] [ADDR_0] [AMT_0].", 2))
	checkContentFree(t, clean)
	s := parsed(t, clean)
	wantHandles := map[string]int{"ADDR": 3, "AMT": 1, "CONTACT": 1, "NAME": 1, "URL": 1, "TX": 1, "MY_WALLET": 1, "EXT_ADDR": 1}
	if s.Messages != 3 || s.Tools != 2 || !maps.Equal(s.Handles, wantHandles) || s.Unparsed != 0 {
		t.Fatalf("summary = %s, want handles %v", clean, wantHandles)
	}
	if s.RawAddresses == nil || *s.RawAddresses != 0 || s.RawHex64 == nil || *s.RawHex64 != 0 {
		t.Fatalf("a clean model request must report zero raw counts, got %s", clean)
	}

	// A raw address, a JSON-escaped address, a hash and a bare 64-hex key trip the counts.
	// Longer hex runs (calldata) and a 40-hex string without 0x do not count as addresses.
	// The second address is written with JSON escapes for "0x", so it is found only after
	// the body is decoded.
	escaped := `\u0030\u0078` + canaryAddress[2:]
	leaky := modelBody(t, "pay "+canaryAddress+" ("+canaryHash+") key "+strings.Repeat("c", 64)+" data 0x"+strings.Repeat("d", 72)+" plain "+strings.Repeat("e", 40), 0)
	leaky = []byte(strings.Replace(string(leaky), "You are a wallet assistant.", "Also "+escaped+".", 1))
	tripped := summarizeRequest(PurposeModel, hosted, leaky)
	checkContentFree(t, tripped)
	s = parsed(t, tripped)
	if *s.RawAddresses != 2 || *s.RawHex64 != 2 || s.Tools != 0 {
		t.Fatalf("tripwire summary = %s, want 2 raw addresses and 2 raw 64-hex strings", tripped)
	}

	// A body that is not JSON is scanned as text and marked unparsed.
	text := summarizeRequest(PurposeModel, hosted, []byte("[ADDR_1] "+canaryAddress+" "+canarySeed))
	checkContentFree(t, text)
	if s = parsed(t, text); s.Unparsed != 1 || *s.RawAddresses != 1 || s.Handles["ADDR"] != 1 {
		t.Fatalf("unparsed model summary = %s", text)
	}

	// A GET of the models list has no body: nothing is unparsed and nothing is counted.
	if got := summarizeRequest(PurposeModel, hosted, nil); got != `{"rawAddresses":0,"rawHex64":0}` {
		t.Fatalf("bodiless model summary = %s", got)
	}

	// F8: Pinned public registry contracts registered via SetPublicAddresses do not inflate
	// RawAddresses while private raw addresses still trip the counter.
	const publicContract = "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238"
	SetPublicAddresses([]string{publicContract})
	t.Cleanup(func() { SetPublicAddresses(nil) })
	pubOnly := summarizeRequest(PurposeModel, hosted, modelBody(t, "Token "+publicContract+" on Sepolia.", 0))
	if s = parsed(t, pubOnly); s.RawAddresses == nil || *s.RawAddresses != 0 {
		t.Fatalf("public registry contract counted as raw address: %s", pubOnly)
	}
	mixed := summarizeRequest(PurposeModel, hosted, modelBody(t, "Token "+publicContract+" to "+canaryAddress, 0))
	if s = parsed(t, mixed); s.RawAddresses == nil || *s.RawAddresses != 1 {
		t.Fatalf("mixed public+private rawAddresses = %s, want 1", mixed)
	}
}

func TestSearchFetchAndDetectSummariesHoldNoContent(t *testing.T) {
	q := url.Values{"q": {canarySeed + " " + canaryAddress}, "format": {"json"}}
	search, _ := url.Parse("https://search.example/search?" + q.Encode())
	summary := summarizeRequest(PurposeSearch, search, nil)
	checkContentFree(t, summary)
	if s := parsed(t, summary); s.QueryBytes != len(canarySeed+" "+canaryAddress) || s.Methods != nil {
		t.Fatalf("search summary = %s", summary)
	}
	fetch, _ := url.Parse(canaryURL)
	if summary = summarizeRequest(PurposeFetch, fetch, nil); summary != "{}" {
		t.Fatalf("fetch summary = %s, want {}", summary)
	}
	detector, _ := url.Parse("http://127.0.0.1:4711/v1/detect")
	summary = summarizeRequest(PurposeDetect, detector, mustJSON(t, map[string]any{"text": canarySeed + " " + canaryAPIKey}))
	if summary != "{}" {
		t.Fatalf("detect summary = %s", summary)
	}
}

func FuzzSummaryIsContentFree(f *testing.F) {
	f.Add("model", []byte(`{"messages":[{"content":"[ADDR_1] `+canaryAddress+`"}],"tools":[{}]}`))
	f.Add("rpc", []byte(`[{"method":"eth_call"},{"method":"`+canaryAPIKey+`"}]`))
	f.Add("sim", []byte(`{"method":"anvil_reset","params":[{"forking":{"jsonRpcUrl":"`+canaryURL+`"}}]}`))
	f.Add("search", []byte(canarySeed))
	f.Fuzz(func(t *testing.T, purpose string, body []byte) {
		target, _ := url.Parse("https://dest.example/path?q=" + url.QueryEscape(string(body)))
		summary := summarizeRequest(Purpose(purpose), target, body)
		var doc map[string]any
		if err := json.Unmarshal([]byte(summary), &doc); err != nil {
			t.Fatalf("summary %q is not JSON", summary)
		}
		keys := summaryKeys()
		var walk func(map[string]any)
		walk = func(obj map[string]any) {
			for k, v := range obj {
				if !keys[k] {
					t.Fatalf("summary key %q is not a fixed name", k)
				}
				switch val := v.(type) {
				case float64, bool:
				case map[string]any:
					walk(val)
				default:
					t.Fatalf("summary value %v is not a count or flag", v)
				}
			}
		}
		walk(doc)
	})
}

// TestPartyIsDecidedFromTheDestination covers the class stored with each row: a literal
// loopback destination is local and every other destination is remote.
func TestPartyIsDecidedFromTheDestination(t *testing.T) {
	for raw, want := range map[string]Party{
		"http://127.0.0.1:8080/v1":       PartyLocal,
		"http://[::1]:8545":              PartyLocal,
		"http://127.0.0.2:8545":          PartyLocal,
		"https://api.example/v1":         PartyRemote,
		"http://localhost:8080/v1":       PartyRemote,
		"https://10.0.0.1/rpc":           PartyRemote,
		"http://[::ffff:127.0.0.1]:8545": PartyLocal,
	} {
		target, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := partyOf(target); got != want {
			t.Errorf("partyOf(%s) = %q, want %q", raw, got, want)
		}
	}
	if got := partyOf(nil); got != PartyRemote {
		t.Errorf("partyOf(nil) = %q, want remote", got)
	}
	// The forwarding mark makes a loopback destination forwarding and leaves a remote one remote.
	for raw, want := range map[string]Party{
		"http://127.0.0.1:8080/v1": PartyForwarding,
		"http://[::1]:8545":        PartyForwarding,
		"https://api.example/v1":   PartyRemote,
		"http://localhost:8080/v1": PartyRemote,
	} {
		target, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := partyOfMarked(target, true); got != want {
			t.Errorf("partyOfMarked(%s, true) = %q, want %q", raw, got, want)
		}
	}
}

func TestSummaryMergeAddsCounts(t *testing.T) {
	a := parsed(t, `{"methods":{"eth_call":2},"rawAddresses":0,"messages":3,"handles":{"ADDR":1}}`)
	b := parsed(t, `{"methods":{"eth_call":1,"other":1},"rawAddresses":2,"rawHex64":1,"handles":{"ADDR":2,"TX":1},"queryBytes":4,"unparsed":1,"tools":2}`)
	a.Merge(b)
	a.Merge(RequestSummary{})
	if !maps.Equal(a.Methods, map[string]int{"eth_call": 3, "other": 1}) || *a.RawAddresses != 2 || *a.RawHex64 != 1 ||
		!maps.Equal(a.Handles, map[string]int{"ADDR": 3, "TX": 1}) || a.Messages != 3 || a.Tools != 2 || a.QueryBytes != 4 || a.Unparsed != 1 {
		t.Fatalf("merged = %+v", a)
	}
	if empty, err := ParseSummary(""); err != nil || empty.Methods != nil {
		t.Fatalf("empty summary = %+v, %v", empty, err)
	}
}

// recordingJournal keeps every begun attempt.
type recordingJournal struct {
	mu   sync.Mutex
	recs []AttemptRecord
}

func (j *recordingJournal) BeginEgressAttempt(_ context.Context, rec AttemptRecord) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.recs = append(j.recs, rec)
	return nil
}

func (j *recordingJournal) FinishEgressAttempt(context.Context, string, Outcome, int64) error {
	return nil
}

func (j *recordingJournal) last(t *testing.T) AttemptRecord {
	t.Helper()
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.recs) == 0 {
		t.Fatal("no attempt was begun")
	}
	return j.recs[len(j.recs)-1]
}

// TestEveryEndpointBeginsItsRowWithScopeAndSummary sends one request through each kind of
// endpoint and checks the begun row: the scope of the context, the body length and a
// summary without any planted canary.
func TestEveryEndpointBeginsItsRowWithScopeAndSummary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1","results":[],"choices":[]}`))
	}))
	defer srv.Close()
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("page"))
	}))
	defer tlsSrv.Close()

	journal := &recordingJournal{}
	ctx := core.WithScope(context.Background(), "turn_scope1")
	// Every test server is on loopback, so every row is local.
	check := func(name string, wantBytes int64) RequestSummary {
		t.Helper()
		rec := journal.last(t)
		if rec.Scope != "turn_scope1" || rec.RequestBytes != wantBytes || rec.Party != PartyLocal {
			t.Fatalf("%s row: scope %q, bytes %d, party %q, want turn_scope1, %d and local", name, rec.Scope, rec.RequestBytes, rec.Party, wantBytes)
		}
		checkContentFree(t, rec.Summary)
		return parsed(t, rec.Summary)
	}

	model, err := NewModelEndpoint(ModelEndpointConfig{
		BaseURL: srv.URL + "/v1", Journal: journal, BearerToken: []byte(canaryAPIKey),
		AllowedRoutes: []Route{{Method: http.MethodPost, Path: "/chat/completions"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer model.Close()
	body := modelBody(t, "send to "+canaryAddress+" "+canarySeed+" with key "+canaryAPIKey+" from "+canaryURL, 1)
	if _, err := model.Do(ctx, http.MethodPost, "/chat/completions", body, "application/json"); err != nil {
		t.Fatal(err)
	}
	if s := check("model", int64(len(body))); s.Messages != 3 || *s.RawAddresses != 1 {
		t.Fatalf("model summary = %+v", s)
	}

	rpc, err := NewRPCEndpointWithPurpose(RPCEndpointConfig{RawURL: srv.URL + "/" + canaryAPIKey, Journal: journal}, PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	defer rpc.Close()
	call := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["` + canaryAddress + `","latest"]}`)
	if _, err := rpc.PostJSON(ctx, call); err != nil {
		t.Fatal(err)
	}
	if s := check("sim", int64(len(call))); !maps.Equal(s.Methods, map[string]int{"eth_getBalance": 1}) {
		t.Fatalf("sim summary = %+v", s)
	}

	search, err := NewSearchEndpoint(SearchEndpointConfig{BaseURL: srv.URL, Journal: journal})
	if err != nil {
		t.Fatal(err)
	}
	defer search.Close()
	query := canarySeed + " " + canaryAPIKey
	if _, err := search.SearchJSON(ctx, query); err != nil {
		t.Fatal(err)
	}
	if s := check("search", 0); s.QueryBytes != len(query) {
		t.Fatalf("search summary = %+v", s)
	}

	opts := defaultTransportOptions()
	opts.allowLoopbackForTLSTests = true
	opts.tlsConfig = tlsSrv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	opts.tlsConfig.MinVersion = tls.VersionTLS12
	fetch, err := newFetchEndpointWithOpts(FetchEndpointConfig{Journal: journal}, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer fetch.Close()
	if _, err := fetch.Get(ctx, tlsSrv.URL+"/private?token=canarytoken&account=7"); err != nil {
		t.Fatal(err)
	}
	if s := check("fetch", 0); s.QueryBytes != 0 || s.Methods != nil {
		t.Fatalf("fetch summary = %+v", s)
	}

	// Outside a scope the row has none.
	if _, err := rpc.PostJSON(context.Background(), call); err != nil {
		t.Fatal(err)
	}
	if rec := journal.last(t); rec.Scope != "" {
		t.Fatalf("unscoped request filed under %q", rec.Scope)
	}
	purposes := []string{}
	for _, rec := range journal.recs {
		purposes = append(purposes, string(rec.Purpose))
	}
	if !slices.Equal(purposes, []string{"model", "sim", "search", "fetch", "sim"}) {
		t.Fatalf("purposes = %v", purposes)
	}
}

// An RPC request that carries an ENS name the user typed counts as a name lookup, so the
// record can say the provider received a name. The count holds no part of the name, and
// a request of another purpose or without the mark counts none.
func TestRPCSummaryCountsNameLookups(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x"}`))
	}))
	defer srv.Close()
	journal := &recordingJournal{}
	call := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0xeEeEEEeE14D718C2B47D9923Deab1335E144EeEe","data":"0x9061b923` + strings.Repeat("00", 64) + `05616c69636503657468"},"latest"]}`)
	for _, tc := range []struct {
		name    string
		purpose Purpose
		mark    bool
		want    int
	}{
		{"marked rpc read", PurposeRPC, true, 1},
		{"unmarked rpc read", PurposeRPC, false, 0},
		{"marked simulation read", PurposeSim, true, 0},
	} {
		ep, err := NewRPCEndpointWithPurpose(RPCEndpointConfig{RawURL: srv.URL, Journal: journal}, tc.purpose)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		if tc.mark {
			ctx = WithNameLookup(ctx)
		}
		if _, err := ep.PostJSON(ctx, call); err != nil {
			t.Fatal(err)
		}
		ep.Close()
		rec := journal.last(t)
		checkContentFree(t, rec.Summary)
		if strings.Contains(rec.Summary, "alice") || strings.Contains(rec.Summary, "616c696365") {
			t.Fatalf("%s: the summary holds the name: %s", tc.name, rec.Summary)
		}
		if s := parsed(t, rec.Summary); s.NameLookups != tc.want {
			t.Fatalf("%s: summary %s, want %d name lookups", tc.name, rec.Summary, tc.want)
		}
	}
	var merged RequestSummary
	merged.Merge(RequestSummary{NameLookups: 2})
	merged.Merge(RequestSummary{NameLookups: 1})
	if merged.NameLookups != 3 {
		t.Fatalf("merged name lookups = %d, want 3", merged.NameLookups)
	}
}
