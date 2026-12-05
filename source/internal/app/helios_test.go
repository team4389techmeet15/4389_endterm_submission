package app

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// fakeHeliosRelay stands in for the loopback relay's Helios sessions, which
// bind a fixed port that tests must not use. It records which session tokens
// are open, so a test can see that a closed session is revoked.
type fakeHeliosRelay struct {
	mu          sync.Mutex
	open        map[string]bool
	opened      int
	unavailable bool
	execOrigins []string
}

func (r *fakeHeliosRelay) OpenHeliosSessions(exec *egress.RPCEndpoint, beacon *egress.BeaconEndpoint, _ string) (string, string, func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unavailable || exec == nil || beacon == nil || exec.Purpose() != egress.PurposeRPC {
		return "", "", func() {}
	}
	if r.open == nil {
		r.open = make(map[string]bool)
	}
	r.opened++
	execTok := fmt.Sprintf("%032x", 2*r.opened)
	beaconTok := fmt.Sprintf("%032x", 2*r.opened+1)
	r.open[execTok], r.open[beaconTok] = true, true
	r.execOrigins = append(r.execOrigins, exec.SafeOrigin())
	var once sync.Once
	return "http://127.0.0.1:42872/h/" + execTok, "http://127.0.0.1:42872/b/" + beaconTok, func() {
		once.Do(func() {
			r.mu.Lock()
			r.open[execTok], r.open[beaconTok] = false, false
			r.mu.Unlock()
		})
	}
}

func (r *fakeHeliosRelay) isOpen(token string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.open[token]
}

func (r *fakeHeliosRelay) openCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.opened
}

// chainNode is a JSON-RPC test server that records each method it is asked.
type chainNode struct {
	*httptest.Server
	mu      sync.Mutex
	methods []string
	calls   []json.RawMessage
}

func newChainNode(t *testing.T, answer func(method string, params []json.RawMessage) (any, *rpcErrorBody)) *chainNode {
	t.Helper()
	n := &chainNode{}
	n.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "batch or malformed request", http.StatusBadRequest)
			return
		}
		n.mu.Lock()
		n.methods = append(n.methods, req.Method)
		if len(req.Params) > 0 {
			n.calls = append(n.calls, req.Params[0])
		}
		n.mu.Unlock()
		result, rpcErr := answer(req.Method, req.Params)
		w.Header().Set("Content-Type", "application/json")
		if rpcErr != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": rpcErr})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(n.Close)
	return n
}

type rpcErrorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (n *chainNode) seen() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.methods)
}

func (n *chainNode) firstParams() []json.RawMessage {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.calls)
}

func (n *chainNode) addr() string { return strings.TrimPrefix(n.URL, "http://") }

// heliosRoot is the synthetic finalized root the fake consensus server reports.
var heliosRoot = [32]byte{0xc4, 0xec, 0x0e, 0x11}

const heliosSlot uint64 = 8_000_000

func finalizedHeaderBody(root [32]byte, slot uint64) []byte {
	return fmt.Appendf(nil, `{"data":{"root":"0x%x","canonical":true,"header":{"message":{"slot":"%d","proposer_index":"1"}}}}`, root, slot)
}

// heliosFixture is an app with bundled Helios switched on for an active
// Sepolia network that a test chain node serves.
type heliosFixture struct {
	h       *testHarness
	host    *fakeHelperHost
	relay   *fakeHeliosRelay
	network *chainNode
	profile store.RPCProfile
	// networkRoot is what the network's EIP-4788 contract returns.
	networkRoot [32]byte
	fetches     int
	mu          sync.Mutex
}

