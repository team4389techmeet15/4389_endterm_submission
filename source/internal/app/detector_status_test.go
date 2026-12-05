package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/privacy/detect"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

// The Status row and the Privacy section show the same state for the user's
// own paired detector: the status runs the live check of the detector view,
// so a detector that does not answer, or that fails the key or model check,
// never reads "Set up".
func TestOwnDetectorStatusUsesTheLiveCheck(t *testing.T) {
	ctx := context.Background()
	pairing := bytes.Repeat([]byte{4}, 32)
	ref := "0000000000000000000000000000000c"
	h := newTestHarness(t)
	if err := h.secrets.Put(ctx, ref, secretOf(hex.EncodeToString(pairing))); err != nil {
		t.Fatal(err)
	}
	_, readyPort := startProtocolHelper(t, pairing)
	_, otherPort := startProtocolHelper(t, bytes.Repeat([]byte{8}, 32))
	loadingPort := startChallengeHelper(t, challengeHelper{key: pairing, ready: false, policy: detect.PolicySHA256})
	mismatchPort := startChallengeHelper(t, challengeHelper{key: pairing, ready: true, policy: strings.Repeat("0", 64)})
	for _, tc := range []struct {
		name  string
		cfg   store.DetectorConfig
		state RowState
		lead  string
	}{
		{"ready", store.DetectorConfig{Mode: store.ModeOwn, Port: readyPort, SecretRef: ref}, RowSetUp, "Your own privacy detector is set up."},
		{"loading", store.DetectorConfig{Mode: store.ModeOwn, Port: loadingPort, SecretRef: ref}, RowStarting, "Privacy protection is starting."},
		{"untrusted", store.DetectorConfig{Mode: store.ModeOwn, Port: otherPort, SecretRef: ref}, RowNotTrusted, "The program on this port does not hold the pairing key"},
		{"mismatch", store.DetectorConfig{Mode: store.ModeOwn, Port: mismatchPort, SecretRef: ref}, RowNotTrusted, "The detector runs a different model or policy"},
		{"unreachable", store.DetectorConfig{Mode: store.ModeOwn, Port: closedLoopbackPort(t), SecretRef: ref}, RowNotAnswering, "Your own detector does not answer on 127.0.0.1."},
		{"key missing", store.DetectorConfig{Mode: store.ModeOwn, Port: readyPort, SecretRef: "0000000000000000000000000000000b"}, RowNeedsSetup, "The pairing key could not be read from the Keychain."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setDetector(t, h, tc.cfg)
			res, err := h.api.GetStatus(ctx, GetStatusRequest{})
			if err != nil {
				t.Fatal(err)
			}
			var row StatusRow
			for _, r := range res.Rows {
				if r.Area == "privacy" {
					row = r
				}
			}
			var view ServiceView
			for _, v := range res.Services {
				if v.Service == ServiceDetector {
					view = v
				}
			}
			if row.State != tc.state || !strings.HasPrefix(row.Message, tc.lead) {
				t.Errorf("privacy row %q %q, want %q starting %q", row.State, row.Message, tc.state, tc.lead)
			}
			if view.State != row.State || view.Message != row.Message {
				t.Errorf("detector service %q %q, want the row's %q %q", view.State, view.Message, row.State, row.Message)
			}
		})
	}
}

// ownDetectorHarness pairs the user's own detector, stored in the test
// Keychain, on port.
func ownDetectorHarness(t *testing.T, port int) (*testHarness, []byte) {
	t.Helper()
	pairing := bytes.Repeat([]byte{4}, 32)
	h := newTestHarness(t)
	const ref = "0000000000000000000000000000000c"
	if err := h.secrets.Put(t.Context(), ref, secretOf(hex.EncodeToString(pairing))); err != nil {
		t.Fatal(err)
	}
	setDetector(t, h, store.DetectorConfig{Mode: store.ModeOwn, Port: port, SecretRef: ref})
	return h, pairing
}

