package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/chain/query"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/store"
)

// setSearchURL saves the search origin and keeps the rest of the execution config.
func setSearchURL(t *testing.T, h *testHarness, searchURL string) {
	t.Helper()
	cfg, err := h.api.executionStore.GetExecutionConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cfg.SearchURL = searchURL
	if err := h.api.executionStore.SetExecutionConfig(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
}

func TestConfiguredTurnCatalogDoesNotDependOnRequestWording(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: "read-profile", Label: "Anvil", ChainID: core.Anvil,
		SafeOrigin: "http://127.0.0.1:8545", SecretRef: "00000000000000000000000000000001",
	}, true); err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)
	var previous []byte
	for i, input := range []string{"Hi", "Show my ETH balance", "How recent is my activity?"} {
		coord, text, err := h.api.screenUserTurn(ctx, conv, i+1, input, nil, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		scope := toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, i+1), screened: text, seq: i + 1}
		cat, err := scope.catalog(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"chain_get_balance", "chain_get_activity", "chain_explain_tx"} {
			if _, ok := cat.Lookup(name); !ok {
				t.Fatalf("configured tool %s missing for %q", name, input)
			}
		}
		got, err := cat.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		if previous != nil && !bytes.Equal(got, previous) {
			t.Fatalf("catalog changed for %q", input)
		}
		previous = got
	}
}

// The query screen runs first in the search tool, before its configuration, dialog or request.
func TestWebSearchCallRejectsOpaqueAliasAndProtectedValue(t *testing.T) {
	scope := toolScope{protected: []string{"paper-order-4521"}}
	for _, input := range []string{
		`{"query":"gas estimate [WALLET_ALIAS_3]"}`,
		`{"query":"gas estimate paper-order-4521"}`,
	} {
		var denied deniedError
		if _, err := scope.searchWeb(t.Context(), json.RawMessage(input)); !errors.As(err, &denied) || denied.code != "query_holds_private_value" {
			t.Fatalf("protected query %s = %v, want the query_holds_private_value denial", input, err)
		}
	}
}

type harnessWebPrompter struct {
	*mockPrompter
	fetchTarget chan string
}

func (p harnessWebPrompter) Confirm(ctx context.Context, req ConfirmRequest) (bool, error) {
	if req.Title == "Read website?" {
		p.fetchTarget <- req.Detail
		return false, nil
	}
	return p.mockPrompter.Confirm(ctx, req)
}

func TestSearchResultMakesOnlyItsExactFetchEligible(t *testing.T) {
	const resultURL = "https://docs.example.com/payments-guide"
	if got := searchThenDeclineFetch(t, resultURL); got != "Send a request to "+resultURL {
		t.Fatalf("incorrect native disclosure: %q", got)
	}
}

// A search result that links to an http page is offered like any other, and reading it asks
// the user to send the https URL.
func TestSearchResultHTTPLinkIsReadOverHTTPS(t *testing.T) {
	got := searchThenDeclineFetch(t, "http://docs.example.com/payments-guide")
	if want := "Send a request to https://docs.example.com/payments-guide"; got != want {
		t.Fatalf("native disclosure = %q, want %q", got, want)
	}
}

