package app

import (
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// localnetNode is a test chain 31337 that answers the reads the app makes
// and anvil_setBalance, and records every balance it is told to set.
type localnetNode struct {
	*chainNode
	mu       sync.Mutex
	chainHex string
	balance  string
	// deployed maps a token address to its decimals; other addresses hold no code.
	deployed map[string]uint8
	sets     [][]string
}

func newLocalnetNode(t *testing.T) *localnetNode {
	t.Helper()
	header := loadRPCFixtureJSON(t, "anvil-amsterdam-block.json")
	n := &localnetNode{chainHex: "0x7a69", balance: "0x1", deployed: map[string]uint8{}}
	n.chainNode = newChainNode(t, func(method string, params []json.RawMessage) (any, *rpcErrorBody) {
		n.mu.Lock()
		defer n.mu.Unlock()
		arg := func(i int) string {
			var s string
			if i < len(params) {
				_ = json.Unmarshal(params[i], &s)
			}
			return strings.ToLower(s)
		}
		switch method {
		case "eth_chainId":
			return n.chainHex, nil
		case "eth_getBlockByNumber":
			return header, nil
		case "eth_getBalance":
			return n.balance, nil
		case "eth_getCode":
			if _, ok := n.deployed[arg(0)]; ok {
				return "0x6000", nil
			}
			return "0x", nil
		case "eth_call":
			var call struct{ To string }
			_ = json.Unmarshal(params[0], &call)
			if d, ok := n.deployed[strings.ToLower(call.To)]; ok {
				return "0x" + strings.Repeat("0", 62) + strconv.FormatUint(uint64(d)+0x100, 16)[1:], nil
			}
			return nil, &rpcErrorBody{Code: 3, Message: "execution reverted"}
		case "anvil_setBalance":
			n.sets = append(n.sets, []string{arg(0), arg(1)})
			return nil, nil
		}
		return nil, &rpcErrorBody{Code: -32601, Message: "Method not found"}
	})
	return n
}

func (n *localnetNode) port(t *testing.T) int {
	t.Helper()
	_, p, err := net.SplitHostPort(n.addr())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(p)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func (n *localnetNode) balanceSets() [][]string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.sets)
}

