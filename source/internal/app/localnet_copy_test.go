package app

import (
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
)

func TestMainnetCopyCaptureKeepsSourceOutOfRPCDrafts(t *testing.T) {
	h := newTestHarness(t)
	h.prompter.secretBytes = []byte("https://ethereum-rpc.publicnode.com/archive?key=test")
	captured, err := h.api.CaptureSecret(t.Context(), CaptureSecretRequest{Kind: "fork_source_url"})
	if err != nil || !captured.Confirmed || captured.SafeOrigin != "https://ethereum-rpc.publicnode.com" {
		t.Fatalf("capture = %+v, %v", captured, err)
	}
	if _, _, err := h.api.forkSourceDraft(captured.SecretDraftID, false); err != nil {
		t.Fatal(err)
	}
	_, err = h.api.TestRPCDraft(t.Context(), RPCDraftRequest{
		ChainID: uint64(core.Anvil), RPCURLSecretDraftID: captured.SecretDraftID,
	})
	requireCode(t, "fork draft used as a network profile", err, "draft_expired")
	profiles, err := h.store.ListRPCProfiles(t.Context())
	if err != nil || len(profiles) != 0 {
		t.Fatalf("profiles = %v, %v", profiles, err)
	}
	h.prompter.secretBytes = []byte("http://127.0.0.1:8545")
	_, err = h.api.CaptureSecret(t.Context(), CaptureSecretRequest{Kind: "fork_source_url"})
	requireCode(t, "non-HTTPS source", err, "invalid_url")
}

func TestMainnetCopyRequiresBundledLocalnet(t *testing.T) {
	h := newTestHarness(t)
	_, err := h.api.SetLocalnetMode(t.Context(), SetLocalnetModeRequest{Mode: executionstore.LocalnetMainnetCopy})
	requireCode(t, "without bundled localnet", err, "localnet_only")
}

func TestMainnetCopyRejectsUnavailableArchiveState(t *testing.T) {
	h := newTestHarness(t)
	methods := make(chan string, 4)
	node := newChainNode(t, func(method string, params []json.RawMessage) (any, *rpcErrorBody) {
		methods <- method
		switch method {
		case "eth_chainId":
			return "0x1", nil
		case "eth_getBalance":
			if len(params) != 2 || string(params[1]) != `"0x64"` {
				t.Errorf("archive check params = %s", params)
			}
			return nil, &rpcErrorBody{Code: -32000, Message: "missing trie node"}
		default:
			t.Errorf("unexpected method %q", method)
			return nil, &rpcErrorBody{Code: -32601}
		}
	})
	requireCode(t, "pruned archive", h.api.archiveCheck(t.Context(), node.URL, 100), "not_archive")
	close(methods)
	var observed []string
	for method := range methods {
		observed = append(observed, method)
	}
	if got := strings.Join(observed, ","); got != "eth_chainId,eth_getBalance" {
		t.Fatalf("methods = %s", got)
	}
}

func TestMainnetCopyRequiresChain31337(t *testing.T) {
	h := newTestHarness(t)
	node := newChainNode(t, func(method string, _ []json.RawMessage) (any, *rpcErrorBody) {
		switch method {
		case "anvil_reset":
			return nil, nil
		case "eth_chainId":
			return "0x1", nil
		default:
			t.Errorf("wrong-chain copy sent %q", method)
			return nil, &rpcErrorBody{Code: -32601}
		}
	})
	sess := &localnetCopySession{url: testForkSessionURL, block: 100}
	st := HostServiceStatus{Service: ServiceLocalnet, State: "ready", Addr: node.addr(), Generation: 1}
	snap := HostSnapshot{Services: map[ServiceName]HostServiceStatus{ServiceLocalnet: st}}
	err := h.api.initializeLocalnetCopyLocked(t.Context(), snap, sess)
	requireCode(t, "fork output chain 1", err, "localnet_only")
	if h.api.localnetCopyIsReady(snap) {
		t.Fatal("wrong-chain copy reported ready")
	}
}

const testForkSessionURL = "http://127.0.0.1:42872/f/0123456789abcdef0123456789abcdef"

