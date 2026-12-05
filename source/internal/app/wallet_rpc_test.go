package app

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// walletRPCNode is a JSON-RPC node that records the methods it receives. It answers
// eth_chainId with chainHex and every other method with 0x1.
func walletRPCNode(t *testing.T, chainHex string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var one struct{ Method string }
		result := "0x1"
		if json.Unmarshal(raw, &one) == nil && one.Method != "" {
			mu.Lock()
			methods = append(methods, one.Method)
			mu.Unlock()
			if one.Method == "eth_chainId" {
				result = chainHex
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"` + result + `"}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), methods...) }
}

const sepoliaChainHex = "0xaa36a7"

// activateSepoliaRPCURL saves an active Sepolia profile, the only network the relay serves.
func activateSepoliaRPCURL(t *testing.T, h *testHarness, origin, keychainURL string) {
	t.Helper()
	rp := store.RPCProfile{ID: "relay-sepolia", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: origin, SecretRef: "00000000000000000000000000000002", CreatedAtMs: 100, UpdatedAtMs: 100}
	url := secrets.New([]byte(keychainURL))
	defer url.Zero()
	if err := h.secrets.Put(t.Context(), rp.SecretRef, url); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(t.Context(), rp, true); err != nil {
		t.Fatal(err)
	}
}

func walletRPCToken(t *testing.T, h *testHarness) string {
	t.Helper()
	view, err := h.api.GetWalletRPC(t.Context(), WalletRPCRequest{})
	if err != nil || !strings.HasPrefix(view.URL, "http://127.0.0.1:42871/rpc/11155111/") || view.Scope != "wallet_relay" {
		t.Fatalf("GetWalletRPC = %+v, %v", view, err)
	}
	again, _ := h.api.GetWalletRPC(t.Context(), WalletRPCRequest{})
	if again.URL != view.URL {
		t.Fatal("the wallet RPC address changed between calls")
	}
	return strings.TrimPrefix(view.URL, "http://127.0.0.1:42871/rpc/11155111/")
}

func TestWalletRPCForwardsReadsAndBroadcasts(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	node, methods := walletRPCNode(t, sepoliaChainHex)
	activateSepoliaRPCURL(t, h, node.URL, node.URL+"/v3/"+rpcKeyCanary)
	token := walletRPCToken(t, h)

	call := func(body string) ([]byte, error) {
		return ServeWalletRPC(ctx, h.api, uint64(core.Sepolia), token, []byte(body))
	}
	for range 2 {
		if out, err := call(`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber"}`); err != nil || !strings.Contains(string(out), `"result":"0x1"`) {
			t.Fatalf("read = %s, %v", out, err)
		}
	}
	if _, err := call(`{"jsonrpc":"2.0","id":2,"method":"eth_sendRawTransaction","params":["0x02f8"]}`); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	for name, body := range map[string]string{
		"signing method":       `{"jsonrpc":"2.0","id":3,"method":"eth_sign","params":[]}`,
		"accounts":             `{"jsonrpc":"2.0","id":3,"method":"eth_accounts"}`,
		"broadcast in a batch": `[{"jsonrpc":"2.0","id":4,"method":"eth_blockNumber"},{"jsonrpc":"2.0","id":5,"method":"eth_sendRawTransaction","params":["0x02"]}]`,
		"unknown key":          `{"jsonrpc":"2.0","id":6,"method":"eth_blockNumber","x":1}`,
		"not JSON-RPC 2.0":     `{"jsonrpc":"1.0","id":7,"method":"eth_blockNumber"}`,
	} {
		if _, err := call(body); !errors.Is(err, walletbridge.ErrWalletRPCDenied) {
			t.Errorf("%s: %v, want refused", name, err)
		}
	}
	if _, err := ServeWalletRPC(ctx, h.api, uint64(core.Sepolia), strings.Repeat("0", 64), []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber"}`)); !errors.Is(err, walletbridge.ErrWalletRPCDenied) {
		t.Fatalf("wrong token: %v", err)
	}
	// One chain check for the run's read endpoint, then the wallet's requests.
	if got := strings.Join(methods(), ","); got != "eth_chainId,eth_blockNumber,eth_blockNumber,eth_sendRawTransaction" {
		t.Fatalf("node saw %s; refused requests must never reach it", got)
	}
	var rows []string
	for _, row := range egressScopes(t, h.store) {
		rows = append(rows, row[0]+"@"+row[1])
	}
	// The journal labels wallet traffic apart from the app's own and files it under the
	// relay's scope.
	if got := strings.Join(rows, ","); got != "wallet_relay@wallet_relay,wallet_relay@wallet_relay,wallet_relay@wallet_relay,wallet_relay_broadcast@wallet_relay" {
		t.Fatalf("journal rows = %s", got)
	}
	// The Record view of that scope shows the relay's traffic.
	rec, err := h.api.GetActionRecord(ctx, GetActionRecordRequest{Scope: "wallet_relay"})
	if err != nil {
		t.Fatal(err)
	}
	var purposes []string
	for _, p := range rec.ReachedExternal {
		purposes = append(purposes, p.Purpose)
	}
	slices.Sort(purposes)
	if strings.Join(purposes, ",") != "wallet_relay,wallet_relay_broadcast" {
		t.Fatalf("relay record parties = %v", purposes)
	}
}