func setLocalnetPort(t *testing.T, h *testHarness, port int) {
	t.Helper()
	cfg, err := h.api.executionStore.GetExecutionConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cfg.LocalnetPort = port
	if err := h.api.executionStore.SetExecutionConfig(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
}

func localnetPort(t *testing.T, h *testHarness) int {
	t.Helper()
	cfg, err := h.api.executionStore.GetExecutionConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return cfg.LocalnetPort
}

// saveProfile stores p with url in the Keychain.
func saveProfile(t *testing.T, h *testHarness, p store.RPCProfile, url string, active bool) {
	t.Helper()
	sec := secrets.New([]byte(url))
	defer sec.Zero()
	if err := h.secrets.Put(t.Context(), p.SecretRef, sec); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(t.Context(), p, active); err != nil {
		t.Fatal(err)
	}
}

// bundledLocalnet makes node the bundled local test network: its port is
// saved, its profile is active, and the host reports it ready.
func bundledLocalnet(t *testing.T, h *testHarness, host *fakeHelperHost, node *localnetNode) store.RPCProfile {
	t.Helper()
	setLocalnetPort(t, h, node.port(t))
	p := store.RPCProfile{
		ID: "localnet", Label: "Local test network", ChainID: core.Anvil, SafeOrigin: node.URL,
		SecretRef: "00000000000000000000000000000007", CreatedAtMs: 100, UpdatedAtMs: 100,
	}
	saveProfile(t, h, p, node.URL, true)
	host.setServices(HostServiceStatus{Service: ServiceLocalnet, State: "ready", Addr: node.addr()})
	return p
}

func localnetApplies(host *fakeHelperHost) []ServiceApply {
	var out []ServiceApply
	for _, a := range host.applies() {
		if a.Service == ServiceLocalnet {
			out = append(out, a)
		}
	}
	return out
}

func newLocalnetHarness(t *testing.T) (*testHarness, *fakeHelperHost) {
	t.Helper()
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	leaseHelperHost(t, h)
	setSimMode(t, h, store.ModeOff)
	h.api.localnetWait = 2 * time.Second
	if _, err := h.api.SetWatchAddress(t.Context(), SetWatchAddressRequest{Address: (core.Address{0x71}).Checksum()}); err != nil {
		t.Fatal(err)
	}
	return h, host
}

// On the local test network the chat lists only the tokens whose contract
// exists, so the user sees no error for a listed token that holds no code.
func TestBalanceHidesUndeployedTokens(t *testing.T) {
	ctx := core.WithRef(t.Context(), "localnet-tokens-test")
	h, host := newLocalnetHarness(t)
	node := newLocalnetNode(t)
	node.balance = "0x1bc16d674ec80000"
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	// The chain 31337 list describes a mainnet copy (chain design 5.1), so a plain local
	// chain holds only the token that the test deploys.
	dai, _ := reg.BySymbol("DAI")
	node.deployed[dai.Address.LowerHex()] = dai.Decimals
	bundledLocalnet(t, h, host, node)

	coord, screened, err := h.api.screenUserTurn(ctx, newConversation(t, h), 1, "What is my balance?", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	scope := toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 0), screened: screened}
	catalog, err := scope.catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(scope.assets, []string{"ETH", "DAI"}) {
		t.Fatalf("assets = %v, want ETH and the deployed DAI, without USDC", scope.assets)
	}
	if text := scope.environment(ctx, ""); !strings.Contains(text, "network: Anvil; assets: ETH, DAI\n") || strings.Contains(text, "USDC") {
		t.Fatalf("environment = %q", text)
	}
	tool, ok := catalog.Lookup(chainBalanceTool)
	if !ok {
		t.Fatal("balance tool missing")
	}
	args := tool.Params()
	usdc := json.RawMessage(`{"account":"[MY_WALLET]","assets":["USDC"]}`)
	if err := model.ValidateArgs(args, usdc); err != nil {
		t.Fatal(err)
	}
	// USDC has no contract deployed on this localnet, so requesting it returns an error result.
	if res, err := tool.Exec(ctx, model.Call{Args: usdc}); err != nil || res.Status != turn.StatusError || res.Code != "unsupported_asset" {
		t.Fatalf("USDC on the local test network = %+v, %v; want an unsupported_asset error result", res, err)
	}
	// Omitting assets reads all deployed assets on the local test network (ETH and DAI).
	res, err := tool.Exec(ctx, model.Call{Args: json.RawMessage(`{"account":"[MY_WALLET]"}`)})
	if err != nil || res.Status != turn.StatusOK {
		t.Fatalf("balance on the local test network: %+v, %v", res, err)
	}
	var got struct{ Balances []string }
	if err := json.Unmarshal(res.Data, &got); err != nil || !slices.Contains(got.Balances, "2 ETH") || strings.Contains(string(res.Data), "USDC") {
		t.Fatalf("balance = %s, want 2 ETH without USDC", res.Data)
	}
}