func newHeliosFixture(t *testing.T) *heliosFixture {
	t.Helper()
	f := &heliosFixture{h: newTestHarness(t), relay: &fakeHeliosRelay{}, networkRoot: heliosRoot}
	f.host, _ = withFakeHelperHost(t, f.h)
	leaseHelperHost(t, f.h)
	f.h.api.heliosRelay = f.relay
	f.h.api.heliosFinalizedHeader = func(context.Context, *egress.BeaconEndpoint) ([]byte, error) {
		f.mu.Lock()
		f.fetches++
		f.mu.Unlock()
		return finalizedHeaderBody(heliosRoot, heliosSlot), nil
	}
	header := loadRPCFixtureJSON(t, "sepolia-block-12055580.json")
	f.network = newChainNode(t, func(method string, _ []json.RawMessage) (any, *rpcErrorBody) {
		switch method {
		case "eth_chainId":
			return "0xaa36a7", nil
		case "eth_getBlockByNumber":
			return header, nil
		case "eth_call":
			f.mu.Lock()
			root := f.networkRoot
			f.mu.Unlock()
			return "0x" + hex.EncodeToString(root[:]), nil
		case "eth_feeHistory":
			return map[string]any{"oldestBlock": "0x1", "baseFeePerGas": []string{"0x1", "0x1"}, "gasUsedRatio": []float64{0.5}, "reward": [][]string{{"0x2"}}}, nil
		}
		return nil, &rpcErrorBody{Code: -32601, Message: "Method not found"}
	})
	f.profile = store.RPCProfile{
		ID: "sepolia", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: f.network.URL,
		SecretRef: "00000000000000000000000000000003", CreatedAtMs: 100, UpdatedAtMs: 100,
	}
	url := secrets.New([]byte(f.network.URL + "/rpc"))
	defer url.Zero()
	if err := f.h.secrets.Put(t.Context(), f.profile.SecretRef, url); err != nil {
		t.Fatal(err)
	}
	if err := f.h.store.UpsertRPCProfile(t.Context(), f.profile, true); err != nil {
		t.Fatal(err)
	}
	f.setHelios(t, store.ModeIncluded, heliosConsensusServers[0].ID)
	setSimMode(t, f.h, store.ModeOff)
	if _, err := f.h.api.SetWatchAddress(t.Context(), SetWatchAddressRequest{Address: (core.Address{0x61}).Checksum()}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *heliosFixture) setHelios(t *testing.T, mode store.ServiceMode, consensus string) {
	t.Helper()
	cfg, err := f.h.api.executionStore.GetExecutionConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cfg.HeliosMode, cfg.HeliosConsensus = mode, consensus
	if err := f.h.api.executionStore.SetExecutionConfig(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
}

func (f *heliosFixture) setNetworkRoot(root [32]byte) {
	f.mu.Lock()
	f.networkRoot = root
	f.mu.Unlock()
}

func (f *heliosFixture) fetchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fetches
}

func (f *heliosFixture) heliosStatus(st HostServiceStatus) {
	st.Service = ServiceHelios
	f.host.setServices(st)
}

func (f *heliosFixture) sync(t *testing.T) {
	t.Helper()
	if err := f.h.api.syncServices(t.Context()); err != nil {
		t.Fatalf("syncServices: %v", err)
	}
}

func heliosOnApplies(host *fakeHelperHost) []ServiceApply {
	var out []ServiceApply
	for _, a := range host.applies() {
		if a.Service == ServiceHelios && a.On {
			out = append(out, a)
		}
	}
	return out
}

func serviceViewMust(t *testing.T, resp GetStatusResponse, s ServiceName) ServiceView {
	t.Helper()
	for _, v := range resp.Services {
		if v.Service == s {
			return v
		}
	}
	t.Fatalf("status has no %s service", s)
	return ServiceView{}
}

func statusRowOf(t *testing.T, resp GetStatusResponse, area string) StatusRow {
	t.Helper()
	for _, r := range resp.Rows {
		if r.Area == area {
			return r
		}
	}
	t.Fatalf("status has no %s row", area)
	return StatusRow{}
}

func journalHasOrigin(t *testing.T, h *testHarness, origin string) bool {
	t.Helper()
	rows, err := h.store.ListEgressAttempts(t.Context(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if strings.Contains(r.DestinationLabel, origin) {
			return true
		}
	}
	return false
}

// openChainErr opens the active network and closes it again, so an open that
// should have failed does not keep the chain gate.
func openChainErr(t *testing.T, h *testHarness) error {
	t.Helper()
	rt, err := h.api.openChain(t.Context(), 0)
	if rt != nil {
		rt.close()
	}
	return err
}

// assertNoAddress fails when a user-facing sentence carries an address.
func assertNoAddress(t *testing.T, what, msg string) {
	t.Helper()
	for _, bad := range []string{"://", "127.0.0.1", "chainsafe", ".io", "/", "_"} {
		if strings.Contains(msg, bad) {
			t.Errorf("%s %q contains %q", what, msg, bad)
		}
	}
}

func TestHeliosNeedsChosenConsensus(t *testing.T) {
	f := newHeliosFixture(t)
	f.setHelios(t, store.ModeIncluded, "")
	f.heliosStatus(HostServiceStatus{State: "off", CheckpointCached: true})
	f.sync(t)

	if got := heliosOnApplies(f.host); len(got) != 0 {
		t.Fatalf("Helios applies with no consensus server: %+v", got)
	}
	if n := f.relay.openCount(); n != 0 {
		t.Fatalf("%d relay sessions opened with no consensus server", n)
	}
	resp, err := f.h.api.GetStatus(t.Context(), GetStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if v := serviceViewMust(t, resp, ServiceHelios); v.State != RowNeedsSetup || !strings.Contains(v.Message, "consensus server") {
		t.Fatalf("Helios view = %+v, want needs_setup naming the consensus server", v)
	}
	if row := statusRowOf(t, resp, "network"); row.State != RowNeedsSetup {
		t.Fatalf("network row = %+v, want needs_setup while the chain data check needs setup", row)
	}
	// The switch is on, so reads fail closed instead of going to the network unchecked.
	_, err = f.h.api.ReadBalance(t.Context(), ReadBalanceRequest{})
	requireCode(t, "ReadBalance with no consensus server", err, "helios_needs_setup")
	res, rerr := toolResult(t.Context(), f.h.api, "chain_get_balance", err)
	if rerr != nil || res.Code != "helios_needs_setup" || res.Retry != turn.RetryNever {
		t.Fatalf("tool result = %+v, %v; want helios_needs_setup that is not retried", res, rerr)
	}
}

func TestHeliosReadsFailClosedWhileNotReady(t *testing.T) {
	f := newHeliosFixture(t)
	f.heliosStatus(HostServiceStatus{State: "starting", CheckpointCached: true})
	f.sync(t)
	if got := heliosOnApplies(f.host); len(got) != 1 {
		t.Fatalf("Helios applies = %+v, want one", got)
	}
	balanceHits := f.h.chain.balanceHits.Load()

	_, err := f.h.api.ReadBalance(t.Context(), ReadBalanceRequest{})
	requireCode(t, "ReadBalance while Helios starts", err, "helios_not_ready")
	err = openChainErr(t, f.h)
	requireCode(t, "openChain while Helios starts", err, "helios_not_ready")
	if f.h.chain.balanceHits.Load() != balanceHits {
		t.Fatal("a balance read ran while Helios was not ready")
	}
	if journalHasOrigin(t, f.h, f.network.URL) || len(f.network.seen()) != 0 {
		t.Fatalf("the network was read while Helios was not ready: %v", f.network.seen())
	}
}

func TestHeliosNeverFallsBackToProfile(t *testing.T) {
	f := newHeliosFixture(t)
	f.heliosStatus(HostServiceStatus{State: "starting", CheckpointCached: true})
	f.sync(t)
	for _, st := range []HostServiceStatus{
		{State: "stopped", Reason: "restart_limit", CheckpointCached: true},
		{State: "stopped", Reason: "exited", CheckpointCached: true},
		{State: "missing", Reason: "not_bundled", CheckpointCached: true},
		// Ready, but at an address that is not literal loopback.
		{State: "ready", Addr: "10.0.0.1:8545", CheckpointCached: true},
	} {
		f.heliosStatus(st)
		_, err := f.h.api.ReadBalance(t.Context(), ReadBalanceRequest{})
		want := "helios_not_ready"
		if st.State == "missing" {
			want = "helios_needs_setup"
		}
		requireCode(t, fmt.Sprintf("ReadBalance with Helios %s/%s", st.State, st.Reason), err, want)
		err = openChainErr(t, f.h)
		requireCode(t, fmt.Sprintf("openChain with Helios %s/%s", st.State, st.Reason), err, want)
	}
	if journalHasOrigin(t, f.h, f.network.URL) || len(f.network.seen()) != 0 {
		t.Fatalf("a read fell back to the network: %v", f.network.seen())
	}
}

func TestHeliosOnlyForSepolia(t *testing.T) {
	f := newHeliosFixture(t)
	f.heliosStatus(HostServiceStatus{State: "starting", CheckpointCached: true})
	f.sync(t)
	on := heliosOnApplies(f.host)
	if len(on) != 1 {
		t.Fatalf("Helios applies on Sepolia = %+v, want one", on)
	}

	// The active network moves to chain 31337.
	node := anvilNode(t)
	local := store.RPCProfile{
		ID: "anvil", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: node.URL,
		SecretRef: "00000000000000000000000000000004", CreatedAtMs: 100, UpdatedAtMs: 100,
	}
	url := secrets.New([]byte(node.URL))
	defer url.Zero()
	if err := f.h.secrets.Put(t.Context(), local.SecretRef, url); err != nil {
		t.Fatal(err)
	}
	if err := f.h.store.UpsertRPCProfile(t.Context(), local, true); err != nil {
		t.Fatal(err)
	}
	f.sync(t)
	if got := heliosOnApplies(f.host); len(got) != 1 {
		t.Fatalf("Helios applies after the move to chain 31337: %+v", got)
	}
	if a, ok := lastApply(f.host, ServiceHelios); !ok || a != (ServiceApply{Service: ServiceHelios}) {
		t.Fatalf("last Helios apply = %+v, %t; want off", a, ok)
	}
	if f.relay.isOpen(tokenOf(on[0].ExecToken)) || f.relay.isOpen(tokenOf(on[0].BeaconToken)) {
		t.Fatal("Helios sessions stay open on chain 31337")
	}
	// Reads on chain 31337 use the network itself.
	rt, err := f.h.api.openChain(t.Context(), core.Anvil)
	if err != nil {
		t.Fatalf("openChain on chain 31337 with Helios on: %v", err)
	}
	rt.close()
	resp, err := f.h.api.GetStatus(t.Context(), GetStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if v := serviceViewMust(t, resp, ServiceHelios); v.State == RowReady || !strings.Contains(v.Message, "Sepolia") {
		t.Fatalf("Helios view on chain 31337 = %+v", v)
	}
}

func TestTorAddressChangeReopensHeliosSessions(t *testing.T) {
	f := newHeliosFixture(t)
	// A public network, reached through bundled Tor.
	pub := store.RPCProfile{
		ID: "sepolia-pub", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: "https://sepolia.example.invalid",
		SecretRef: "00000000000000000000000000000005", CreatedAtMs: 100, UpdatedAtMs: 100,
	}
	url := secrets.New([]byte("https://sepolia.example.invalid/v3/synthetic-key"))
	defer url.Zero()
	if err := f.h.secrets.Put(t.Context(), pub.SecretRef, url); err != nil {
		t.Fatal(err)
	}
	if err := f.h.store.UpsertRPCProfile(t.Context(), pub, true); err != nil {
		t.Fatal(err)
	}
	setTorMode(t, f.h, store.ModeIncluded, "")
	helios := HostServiceStatus{Service: ServiceHelios, State: "starting", CheckpointCached: true}
	f.host.setServices(HostServiceStatus{Service: ServiceTor, State: "ready", Addr: "127.0.0.1:49050"}, helios)

	SyncStartupServices(t.Context(), f.h.api)
	var first ServiceApply
	waitFor(t, "the first Helios apply", func() bool {
		got := heliosOnApplies(f.host)
		if len(got) == 1 {
			first = got[0]
		}
		return len(got) == 1
	})
	if !f.relay.isOpen(tokenOf(first.ExecToken)) || !f.relay.isOpen(tokenOf(first.BeaconToken)) {
		t.Fatal("the first sessions are not open")
	}

	// Tor restarts on a new port.
	f.host.setServices(HostServiceStatus{Service: ServiceTor, State: "ready", Addr: "127.0.0.1:49051"}, helios)
	var second ServiceApply
	waitFor(t, "a Helios apply with new sessions", func() bool {
		got := heliosOnApplies(f.host)
		if len(got) >= 2 {
			second = got[len(got)-1]
		}
		return len(got) >= 2
	})
	if tokenOf(second.ExecToken) == tokenOf(first.ExecToken) || tokenOf(second.BeaconToken) == tokenOf(first.BeaconToken) {
		t.Fatalf("the new apply reuses the old tokens: %+v", second)
	}
	if f.relay.isOpen(tokenOf(first.ExecToken)) || f.relay.isOpen(tokenOf(first.BeaconToken)) {
		t.Fatal("the old sessions are still open after Tor moved")
	}
	if !f.relay.isOpen(tokenOf(second.ExecToken)) || !f.relay.isOpen(tokenOf(second.BeaconToken)) {
		t.Fatal("the new sessions are not open")
	}
}

func TestHeliosCheckpointMismatchKeepsHeliosOff(t *testing.T) {
	f := newHeliosFixture(t)
	f.setNetworkRoot([32]byte{0x0b, 0xad})
	f.heliosStatus(HostServiceStatus{State: "off"})
	f.sync(t)
	f.sync(t)

	if got := heliosOnApplies(f.host); len(got) != 0 {
		t.Fatalf("Helios applies after a checkpoint mismatch: %+v", got)
	}
	if n := f.relay.openCount(); n != 0 {
		t.Fatalf("%d relay sessions opened after a checkpoint mismatch", n)
	}
	if n := f.fetchCount(); n != 1 {
		t.Fatalf("finalized header fetched %d times; a mismatch waits for a new choice", n)
	}
	resp, err := f.h.api.GetStatus(t.Context(), GetStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	v := serviceViewMust(t, resp, ServiceHelios)
	if v.State != RowNeedsSetup || !strings.Contains(v.Message, "disagree") {
		t.Fatalf("Helios view = %+v, want needs_setup saying the sources disagree", v)
	}
	assertNoAddress(t, "mismatch message", v.Message)
	row := statusRowOf(t, resp, "network")
	if row.State != RowNeedsSetup {
		t.Fatalf("network row = %+v", row)
	}
	assertNoAddress(t, "network row", row.Message)
}

func TestHeliosChecksCheckpointWhenNotCached(t *testing.T) {
	f := newHeliosFixture(t)
	f.heliosStatus(HostServiceStatus{State: "off"})
	f.sync(t)
	got := heliosOnApplies(f.host)
	if len(got) != 1 || got[0].Checkpoint != "0x"+hex.EncodeToString(heliosRoot[:]) {
		t.Fatalf("Helios applies = %+v, want one with the checked checkpoint", got)
	}
	// The check read parentBeaconBlockRoot for the slot after the checkpoint.
	var ts [32]byte
	binary.BigEndian.PutUint64(ts[24:], sepoliaBeaconGenesisTime+(heliosSlot+1)*sepoliaSecondsPerSlot)
	params := f.network.firstParams()
	if len(params) != 1 || !strings.Contains(string(params[0]), hex.EncodeToString(ts[:])) || !strings.Contains(string(params[0]), beaconRootsAddress) {
		t.Fatalf("network reads = %v %s, want one EIP-4788 read for slot %d", f.network.seen(), params, heliosSlot+1)
	}

	// With a cached checkpoint, the app checks nothing and sends none.
	g := newHeliosFixture(t)
	g.heliosStatus(HostServiceStatus{State: "off", CheckpointCached: true})
	g.sync(t)
	got = heliosOnApplies(g.host)
	if len(got) != 1 || got[0].Checkpoint != "" || g.fetchCount() != 0 || len(g.network.seen()) != 0 {
		t.Fatalf("cached: applies %+v, fetches %d, network reads %v", got, g.fetchCount(), g.network.seen())
	}
}

// heliosReader records the endpoint and profile of each balance read.
type heliosReader struct {
	mockChainReader
	mu     sync.Mutex
	origin string
	light  bool
}

func (r *heliosReader) ProbeRPCWithOptions(ctx context.Context, ep *egress.RPCEndpoint, expected core.ChainID, _ bool) (RPCProbeResult, error) {
	return r.mockChainReader.ProbeRPC(ctx, ep, expected)
}

func (r *heliosReader) ReadBalanceWithOptions(ctx context.Context, ep *egress.RPCEndpoint, expected core.ChainID, addr core.Address, light bool) (BalanceResult, error) {
	r.mu.Lock()
	r.origin, r.light = ep.SafeOrigin(), light
	r.mu.Unlock()
	return r.mockChainReader.ReadBalance(ctx, ep, expected, addr)
}

func TestHeliosReadsThroughHeliosWhenReady(t *testing.T) {
	f := newHeliosFixture(t)
	reader := &heliosReader{}
	f.h.api.chainReader = reader
	f.heliosStatus(HostServiceStatus{State: "starting", CheckpointCached: true})
	f.sync(t)
	f.heliosStatus(HostServiceStatus{State: "ready", Addr: "127.0.0.1:49401", CheckpointCached: true})

	if _, err := f.h.api.ReadBalance(t.Context(), ReadBalanceRequest{}); err != nil {
		t.Fatalf("ReadBalance with Helios ready: %v", err)
	}
	if reader.origin != "http://127.0.0.1:49401" || !reader.light {
		t.Fatalf("balance read went to %q with light client %t, want Helios with the light client profile", reader.origin, reader.light)
	}
	resp, err := f.h.api.GetStatus(t.Context(), GetStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if v := serviceViewMust(t, resp, ServiceHelios); v.State != RowReady {
		t.Fatalf("Helios view = %+v", v)
	}
	if row := statusRowOf(t, resp, "network"); row.State != RowReady || !strings.Contains(row.Message, "checked on this Mac") {
		t.Fatalf("network row = %+v", row)
	}
}

// Helios answers eth_feeHistory with -32601, and a fee suggestion is not chain
// data it checks. Fee reads go to the active network, so they neither fail
// against Helios nor end a turn.
func TestHeliosFeeReadsGoToTheNetwork(t *testing.T) {
	f := newHeliosFixture(t)
	header := loadRPCFixtureJSON(t, "sepolia-block-12055580.json")
	helios := newChainNode(t, func(method string, _ []json.RawMessage) (any, *rpcErrorBody) {
		switch method {
		case "eth_chainId":
			return "0xaa36a7", nil
		case "eth_getBlockByNumber":
			return header, nil
		case "eth_getBalance":
			return "0x5", nil
		}
		return nil, &rpcErrorBody{Code: -32601, Message: "Method not found"}
	})
	f.heliosStatus(HostServiceStatus{State: "starting", CheckpointCached: true})
	f.sync(t)
	f.heliosStatus(HostServiceStatus{State: "ready", Addr: helios.addr(), CheckpointCached: true})

	rt, err := f.h.api.openChain(t.Context(), core.Sepolia)
	if err != nil {
		t.Fatalf("openChain with Helios ready: %v", err)
	}
	defer rt.close()
	if !rt.reader.LightClient() {
		t.Fatal("reads through bundled Helios must use the light client profile")
	}
	for _, method := range []string{"eth_feeHistory", "eth_gasPrice", "eth_maxPriorityFeePerGas"} {
		var args []any
		if method == "eth_feeHistory" {
			args = []any{"0xa", "latest", []int{50}}
		}
		if _, err := rt.rpc.Call(t.Context(), method, args...); method == "eth_feeHistory" && err != nil {
			t.Fatalf("%s through the app: %v", method, err)
		}
	}
	if _, err := rt.rpc.Call(t.Context(), "eth_getBalance", (core.Address{0x61}).LowerHex(), "latest"); err != nil {
		t.Fatalf("eth_getBalance: %v", err)
	}
	for _, m := range helios.seen() {
		if m == "eth_feeHistory" || m == "eth_gasPrice" || m == "eth_maxPriorityFeePerGas" {
			t.Errorf("fee read %s went to Helios", m)
		}
	}
	if !slices.Contains(helios.seen(), "eth_getBalance") || slices.Contains(f.network.seen(), "eth_getBalance") {
		t.Fatalf("state read: Helios saw %v, network saw %v; want the balance from Helios", helios.seen(), f.network.seen())
	}
	if !slices.Contains(f.network.seen(), "eth_feeHistory") {
		t.Fatalf("network saw %v, want eth_feeHistory", f.network.seen())
	}
}

// While Helios catches up, its row says so with the time since it started.
// That is not a failure: the row says starting, and reads fail closed with
// the same reason.
func TestHeliosSyncingShowsTimeSinceStart(t *testing.T) {
	f := newHeliosFixture(t)
	f.heliosStatus(HostServiceStatus{State: "starting", CheckpointCached: true})
	f.sync(t)
	f.h.advance(12 * time.Minute)
	for _, st := range []HostServiceStatus{
		{State: "starting", CheckpointCached: true},
		{State: "starting", Reason: "behind", CheckpointCached: true},
	} {
		f.heliosStatus(st)
		resp, err := f.h.api.GetStatus(t.Context(), GetStatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		v := serviceViewMust(t, resp, ServiceHelios)
		if v.State != RowStarting || !strings.Contains(v.Message, "12 minutes ago") || v.CanRestart {
			t.Errorf("Helios view with reason %q = %+v, want starting with the time since start", st.Reason, v)
		}
		if row := statusRowOf(t, resp, "network"); row.State != RowStarting || row.Message != v.Message {
			t.Errorf("network row = %+v, want the Helios sentence", row)
		}
		_, err = f.h.api.ReadBalance(t.Context(), ReadBalanceRequest{})
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "helios_not_ready" || !strings.Contains(apiErr.Message, "12 minutes ago") {
			t.Errorf("ReadBalance while Helios catches up = %v", err)
		}
	}
}

func TestSetHeliosConsensusOnlyFromTheList(t *testing.T) {
	f := newHeliosFixture(t)
	f.setHelios(t, store.ModeIncluded, "")
	for _, id := range []string{"lodestar", "CHAINSAFE-LODESTAR", "https://lodestar-sepolia.chainsafe.io", "chainsafe-lodestar "} {
		if _, err := f.h.api.SetHeliosConsensus(t.Context(), SetHeliosConsensusRequest{Consensus: id}); apiErrorCode(err) != "invalid_params" {
			t.Errorf("SetHeliosConsensus(%q) = %v, want invalid_params", id, err)
		}
	}
	cfg, err := f.h.api.executionStore.GetExecutionConfig(t.Context())
	if err != nil || cfg.HeliosConsensus != "" {
		t.Fatalf("refused choices stored %q, %v", cfg.HeliosConsensus, err)
	}

	f.heliosStatus(HostServiceStatus{State: "off", CheckpointCached: true})
	if _, err := f.h.api.SetHeliosConsensus(t.Context(), SetHeliosConsensusRequest{Consensus: heliosConsensusServers[0].ID}); err != nil {
		t.Fatal(err)
	}
	if cfg, _ := f.h.api.executionStore.GetExecutionConfig(t.Context()); cfg.HeliosConsensus != heliosConsensusServers[0].ID {
		t.Fatalf("stored consensus = %q", cfg.HeliosConsensus)
	}
	f.sync(t)
	if got := heliosOnApplies(f.host); len(got) != 1 {
		t.Fatalf("Helios applies after the choice = %+v", got)
	}
	// Clearing the choice turns Helios off and revokes its sessions.
	on := heliosOnApplies(f.host)[0]
	if _, err := f.h.api.SetHeliosConsensus(t.Context(), SetHeliosConsensusRequest{}); err != nil {
		t.Fatal(err)
	}
	f.sync(t)
	if a, _ := lastApply(f.host, ServiceHelios); a.On {
		t.Fatalf("last Helios apply after clearing = %+v", a)
	}
	if f.relay.isOpen(tokenOf(on.ExecToken)) {
		t.Fatal("sessions stay open after the choice was cleared")
	}
}

// tokenOf is the relay token a plan carries, or "" when it carries none.
func tokenOf(s hostSecret) string {
	if s == nil {
		return ""
	}
	return *s
}

func TestSetHeliosConsensusCustomURL(t *testing.T) {
	f := newHeliosFixture(t)
	f.setHelios(t, store.ModeIncluded, "")
	for _, req := range []SetHeliosConsensusRequest{
		{Consensus: customConsensusID},
		{Consensus: customConsensusID, URL: "http://beacon.example.org"},
		{Consensus: customConsensusID, URL: "https://127.0.0.1"},
		{Consensus: customConsensusID, URL: "https://localhost:5052"},
		{Consensus: customConsensusID, URL: "https://[::1]"},
		{Consensus: customConsensusID, URL: "https://10.0.0.7"},
		{Consensus: customConsensusID, URL: "https://192.168.1.5:5052"},
		{Consensus: customConsensusID, URL: "https://user:pw@beacon.example.org"},
		{Consensus: customConsensusID, URL: "https://beacon.example.org/?key=1"},
		{Consensus: customConsensusID, URL: "https://beacon.example.org/#x"},
		{Consensus: heliosConsensusServers[0].ID, URL: "https://beacon.example.org"},
	} {
		if _, err := f.h.api.SetHeliosConsensus(t.Context(), req); apiErrorCode(err) != "invalid_params" {
			t.Errorf("SetHeliosConsensus(%+v) = %v, want invalid_params", req, err)
		}
	}
	if cfg, err := f.h.api.executionStore.GetExecutionConfig(t.Context()); err != nil || cfg.HeliosConsensus != "" || cfg.HeliosConsensusURL != "" {
		t.Fatalf("refused choices stored %q %q, %v", cfg.HeliosConsensus, cfg.HeliosConsensusURL, err)
	}

	f.heliosStatus(HostServiceStatus{State: "off", CheckpointCached: true})
	if _, err := f.h.api.SetHeliosConsensus(t.Context(), SetHeliosConsensusRequest{Consensus: customConsensusID, URL: " https://Beacon.Example.org/ "}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := f.h.api.executionStore.GetExecutionConfig(t.Context())
	if server, ok := heliosServer(cfg); !ok || server.URL != "https://beacon.example.org" {
		t.Fatalf("custom server = %+v %v, stored %q", server, ok, cfg.HeliosConsensusURL)
	}
	f.sync(t)
	first := heliosOnApplies(f.host)
	if len(first) != 1 {
		t.Fatalf("Helios applies after the custom choice = %+v", first)
	}
	// A new URL opens new sessions to the new server and revokes the old ones.
	if _, err := f.h.api.SetHeliosConsensus(t.Context(), SetHeliosConsensusRequest{Consensus: customConsensusID, URL: "https://beacon2.example.org/eth"}); err != nil {
		t.Fatal(err)
	}
	f.sync(t)
	if f.relay.isOpen(tokenOf(first[0].ExecToken)) {
		t.Fatal("sessions for the old URL stay open")
	}
	if got := heliosOnApplies(f.host); len(got) != 2 {
		t.Fatalf("Helios applies after the new URL = %+v", got)
	}
	// Picking a server from the list drops the custom URL.
	if _, err := f.h.api.SetHeliosConsensus(t.Context(), SetHeliosConsensusRequest{Consensus: heliosConsensusServers[0].ID}); err != nil {
		t.Fatal(err)
	}
	if cfg, _ := f.h.api.executionStore.GetExecutionConfig(t.Context()); cfg.HeliosConsensusURL != "" {
		t.Fatalf("custom URL kept after picking the list server: %q", cfg.HeliosConsensusURL)
	}
}
