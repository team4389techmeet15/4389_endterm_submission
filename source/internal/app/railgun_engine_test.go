package app

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/railgun"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// Engine calldata from internal/railgun's ethers vectors: a 0.25 USDC shield and a
// private transact on Sepolia.
const (
	engineVecShield   = "0x044a40c300000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000001111111111111111111111111111111111111111111111111111111111111111100000000000000000000000000000000000000000000000000000000000000000000000000000000000000001c7d4b196cb0c7b01d743fbc6116a902379c72380000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000003d0902222222222222222222222222222222222222222222222222222222222222222333333333333333333333333333333333333333333333333333333333333333344444444444444444444444444444444444444444444444444444444444444445555555555555555555555555555555555555555555555555555555555555555"
	engineVecTransact = "0xd8ae136a00000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000001000000000000000000000000000000000000000000000000000000000000002000000000000000000000000000000000000000000000000000000000000000010000000000000000000000000000000000000000000000000000000000000002000000000000000000000000000000000000000000000000000000000000000300000000000000000000000000000000000000000000000000000000000000040000000000000000000000000000000000000000000000000000000000000005000000000000000000000000000000000000000000000000000000000000000600000000000000000000000000000000000000000000000000000000000000070000000000000000000000000000000000000000000000000000000000000008aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa0000000000000000000000000000000000000000000000000000000000000220000000000000000000000000000000000000000000000000000000000000026000000000000000000000000000000000000000000000000000000000000002c0000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000001bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb0000000000000000000000000000000000000000000000000000000000000002ccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccdddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd0000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000aa36a70000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000e00000000000000000000000000000000000000000000000000000000000000001000000000000000000000000000000000000000000000000000000000000002001010101010101010101010101010101010101010101010101010101010101010202020202020202020202020202020202020202020202020202020202020202030303030303030303030303030303030303030303030303030303030303030304040404040404040404040404040404040404040404040404040404040404040505050505050505050505050505050505050505050505050505050505050505060606060606060606060606060606060606060606060606060606060606060600000000000000000000000000000000000000000000000000000000000001000000000000000000000000000000000000000000000000000000000000000140000000000000000000000000000000000000000000000000000000000000000212340000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000"
)

// fakeEngineBridge is a bridge whose background engine answers with canned calls.
type fakeEngineBridge struct {
	stubActionBridge
	mu       sync.Mutex
	running  bool
	started  []walletbridge.EngineRequest
	cmds     []walletbridge.EngineCommand
	replies  map[walletbridge.EngineCommandKind]walletbridge.EngineReply
	railguns []walletbridge.RailgunRequest
	busy     bool
	runErr   error         // returned by RunEngine when set
	gate     chan struct{} // when set, RunEngine waits for it to close
}