// searchThenDeclineFetch runs a turn in which the model searches, gets one result that links to
// resultURL, and asks to read it, and the user declines. It returns the native confirmation's detail.
func searchThenDeclineFetch(t *testing.T, resultURL string) string {
	t.Helper()
	ctx := t.Context()
	h := newTestHarness(t)
	const snippetURL = "https://example.net/related-guide"
	search := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("q") != "Ethereum transaction fees" {
			t.Errorf("unexpected public search: %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]string{{
			"title": "Transaction fees", "url": resultURL, "content": "Related materials at " + snippetURL,
		}}})
	}))
	defer search.Close()
	setSearchURL(t, h, search.URL)
	prompter := harnessWebPrompter{h.prompter, make(chan string, 1)}
	h.api.prompter = prompter

	var calls int
	handle := regexp.MustCompile(`\[EXT_URL_[1-9][0-9]*\]`)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var got struct {
			Tools    []struct{ Function struct{ Name string } }
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(req.Body).Decode(&got); err != nil {
			t.Error(err)
			return
		}
		name, args, text := "", "", ""
		calls++
		var offered []string
		for _, tool := range got.Tools {
			offered = append(offered, tool.Function.Name)
		}
		// The card tools read and change only local synthetic card data, so they are offered
		// without a network or a wallet (defi_tools.go). A web result in the turn does not
		// remove them: the simulation still asks in a native dialog.
		wantOffered := []string{"cards_list", "cards_totals", "cards_import", "cards_simulate", saveContactTool, webSearchTool, protocolLookupTool, webOpenLinkTool, webFetchTool, webReadTool, memoryRecallTool, memorySaveTool, memoryNoteTool, readDocumentTool, askUserTool}
		if !slices.Equal(offered, wantOffered) {
			t.Errorf("step %d offered %v, want %v", calls, offered, wantOffered)
		}
		switch calls {
		case 1:
			name, args = webSearchTool, `{"query":"Ethereum transaction fees"}`
		case 2:
			last := got.Messages[len(got.Messages)-1]
			var result struct {
				Status string
				Data   json.RawMessage
			}
			var search struct {
				Page    string
				Results []struct{ URL, Snippet string }
			}
			content := last.Content
			if err := json.Unmarshal([]byte(content), &result); err != nil || result.Status != "ok" ||
				json.Unmarshal(result.Data, &search) != nil || search.Page != "[PAGE_1]" || len(search.Results) != 1 ||
				!handle.MatchString(search.Results[0].URL) || !handle.MatchString(search.Results[0].Snippet) ||
				strings.Contains(content, resultURL) || strings.Contains(content, snippetURL) {
				t.Errorf("search results were not separately screened: role=%q content=%q", last.Role, last.Content)
				return
			}
			a, _ := json.Marshal(map[string]string{"url": search.Results[0].URL})
			name, args = webFetchTool, string(a)
		case 3:
			if !strings.Contains(got.Messages[len(got.Messages)-1].Content, `"status":"declined"`) {
				t.Error("declined native request was not reported")
			}
			text = "The page was not read because you declined."
		default:
			t.Errorf("unexpected model call %d", calls)
		}
		msg := map[string]any{"content": text}
		finish := "stop"
		if name != "" {
			msg["tool_calls"] = []any{map[string]any{"id": "c", "type": "function", "function": map[string]string{"name": name, "arguments": args}}}
			finish = "tool_calls"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": finish, "message": msg}}})
	}))
	defer provider.Close()
	if err := h.store.UpsertModelConnection(ctx, store.ModelConnection{
		ID: "native", Label: "Native", Adapter: "openai", Preset: "custom", ModelID: "fixture",
		SafeOrigin: provider.URL, BaseURL: provider.URL + "/v1", AuthKind: store.AuthNone,
	}, true); err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)
	done := sendAndWait(t, h, conv, "What are current Ethereum transaction fees?", "research")
	turns := turnsOf(t, h.store, conv)
	if done.State != "answered" || calls != 3 || len(turns) != 1 || !turns[0].Tainted {
		t.Fatalf("expected read-only search and declined fetch, got %+v and %d model calls", done, calls)
	}
	select {
	case got := <-prompter.fetchTarget:
		return got
	default:
		t.Fatal("the selected search URL received no native confirmation")
		return ""
	}
}

// A link that the user types as http is read over https: the native confirmation names the
// https URL, and that is the URL the fetcher sends once the user approves.
func TestTypedHTTPLinkIsReadOverHTTPS(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	prompter := harnessWebPrompter{h.prompter, make(chan string, 1)}
	h.api.prompter = prompter

	var calls int
	handle := regexp.MustCompile(`\[URL_[1-9][0-9]*\]`)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var got struct {
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(req.Body).Decode(&got); err != nil {
			t.Error(err)
			return
		}
		calls++
		last := got.Messages[len(got.Messages)-1].Content
		msg := map[string]any{}
		finish := "stop"
		switch calls {
		case 1:
			ref := handle.FindString(last)
			if ref == "" || strings.Contains(last, "docs.example.com") {
				t.Errorf("the typed link reached the model unscreened: %q", last)
			}
			a, _ := json.Marshal(map[string]string{"url": ref})
			msg["tool_calls"] = []any{map[string]any{"id": "c", "type": "function", "function": map[string]string{"name": webFetchTool, "arguments": string(a)}}}
			finish = "tool_calls"
		case 2:
			if !strings.Contains(last, `"status":"declined"`) {
				t.Errorf("declined native request was not reported: %q", last)
			}
			msg["content"] = "The page was not read because you declined."
		default:
			t.Errorf("unexpected model call %d", calls)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": finish, "message": msg}}})
	}))
	defer provider.Close()
	if err := h.store.UpsertModelConnection(ctx, store.ModelConnection{
		ID: "native", Label: "Native", Adapter: "openai", Preset: "custom", ModelID: "fixture",
		SafeOrigin: provider.URL, BaseURL: provider.URL + "/v1", AuthKind: store.AuthNone,
	}, true); err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)
	done := sendAndWait(t, h, conv, "Read http://docs.example.com/guide and summarize it.", "typed-http")
	if done.State != "answered" || calls != 2 {
		t.Fatalf("expected a declined fetch, got %+v and %d model calls", done, calls)
	}
	select {
	case got := <-prompter.fetchTarget:
		if want := "Send a request to https://docs.example.com/guide"; got != want {
			t.Fatalf("native disclosure = %q, want %q", got, want)
		}
	default:
		t.Fatal("the typed link received no native confirmation")
	}
}