// The chain in the path must be one the relay serves, and the active network's: the wallet
// would otherwise read another chain as the one it saved the address for. Nothing reaches
// the server.
func TestWalletRPCServesOnlyThePathsChain(t *testing.T) {
	for name, tc := range map[string]struct {
		pathChain uint64
		sepolia   bool
		want      error
	}{
		"path names mainnet":           {1, true, walletbridge.ErrWalletRPCDenied},
		"path names the local network": {uint64(core.Anvil), false, walletbridge.ErrWalletRPCDenied},
		"active network is local":      {uint64(core.Sepolia), false, walletbridge.ErrWalletRPCUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTestHarness(t)
			node, methods := walletRPCNode(t, sepoliaChainHex)
			if tc.sepolia {
				activateSepoliaRPCURL(t, h, node.URL, node.URL+"/v3/"+rpcKeyCanary)
			} else {
				activateFixtureRPC(t, h, node) // chain 31337
			}
			token := walletRPCToken(t, h)
			if _, err := ServeWalletRPC(t.Context(), h.api, tc.pathChain, token, []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber"}`)); !errors.Is(err, tc.want) {
				t.Fatalf("relay: %v, want %v", err, tc.want)
			}
			if got := methods(); len(got) != 0 {
				t.Fatalf("node saw %v", got)
			}
			if rows := egressScopes(t, h.store); len(rows) != 0 {
				t.Fatalf("egress rows: %v", rows)
			}
		})
	}
}

// A server that answers eth_chainId with another chain gets no request of the wallet, and
// the next request checks again instead of trusting it.
func TestWalletRPCChecksTheServersChain(t *testing.T) {
	h := newTestHarness(t)
	node, methods := walletRPCNode(t, "0x1")
	activateSepoliaRPCURL(t, h, node.URL, node.URL+"/v3/"+rpcKeyCanary)
	token := walletRPCToken(t, h)
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber"}`,
		`{"jsonrpc":"2.0","id":2,"method":"eth_sendRawTransaction","params":["0x02f8"]}`,
	} {
		if _, err := ServeWalletRPC(t.Context(), h.api, uint64(core.Sepolia), token, []byte(body)); !errors.Is(err, walletbridge.ErrWalletRPCUnavailable) {
			t.Fatalf("%s to a mainnet server: %v, want unavailable", body, err)
		}
	}
	if got := strings.Join(methods(), ","); got != "eth_chainId,eth_chainId" {
		t.Fatalf("node saw %s, want only the two chain checks", got)
	}
}

// Every relay request is filed under the relay's scope. Its Tor circuit is egress's rule
// (TestWalletRelayTorIsolation), so the context carries no isolation id of its own.
func TestWalletRelayContextFilesUnderTheRelayScope(t *testing.T) {
	ctx := (&API{}).walletRelayContext(t.Context())
	if scope := core.ScopeFrom(ctx); scope != "wallet_relay" {
		t.Fatalf("relay scope = %q", scope)
	}
	if ref := core.RefOf(ctx); ref != "" {
		t.Fatalf("relay context carries isolation id %q", ref)
	}
}

// Two first calls that race get the same token.
func TestWalletRPCTokenIsCreatedOnce(t *testing.T) {
	h := newTestHarness(t)
	var wg sync.WaitGroup
	urls := make([]string, 8)
	for i := range urls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := h.api.GetWalletRPC(t.Context(), WalletRPCRequest{})
			if err != nil {
				t.Error(err)
			}
			urls[i] = v.URL
		}()
	}
	wg.Wait()
	for _, u := range urls {
		if u != urls[0] {
			t.Fatalf("racing first calls returned different addresses: %v", urls)
		}
	}
}

