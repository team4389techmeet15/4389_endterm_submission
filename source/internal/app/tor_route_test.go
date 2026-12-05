package app

import (
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// TestEgressSitesUseTorRoute scans internal/app: every egress site takes its
// Tor address from torSOCKS, so none may read the saved address itself. Only
// tor_route.go and the old Execution panel's view and setter in payments.go
// may name it.
func TestEgressSitesUseTorRoute(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"tor_route.go": true, "payments.go": true}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || allowed[name] {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "TorSOCKSAddr" {
				t.Errorf("%s reads the saved Tor address; take it from torSOCKS", fset.Position(sel.Pos()))
			}
			return true
		})
	}
}

func setTorMode(t *testing.T, h *testHarness, mode store.ServiceMode, addr string) {
	t.Helper()
	if err := h.store.SetTorMode(t.Context(), mode, addr, 1); err != nil {
		t.Fatal(err)
	}
}

func torStatus(state, addr string) HostSnapshot {
	return HostSnapshot{Services: map[ServiceName]HostServiceStatus{ServiceTor: {Service: ServiceTor, State: state, Addr: addr}}}
}

func requireCode(t *testing.T, what string, err error, code string) {
	t.Helper()
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != code {
		t.Errorf("%s = %v, want code %s", what, err, code)
	}
}

// TestBundledTorStartingBlocksEgress: with bundled Tor on and still starting,
// nothing leaves the Mac. Each public request fails with tor_down before an
// egress handle exists, so the journal has no attempt.
func TestBundledTorStartingBlocksEgress(t *testing.T) {
	ctx := core.WithRef(t.Context(), "tor-starting-test")
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	setTorMode(t, h, store.ModeIncluded, "")
	host.setServices(HostServiceStatus{Service: ServiceTor, State: "starting", Progress: 40})

	// A hosted model.
	if err := h.store.UpsertModelConnection(ctx, store.ModelConnection{
		ID: "hosted", Label: "Hosted", Adapter: "openai", Preset: "custom", ModelID: "m",
		SafeOrigin: "https://llm.example.invalid", BaseURL: "https://llm.example.invalid/v1", AuthKind: store.AuthNone,
	}, true); err != nil {
		t.Fatal(err)
	}
	_, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: newConversation(t, h), Text: "What is gas?"})
	requireCode(t, "SendChat to a hosted model", err, "tor_down")

	// A public network and a wallet to read.
	p := store.RPCProfile{
		ID: "sepolia", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: "https://rpc.example.invalid",
		SecretRef: "00000000000000000000000000000002", CreatedAtMs: 100, UpdatedAtMs: 100,
	}
	url := secrets.New([]byte("https://rpc.example.invalid/v3/synthetic-key"))
	if err := h.secrets.Put(ctx, p.SecretRef, url); err != nil {
		t.Fatal(err)
	}
	url.Zero()
	if err := h.store.UpsertRPCProfile(ctx, p, true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: (core.Address{0x51}).Checksum()}); err != nil {
		t.Fatal(err)
	}
	_, err = h.api.ReadBalance(ctx, ReadBalanceRequest{})
	requireCode(t, "ReadBalance", err, "tor_down")
	_, err = h.api.openChain(ctx, 0)
	requireCode(t, "openChain", err, "tor_down")

	// Web search and fetch. Their hosts must pass the URL gate, so that a broken
	// route reaches egress and this test sees it. Run a break of this test only
	// inside a sandbox that denies the network.
	cfg, err := h.api.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SearchURL = "https://search.example.com"
	if err := h.api.executionStore.SetExecutionConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	coord, text, err := h.api.screenUserTurn(ctx, newConversation(t, h), 1, "Search the web for Ethereum gas prices.", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	scope := toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: text, seq: 1}
	_, err = scope.searchWeb(ctx, json.RawMessage(`{"query":"ethereum gas prices"}`))
	requireCode(t, "web search", err, "tor_down")
	scope.discoveredURLs = map[string]string{"[URL_1]": "https://docs.example.com/gas"}
	_, err = scope.fetchPage(ctx, json.RawMessage(`{"url":"[URL_1]"}`))
	requireCode(t, "web fetch", err, "tor_down")

	h.prompter.mu.Lock()
	prompts := len(h.prompter.confirmReqs)
	h.prompter.mu.Unlock()
	if prompts != 0 {
		t.Errorf("%d native prompts; a request that cannot leave must not ask first", prompts)
	}
	rows, err := h.store.ListEgressAttempts(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("egress_attempts has %d rows while Tor starts, want 0: %+v", len(rows), rows)
	}
}