func TestAddTestETHOnlyOnBundledLocalnet(t *testing.T) {
	ctx := t.Context()
	h, host := newLocalnetHarness(t)
	bundled := newLocalnetNode(t)
	own := newLocalnetNode(t)

	// The user's own Anvil on chain 31337 is not the bundled service.
	setLocalnetPort(t, h, bundled.port(t))
	saveProfile(t, h, store.RPCProfile{
		ID: "own-anvil", Label: "Anvil", ChainID: core.Anvil, SafeOrigin: own.URL,
		SecretRef: "00000000000000000000000000000008", CreatedAtMs: 100, UpdatedAtMs: 100,
	}, own.URL, true)
	host.setServices(HostServiceStatus{Service: ServiceLocalnet, State: "ready", Addr: bundled.addr()})
	_, err := h.api.AddLocalnetTestETH(ctx, AddLocalnetTestETHRequest{})
	requireCode(t, "AddLocalnetTestETH on the user's own Anvil", err, "localnet_only")

	// Sepolia.
	addProfile(t, h, "sepolia", core.Sepolia, true)
	_, err = h.api.AddLocalnetTestETH(ctx, AddLocalnetTestETHRequest{})
	requireCode(t, "AddLocalnetTestETH on Sepolia", err, "localnet_only")
	if len(own.balanceSets()) != 0 || len(bundled.balanceSets()) != 0 {
		t.Fatal("a refused request set a balance")
	}

	// The bundled service, but the host reports it on another address, or the
	// node answers as another chain.
	bundledLocalnet(t, h, host, bundled)
	host.setServices(HostServiceStatus{Service: ServiceLocalnet, State: "ready", Addr: own.addr()})
	_, err = h.api.AddLocalnetTestETH(ctx, AddLocalnetTestETHRequest{})
	requireCode(t, "AddLocalnetTestETH with the service on another address", err, "localnet_only")
	host.setServices(HostServiceStatus{Service: ServiceLocalnet, State: "starting"})
	_, err = h.api.AddLocalnetTestETH(ctx, AddLocalnetTestETHRequest{})
	requireCode(t, "AddLocalnetTestETH while the service starts", err, "localnet_not_ready")
	host.setServices(HostServiceStatus{Service: ServiceLocalnet, State: "ready", Addr: bundled.addr()})
	bundled.mu.Lock()
	bundled.chainHex = "0xaa36a7"
	bundled.mu.Unlock()
	_, err = h.api.AddLocalnetTestETH(ctx, AddLocalnetTestETHRequest{})
	requireCode(t, "AddLocalnetTestETH against a node of another chain", err, "localnet_only")
	if len(bundled.balanceSets()) != 0 {
		t.Fatal("a refused request set a balance")
	}

	bundled.mu.Lock()
	bundled.chainHex = "0x7a69"
	bundled.mu.Unlock()
	res, err := h.api.AddLocalnetTestETH(ctx, AddLocalnetTestETHRequest{})
	if err != nil {
		t.Fatalf("AddLocalnetTestETH on the bundled service: %v", err)
	}
	wallet := (core.Address{0x71}).LowerHex()
	if sets := bundled.balanceSets(); len(sets) != 1 || !slices.Equal(sets[0], []string{wallet, "0x8ac7230489e80001"}) {
		t.Fatalf("anvil_setBalance calls = %v, want one for %s with 1 wei plus 10 ETH", sets, wallet)
	}
	if res.Wei != "10000000000000000001" || res.Address != (core.Address{0x71}).Checksum() {
		t.Fatalf("response = %+v", res)
	}
	for _, m := range bundled.seen() {
		if strings.HasPrefix(m, "anvil_") && m != "anvil_setBalance" {
			t.Fatalf("unexpected admin call %s", m)
		}
	}
}