// With bundled Tor on and not ready, a wallet request to a public RPC is refused before
// any connection exists: it never falls back to a direct one.
func TestWalletRPCNeverSendsDirectWhileTorIsNotReady(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	activateSepoliaRPCURL(t, h, "https://rpc.example.test", "https://rpc.example.test/v3/synthetic-key")
	host, _ := withFakeHelperHost(t, h)
	if err := h.store.SetTorMode(ctx, store.ModeIncluded, "", 1); err != nil {
		t.Fatal(err)
	}
	host.setServices(HostServiceStatus{Service: ServiceTor, State: "starting", Progress: 40})
	token := walletRPCToken(t, h)
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber"}`,
		`{"jsonrpc":"2.0","id":2,"method":"eth_sendRawTransaction","params":["0x02f8"]}`,
	} {
		if _, err := ServeWalletRPC(ctx, h.api, uint64(core.Sepolia), token, []byte(body)); !errors.Is(err, walletbridge.ErrWalletRPCUnavailable) {
			t.Fatalf("%s while Tor starts: %v, want unavailable", body, err)
		}
	}
	if rows := egressScopes(t, h.store); len(rows) != 0 {
		t.Fatalf("egress rows while Tor was not ready: %v", rows)
	}
}

// The wallet browser's Tor switch needs the app's Tor (DA-83): turning it on turns Tor on,
// turning Tor off turns it off after one dialog, and turning Tor on leaves it alone. At
// launch it gives Tor's address, waiting while Tor starts, and never opens without Tor.
func TestWalletBrowserTorSwitch(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	defer func(w time.Duration) { walletBrowserTorWait = w }(walletBrowserTorWait)
	walletBrowserTorWait = 300 * time.Millisecond
	host, _ := withFakeHelperHost(t, h)
	if addr, err := WalletBrowserTorAddr(ctx, h.api); addr != "" || err != nil {
		t.Fatalf("switch off: %q, %v", addr, err)
	}

	// Tor on alone does not turn the browser switch on.
	setTorMode(t, h, store.ModeIncluded, "")
	if v, err := h.api.GetWalletBrowserTor(ctx, WalletRPCRequest{}); err != nil || v.Enabled || !v.TorOn {
		t.Fatalf("Tor on: %+v, %v", v, err)
	}
	setTorMode(t, h, store.ModeOff, "")

	// Turning the browser switch on with Tor off turns the bundled Tor on, with no dialog.
	before := confirmCount(h.prompter)
	if v, err := h.api.SetWalletBrowserTor(ctx, WalletBrowserTorRequest{Enabled: true}); err != nil || !v.Enabled || !v.TorOn {
		t.Fatalf("enable with Tor off: %+v, %v", v, err)
	}
	if mode, _ := storedTor(t, h); mode != store.ModeIncluded {
		t.Fatalf("Tor after enabling the browser switch: %q, want included", mode)
	}
	if confirmCount(h.prompter) != before {
		t.Fatal("turning privacy up asked a question")
	}

	// While Tor starts, the browser waits and then refuses; it never opens without Tor.
	host.setServices(HostServiceStatus{Service: ServiceTor, State: "starting", Progress: 30})
	if addr, err := WalletBrowserTorAddr(ctx, h.api); addr != "" || apiCode(err) != "tor_down" {
		t.Fatalf("Tor starting: %q, %v; the browser must not open without Tor", addr, err)
	}
	if err := h.store.SetTorMode(ctx, store.ModeOwn, "127.0.0.1:9050", 2); err != nil {
		t.Fatal(err)
	}
	if addr, err := WalletBrowserTorAddr(ctx, h.api); addr != "127.0.0.1:9050" || err != nil {
		t.Fatalf("own Tor: %q, %v", addr, err)
	}

	// A saved state with the switch on and Tor off (from before the two were tied): opening
	// the wallet refuses at once and changes no setting; it never opens without Tor.
	if err := h.store.SetTorMode(ctx, store.ModeOff, "", 3); err != nil {
		t.Fatal(err)
	}
	walletBrowserTorWait = time.Minute
	start := time.Now()
	if addr, err := WalletBrowserTorAddr(ctx, h.api); addr != "" || apiCode(err) != "tor_down" {
		t.Fatalf("Tor off at launch: %q, %v", addr, err)
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("the refusal waited %s for a Tor that is off", waited)
	}
	walletBrowserTorWait = 300 * time.Millisecond
	if mode, _ := storedTor(t, h); mode != store.ModeOff {
		t.Fatalf("Tor after a launch with the switch on: %q, want off: opening a browser changes no setting", mode)
	}
	// The rest of this test starts from Tor on, as the switches keep them.
	setTorMode(t, h, store.ModeIncluded, "")

	// Turning Tor off asks once, names the wallet browser, and turns the switch off too.
	h.prompter.mu.Lock()
	h.prompter.confirmAllow = false
	h.prompter.mu.Unlock()
	_, err := h.api.SetServiceMode(ctx, SetServiceModeRequest{Service: ServiceTor, Mode: store.ModeOff})
	expectCanceled(t, err)
	if v, _ := h.api.GetWalletBrowserTor(ctx, WalletRPCRequest{}); !v.Enabled || !v.TorOn {
		t.Fatalf("a declined Tor turn-off changed the switches: %+v", v)
	}
	h.prompter.mu.Lock()
	h.prompter.confirmAllow = true
	h.prompter.mu.Unlock()
	before = confirmCount(h.prompter)
	if _, err := h.api.SetServiceMode(ctx, SetServiceModeRequest{Service: ServiceTor, Mode: store.ModeOff}); err != nil {
		t.Fatal(err)
	}
	expectDialog(t, h, before, "Turn off Tor?")
	if !strings.Contains(h.prompter.lastConfirm().Message, "wallet browser") {
		t.Fatalf("the Tor dialog does not name the wallet browser: %q", h.prompter.lastConfirm().Message)
	}
	if v, _ := h.api.GetWalletBrowserTor(ctx, WalletRPCRequest{}); v.Enabled || v.TorOn {
		t.Fatalf("after Tor off: %+v, want both off", v)
	}
	if addr, err := WalletBrowserTorAddr(ctx, h.api); addr != "" || err != nil {
		t.Fatalf("both off: %q, %v", addr, err)
	}

	// Turning the switch off on its own lowers privacy: it asks, and Cancel keeps it on.
	setTorMode(t, h, store.ModeIncluded, "")
	if _, err := h.api.SetWalletBrowserTor(ctx, WalletBrowserTorRequest{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	h.prompter.mu.Lock()
	h.prompter.confirmAllow = false
	h.prompter.mu.Unlock()
	if v, err := h.api.SetWalletBrowserTor(ctx, WalletBrowserTorRequest{Enabled: false}); err != nil || !v.Enabled {
		t.Fatalf("cancelled turn-off: %+v, %v", v, err)
	}
	h.prompter.mu.Lock()
	h.prompter.confirmAllow = true
	h.prompter.mu.Unlock()
	if v, err := h.api.SetWalletBrowserTor(ctx, WalletBrowserTorRequest{Enabled: false}); err != nil || v.Enabled || !v.TorOn {
		t.Fatalf("confirmed turn-off: %+v, %v; Tor itself stays on", v, err)
	}
}

// The wallet browser through Tor opens only through the helper host, with the bridge's
// fragment and Tor's loopback port and nothing else. Without the host, with a browser
// that cannot take the proxy, or when the host cannot start it, nothing opens.
func TestOpenTorWalletBrowserGoesThroughTheHelperHost(t *testing.T) {
	ctx := t.Context()
	fragment := strings.Repeat("0123456789abcdef", 4)
	bridgeURL := "http://127.0.0.1:42871/#" + fragment

	bare := newTestHarness(t)
	if err := OpenTorWalletBrowser(ctx, bare.api, "com.brave.Browser", bridgeURL, "127.0.0.1:19050"); apiCode(err) != "tor_browser_unavailable" {
		t.Fatalf("without a helper host: %v, want tor_browser_unavailable", err)
	}

	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	if err := OpenTorWalletBrowser(ctx, h.api, "com.apple.Safari", bridgeURL, "127.0.0.1:19050"); apiCode(err) != "tor_browser_unsupported" {
		t.Fatalf("Safari: %v, want tor_browser_unsupported", err)
	}
	if err := OpenTorWalletBrowser(ctx, h.api, "com.brave.Browser", "http://evil.example/#"+fragment, "127.0.0.1:19050"); apiCode(err) != "tor_browser_failed" {
		t.Fatalf("another page: %v, want tor_browser_failed", err)
	}
	if ops := host.ops(); slices.Contains(ops, "open_browser") {
		t.Fatalf("refused launches reached the host: %v", ops)
	}
	if err := OpenTorWalletBrowser(ctx, h.api, "com.brave.Browser", bridgeURL, "127.0.0.1:19050"); err != nil {
		t.Fatal(err)
	}
	host.mu.Lock()
	var got *HostBrowser
	for _, r := range host.requests {
		if r.Op == "open_browser" {
			got = r.Browser
		}
	}
	host.mu.Unlock()
	if got == nil || *got != (HostBrowser{BundleID: "com.brave.Browser", Fragment: fragment, TorPort: 19050}) {
		t.Fatalf("host request = %+v", got)
	}
	host.mu.Lock()
	host.refuseBrowser = "browser_failed"
	host.mu.Unlock()
	if err := OpenTorWalletBrowser(ctx, h.api, "com.brave.Browser", bridgeURL, "127.0.0.1:19050"); apiCode(err) != "tor_browser_failed" {
		t.Fatalf("host refusal: %v, want tor_browser_failed", err)
	}
}
