package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/store"
)

// Turning Tor on changes the watcher socket's fingerprint, tears down a live clearnet socket
// immediately (without waiting watchProfileCheck), and stops any background Railgun engine
// whose proxy was bound to the old Tor route (TOB-16, DA-12).
func TestWatcherSocketFollowsTheTorRoute(t *testing.T) {
	h := newTestHarness(t)
	ctx := t.Context()
	p := store.RPCProfile{ID: "sepolia-1", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: "https://rpc.example.org",
		SecretRef: "00000000000000000000000000000009", CreatedAtMs: 1, UpdatedAtMs: 1}
	saveProfile(t, h, p, "https://rpc.example.org/v1/key", true)

	stopHeads := make(chan struct{})
	defer close(stopHeads)
	srv := headServer(t, stopHeads)
	dialed := make(chan string, 4)
	h.api.watchSocketDial = func(c context.Context) (*egress.RPCEndpoint, string, error) {
		_, fp, err := h.api.watchSocketEndpointInfo(c)
		if err != nil {
			return nil, "", err
		}
		ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{RawURL: srv.URL, Journal: h.api.journal})
		if err != nil {
			return nil, "", err
		}
		dialed <- fp
		return ep, fp, nil
	}

	subCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.api.superviseWatchSocket(subCtx, make(chan struct{}, 1))
	}()
	defer func() {
		cancel()
		<-done
	}()

	var before string
	select {
	case before = <-dialed:
	case <-time.After(3 * time.Second):
		t.Fatal("watcher did not open initial socket")
	}

	// Simulate an active background Railgun engine bound to clearnet.
	eb := &fakeEngineBridge{running: true}
	h.api.actionBridge = eb
	h.api.walletBridge = availableBridge{}
	h.api.browser = &engineHost{BrowserLauncher: h.api.browser}
	h.api.rgEngine.mu.Lock()
	h.api.rgEngine.key = "old-clearnet-key"
	h.api.rgEngine.mu.Unlock()

	if err := h.api.saveServiceMode(ctx, ServiceTor, store.ModeOwn, "127.0.0.1:9050"); err != nil {
		t.Fatal(err)
	}
	if eb.EngineRunning() {
		t.Fatal("saving Tor mode did not stop the running Railgun engine")
	}

	select {
	case after := <-dialed:
		if after == before || !strings.Contains(after, "|own|127.0.0.1:9050") {
			t.Fatalf("redialed fingerprint = %q (before %q), want updated own Tor route", after, before)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("saving Tor mode did not tear down and redial the live watcher socket promptly")
	}
}