func TestActivityToolOnlyReturnsTotalsForCoveredConfirmedTransfers(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	coord, text, err := h.api.screenUserTurn(ctx, newConversation(t, h), 1, "How much USDC did I send yesterday?", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	scope := toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: text, seq: 1}
	req := query.Request{Kind: query.KindActivity, Asset: "USDC", OutgoingOnly: true}
	result := query.Result{Transactions: []query.Transaction{
		{Hash: fmt.Sprintf("0x%x", sha256.Sum256([]byte("first"))), Asset: "USDC", Status: "confirmed; contract call", Units: core.UnitsFromUint64(10_500_000), Decimals: 6},
		{Hash: fmt.Sprintf("0x%x", sha256.Sum256([]byte("second"))), Asset: "USDC", Status: "confirmed; contract call", Units: core.UnitsFromUint64(2_020_000), Decimals: 6},
		{Hash: fmt.Sprintf("0x%x", sha256.Sum256([]byte("third"))), Asset: "USDC", Status: "reverted; contract call", Units: core.UnitsFromUint64(5_000_000), Decimals: 6},
	}}
	got, err := scope.screenChainResult(ctx, req, result)
	if err != nil || !bytes.Contains(got, []byte(`"total_base_units":{"USDC":"12520000"}`)) {
		t.Fatalf("covered activity: %s (%v)", got, err)
	}
	result.Incomplete = true
	got, err = scope.screenChainResult(ctx, req, result)
	if err != nil || bytes.Contains(got, []byte("total_base_units")) || !bytes.Contains(got, []byte(`"incomplete":true`)) {
		t.Fatalf("partial activity: %s (%v)", got, err)
	}
}

func TestChainResultNamesAssetsNotDeployed(t *testing.T) {
	for _, hosted := range []bool{true, false} {
		ctx := t.Context()
		h := newTestHarness(t)
		coord, text, err := h.api.screenUserTurn(ctx, newConversation(t, h), 1, "Show all my balances", nil, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		scope := toolScope{api: h.api, privacy: coord, out: newResultBuilder(testMode(hosted), coord, 1), screened: text, seq: 1}
		result := query.Result{
			Balances:    []query.Balance{{Asset: "ETH", Units: core.UnitsFromUint64(2_000_000_000_000_000_000), Decimals: 18}},
			NotDeployed: []string{"USDC", "TST"},
		}
		got, err := scope.screenChainResult(ctx, query.Request{Kind: query.KindBalance}, result)
		if err != nil || !strings.Contains(string(got), `"assets_not_deployed":["USDC","TST"]`) {
			t.Errorf("hosted %v: %s, %v", hosted, got, err)
		}
		result.NotDeployed = nil
		if got, _ := scope.screenChainResult(ctx, query.Request{Kind: query.KindBalance}, result); strings.Contains(string(got), "assets_not_deployed") {
			t.Errorf("hosted %v: a read with every asset deployed named some: %s", hosted, got)
		}
	}
}

func TestDeclinedSearchLeavesTurnUntainted(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	searchCalls := 0
	search := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		searchCalls++
		http.Error(w, "unexpected search", http.StatusBadRequest)
	}))
	defer search.Close()
	setSearchURL(t, h, search.URL)
	h.prompter.confirmAllow = false
	modelCalls := 0
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		modelCalls++
		w.Header().Set("Content-Type", "application/json")
		if modelCalls == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"tool_calls":[{"id":"c","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"Ethereum transaction fees\"}"}}]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"You declined the search."}}]}`))
	}))
	defer provider.Close()
	if err := h.store.UpsertModelConnection(ctx, store.ModelConnection{
		ID: "native", Label: "Native", Adapter: "openai", Preset: "custom", ModelID: "fixture",
		SafeOrigin: provider.URL, BaseURL: provider.URL + "/v1", AuthKind: store.AuthNone,
	}, true); err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)
	done := sendAndWait(t, h, conv, "What are Ethereum transaction fees right now?", "declined")
	turns := turnsOf(t, h.store, conv)
	if done.State != "answered" || searchCalls != 0 || modelCalls != 2 || len(turns) != 1 || turns[0].Tainted {
		t.Fatalf("declined search yielded %+v, %d search calls, %d model calls, turns %+v", done, searchCalls, modelCalls, turns)
	}
}