func TestMainnetCopyRestore(t *testing.T) {
	for _, tc := range []struct {
		name    string
		block   uint64
		loads   int
		resets  int
		failure bool
	}{
		{name: "same block", block: 100, loads: 1, resets: 1},
		{name: "different block", block: 101, resets: 1},
		{name: "load fails", block: 100, loads: 1, resets: 2, failure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			now := h.api.clock().UnixMilli()
			if err := h.api.executionStore.SaveCopyState(t.Context(), tc.block, []byte("0x1234"), now); err != nil {
				t.Fatal(err)
			}
			var loads, resets atomic.Int32
			node := newChainNode(t, func(method string, _ []json.RawMessage) (any, *rpcErrorBody) {
				switch method {
				case "anvil_reset":
					resets.Add(1)
				case "eth_chainId":
					return "0x7a69", nil
				case "anvil_setCode":
				case "anvil_loadState":
					loads.Add(1)
					return !tc.failure, nil
				case "anvil_dumpState":
					return "0xabcd", nil
				default:
					t.Errorf("unexpected method %q", method)
					return nil, &rpcErrorBody{Code: -32601}
				}
				return nil, nil
			})
			sess := &localnetCopySession{url: testForkSessionURL, block: 100, close: func() {}}
			st := HostServiceStatus{Service: ServiceLocalnet, State: "ready", Addr: node.addr(), Generation: 1}
			host, _ := withFakeHelperHost(t, h)
			host.setServices(st)
			leaseHelperHost(t, h)
			snap, err := h.api.helperHost.LeasedSnapshot(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if err := h.api.initializeLocalnetCopyLocked(t.Context(), snap, sess); err != nil {
				t.Fatal(err)
			}
			if loads.Load() != int32(tc.loads) || resets.Load() != int32(tc.resets) {
				t.Fatalf("loads = %d, resets = %d, want %d and %d", loads.Load(), resets.Load(), tc.loads, tc.resets)
			}
			newProcess := HostSnapshot{Services: map[ServiceName]HostServiceStatus{
				ServiceLocalnet: {State: "ready", Addr: st.Addr, Generation: 2},
			}, lease: snap.lease}
			if !h.api.localnetCopyIsReady(snap) || h.api.localnetCopyIsReady(newProcess) {
				t.Fatal("copy readiness did not track the process generation")
			}
			wantRestart := tc.failure || tc.block != 100
			if got := h.api.localnetCopy.restarted.Load(); got != wantRestart {
				t.Fatalf("restarted = %t, want %t", got, wantRestart)
			}
			if _, err := h.api.executionStore.LoadCopyState(t.Context()); wantRestart && !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("obsolete snapshot survived: %v", err)
			}
			if err := h.api.saveLocalnetCopyLocked(t.Context(), snap); err != nil {
				t.Fatal(err)
			}
			saved, err := h.api.executionStore.LoadCopyState(t.Context())
			if err != nil || saved.ForkBlock != 100 || string(saved.State) != "0xabcd" {
				t.Fatalf("checkpoint = %+v, %v", saved, err)
			}
		})
	}
}