// Loopback destinations never route through Tor (DA-12), so a chat with a
// model on this Mac works while bundled Tor starts.
func TestLocalModelChatWorksWhileTorStarts(t *testing.T) {
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	setTorMode(t, h, store.ModeIncluded, "")
	host.setServices(HostServiceStatus{Service: ServiceTor, State: "starting"})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
			"finish_reason": "stop", "message": map[string]any{"content": "Gas is the fee for computation."},
		}}})
	}))
	defer provider.Close()
	if err := h.store.UpsertModelConnection(t.Context(), store.ModelConnection{
		ID: "local", Label: "Local", Adapter: "openai", Preset: "custom", ModelID: "fixture",
		SafeOrigin: provider.URL, BaseURL: provider.URL + "/v1", AuthKind: store.AuthNone,
	}, true); err != nil {
		t.Fatal(err)
	}
	done := sendAndWait(t, h, newConversation(t, h), "What is gas?", "local-tor-starting")
	if done.State != "answered" {
		t.Fatalf("local chat while Tor starts: %+v", done)
	}
}

// A chain read in chat that waits for bundled Tor says so, instead of "A tool
// failed".
func TestChatReadWhileTorStartsSaysTorIsNotReady(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	p := store.RPCProfile{
		ID: "sepolia", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: "https://rpc.example.invalid",
		SecretRef: "00000000000000000000000000000002", CreatedAtMs: 100, UpdatedAtMs: 100,
	}
	url := secrets.New([]byte("https://rpc.example.invalid/v3/synthetic-key"))
	if err := h.secrets.Put(ctx, p.SecretRef, url); err != nil {
		t.Fatal(err)
	}
	url.Zero()
	if err := h.store.UpsertRPCProfile(ctx, p, true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: (core.Address{0x43}).Checksum()}); err != nil {
		t.Fatal(err)
	}
	call, _ := json.Marshal(map[string]any{"tool": "chain_get_balance", "args": map[string]string{"account": vault.MyWalletHandle}})
	result := readFailureModel(t, string(call), "Tor is still starting.")
	llama := newFakeLlama(t, result.reply)
	activateLoopbackModel(t, h, llama.srv)
	setTorMode(t, h, store.ModeIncluded, "")
	host.setServices(HostServiceStatus{Service: ServiceTor, State: "starting", Progress: 40})

	done := sendAndWait(t, h, newConversation(t, h), "Show my ETH balance", "read-tor-starting")
	got := result.get()
	if done.State != "answered" || got.Code != "network_busy" || got.Retry != turn.RetryLater || got.Message != errTorNotReady.Message {
		t.Fatalf("chat.done = %+v, tool result %+v; want network_busy with the Tor message", done, got)
	}
	rows, err := h.store.ListEgressAttempts(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Purpose != store.PurposeModel {
			t.Fatalf("an attempt other than the local model was journaled while Tor starts: %+v", r)
		}
	}
}

func TestBundledTorReadyUsesSnapshotAddr(t *testing.T) {
	h := newTestHarness(t)
	setTorMode(t, h, store.ModeIncluded, "")
	got, err := h.api.torSOCKS(t.Context(), torStatus("ready", "127.0.0.1:49401"))
	if err != nil || got != "127.0.0.1:49401" {
		t.Fatalf("torSOCKS = %q, %v; want the snapshot's address", got, err)
	}
	for _, snap := range []HostSnapshot{
		{},
		torStatus("starting", "127.0.0.1:49401"),
		torStatus("stopped", ""),
		torStatus("ready", ""),
		// The host only ever reports a literal loopback address.
		torStatus("ready", "10.0.0.1:9050"),
	} {
		got, err := h.api.torSOCKS(t.Context(), snap)
		if got != "" {
			t.Errorf("snapshot %+v gave address %q", snap, got)
		}
		requireCode(t, "torSOCKS with Tor not ready", err, "tor_down")
	}
	// A loopback destination never waits for Tor, and never reads the helper host.
	noSnapshot := func() HostSnapshot {
		t.Fatal("torFor read a host snapshot for a loopback destination")
		return HostSnapshot{}
	}
	if got, err := h.api.torFor(t.Context(), noSnapshot, egress.ClassLoopbackHTTP); err != nil || got != "" {
		t.Fatalf("torFor loopback = %q, %v; want direct", got, err)
	}
	if got, err := h.api.torForRPC(t.Context(), noSnapshot, "http://127.0.0.1:8545"); err != nil || got != "" {
		t.Fatalf("torForRPC loopback = %q, %v; want direct", got, err)
	}
	read := 0
	if _, err := h.api.torFor(t.Context(), func() HostSnapshot { read++; return HostSnapshot{} }, egress.ClassPublicHTTPS); read != 1 {
		t.Fatalf("torFor public read %d snapshots (%v); want one", read, err)
	}
}

func TestOwnTorUsesSavedAddr(t *testing.T) {
	h := newTestHarness(t)
	setTorMode(t, h, store.ModeOwn, "127.0.0.1:9050")
	got, err := h.api.torSOCKS(t.Context(), torStatus("ready", "127.0.0.1:49401"))
	if err != nil || got != "127.0.0.1:9050" {
		t.Fatalf("torSOCKS = %q, %v; want the saved address", got, err)
	}
}

func TestTorOffIsDirect(t *testing.T) {
	h := newTestHarness(t)
	setTorMode(t, h, store.ModeOff, "")
	got, err := h.api.torSOCKS(t.Context(), torStatus("ready", "127.0.0.1:49401"))
	if err != nil || got != "" {
		t.Fatalf("torSOCKS = %q, %v; want direct", got, err)
	}
}