func TestResetLocalnetNeedsConfirm(t *testing.T) {
	ctx := t.Context()
	h, host := newLocalnetHarness(t)
	node := newLocalnetNode(t)
	bundledLocalnet(t, h, host, node)
	if err := h.api.syncServices(ctx); err != nil {
		t.Fatal(err)
	}
	port := node.port(t)
	if got := localnetApplies(host); len(got) != 1 || got[0] != (ServiceApply{Service: ServiceLocalnet, On: true, Port: port}) {
		t.Fatalf("localnet applies = %+v, want the saved port", got)
	}

	h.prompter.confirmAllow = false
	_, err := h.api.ResetLocalnet(ctx, ResetLocalnetRequest{})
	requireCode(t, "declined ResetLocalnet", err, "canceled")
	if got := localnetApplies(host); len(got) != 1 {
		t.Fatalf("a declined reset sent %+v", got[1:])
	}
	dialog := h.prompter.lastConfirm()
	if !dialog.Destructive || !strings.Contains(dialog.Message, "MetaMask") {
		t.Fatalf("reset dialog = %+v, want a destructive dialog that names MetaMask", dialog)
	}

	h.prompter.confirmAllow = true
	if _, err := h.api.ResetLocalnet(ctx, ResetLocalnetRequest{}); err != nil {
		t.Fatalf("approved ResetLocalnet: %v", err)
	}
	got := localnetApplies(host)
	if len(got) != 2 || got[1] != (ServiceApply{Service: ServiceLocalnet, On: true, Port: port, ResetState: true}) {
		t.Fatalf("localnet applies = %+v, want one reset on the saved port", got)
	}
	// The reset is not sent again: neither by the next sync nor to a new host.
	if err := h.api.syncServices(ctx); err != nil {
		t.Fatal(err)
	}
	if got := localnetApplies(host); len(got) != 2 {
		t.Fatalf("a sync after the reset sent %+v", got[2:])
	}
	h.api.servicesReopened()
	if err := h.api.syncServices(ctx); err != nil {
		t.Fatal(err)
	}
	got = localnetApplies(host)
	if last := got[len(got)-1]; last != (ServiceApply{Service: ServiceLocalnet, On: true, Port: port}) {
		t.Fatalf("apply to a new host = %+v; a new host must keep the state", last)
	}
	if localnetPort(t, h) != port {
		t.Fatal("a reset without a port conflict moved the port")
	}

	// Only the bundled service can be reset.
	addProfile(t, h, "sepolia", core.Sepolia, true)
	_, err = h.api.ResetLocalnet(ctx, ResetLocalnetRequest{})
	requireCode(t, "ResetLocalnet on Sepolia", err, "localnet_only")
}