func privacyRow(t *testing.T, h *testHarness) StatusRow {
	t.Helper()
	res, err := h.api.GetStatus(t.Context(), GetStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res.Rows {
		if r.Area == "privacy" {
			return r
		}
	}
	t.Fatal("no privacy row")
	return StatusRow{}
}

// The Status panel loads the status every 2 s while a row starts. The
// pairing key is read from the Keychain once and then kept in memory.
func TestStatusReadsThePairingKeyOnce(t *testing.T) {
	pairing := bytes.Repeat([]byte{4}, 32)
	_, port := startProtocolHelper(t, pairing)
	h, _ := ownDetectorHarness(t, port)
	before := h.secrets.OpsCount()
	for range 20 {
		if row := privacyRow(t, h); row.State != RowSetUp {
			t.Fatalf("privacy row %+v, want set up", row)
		}
	}
	if reads := h.secrets.OpsCount() - before; reads > 1 {
		t.Fatalf("20 status loads read the Keychain %d times, want at most 1", reads)
	}
}

// After a cancelled or failed Keychain read, the status reads the Keychain
// again only after Retry Keychain Unlock, so a cancelled prompt does not come
// back at each load.
func TestCancelledKeyReadWaitsForRetry(t *testing.T) {
	pairing := bytes.Repeat([]byte{4}, 32)
	_, port := startProtocolHelper(t, pairing)
	h, _ := ownDetectorHarness(t, port)
	h.secrets.SetForcedError(secrets.ErrUserDenied)
	before := h.secrets.OpsCount()
	for range 5 {
		row := privacyRow(t, h)
		if row.State != RowNeedsSetup || !strings.Contains(row.Message, "Retry Keychain Unlock") {
			t.Fatalf("privacy row %+v, want needs setup with the Keychain sentence", row)
		}
	}
	if reads := h.secrets.OpsCount() - before; reads != 1 {
		t.Fatalf("5 status loads after a cancel read the Keychain %d times, want 1", reads)
	}
	h.secrets.SetForcedError(nil)
	before = h.secrets.OpsCount()
	if row := privacyRow(t, h); row.State != RowNeedsSetup {
		t.Fatalf("before Retry: privacy row %+v, want it still waiting", row)
	}
	if reads := h.secrets.OpsCount() - before; reads != 0 {
		t.Fatalf("a load before Retry read the Keychain %d times, want 0", reads)
	}
	if _, err := h.api.RetryKeychainUnlock(t.Context(), RetryKeychainUnlockRequest{}); err != nil {
		t.Fatal(err)
	}
	if row := privacyRow(t, h); row.State != RowSetUp {
		t.Fatalf("after Retry: privacy row %+v, want set up", row)
	}
}

// listenSilently accepts connections on a loopback port and never answers.
func listenSilently(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var held []net.Conn
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		for _, c := range held {
			c.Close()
		}
		mu.Unlock()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// A detector that accepts and never answers costs the status at most the
// live check's timeout.
func TestStatusLiveCheckHasATimeout(t *testing.T) {
	const limit = 2 * time.Second
	if statusCheckTimeout != limit {
		t.Errorf("statusCheckTimeout is %v, want %v", statusCheckTimeout, limit)
	}
	h, _ := ownDetectorHarness(t, listenSilently(t))
	done := make(chan StatusRow, 1)
	start := time.Now()
	go func() { done <- privacyRow(t, h) }()
	select {
	case row := <-done:
		if row.State != RowNotAnswering {
			t.Fatalf("privacy row %+v, want not answering", row)
		}
		if d := time.Since(start); d > limit+time.Second {
			t.Fatalf("the status took %v, want at most about %v", d, limit)
		}
	case <-time.After(limit + 3*time.Second):
		t.Fatal("the status still waits for the detector")
	}
}

// SetServiceMode releases changeMu before it builds the status, so a slow
// status never holds back another Settings change.
func TestSettingsChangeIsNotBlockedBySlowStatus(t *testing.T) {
	h, _ := ownDetectorHarness(t, listenSilently(t))
	slow := make(chan error, 1)
	go func() {
		_, err := h.api.SetServiceMode(t.Context(), SetServiceModeRequest{Service: ServiceTor, Mode: store.ModeOff})
		slow <- err
	}()
	// The first change is now in its status, which waits for the detector.
	time.Sleep(500 * time.Millisecond)
	cfg, err := h.api.GetExecutionConfig(t.Context(), ExecutionConfigRequest{})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := h.api.SetExecutionConfig(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("a Settings change waited %v behind a slow status", d)
	}
	if err := <-slow; err != nil {
		t.Fatal(err)
	}
}