func (b *fakeEngineBridge) StartEngine(req walletbridge.EngineRequest) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if req.SpendingKey != nil {
		k := *req.SpendingKey
		req.SpendingKey = &k
	}
	b.started = append(b.started, req)
	b.running = true
	return walletbridge.ExpectedOrigin + "/engine#" + strings.Repeat("e", 64), nil
}
func (b *fakeEngineBridge) StopEngine() { b.mu.Lock(); b.running = false; b.mu.Unlock() }
func (b *fakeEngineBridge) EngineRunning() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.running
}
func (b *fakeEngineBridge) EngineStatus() walletbridge.EngineStatus {
	return walletbridge.EngineStatus{Running: b.EngineRunning()}
}
func (b *fakeEngineBridge) RunEngine(_ context.Context, cmd walletbridge.EngineCommand) (walletbridge.EngineReply, error) {
	b.mu.Lock()
	gate := b.gate
	b.mu.Unlock()
	if gate != nil && cmd.Kind != walletbridge.EngineSync {
		<-gate
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if cmd.SpendingKey != nil {
		k := *cmd.SpendingKey
		cmd.SpendingKey = &k
	}
	b.cmds = append(b.cmds, cmd)
	if b.runErr != nil {
		return walletbridge.EngineReply{}, b.runErr
	}
	if b.busy {
		return walletbridge.EngineReply{}, walletbridge.ErrEngineBusy
	}
	r, ok := b.replies[cmd.Kind]
	if !ok {
		return walletbridge.EngineReply{}, &walletbridge.ErrEngineCommand{Code: "railgun_failed"}
	}
	return r, nil
}
func (b *fakeEngineBridge) StartRailgun(_ context.Context, _ string, req walletbridge.RailgunRequest) (walletbridge.Operation, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.railguns = append(b.railguns, req)
	return walletbridge.Operation{OperationID: "op-send", Kind: walletbridge.KindRailgun, TargetChainID: core.Sepolia}, nil
}
func (b *fakeEngineBridge) commands(kind walletbridge.EngineCommandKind) []walletbridge.EngineCommand {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []walletbridge.EngineCommand
	for _, c := range b.cmds {
		if c.Kind == kind {
			out = append(out, c)
		}
	}
	return out
}

// engineHost adds the hidden engine view to the harness's browser port.
type engineHost struct {
	BrowserLauncher
	mu     sync.Mutex
	opened []string
	closed int
}

func (h *engineHost) OpenEnginePage(_ context.Context, url string) error {
	h.mu.Lock()
	h.opened = append(h.opened, url)
	h.mu.Unlock()
	return nil
}
func (h *engineHost) CloseEnginePage() {
	h.mu.Lock()
	h.closed++
	h.mu.Unlock()
}

func mustDecodeHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRailgunEngineSyncShieldTransfer(t *testing.T) {
	f, _ := newRailgunOpsFixture(t)
	ctx := context.Background()
	usdc := mustAppAddr(t, "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238")
	amount := core.UnitsFromUint64(250000)
	eb := &fakeEngineBridge{replies: map[walletbridge.EngineCommandKind]walletbridge.EngineReply{
		walletbridge.EngineSync: {},
		walletbridge.EngineShield: {Calls: []walletbridge.RailgunCall{
			{To: usdc, Data: railgun.ApproveCalldata(railgun.SepoliaProxy, amount)},
			{To: railgun.SepoliaProxy, Data: mustDecodeHex(t, engineVecShield)},
		}},
		walletbridge.EngineTransfer: {Calls: []walletbridge.RailgunCall{{To: railgun.SepoliaProxy, Data: mustDecodeHex(t, engineVecTransact)}}},
	}}
	host := &engineHost{BrowserLauncher: f.h.api.browser}
	f.h.api.actionBridge = eb
	f.h.api.browser = host

	// Sync runs in the background engine: no browser operation.
	resp, err := f.h.api.RailgunSync(ctx, RailgunWalletRequest{})
	if err != nil || !resp.Background || resp.Operation.OperationID != "" {
		t.Fatalf("sync: %+v %v", resp, err)
	}
	if len(eb.started) != 1 || len(host.opened) != 1 || !strings.HasPrefix(host.opened[0], walletbridge.ExpectedOrigin+"/engine#") {
		t.Fatalf("engine not started: %d %v", len(eb.started), host.opened)
	}
	keys, err := f.h.api.railgunKeys(ctx, core.Sepolia, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	defer keys.Zero()
	start := eb.started[0]
	// The spending public key is not known yet, so the engine gets the spending key once.
	if start.ViewingKey != keys.Viewing || start.SpendingKey == nil || *start.SpendingKey != keys.Spending || start.SpendingPublicKey != "" {
		t.Fatal("engine keys")
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(eb.commands(walletbridge.EngineSync)) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(eb.commands(walletbridge.EngineSync)) == 0 {
		t.Fatal("no sync command")
	}
	// A second ensure does not restart a running engine.
	if err := f.h.api.ensureRailgunEngine(ctx); err != nil || len(eb.started) != 1 {
		t.Fatalf("restart: %v, %d", err, len(eb.started))
	}

	// The engine's report becomes the stored state.
	zk := core.EncodeZkAddress([32]byte{1}, [32]byte(keys.ViewingPublicKey()), 0)
	spendPub := strings.Repeat("ab", 64)
	start.OnReport(ctx, walletbridge.RailgunResult{Action: walletbridge.RailgunSync, ZkAddress: zk, SpendingPublicKey: spendPub, ScanComplete: true, ScanPercent: 100,
		Balances: []walletbridge.RailgunBalance{{Token: usdc, Spendable: core.UnitsFromUint64(1), Total: core.UnitsFromUint64(2)}}})
	view, err := f.h.api.GetRailgunWallet(ctx, RailgunWalletRequest{})
	if err != nil || !view.Synced || !view.ScanComplete || view.ZkAddress != zk || len(view.Balances) != 1 || view.Engine == nil || !view.Engine.Running {
		t.Fatalf("view after report: %+v %v", view, err)
	}

	// Shield: the engine builds, Go decodes and asks, the browser only sends.
	if _, err := f.h.api.RailgunShield(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "0.25"}); err != nil {
		t.Fatal(err)
	}
	sh := eb.commands(walletbridge.EngineShield)
	if len(sh) != 1 || sh[0].ShieldKey == nil || sh[0].SpendingKey != nil || sh[0].Token != usdc.Checksum() || sh[0].Amount.String() != "250000" {
		t.Fatalf("shield command: %+v", sh)
	}
	if c := f.h.prompter.lastConfirm(); c.Title != "Shield into your private balance?" {
		t.Fatalf("review: %+v", c)
	}
	if len(eb.railguns) != 1 {
		t.Fatalf("send operations: %d", len(eb.railguns))
	}
	send := eb.railguns[0]
	if send.Action != walletbridge.RailgunSend || len(send.Calls) != 2 || send.From != f.owner.Checksum() ||
		send.ViewingKey != ([32]byte{}) || send.ShieldKey != nil || send.SpendingKey != nil || send.Proxy == nil {
		t.Fatalf("send request: %+v", send)
	}

	// Calls that do not match the request are refused without a prompt or a send.
	confirms := len(f.h.prompter.confirms())
	eb.replies[walletbridge.EngineShield] = walletbridge.EngineReply{Calls: []walletbridge.RailgunCall{
		{To: usdc, Data: railgun.ApproveCalldata(railgun.SepoliaProxy, core.UnitsFromUint64(999999))},
		{To: railgun.SepoliaProxy, Data: mustDecodeHex(t, engineVecShield)},
	}}
	if _, err := f.h.api.RailgunShield(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "0.25"}); err == nil {
		t.Fatal("mismatched engine calls were sent")
	}
	if len(f.h.prompter.confirms()) != confirms || len(eb.railguns) != 1 {
		t.Fatal("mismatched calls reached the user or the wallet")
	}

	// Transfer: the spending key goes to the engine for this command only.
	if err := f.h.store.SetRailgunSettings(ctx, store.RailgunSettings{POIURL: "https://poi.example/", IndexerEnabled: true}); err != nil {
		t.Fatal(err)
	}
	other := core.EncodeZkAddress([32]byte{2}, [32]byte{3}, 0)
	if _, err := f.h.api.RailgunTransfer(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "1", Recipient: other}); err != nil {
		t.Fatal(err)
	}
	tr := eb.commands(walletbridge.EngineTransfer)
	if len(tr) != 1 || tr[0].SpendingKey == nil || *tr[0].SpendingKey != keys.Spending || tr[0].Recipient != other || tr[0].ShieldKey != nil {
		t.Fatalf("transfer command: %+v", tr)
	}
	if len(eb.railguns) != 2 || eb.railguns[1].Action != walletbridge.RailgunSend || len(eb.railguns[1].Calls) != 1 {
		t.Fatalf("transfer send: %+v", eb.railguns)
	}

	// A sent transaction's result asks the engine for a sync.
	syncs := len(eb.commands(walletbridge.EngineSync))
	if err := f.h.api.rememberRailgunResult(ctx, walletbridge.Result{Status: walletbridge.StatusOK, Kind: walletbridge.KindRailgun,
		Railgun: &walletbridge.RailgunResult{Action: walletbridge.RailgunSend, TxHash: "0x" + strings.Repeat("cd", 32)}}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for len(eb.commands(walletbridge.EngineSync)) == syncs && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(eb.commands(walletbridge.EngineSync)) == syncs {
		t.Fatal("no sync after the send")
	}

	// An engine failure is reported, not sent.
	delete(eb.replies, walletbridge.EngineShield)
	_, err = f.h.api.RailgunShield(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "0.25"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "railgun_engine_failed" {
		t.Fatalf("engine failure: %v", err)
	}
}

func TestRailgunWithoutEngineHostUsesTheTab(t *testing.T) {
	f, fb := newRailgunOpsFixture(t)
	ctx := context.Background()
	resp, err := f.h.api.RailgunSync(ctx, RailgunWalletRequest{})
	if err != nil || resp.Background || len(fb.got) != 1 || fb.got[0].Action != walletbridge.RailgunSync {
		t.Fatalf("tab sync: %+v %v", resp, err)
	}
	if view, _ := f.h.api.GetRailgunWallet(ctx, RailgunWalletRequest{}); view.Engine != nil {
		t.Fatal("engine view without an engine host")
	}
}

// A busy or stopped engine falls back to the browser-tab flow.
func TestRailgunEngineBusyFallsBackToTheTab(t *testing.T) {
	f, _ := newRailgunOpsFixture(t)
	ctx := context.Background()
	eb := &fakeEngineBridge{replies: map[walletbridge.EngineCommandKind]walletbridge.EngineReply{}, busy: true}
	f.h.api.actionBridge = eb
	f.h.api.browser = &engineHost{BrowserLauncher: f.h.api.browser}
	w, err := f.h.store.GetRailgunWallet(ctx, uint64(core.Sepolia), f.owner.Checksum())
	if err != nil {
		t.Fatal(err)
	}
	keys, _ := f.h.api.railgunKeys(ctx, core.Sepolia, f.owner)
	zk := core.EncodeZkAddress([32]byte{1}, [32]byte(keys.ViewingPublicKey()), 0)
	keys.Zero()
	if err := f.h.store.SetRailgunEngineState(ctx, uint64(core.Sepolia), w.Owner, zk, strings.Repeat("ab", 64), "", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.api.RailgunShield(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "0.25"}); err != nil {
		t.Fatal(err)
	}
	if len(eb.commands(walletbridge.EngineShield)) != 1 || len(eb.railguns) != 1 || eb.railguns[0].Action != walletbridge.RailgunShield {
		t.Fatalf("fallback: %d engine shields, sends %+v", len(eb.commands(walletbridge.EngineShield)), eb.railguns)
	}
}

// stoppingHost stops the engine while the app is still starting it.
type stoppingHost struct {
	engineHost
	api *API
}

func (h *stoppingHost) OpenEnginePage(ctx context.Context, url string) error {
	h.api.stopRailgunEngine()
	return h.engineHost.OpenEnginePage(ctx, url)
}

// A stop during a start wins: the engine started on old settings is stopped again.
func TestRailgunEngineStopDuringStart(t *testing.T) {
	f, _ := newRailgunOpsFixture(t)
	eb := &fakeEngineBridge{replies: map[walletbridge.EngineCommandKind]walletbridge.EngineReply{}}
	f.h.api.actionBridge = eb
	f.h.api.browser = &stoppingHost{engineHost: engineHost{BrowserLauncher: f.h.api.browser}, api: f.h.api}
	if err := f.h.api.ensureRailgunEngine(context.Background()); err != nil {
		t.Fatal(err)
	}
	if eb.EngineRunning() || f.h.api.rgEngine.key != "" {
		t.Fatalf("engine kept after a concurrent stop: running=%v key=%q", eb.EngineRunning(), f.h.api.rgEngine.key)
	}
}

// syncedEngineFixture is a Railgun fixture whose wallet the engine already synced, with eb
// as the engine.
func syncedEngineFixture(t *testing.T, eb *fakeEngineBridge) x402Fixture {
	t.Helper()
	f, _ := newRailgunOpsFixture(t)
	ctx := context.Background()
	f.h.api.actionBridge = eb
	f.h.api.browser = &engineHost{BrowserLauncher: f.h.api.browser}
	w, err := f.h.store.GetRailgunWallet(ctx, uint64(core.Sepolia), f.owner.Checksum())
	if err != nil {
		t.Fatal(err)
	}
	keys, _ := f.h.api.railgunKeys(ctx, core.Sepolia, f.owner)
	zk := core.EncodeZkAddress([32]byte{1}, [32]byte(keys.ViewingPublicKey()), 0)
	keys.Zero()
	if err := f.h.store.SetRailgunEngineState(ctx, uint64(core.Sepolia), w.Owner, zk, strings.Repeat("ab", 64), "", 1); err != nil {
		t.Fatal(err)
	}
	return f
}

// Clicks that arrive together start one proof: the others are refused while it builds.
func TestRailgunSecondOperationWhileBuildingIsRefused(t *testing.T) {
	eb := &fakeEngineBridge{replies: map[walletbridge.EngineCommandKind]walletbridge.EngineReply{}, gate: make(chan struct{})}
	f := syncedEngineFixture(t, eb)
	ctx := context.Background()
	const clicks = 8
	errs := make(chan error, clicks)
	ready := make(chan struct{})
	for range clicks {
		go func() {
			<-ready
			_, err := f.h.api.RailgunShield(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "0.25"})
			errs <- err
		}()
	}
	close(ready)
	// All but the one that builds return at once; the builder waits on the gate.
	for range clicks - 1 {
		var err error
		select {
		case err = <-errs:
		case <-time.After(5 * time.Second):
			close(eb.gate) // release the extra proofs so the test ends
			t.Fatal("concurrent clicks were not refused: more than one proof is building")
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "railgun_operation_running" {
			t.Fatalf("concurrent click: %v, want railgun_operation_running", err)
		}
	}
	close(eb.gate)
	<-errs
	if n := len(eb.commands(walletbridge.EngineShield)); n != 1 {
		t.Fatalf("%d shield proofs started, want 1", n)
	}
}

// The engine command's own time limit says so, and the panel keeps that code.
func TestRailgunProofTimeoutSaysNothingWasSent(t *testing.T) {
	eb := &fakeEngineBridge{replies: map[walletbridge.EngineCommandKind]walletbridge.EngineReply{}, runErr: context.DeadlineExceeded}
	f := syncedEngineFixture(t, eb)
	_, err := f.h.api.RailgunShield(context.Background(), RailgunAmountRequest{Asset: "USDC", Amount: "0.25"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "railgun_proof_timeout" {
		t.Fatalf("shield: %v, want railgun_proof_timeout", err)
	}
	if ops := f.h.api.railgunOperations(context.Background(), f.owner.Checksum(), f.h.api.clock()); len(ops) != 1 || ops[0].State != railgunStateFailed || ops[0].Code != "railgun_proof_timeout" {
		t.Fatalf("progress: %+v", ops)
	}
	if len(eb.railguns) != 0 {
		t.Fatalf("a send operation opened after the timeout: %+v", eb.railguns)
	}
}

// TOB-15: switching Tor on (while Tor is still starting) must stop any clearnet Railgun
// engine immediately even when restart fails with errTorNotReady, and must restart
// immediately once Tor becomes ready. SetActiveRPC also stops the stale engine.
func TestRailgunEngineStopsStaleClearnetEngineWhenTorStartsAndRecoversOnReady(t *testing.T) {
	f, _ := newRailgunOpsFixture(t)
	ctx := context.Background()
	eb := &fakeEngineBridge{replies: map[walletbridge.EngineCommandKind]walletbridge.EngineReply{
		walletbridge.EngineSync: {},
	}}
	host := &engineHost{BrowserLauncher: f.h.api.browser}
	f.h.api.actionBridge = eb
	f.h.api.browser = host
	helperHost, _ := withFakeHelperHost(t, f.h)
	leaseHelperHost(t, f.h)

	// Start in ModeOff (clearnet).
	if err := f.h.api.ensureRailgunEngine(ctx); err != nil {
		t.Fatalf("start clearnet: %v", err)
	}
	if !eb.EngineRunning() || len(eb.started) != 1 {
		t.Fatalf("clearnet engine not running: running=%v starts=%d", eb.EngineRunning(), len(eb.started))
	}

	// Switch Tor to ModeIncluded while Tor is still starting (without calling stopRailgunEngine
	// explicitly, simulating a supervisor tick noticing the changed key).
	if err := f.h.store.SetTorMode(ctx, store.ModeIncluded, "", f.h.api.clock().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	helperHost.setServices(HostServiceStatus{Service: ServiceTor, State: "starting"})
	if err := f.h.api.ensureRailgunEngine(ctx); err == nil {
		t.Fatal("expected errTorNotReady while Tor is starting")
	}
	host.mu.Lock()
	closed := host.closed
	host.mu.Unlock()
	if eb.EngineRunning() || closed == 0 {
		t.Fatalf("stale clearnet engine survived Tor transition: running=%v closed=%d", eb.EngineRunning(), closed)
	}

	// Once Tor reaches ready, the changed key clears the starting backoff and starts immediately.
	helperHost.setServices(HostServiceStatus{Service: ServiceTor, State: "ready", Addr: "127.0.0.1:9050"})
	if err := f.h.api.ensureRailgunEngine(ctx); err != nil {
		t.Fatalf("start after Tor ready: %v", err)
	}
	if !eb.EngineRunning() || len(eb.started) != 2 {
		t.Fatalf("engine did not restart on Tor ready: running=%v starts=%d", eb.EngineRunning(), len(eb.started))
	}

	// Switching the active RPC profile stops the running engine immediately.
	f.h.prompter.confirmAllow = true
	profiles, err := f.h.store.ListRPCProfiles(ctx)
	if err != nil || len(profiles) == 0 {
		t.Fatalf("profiles: %+v %v", profiles, err)
	}
	if _, err := f.h.api.SetActiveRPC(ctx, SetActiveRPCRequest{ProfileID: profiles[0].ID}); err != nil {
		t.Fatalf("SetActiveRPC: %v", err)
	}
	if eb.EngineRunning() {
		t.Fatal("SetActiveRPC left stale Railgun engine running")
	}
}

// The background loop starts the engine for an existing private wallet without the
// user pressing Sync; the bridge then hands the engine its first sync on its own.
func TestRailgunEngineTickStartsWithoutSync(t *testing.T) {
	f, _ := newRailgunOpsFixture(t)
	eb := &fakeEngineBridge{}
	host := &engineHost{BrowserLauncher: f.h.api.browser}
	f.h.api.actionBridge = eb
	f.h.api.browser = host

	f.h.api.railgunEngineTick(context.Background())
	if len(eb.started) != 1 || len(host.opened) != 1 || !strings.HasPrefix(host.opened[0], walletbridge.ExpectedOrigin+"/engine#") {
		t.Fatalf("tick did not start the engine: %d %v", len(eb.started), host.opened)
	}
	if len(eb.commands(walletbridge.EngineSync)) != 0 {
		t.Fatal("tick should leave syncing to the engine's own schedule")
	}
	// Later ticks keep the running engine instead of restarting it.
	f.h.api.railgunEngineTick(context.Background())
	if len(eb.started) != 1 {
		t.Fatalf("restarted: %d", len(eb.started))
	}
}