// When another program holds the saved port, an approved reset moves the
// service to a new port and updates its network (ruling 24).
func TestResetLocalnetMovesThePortOnlyWhenTaken(t *testing.T) {
	ctx := t.Context()
	h, host := newLocalnetHarness(t)
	oldNode, newNode := newLocalnetNode(t), newLocalnetNode(t)
	p := bundledLocalnet(t, h, host, oldNode)
	host.setServices(HostServiceStatus{Service: ServiceLocalnet, State: "stopped", Reason: "port_taken"})
	if err := h.api.syncServices(ctx); err != nil {
		t.Fatal(err)
	}
	resp, err := h.api.GetStatus(ctx, GetStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if v := serviceViewMust(t, resp, ServiceLocalnet); v.State != RowStopped || !strings.Contains(v.Message, "Reset") || v.CanRestart {
		t.Fatalf("localnet view with its port taken = %+v, want stopped offering Reset and no Restart", v)
	}
	if row := statusRowOf(t, resp, "network"); row.State != RowStopped || !strings.Contains(row.Message, "Reset") {
		t.Fatalf("network row with the port taken = %+v", row)
	}

	// The host starts the service on a free port once it gets the reset.
	host.mu.Lock()
	host.onRequest = func(req hostRequest) {
		if a := req.Apply; a != nil && a.Service == ServiceLocalnet && a.ResetState && a.Port == 0 {
			host.setServices(HostServiceStatus{Service: ServiceLocalnet, State: "ready", Addr: newNode.addr()})
		}
	}
	host.mu.Unlock()
	if _, err := h.api.ResetLocalnet(ctx, ResetLocalnetRequest{}); err != nil {
		t.Fatalf("ResetLocalnet with the port taken: %v", err)
	}
	if got := localnetPort(t, h); got != newNode.port(t) {
		t.Fatalf("saved port = %d, want the new port %d", got, newNode.port(t))
	}
	moved, err := h.store.GetRPCProfile(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if moved.SafeOrigin != newNode.URL || moved.ChainID != core.Anvil {
		t.Fatalf("profile after the move = %+v, want %s", moved, newNode.URL)
	}
	if st, _ := h.store.GetSettings(ctx); st.ActiveRPCID != p.ID {
		t.Fatalf("active network = %q, want the moved profile", st.ActiveRPCID)
	}
	raw, err := h.api.loadChainURL(ctx, moved)
	if err != nil || string(raw) != newNode.URL {
		t.Fatalf("Keychain URL = %q, %v; want %s", raw, err, newNode.URL)
	}
	before := localnetApplies(host)
	if last := before[len(before)-1]; !last.ResetState || last.Port != 0 {
		t.Fatalf("localnet applies = %+v, want a reset with port 0 last", before)
	}
	// The host already runs the service on the new port: no restart follows.
	if err := h.api.syncServices(ctx); err != nil {
		t.Fatal(err)
	}
	if got := localnetApplies(host); len(got) != len(before) {
		t.Fatalf("a sync after the move sent %+v", got[len(before):])
	}
	// A new host gets the new port and keeps the state.
	h.api.servicesReopened()
	if err := h.api.syncServices(ctx); err != nil {
		t.Fatal(err)
	}
	got := localnetApplies(host)
	if last := got[len(got)-1]; last != (ServiceApply{Service: ServiceLocalnet, On: true, Port: newNode.port(t)}) {
		t.Fatalf("apply to a new host = %+v", last)
	}
}

func TestLocalnetPortSavedAfterFirstStart(t *testing.T) {
	ctx := t.Context()
	h, host := newLocalnetHarness(t)
	node := newLocalnetNode(t)
	host.setServices(HostServiceStatus{Service: ServiceLocalnet, State: "ready", Addr: node.addr()})
	if localnetPort(t, h) != 0 {
		t.Fatal("test setup: a port is saved already")
	}
	if res, err := h.api.ActivateNetworkPreset(ctx, ActivateNetworkPresetRequest{Preset: PresetLocalnet}); err != nil || !res.Activated {
		t.Fatalf("ActivateNetworkPreset(localnet) = %+v, %v", res, err)
	}
	port := node.port(t)
	if got := localnetPort(t, h); got != port {
		t.Fatalf("saved port = %d, want the reported %d", got, port)
	}
	got := localnetApplies(host)
	if len(got) != 1 || got[0] != (ServiceApply{Service: ServiceLocalnet, On: true}) {
		t.Fatalf("localnet applies = %+v, want one first start with port 0", got)
	}
	// The saved port does not restart the running service.
	if err := h.api.syncServices(ctx); err != nil {
		t.Fatal(err)
	}
	if got := localnetApplies(host); len(got) != 1 {
		t.Fatalf("a sync after the first start sent %+v", got[1:])
	}
	// A new host gets the saved port.
	h.api.servicesReopened()
	if err := h.api.syncServices(ctx); err != nil {
		t.Fatal(err)
	}
	got = localnetApplies(host)
	if last := got[len(got)-1]; last != (ServiceApply{Service: ServiceLocalnet, On: true, Port: port}) {
		t.Fatalf("apply to a new host = %+v, want the saved port %d", last, port)
	}
}

func TestActivateLocalnetPresetCreatesProfileOnReportedPort(t *testing.T) {
	ctx := t.Context()
	h, host := newLocalnetHarness(t)
	reader := &presetProbeReader{}
	h.api.chainReader = reader
	node := newLocalnetNode(t)
	host.setServices(HostServiceStatus{Service: ServiceLocalnet, State: "ready", Addr: node.addr()})

	res, err := h.api.ActivateNetworkPreset(ctx, ActivateNetworkPresetRequest{Preset: PresetLocalnet})
	if err != nil || !res.Activated || res.Profile == nil {
		t.Fatalf("ActivateNetworkPreset(localnet) = %+v, %v", res, err)
	}
	p := res.Profile
	if p.SafeOrigin != node.URL || p.ChainID != uint64(core.Anvil) || !p.IsActive {
		t.Fatalf("profile = %+v, want the active chain 31337 profile on %s", p, node.URL)
	}
	if got := reader.probes(); len(got) != 1 || got[0] != node.URL || reader.chains[0] != core.Anvil {
		t.Fatalf("RPC tests reached %v on %v, want one test of %s on chain 31337", got, reader.chains, node.URL)
	}
	dialog := h.prompter.lastConfirm()
	if !strings.Contains(dialog.Detail, node.URL) || !strings.Contains(dialog.Detail, "31337") {
		t.Fatalf("dialog detail %q does not name the address and chain", dialog.Detail)
	}
	stored, err := h.store.GetRPCProfile(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := h.api.loadChainURL(ctx, stored); err != nil || string(raw) != node.URL {
		t.Fatalf("Keychain holds %q, %v", raw, err)
	}
	resp, err := h.api.GetStatus(ctx, GetStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if v := serviceViewMust(t, resp, ServiceLocalnet); v.Mode != store.ModeIncluded || v.State != RowReady {
		t.Fatalf("localnet view = %+v, want included and ready", v)
	}
	if row := statusRowOf(t, resp, "network"); row.State != RowReady || !strings.Contains(row.Message, "local test network") {
		t.Fatalf("network row = %+v", row)
	}

	// Picking it again keeps one profile.
	again, err := h.api.ActivateNetworkPreset(ctx, ActivateNetworkPresetRequest{Preset: PresetLocalnet})
	if err != nil || !again.Activated || again.Profile.ID != p.ID {
		t.Fatalf("second activation = %+v, %v", again, err)
	}
	if rpcs, _ := h.store.ListRPCProfiles(ctx); len(rpcs) != 1 {
		t.Fatalf("%d networks after picking the preset twice", len(rpcs))
	}

	// Declined: nothing is saved and the service stops.
	h2, host2 := newLocalnetHarness(t)
	host2.setServices(HostServiceStatus{Service: ServiceLocalnet, State: "ready", Addr: node.addr()})
	h2.prompter.confirmAllow = false
	if res, err := h2.api.ActivateNetworkPreset(ctx, ActivateNetworkPresetRequest{Preset: PresetLocalnet}); err != nil || res.Activated {
		t.Fatalf("declined activation = %+v, %v", res, err)
	}
	if rpcs, _ := h2.store.ListRPCProfiles(ctx); len(rpcs) != 0 {
		t.Fatalf("a declined activation saved %d networks", len(rpcs))
	}
	if a, ok := lastApply(host2, ServiceLocalnet); !ok || a.On {
		t.Fatalf("last localnet apply after a decline = %+v, want off", a)
	}
}

// The worker keeps syncing while the preset waits for the service and the
// dialog. A pending flag keeps the plan on, so no sync stops the first start
// (ruling 23).
func TestLocalnetPresetStartSurvivesTheWatcher(t *testing.T) {
	ctx := t.Context()
	h, host := newLocalnetHarness(t)
	setTorMode(t, h, store.ModeIncluded, "")
	node := newLocalnetNode(t)
	host.setServices(
		HostServiceStatus{Service: ServiceTor, State: "starting"},
		HostServiceStatus{Service: ServiceLocalnet, State: "ready", Addr: node.addr()},
	)
	SyncStartupServices(ctx, h.api)
	waitFor(t, "the first Tor apply", func() bool { _, ok := lastApply(host, ServiceTor); return ok })
	h.prompter.onConfirm = func(ConfirmRequest) {
		// The worker and a direct sync run while the dialog is open.
		h.api.kickServices()
		if err := h.api.syncServices(ctx); err != nil {
			t.Errorf("sync during activation: %v", err)
		}
	}
	h.prompter.confirmDelay = 200 * time.Millisecond

	if res, err := h.api.ActivateNetworkPreset(ctx, ActivateNetworkPresetRequest{Preset: PresetLocalnet}); err != nil || !res.Activated {
		t.Fatalf("ActivateNetworkPreset(localnet) = %+v, %v", res, err)
	}
	started := false
	for _, a := range localnetApplies(host) {
		if a.On {
			started = true
		} else if started {
			t.Fatalf("a sync stopped the local test network during activation: %+v", localnetApplies(host))
		}
	}
	if !started {
		t.Fatal("the local test network never started")
	}
}

// After a crash past the restart limit, an equal apply does nothing, so the
// preset asks the host to restart the service once.
func TestLocalnetPresetRestartsAServiceAtItsLimit(t *testing.T) {
	ctx := t.Context()
	h, host := newLocalnetHarness(t)
	node := newLocalnetNode(t)
	p := bundledLocalnet(t, h, host, node)
	addProfile(t, h, "sepolia", core.Sepolia, true)
	host.setServices(HostServiceStatus{Service: ServiceLocalnet, State: "stopped", Reason: "restart_limit"})
	host.mu.Lock()
	host.onRequest = func(req hostRequest) {
		if req.Op == "restart" && req.Service == ServiceLocalnet {
			host.setServices(HostServiceStatus{Service: ServiceLocalnet, State: "ready", Addr: node.addr()})
		}
	}
	host.mu.Unlock()
	res, err := h.api.ActivateNetworkPreset(ctx, ActivateNetworkPresetRequest{Preset: PresetLocalnet})
	if err != nil || !res.Activated || res.Profile.ID != p.ID {
		t.Fatalf("ActivateNetworkPreset(localnet) = %+v, %v", res, err)
	}
	if n := host.count("restart"); n != 1 {
		t.Fatalf("restart requests = %d, want 1", n)
	}

	// A port held by another program is not restarted: Reset moves it.
	h2, host2 := newLocalnetHarness(t)
	bundledLocalnet(t, h2, host2, node)
	addProfile(t, h2, "sepolia", core.Sepolia, true)
	host2.setServices(HostServiceStatus{Service: ServiceLocalnet, State: "stopped", Reason: "port_taken"})
	_, err = h2.api.ActivateNetworkPreset(ctx, ActivateNetworkPresetRequest{Preset: PresetLocalnet})
	requireCode(t, "ActivateNetworkPreset with the port taken", err, "localnet_not_ready")
	var apiErr *APIError
	if errors.As(err, &apiErr) && !strings.Contains(apiErr.Message, "Reset") {
		t.Fatalf("port taken message %q does not offer Reset", apiErr.Message)
	}
	if n := host2.count("restart"); n != 0 {
		t.Fatalf("restart requests with the port taken = %d", n)
	}
}

func TestLocalnetOffWhenAnotherNetworkIsActive(t *testing.T) {
	ctx := t.Context()
	h, host := newLocalnetHarness(t)
	node := newLocalnetNode(t)
	bundledLocalnet(t, h, host, node)
	if err := h.api.syncServices(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.RestartService(ctx, RestartServiceRequest{Service: ServiceLocalnet}); err != nil || host.count("restart") != 1 {
		t.Fatalf("RestartService(localnet) while active = %v, %d restarts", err, host.count("restart"))
	}
	addProfile(t, h, "sepolia", core.Sepolia, true)
	if err := h.api.syncServices(ctx); err != nil {
		t.Fatal(err)
	}
	if a, _ := lastApply(host, ServiceLocalnet); a.On {
		t.Fatalf("last localnet apply with Sepolia active = %+v, want off", a)
	}
	resp, err := h.api.GetStatus(ctx, GetStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if v := serviceViewMust(t, resp, ServiceLocalnet); v.Mode != store.ModeOff || v.State == RowNeedsSetup {
		t.Fatalf("localnet view with Sepolia active = %+v, want off and usable", v)
	}
	_, err = h.api.AddLocalnetTestETH(ctx, AddLocalnetTestETHRequest{})
	requireCode(t, "AddLocalnetTestETH with Sepolia active", err, "localnet_only")
	_, err = h.api.RestartService(ctx, RestartServiceRequest{Service: ServiceLocalnet})
	requireCode(t, "RestartService(localnet) while off", err, "invalid_params")
}
