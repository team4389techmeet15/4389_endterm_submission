package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

// withFakeHelperHost attaches a fake helper host to h's API, as New does for a
// real one, and returns it.
func withFakeHelperHost(t *testing.T, h *testHarness) (*fakeHelperHost, *fakeHostPort) {
	t.Helper()
	host := &fakeHelperHost{}
	port := &fakeHostPort{host: host}
	h.api.attachHelperHost(port, 2*time.Second)
	h.api.serviceWatchEvery = 50 * time.Millisecond
	return host, port
}

// leaseHelperHost opens the fake helper host as the service worker does, so an
// operation reads its snapshot on that lease. An operation never opens the host.
func leaseHelperHost(t *testing.T, h *testHarness) {
	t.Helper()
	if _, err := h.api.helperHost.Snapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// waitFor polls cond until it holds or two seconds pass.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func lastApply(host *fakeHelperHost, s ServiceName) (ServiceApply, bool) {
	applies := host.applies()
	for i := len(applies) - 1; i >= 0; i-- {
		if applies[i].Service == s {
			return applies[i], true
		}
	}
	return ServiceApply{}, false
}

func setSimMode(t *testing.T, h *testHarness, mode store.ServiceMode) {
	t.Helper()
	cfg, err := h.api.executionStore.GetExecutionConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cfg.SimMode = mode
	if err := h.api.executionStore.SetExecutionConfig(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
}

func addProfile(t *testing.T, h *testHarness, id string, chain core.ChainID, active bool) store.RPCProfile {
	t.Helper()
	p := store.RPCProfile{
		ID: id, Label: id, ChainID: chain, SafeOrigin: "https://" + id + ".example",
		SecretRef: "ref-" + id, CreatedAtMs: 100, UpdatedAtMs: 100,
	}
	if err := h.store.UpsertRPCProfile(t.Context(), p, active); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestStartupSyncReturnsWithoutWaiting(t *testing.T) {
	h := newTestHarness(t)
	_, port := withFakeHelperHost(t, h)
	// The host takes a second to accept, so a startup that waits for it fails
	// this test instead of hanging it.
	port.block = make(chan struct{})
	release := time.AfterFunc(time.Second, func() { close(port.block) })
	t.Cleanup(func() {
		if release.Stop() {
			close(port.block)
		}
	})
	start := time.Now()
	SyncStartupServices(t.Context(), h.api)
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("SyncStartupServices took %v; app startup must not wait for the helper host", d)
	}
}

func TestOffPlansCarryOnlyTheService(t *testing.T) {
	h := newTestHarness(t)
	setSimMode(t, h, store.ModeOff)
	plans, err := h.api.servicePlans(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range AllServices {
		if plans[s] != (ServiceApply{Service: s}) {
			t.Errorf("off plan for %s = %+v; the host refuses an off apply with any other field", s, plans[s])
		}
	}
	setSimMode(t, h, store.ModeOwn)
	if err := h.store.SetTorMode(t.Context(), store.ModeOwn, "127.0.0.1:9050", 1); err != nil {
		t.Fatal(err)
	}
	plans, err = h.api.servicePlans(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range AllServices {
		if plans[s] != (ServiceApply{Service: s}) {
			t.Errorf("plan for %s in mode own = %+v; the app runs nothing for the user's own service", s, plans[s])
		}
	}
}

func TestIncludedPlansTurnServicesOn(t *testing.T) {
	h := newTestHarness(t)
	if err := h.store.SetTorMode(t.Context(), store.ModeIncluded, "", 1); err != nil {
		t.Fatal(err)
	}
	plans, err := h.api.servicePlans(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if plans[ServiceTor] != (ServiceApply{Service: ServiceTor, On: true}) {
		t.Fatalf("tor plan = %+v", plans[ServiceTor])
	}
	// No active network: the simulator forks Sepolia.
	if plans[ServiceSim] != (ServiceApply{Service: ServiceSim, On: true, ChainID: 11155111}) {
		t.Fatalf("sim plan = %+v", plans[ServiceSim])
	}
}

func TestSimChainIDFollowsActiveProfile(t *testing.T) {
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	addProfile(t, h, "sepolia", core.Sepolia, true)
	local := addProfile(t, h, "anvil", core.Anvil, false)

	SyncStartupServices(t.Context(), h.api)
	waitFor(t, "a simulator apply on Sepolia", func() bool {
		a, ok := lastApply(host, ServiceSim)
		return ok && a.On && a.ChainID == 11155111
	})
	if _, err := h.api.SetActiveRPC(t.Context(), SetActiveRPCRequest{ProfileID: local.ID}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a simulator apply on chain 31337", func() bool {
		a, ok := lastApply(host, ServiceSim)
		return ok && a == ServiceApply{Service: ServiceSim, On: true, ChainID: 31337}
	})
}

// A network preset becomes the active network, so the simulator follows it too.
func TestSimChainIDFollowsNetworkPreset(t *testing.T) {
	h, _ := newPresetHarness(t)
	host, _ := withFakeHelperHost(t, h)
	addProfile(t, h, "anvil", core.Anvil, true)

	SyncStartupServices(t.Context(), h.api)
	waitFor(t, "a simulator apply on chain 31337", func() bool {
		a, ok := lastApply(host, ServiceSim)
		return ok && a.On && a.ChainID == 31337
	})
	if res, err := h.api.ActivateNetworkPreset(t.Context(), ActivateNetworkPresetRequest{Preset: PresetSepoliaPublic}); err != nil || !res.Activated {
		t.Fatalf("ActivateNetworkPreset = %+v, %v", res, err)
	}
	waitFor(t, "a simulator apply on Sepolia", func() bool {
		a, ok := lastApply(host, ServiceSim)
		return ok && a == ServiceApply{Service: ServiceSim, On: true, ChainID: 11155111}
	})
}

func TestServicesReappliedAfterHostReopen(t *testing.T) {
	h := newTestHarness(t)
	host, port := withFakeHelperHost(t, h)
	SyncStartupServices(t.Context(), h.api)
	waitFor(t, "the first simulator apply", func() bool { _, ok := lastApply(host, ServiceSim); return ok })

	// The host exits, which stops every service.
	host.mu.Lock()
	first := host.server[0]
	host.mu.Unlock()
	first.Close()

	waitFor(t, "a second lease", func() bool { _, connects := port.counts(); return connects >= 2 })
	waitFor(t, "the simulator applied on the new lease", func() bool {
		host.mu.Lock()
		defer host.mu.Unlock()
		leases := 0
		for _, r := range host.requests {
			if r.Op == "lease" {
				leases++
			}
			if leases == 2 && r.Apply != nil && r.Apply.Service == ServiceSim && r.Apply.On {
				return true
			}
		}
		return false
	})
}

func restartsOf(host *fakeHelperHost, s ServiceName) int {
	host.mu.Lock()
	defer host.mu.Unlock()
	n := 0
	for _, r := range host.requests {
		if r.Op == "restart" && r.Service == s {
			n++
		}
	}
	return n
}

// After a crash an equal apply does nothing, so a service that the app runs and
// that reached restart_limit gets one restart from the app. It gets another only
// after its plan changes.
func TestServiceAtRestartLimitGetsOneRestart(t *testing.T) {
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	setTorMode(t, h, store.ModeIncluded, "")
	SyncStartupServices(t.Context(), h.api)
	waitFor(t, "the first Tor and simulator applies", func() bool {
		tor, okTor := lastApply(host, ServiceTor)
		sim, okSim := lastApply(host, ServiceSim)
		return okTor && tor.On && okSim && sim.On
	})

	// A stop for another reason is not a crash loop, so Tor gets no restart.
	host.setServices(
		HostServiceStatus{Service: ServiceSim, State: "stopped", Reason: "restart_limit", Restarts: 3},
		HostServiceStatus{Service: ServiceTor, State: "stopped", Reason: "bad_settings"},
	)
	waitFor(t, "a restart of the simulator", func() bool { return restartsOf(host, ServiceSim) == 1 })
	time.Sleep(10 * h.api.serviceWatchEvery)
	if sim, tor := restartsOf(host, ServiceSim), restartsOf(host, ServiceTor); sim != 1 || tor != 0 {
		t.Fatalf("restarts: simulator at the limit %d, want 1; Tor at bad_settings %d, want 0", sim, tor)
	}

	// A new plan for the simulator allows one more restart.
	local := addProfile(t, h, "anvil", core.Anvil, false)
	if _, err := h.api.SetActiveRPC(t.Context(), SetActiveRPCRequest{ProfileID: local.ID}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a second restart after the new plan", func() bool { return restartsOf(host, ServiceSim) == 2 })
	time.Sleep(10 * h.api.serviceWatchEvery)
	if n := restartsOf(host, ServiceSim); n != 2 {
		t.Fatalf("restarts after one new plan = %d, want 2", n)
	}

	// The user's Restart also allows one more restart at the limit.
	if _, err := h.api.RestartService(t.Context(), RestartServiceRequest{Service: ServiceSim}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the app's restart after the user's restart", func() bool { return restartsOf(host, ServiceSim) == 4 })
	time.Sleep(10 * h.api.serviceWatchEvery)
	if n := restartsOf(host, ServiceSim); n != 4 {
		t.Fatalf("restarts after the user's restart = %d, want 4 (the user's and one from the app)", n)
	}
}

// A service that the app does not run gets no restart at the limit.
func TestOffServiceAtRestartLimitGetsNoRestart(t *testing.T) {
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	setTorMode(t, h, store.ModeIncluded, "")
	// The payment check has no Off; with the user's own simulator the app runs none.
	setSimMode(t, h, store.ModeOwn)
	SyncStartupServices(t.Context(), h.api)
	waitFor(t, "the Tor apply", func() bool { a, ok := lastApply(host, ServiceTor); return ok && a.On })
	host.setServices(HostServiceStatus{Service: ServiceSim, State: "stopped", Reason: "restart_limit"})
	time.Sleep(10 * h.api.serviceWatchEvery)
	if n := restartsOf(host, ServiceSim); n != 0 {
		t.Fatalf("restarts of a simulator the app does not run = %d, want 0", n)
	}
}

func TestNoServiceIncludedOpensNoHost(t *testing.T) {
	h := newTestHarness(t)
	_, port := withFakeHelperHost(t, h)
	setSimMode(t, h, store.ModeOwn)
	SyncStartupServices(t.Context(), h.api)
	time.Sleep(200 * time.Millisecond)
	if opens, connects := port.counts(); opens != 0 || connects != 0 {
		t.Fatalf("opens %d, connects %d; with no included service the app must not open the host", opens, connects)
	}
}

// fakeRelay stands in for the loopback relay, which binds a fixed port that
// tests must not use.
type fakeRelay struct{}

func (fakeRelay) Available() bool { return true }
func (fakeRelay) OpenSession(*egress.RPCEndpoint, string, string) (string, func()) {
	return "http://127.0.0.1:42872/s/" + "0123456789abcdef0123456789abcdef", func() {}
}

// anvilNode serves the two reads that openChain makes, as a local Anvil.
func anvilNode(t *testing.T) *httptest.Server {
	t.Helper()
	fixture, err := os.ReadFile(filepath.Join("..", "chain", "read", "testdata", "anvil-amsterdam-block.json"))
	if err != nil {
		t.Fatal(err)
	}
	var header struct{ Result json.RawMessage }
	if err := json.Unmarshal(fixture, &header); err != nil {
		t.Fatal(err)
	}
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     uint64
			Method string
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var result any
		switch req.Method {
		case "eth_getBlockByNumber":
			result = header.Result
		case "eth_chainId":
			result = "0x7a69"
		default:
			http.Error(w, "unexpected method", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(node.Close)
	return node
}

// activeAnvil saves an active Anvil profile whose Keychain URL points at node.
func activeAnvil(t *testing.T, h *testHarness, node *httptest.Server) {
	t.Helper()
	p := store.RPCProfile{
		ID: "anvil", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: node.URL,
		SecretRef: "00000000000000000000000000000001", CreatedAtMs: 100, UpdatedAtMs: 100,
	}
	url := secrets.New([]byte(node.URL + "/rpc"))
	defer url.Zero()
	if err := h.secrets.Put(t.Context(), p.SecretRef, url); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(t.Context(), p, true); err != nil {
		t.Fatal(err)
	}
}

func simEndpointOrigin(rt *chainRuntime) string {
	for _, ep := range rt.endpoints {
		if ep.Purpose() == egress.PurposeSim && ep.Class() == egress.ClassLoopbackHTTP && ep.SafeOrigin() != rt.profile.SafeOrigin {
			return ep.SafeOrigin()
		}
	}
	return ""
}

func TestSimAddressReadFromSnapshotAtUse(t *testing.T) {
	ctx := core.WithRef(t.Context(), "sim-address-test")
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	h.api.simRelay = fakeRelay{}
	activeAnvil(t, h, anvilNode(t))
	leaseHelperHost(t, h)
	statusBefore := host.count("status")

	host.setServices(HostServiceStatus{Service: ServiceSim, State: "ready", Addr: "127.0.0.1:49301"})
	rt, err := h.api.openChain(ctx, core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	got := simEndpointOrigin(rt)
	rt.close()
	if got != "http://127.0.0.1:49301" {
		t.Fatalf("first simulator endpoint = %q", got)
	}

	host.setServices(HostServiceStatus{Service: ServiceSim, State: "ready", Addr: "127.0.0.1:49302"})
	rt, err = h.api.openChain(ctx, core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	got = simEndpointOrigin(rt)
	rt.close()
	if got != "http://127.0.0.1:49302" {
		t.Fatalf("second simulator endpoint = %q; the address must come from the snapshot at use", got)
	}
	if n := host.count("status") - statusBefore; n != 2 {
		t.Fatalf("status requests = %d, want one per operation", n)
	}
}

func TestSimNotReadyIsSimulatorNotReady(t *testing.T) {
	h := newTestHarness(t)
	cfg, err := h.api.executionStore.GetExecutionConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SimMode != store.ModeIncluded {
		t.Fatalf("default simulator mode = %q, want included", cfg.SimMode)
	}
	for _, snap := range []HostSnapshot{
		{},
		{Services: map[ServiceName]HostServiceStatus{ServiceSim: {Service: ServiceSim, State: "starting"}}},
		{Services: map[ServiceName]HostServiceStatus{ServiceSim: {Service: ServiceSim, State: "stopped", Reason: "restart_limit"}}},
		// A ready state with an address that is not literal loopback is not used.
		{Services: map[ServiceName]HostServiceStatus{ServiceSim: {Service: ServiceSim, State: "ready", Addr: "10.0.0.1:8545"}}},
	} {
		url, err := h.api.simAnvilURL(t.Context(), cfg, snap)
		var apiErr *APIError
		if url != "" || !errors.As(err, &apiErr) || apiErr.Code != "simulator_not_ready" {
			t.Errorf("snapshot %+v: simAnvilURL = %q, %v; want simulator_not_ready", snap, url, err)
		}
	}
	ready := HostSnapshot{Services: map[ServiceName]HostServiceStatus{ServiceSim: {Service: ServiceSim, State: "ready", Addr: "127.0.0.1:49301"}}}
	if url, err := h.api.simAnvilURL(t.Context(), cfg, ready); err != nil || url != "http://127.0.0.1:49301" {
		t.Fatalf("ready simulator: %q, %v", url, err)
	}
	cfg.SimMode, cfg.SimAnvilURL = store.ModeOwn, "http://127.0.0.1:8546"
	if url, err := h.api.simAnvilURL(t.Context(), cfg, HostSnapshot{}); err != nil || url != "http://127.0.0.1:8546" {
		t.Fatalf("own simulator: %q, %v", url, err)
	}
	cfg.SimMode = store.ModeOff
	if url, err := h.api.simAnvilURL(t.Context(), cfg, ready); err != nil || url != "" {
		t.Fatalf("simulator off: %q, %v", url, err)
	}
}

// While the bundled simulator starts, chain reads still work, and only the
// simulation step fails, unless the provider fallback is on.
func TestChainReadWorksWhileSimulatorStarts(t *testing.T) {
	ctx := core.WithRef(t.Context(), "sim-starting-test")
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	h.api.simRelay = fakeRelay{}
	activeAnvil(t, h, anvilNode(t))
	host.setServices(HostServiceStatus{Service: ServiceSim, State: "starting"})

	rt, err := h.api.openChain(ctx, core.Anvil)
	if err != nil {
		t.Fatalf("openChain while the simulator starts: %v", err)
	}
	if rt.reader == nil || simEndpointOrigin(rt) != "" {
		t.Fatal("a chain read needs the reader and no simulator endpoint")
	}
	_, simErr := rt.simulator.Simulate(ctx, sim.Request{})
	rt.close()
	var apiErr *APIError
	if !errors.As(paymentError(simErr), &apiErr) || apiErr.Code != "simulator_not_ready" {
		t.Fatalf("simulation while the simulator starts = %v, want simulator_not_ready", simErr)
	}

	cfg, err := h.api.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AllowRPCSimulationFallback = true
	if err := h.api.executionStore.SetExecutionConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	rt, err = h.api.openChain(ctx, core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	_, simErr = rt.simulator.Simulate(context.Background(), sim.Request{})
	rt.close()
	if errors.As(paymentError(simErr), &apiErr) && apiErr.Code == "simulator_not_ready" {
		t.Fatal("with the provider fallback on, the router must try the provider, not stop at simulator_not_ready")
	}
}

// unavailableRelay is a relay that did not start.
type unavailableRelay struct{}

func (unavailableRelay) Available() bool { return false }
func (unavailableRelay) OpenSession(*egress.RPCEndpoint, string, string) (string, func()) {
	return "", func() {}
}

// TestSimulationErrorNamesTheMissingPart: no simulator, a relay that is down
// while the simulator is set up, and a run that fails at step 2 each get
// their own plain message, and the step case names the step number.
func TestSimulationErrorNamesTheMissingPart(t *testing.T) {
	ctx := core.WithRef(t.Context(), "missing-part-test")
	h := newTestHarness(t)
	activeAnvil(t, h, anvilNode(t))
	simulate := func() *APIError {
		t.Helper()
		rt, err := h.api.openChain(ctx, core.Anvil)
		if err != nil {
			t.Fatal(err)
		}
		defer rt.close()
		_, simErr := rt.simulator.Simulate(ctx, sim.Request{})
		var apiErr *APIError
		if !errors.As(paymentError(simErr), &apiErr) {
			t.Fatalf("paymentError(%v) is not an API error", simErr)
		}
		return apiErr
	}
	messages := map[string]string{}

	setSimMode(t, h, store.ModeOff)
	off := simulate()
	if off.Code != "simulator_off" {
		t.Fatalf("no simulator: %s %q", off.Code, off.Message)
	}
	messages[off.Code] = off.Message

	// The user's own simulator is set up, but the relay that gives it the
	// network's state did not start.
	cfg, err := h.api.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SimMode, cfg.SimAnvilURL = store.ModeOwn, "http://127.0.0.1:49311"
	if err := h.api.executionStore.SetExecutionConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	h.api.simRelay = unavailableRelay{}
	relay := simulate()
	if relay.Code != "simulator_relay_down" {
		t.Fatalf("relay down: %s %q; the simulator is set up, so it must not say it is off", relay.Code, relay.Message)
	}
	messages[relay.Code] = relay.Message

	step := simulationAvailabilityError(fmt.Errorf("prepare: %w", &sim.StepError{Step: 2, Name: "eth_chainId", Code: -32603}))
	if step.Code != "simulation_failed" || !strings.Contains(step.Message, "step 2 of") || !strings.Contains(step.Message, "-32603") {
		t.Fatalf("failed step: %s %q; want the step number and the code", step.Code, step.Message)
	}
	messages[step.Code] = step.Message

	notReady := simulationAvailabilityError(fmt.Errorf("%w: %w", sim.ErrUnavailable, sim.ErrAnvilUnreachable))
	if notReady.Code != "simulator_not_ready" {
		t.Fatalf("unreachable simulator: %s %q", notReady.Code, notReady.Message)
	}
	messages[notReady.Code] = notReady.Message

	seen := map[string]bool{}
	for code, msg := range messages {
		if seen[msg] || strings.ContainsAny(msg, "/~_") || strings.Contains(msg, "Execution settings") {
			t.Errorf("%s message %q is not its own plain sentence", code, msg)
		}
		seen[msg] = true
	}
}

func serviceViewOf(resp GetStatusResponse, s ServiceName) ServiceView {
	for _, v := range resp.Services {
		if v.Service == s {
			return v
		}
	}
	return ServiceView{}
}

// TestDeadHelperHostAddsNoWait: a helper host that never comes up costs a local chat, a
// chain read on this Mac and the status nothing. Only the worker opens the host, and an
// operation reads a snapshot only on a lease that the worker holds.
func TestDeadHelperHostAddsNoWait(t *testing.T) {
	ctx := core.WithRef(t.Context(), "dead-host-test")
	h := newTestHarness(t)
	llama := newFakeLlama(t, replyWith("Gas is the fee for computation."))
	activateLoopbackModel(t, h, llama.srv)
	activeAnvil(t, h, anvilNode(t))
	h.api.simRelay = fakeRelay{}

	const wait = time.Second
	port := &fakeHostPort{host: &fakeHelperHost{}, connectErr: func(int) error { return ErrHelperHostNotRunning }}
	h.api.attachHelperHost(port, wait)
	h.api.serviceWatchEvery = 20 * time.Millisecond
	// One backoff step lasts longer than this test, so every open after the first would be
	// an operation's.
	h.api.helperHost.retryMin = time.Minute
	// The simulator is included by default, so the worker opens the host at once.
	SyncStartupServices(ctx, h.api)
	waitFor(t, "the worker's open", func() bool { opens, _ := port.counts(); return opens == 1 })

	quick := func(what string, op func()) {
		t.Helper()
		start := time.Now()
		op()
		if d := time.Since(start); d > wait/4 {
			t.Errorf("%s took %v while the helper host does not start; it must not wait for it", what, d)
		}
	}
	quick("a local chat", func() {
		if done := sendAndWait(t, h, newConversation(t, h), "What is gas?", "dead-host-chat"); done.State != "answered" {
			t.Errorf("local chat: %+v", done)
		}
	})
	quick("a chain read on this Mac", func() {
		rt, err := h.api.openChain(ctx, core.Anvil)
		if err != nil {
			t.Errorf("openChain: %v", err)
			return
		}
		rt.close()
	})
	var resp GetStatusResponse
	quick("the status", func() {
		var err error
		if resp, err = h.api.GetStatus(ctx, GetStatusRequest{}); err != nil {
			t.Error(err)
		}
	})
	if v := serviceViewOf(resp, ServiceSim); v.State != RowStarting || v.CanRestart {
		t.Errorf("simulator while the worker opens the helper = %+v, want starting", v)
	}

	// After the worker's open fails, the status says so at once.
	time.Sleep(wait + 100*time.Millisecond)
	quick("the status after a failed open", func() {
		var err error
		if resp, err = h.api.GetStatus(ctx, GetStatusRequest{}); err != nil {
			t.Error(err)
		}
	})
	if v := serviceViewOf(resp, ServiceSim); v.State != RowStopped || v.Message != "Access Layer could not start its background helper." {
		t.Errorf("simulator after a failed open = %+v", v)
	}
	if opens, _ := port.counts(); opens != 1 {
		t.Fatalf("opens = %d; only the worker opens the helper host, once per backoff step", opens)
	}
}

// TestBuildWithoutHelperHost: a build with no bundled helper, such as the
// development build, says so and offers no restart that cannot work.
func TestBuildWithoutHelperHost(t *testing.T) {
	ctx := core.WithRef(t.Context(), "no-helper-test")
	h := newTestHarness(t)
	port := &fakeHostPort{
		host:       &fakeHelperHost{},
		connectErr: func(int) error { return ErrHelperHostNotRunning },
		openErr:    ErrNoHelperHost,
	}
	h.api.attachHelperHost(port, time.Second)
	h.api.serviceWatchEvery = 20 * time.Millisecond
	SyncStartupServices(ctx, h.api)
	waitFor(t, "the worker's open", func() bool { opens, _ := port.counts(); return opens == 1 })
	var v ServiceView
	waitFor(t, "the status after the open", func() bool {
		resp, err := h.api.GetStatus(ctx, GetStatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		v = serviceViewOf(resp, ServiceSim)
		return v.State == RowStopped
	})
	if v.Message != "This copy of Access Layer has no background helper." || v.CanRestart {
		t.Errorf("simulator in a build without a helper = %+v", v)
	}
}