func TestMainnetCopyKeepsLastCheckpointWhenProcessChanges(t *testing.T) {
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	leaseHelperHost(t, h)

	var addr string
	node := newChainNode(t, func(method string, _ []json.RawMessage) (any, *rpcErrorBody) {
		if method != "anvil_dumpState" {
			t.Errorf("unexpected method %q", method)
			return nil, &rpcErrorBody{Code: -32601}
		}
		host.setServices(HostServiceStatus{Service: ServiceLocalnet, State: "ready", Addr: addr, Generation: 2})
		return "0xabcd", nil
	})
	addr = node.addr()
	host.setServices(HostServiceStatus{Service: ServiceLocalnet, State: "ready", Addr: addr, Generation: 1})
	snap, err := h.api.helperHost.LeasedSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	sess := &localnetCopySession{url: testForkSessionURL, block: 100, close: func() {}}
	if err := h.api.setLocalnetCopyReadyLocked(t.Context(), snap, sess); err != nil {
		t.Fatal(err)
	}
	if err := h.api.executionStore.SaveCopyState(t.Context(), 100, []byte("0x1234"), h.api.clock().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	err = h.api.saveLocalnetCopyLocked(t.Context(), snap)
	requireCode(t, "checkpoint after process changed", err, "copy_save_failed")
	saved, err := h.api.executionStore.LoadCopyState(t.Context())
	if err != nil || string(saved.State) != "0x1234" {
		t.Fatalf("last good checkpoint = %+v, %v", saved, err)
	}
}

func TestMainnetCopyRetainsInitializedProcessDuringTorOutage(t *testing.T) {
	h, host := newLocalnetHarness(t)
	node := newLocalnetNode(t)
	bundledLocalnet(t, h, host, node)
	ctx := t.Context()
	cfg, err := h.api.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.LocalnetMode = executionstore.LocalnetMainnetCopy
	cfg.LocalnetForkOrigin = "https://example.com"
	cfg.LocalnetForkSecretRef = "0123456789abcdef0123456789abcdef"
	if err := h.api.executionStore.SetExecutionConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetTorMode(ctx, store.ModeIncluded, "", 1); err != nil {
		t.Fatal(err)
	}
	h.api.appliedPlans = map[ServiceName]ServiceApply{
		ServiceLocalnet: {Service: ServiceLocalnet, On: true, ForkMode: true, Port: cfg.LocalnetPort},
	}
	snap, err := h.api.helperHost.LeasedSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	sess := &localnetCopySession{block: 100, tor: "127.0.0.1:9050", close: func() { closed = true }}
	if err := h.api.setLocalnetCopyReadyLocked(ctx, snap, sess); err != nil {
		t.Fatal(err)
	}
	h.api.syncLocalnetCopy(ctx)
	if closed || !h.api.localnetCopyIsReady(snap) || h.api.localnetCopy.failure.Load() != errTorNotReady {
		t.Fatal("the Tor outage invalidated the initialized copy")
	}
	host.setServices(snap.Services[ServiceLocalnet], HostServiceStatus{
		Service: ServiceTor, State: "ready", Addr: sess.tor,
	})
	h.api.syncLocalnetCopy(ctx)
	if closed || !h.api.localnetCopyIsReady(snap) || h.api.localnetCopy.failure.Load() != nil {
		t.Fatal("Tor recovery did not preserve the initialized copy")
	}
}

// TOB-15: a clearnet localnet_copy session (tor == "") must be closed immediately as soon
// as Tor is enabled, whether Tor is still starting or ready during a retry backoff.
func TestMainnetCopyClosesClearnetSessionWhenTorTurnsOn(t *testing.T) {
	for _, torReady := range []bool{false, true} {
		name := "tor_starting"
		if torReady {
			name = "tor_ready_during_backoff"
		}
		t.Run(name, func(t *testing.T) {
			h, host := newLocalnetHarness(t)
			node := newLocalnetNode(t)
			bundledLocalnet(t, h, host, node)
			ctx := t.Context()
			cfg, err := h.api.executionStore.GetExecutionConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			cfg.LocalnetMode = executionstore.LocalnetMainnetCopy
			cfg.LocalnetForkOrigin = "https://example.com"
			cfg.LocalnetForkSecretRef = "0123456789abcdef0123456789abcdef"
			if err := h.api.executionStore.SetExecutionConfig(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			h.api.appliedPlans = map[ServiceName]ServiceApply{
				ServiceLocalnet: {Service: ServiceLocalnet, On: true, ForkMode: true, Port: cfg.LocalnetPort},
			}
			snap, err := h.api.helperHost.LeasedSnapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			closed := false
			clearnet := &localnetCopySession{block: 100, tor: "", close: func() { closed = true }}
			if err := h.api.setLocalnetCopyReadyLocked(ctx, snap, clearnet); err != nil {
				t.Fatal(err)
			}
			if err := h.store.SetTorMode(ctx, store.ModeIncluded, "", 1); err != nil {
				t.Fatal(err)
			}
			if torReady {
				host.setServices(snap.Services[ServiceLocalnet], HostServiceStatus{
					Service: ServiceTor, State: "ready", Addr: "127.0.0.1:9050",
				})
				h.api.serviceMu.Lock()
				h.api.setLocalnetCopyFailureLocked(errCopyStart) // puts retryAt 30s in the future
				h.api.serviceMu.Unlock()
			}
			h.api.syncLocalnetCopy(ctx)
			if !closed || h.api.localnetCopyIsReady(snap) {
				t.Fatalf("clearnet session survived Tor activation: closed=%v ready=%v", closed, h.api.localnetCopyIsReady(snap))
			}
		})
	}
}
