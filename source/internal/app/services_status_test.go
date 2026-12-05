package app

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

func TestGetStatusUsesOneSnapshot(t *testing.T) {
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	setTorMode(t, h, store.ModeIncluded, "")
	host.setServices(
		HostServiceStatus{Service: ServiceTor, State: "starting", Progress: 30},
		HostServiceStatus{Service: ServiceSim, State: "ready", Addr: "127.0.0.1:49301"},
	)
	leaseHelperHost(t, h)
	before := host.count("status")
	for i := 1; i <= 3; i++ {
		resp, err := h.api.GetStatus(t.Context(), GetStatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if n := host.count("status") - before; n != i {
			t.Fatalf("after %d GetStatus calls the host got %d status requests, want one per call", i, n)
		}
		if len(resp.Services) != len(AllServices) || len(resp.Rows) != 5 {
			t.Fatalf("status has %d services and %d rows", len(resp.Services), len(resp.Rows))
		}
	}
}

// The JSON names and shapes equal the frontend contract in
// frontend/src/bridge/api.ts (GetStatusResponse, StatusRow, ServiceView).
func TestGetStatusJSONMatchesFrontendContract(t *testing.T) {
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	host.setServices(HostServiceStatus{Service: ServiceSim, State: "ready", Addr: "127.0.0.1:49301"})
	resp, err := h.api.GetStatus(t.Context(), GetStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Rows     []map[string]any `json:"rows"`
		Services []map[string]any `json:"services"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	keys := func(m map[string]any) []string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	for _, r := range got.Rows {
		if k := keys(r); !slices.Equal(k, []string{"area", "message", "section", "state"}) {
			t.Fatalf("row keys = %v", k)
		}
	}
	var areas []string
	for _, r := range got.Rows {
		areas = append(areas, r["area"].(string))
	}
	if !slices.Equal(areas, []string{"assistant", "privacy", "network", "wallet", "payment_checks"}) {
		t.Fatalf("row areas = %v", areas)
	}
	var names []string
	for _, s := range got.Services {
		if k := keys(s); !slices.Equal(k, []string{"canRestart", "message", "mode", "ownAddr", "progress", "service", "state"}) {
			t.Fatalf("service keys = %v", k)
		}
		names = append(names, s["service"].(string))
	}
	if !slices.Equal(names, []string{"tor", "sim", "localnet", "helios", "detector"}) {
		t.Fatalf("services = %v", names)
	}
	sections := []string{"assistant", "privacy", "network", "wallet", "security", "checks", "search"}
	states := []string{"ready", "starting", "needs_setup", "stopped", "set_up"}
	for _, r := range got.Rows {
		if !slices.Contains(sections, r["section"].(string)) || !slices.Contains(states, r["state"].(string)) {
			t.Fatalf("row %v is outside the contract", r)
		}
	}
}

func TestStatusMessagesHaveNoPaths(t *testing.T) {
	states := []string{"", "off", "starting", "ready", "stopped", "missing", "unknown"}
	reasons := []string{"", "exited", "restart_limit", "port_not_owned", "open_listener", "port_taken",
		"bad_settings", "not_bundled", "chain_mismatch", "behind", "start_failed", "unknown"}
	for _, s := range AllServices {
		for _, state := range states {
			for _, reason := range reasons {
				msg := serviceMessage(s, HostServiceStatus{Service: s, State: state, Reason: reason, Addr: "127.0.0.1:49301"})
				if msg == "" || strings.ContainsAny(msg, "/~") || strings.Contains(msg, ".log") || strings.Contains(msg, "_") {
					t.Errorf("serviceMessage(%s, %s, %s) = %q", s, state, reason, msg)
				}
				if strings.Contains(msg, "\u2014") {
					t.Errorf("serviceMessage(%s, %s, %s) has an em dash", s, state, reason)
				}
			}
		}
	}
	// The status view as a whole, in each mode, with a home-like path nowhere.
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	setTorMode(t, h, store.ModeIncluded, "")
	host.setServices(HostServiceStatus{Service: ServiceTor, State: "stopped", Reason: "restart_limit"})
	resp, err := h.api.GetStatus(t.Context(), GetStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range resp.Rows {
		if strings.ContainsAny(r.Message, "/~") || strings.Contains(r.Message, ".log") {
			t.Errorf("row %s message %q", r.Area, r.Message)
		}
	}
	for _, v := range resp.Services {
		if strings.ContainsAny(v.Message, "/~") || strings.Contains(v.Message, ".log") {
			t.Errorf("service %s message %q", v.Service, v.Message)
		}
	}
}

func TestRowSaysSetUpWithoutCheck(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	tor := fakeTorSOCKS(t)
	setTorMode(t, h, store.ModeOwn, tor)
	setSimMode(t, h, store.ModeOff)
	if err := h.store.UpsertModelConnection(ctx, store.ModelConnection{
		ID: "local", Label: "Local", Adapter: "openai", Preset: "custom", ModelID: "m",
		SafeOrigin: "http://127.0.0.1:11434", BaseURL: "http://127.0.0.1:11434/v1", AuthKind: store.AuthNone,
	}, true); err != nil {
		t.Fatal(err)
	}
	addProfile(t, h, "sepolia", core.Sepolia, true)
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: (core.Address{0x52}).Checksum()}); err != nil {
		t.Fatal(err)
	}
	resp, err := h.api.GetStatus(ctx, GetStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range resp.Rows {
		if r.State == RowReady {
			t.Errorf("row %s says ready, but the app has no check for it: %+v", r.Area, r)
		}
		switch r.Area {
		case "assistant", "network", "wallet":
			if r.State != RowSetUp {
				t.Errorf("row %s = %+v, want set_up", r.Area, r)
			}
		}
	}
	for _, v := range resp.Services {
		if v.Service == ServiceTor && (v.State != RowSetUp || v.Mode != store.ModeOwn || v.OwnAddr != tor ||
			v.Message != "Your own Tor answers at this address. Requests go through it.") {
			t.Errorf("the user's own Tor = %+v, want set_up with its address", v)
		}
	}
}

// fakeTorSOCKS listens on loopback and accepts the SOCKS5 username/password method, as Tor
// with IsolateSOCKSAuth does, then closes.
func fakeTorSOCKS(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			var greeting [3]byte
			if _, err := io.ReadFull(c, greeting[:]); err == nil {
				_, _ = c.Write([]byte{0x05, 0x02})
			}
			_ = c.Close()
		}
	}()
	return ln.Addr().String()
}

func TestOwnTorThatDoesNotAnswerSaysSo(t *testing.T) {
	h := newTestHarness(t)
	setTorMode(t, h, store.ModeOwn, "127.0.0.1:"+strconv.Itoa(closedLoopbackPort(t)))
	resp, err := h.api.GetStatus(t.Context(), GetStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range resp.Services {
		if v.Service == ServiceTor && (v.State != RowNotAnswering || !strings.Contains(v.Message, "does not answer")) {
			t.Errorf("own Tor on a closed port = %+v, want not_answering", v)
		}
	}
}

func TestRestartServiceSendsRestart(t *testing.T) {
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	host.setServices(HostServiceStatus{Service: ServiceSim, State: "stopped", Reason: "restart_limit"})
	resp, err := h.api.RestartService(t.Context(), RestartServiceRequest{Service: ServiceSim})
	if err != nil {
		t.Fatal(err)
	}
	host.mu.Lock()
	var restarts []ServiceName
	for _, r := range host.requests {
		if r.Op == "restart" {
			restarts = append(restarts, r.Service)
		}
	}
	host.mu.Unlock()
	if !slices.Equal(restarts, []ServiceName{ServiceSim}) {
		t.Fatalf("restart requests = %v, want one for sim", restarts)
	}
	if len(resp.Services) != len(AllServices) {
		t.Fatalf("RestartService returned %d services", len(resp.Services))
	}
	// A service the app does not run cannot restart.
	_, err = h.api.RestartService(t.Context(), RestartServiceRequest{Service: ServiceTor})
	requireCode(t, "RestartService of a service that is off", err, "invalid_params")
	_, err = h.api.RestartService(t.Context(), RestartServiceRequest{Service: "llama"})
	requireCode(t, "RestartService of an unknown service", err, "invalid_params")
}

func TestSetServiceModeValidatesOwnAddr(t *testing.T) {
	h := newTestHarness(t)
	withFakeHelperHost(t, h)
	for _, req := range []SetServiceModeRequest{
		{Service: ServiceTor, Mode: store.ModeOwn, OwnAddr: "10.0.0.1:9050"},
		{Service: ServiceTor, Mode: store.ModeOwn, OwnAddr: "localhost:9050"},
		{Service: ServiceTor, Mode: store.ModeOwn},
		{Service: ServiceSim, Mode: store.ModeOwn, OwnAddr: "http://10.0.0.1:8545"},
		{Service: ServiceSim, Mode: store.ModeOwn, OwnAddr: "https://rpc.example.invalid"},
		{Service: ServiceSim, Mode: store.ModeOwn},
		{Service: ServiceDetector, Mode: store.ModeOwn, OwnAddr: "10.0.0.1:42873"},
		{Service: ServiceDetector, Mode: store.ModeOwn, OwnAddr: "[::1]:42873"},
		{Service: ServiceLocalnet, Mode: store.ModeIncluded},
		{Service: "llama", Mode: store.ModeOff},
		{Service: ServiceTor, Mode: "on"},
	} {
		_, err := h.api.SetServiceMode(t.Context(), req)
		requireCode(t, "SetServiceMode "+string(req.Service)+" "+string(req.Mode)+" "+req.OwnAddr, err, "invalid_params")
	}
	st, err := h.store.GetSettings(t.Context())
	if err != nil || st.TorMode != store.ModeOff || st.TorSOCKSAddr != "" {
		t.Fatalf("a refused request changed Tor: %+v %v", st, err)
	}

	resp, err := h.api.SetServiceMode(t.Context(), SetServiceModeRequest{Service: ServiceTor, Mode: store.ModeOwn, OwnAddr: "127.0.0.1:9150"})
	if err != nil {
		t.Fatal(err)
	}
	if v := resp.Services[0]; v.Service != ServiceTor || v.Mode != store.ModeOwn || v.OwnAddr != "127.0.0.1:9150" {
		t.Fatalf("Tor after SetServiceMode own = %+v", v)
	}
	if _, err := h.api.SetServiceMode(t.Context(), SetServiceModeRequest{Service: ServiceSim, Mode: store.ModeOwn, OwnAddr: "http://127.0.0.1:8546"}); err != nil {
		t.Fatal(err)
	}
	cfg, err := h.api.executionStore.GetExecutionConfig(t.Context())
	if err != nil || cfg.SimMode != store.ModeOwn || cfg.SimAnvilURL != "http://127.0.0.1:8546" {
		t.Fatalf("simulator own = %+v %v", cfg, err)
	}
	if _, err := h.api.SetServiceMode(t.Context(), SetServiceModeRequest{Service: ServiceDetector, Mode: store.ModeOwn, OwnAddr: "127.0.0.1:42999"}); err != nil {
		t.Fatal(err)
	}
	det, err := h.store.GetDetectorConfig(t.Context())
	if err != nil || det.Mode != store.ModeOwn || det.Port != 42999 {
		t.Fatalf("detector own = %+v %v", det, err)
	}
	if _, err := h.api.SetServiceMode(t.Context(), SetServiceModeRequest{Service: ServiceHelios, Mode: store.ModeOwn}); err != nil {
		t.Fatal(err)
	}
	if cfg, err := h.api.executionStore.GetExecutionConfig(t.Context()); err != nil || cfg.HeliosMode != store.ModeOwn {
		t.Fatalf("Helios own = %+v %v", cfg, err)
	}
}

// Concurrent flips of the simulator end with the host's last apply equal to the
// stored mode, while the worker syncs and the old panel saves the row that holds
// the simulator mode. changeMu orders the flips and the save, so only serviceMu
// orders a flip with a sync of the worker.
func TestRapidTogglesEndInLastState(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	SyncStartupServices(ctx, h.api)
	var wg sync.WaitGroup
	for i := range 30 {
		wg.Add(3)
		go func() {
			defer wg.Done()
			// The simulator has no Off, so the flips go between Included and My own; both
			// change whether the host runs the bundled one.
			req := SetServiceModeRequest{Service: ServiceSim, Mode: store.ModeOwn, OwnAddr: "http://127.0.0.1:8545"}
			if i%2 == 0 {
				req = SetServiceModeRequest{Service: ServiceSim, Mode: store.ModeIncluded}
			}
			if _, err := h.api.SetServiceMode(ctx, req); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			if err := h.api.syncServices(ctx); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := h.api.SetExecutionConfig(ctx, executionConfigView{}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	cfg, err := h.api.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	last, ok := lastApply(host, ServiceSim)
	if !ok {
		t.Fatal("the host got no simulator apply")
	}
	if last.On != (cfg.SimMode == store.ModeIncluded) {
		t.Fatalf("stored simulator mode %q, but the host's last apply is %+v", cfg.SimMode, last)
	}
}

// No dialog holds serviceMu. While a downgrade dialog is open, the host exits, and the worker
// opens it again and applies the services before the dialog is answered.
func TestWorkerSyncsWhileADowngradeDialogIsOpen(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	setTorMode(t, h, store.ModeIncluded, "")
	SyncStartupServices(ctx, h.api)
	waitFor(t, "the first Tor apply", func() bool {
		a, ok := lastApply(host, ServiceTor)
		return ok && a.On
	})
	reapplied := false
	h.prompter.onConfirm = func(ConfirmRequest) {
		host.mu.Lock()
		before := len(host.requests)
		lease := host.server[len(host.server)-1]
		host.mu.Unlock()
		lease.Close()
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			host.mu.Lock()
			after := slices.Clone(host.requests[before:])
			host.mu.Unlock()
			leased := false
			for _, r := range after {
				leased = leased || r.Op == "lease"
				if leased && r.Apply != nil && r.Apply.Service == ServiceTor && r.Apply.On {
					reapplied = true
					return
				}
			}
		}
	}
	if _, err := h.api.SetServiceMode(ctx, SetServiceModeRequest{Service: ServiceTor, Mode: store.ModeOff}); err != nil {
		t.Fatal(err)
	}
	if !reapplied {
		t.Fatal("the worker did not apply the services to the new host while the dialog was open")
	}
}

// The view shows the Tor mode read-only, so a save that carries a stale one keeps Tor.
func TestExecutionConfigSaveKeepsTorMode(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	setTorMode(t, h, store.ModeIncluded, "")
	cfg, err := h.api.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.HeliosMode = store.ModeIncluded
	if err := h.api.executionStore.SetExecutionConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	var req executionConfigView
	if err := decodeStrictJSON([]byte(`{"simAnvilUrl":"","allowRpcSimulationFallback":false,"searchUrl":"","heliosMode":"off","torMode":"off"}`), &req); err != nil {
		t.Fatalf("save request refused: %v", err)
	}
	view, err := h.api.SetExecutionConfig(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	st, err := h.store.GetSettings(ctx)
	if err != nil || st.TorMode != store.ModeIncluded {
		t.Fatalf("Tor after a save = %+v %v; included must stay", st, err)
	}
	if view.TorMode != store.ModeIncluded {
		t.Fatalf("view Tor mode = %q, want included", view.TorMode)
	}
	if saved, err := h.api.executionStore.GetExecutionConfig(ctx); err != nil || saved.HeliosMode != store.ModeIncluded {
		t.Fatalf("Helios after a save = %+v %v; included must stay", saved, err)
	}
}

func TestStatusWithUnverifiedHostSaysSo(t *testing.T) {
	h := newTestHarness(t)
	_, port := withFakeHelperHost(t, h)
	port.connectErr = func(int) error { return ErrHelperHostUnverified }
	// The worker's open is refused.
	if _, err := h.api.helperHost.Snapshot(t.Context()); err == nil {
		t.Fatal("the open of an untrusted helper succeeded")
	}
	resp, err := h.api.GetStatus(t.Context(), GetStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range resp.Services {
		if v.Service == ServiceSim && (v.State != RowStopped || v.CanRestart || v.Message == "") {
			t.Fatalf("simulator with an untrusted helper = %+v", v)
		}
	}
}

// The old panel's save reads the modes and writes them back, and a mode
// change writes a mode and applies it. Either one running inside the other
// loses an update, so both wait for serviceMu.
func TestServiceModeWritersShareOneLock(t *testing.T) {
	h := newTestHarness(t)
	withFakeHelperHost(t, h)
	for name, call := range map[string]func() error{
		"SetExecutionConfig": func() error {
			_, err := h.api.SetExecutionConfig(context.Background(), executionConfigView{})
			return err
		},
		"SetServiceMode": func() error {
			_, err := h.api.SetServiceMode(context.Background(), SetServiceModeRequest{Service: ServiceTor, Mode: store.ModeIncluded})
			return err
		},
	} {
		h.api.serviceMu.Lock()
		done := make(chan error, 1)
		go func() { done <- call() }()
		select {
		case err := <-done:
			h.api.serviceMu.Unlock()
			t.Fatalf("%s finished (%v) while another writer held serviceMu", name, err)
		case <-time.After(200 * time.Millisecond):
		}
		h.api.serviceMu.Unlock()
		if err := <-done; err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
