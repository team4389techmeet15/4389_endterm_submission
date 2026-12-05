package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

func TestParseSetupFileRefusesUnsafeInput(t *testing.T) {
	cases := map[string]string{
		"unknown field":          `{"version":1,"extra":true}`,
		"other version":          `{"version":2}`,
		"no version":             `{}`,
		"two values":             `{"version":1}{"version":1}`,
		"mainnet":                `{"version":1,"network":{"rpcUrl":"http://127.0.0.1:8545","chainId":1}}`,
		"unknown chain":          `{"version":1,"network":{"rpcUrl":"http://127.0.0.1:8545","chainId":5}}`,
		"remote network":         `{"version":1,"network":{"rpcUrl":"https://rpc.example.org","chainId":11155111}}`,
		"network path":           `{"version":1,"network":{"rpcUrl":"http://127.0.0.1:8545/v1/key","chainId":31337}}`,
		"network localhost":      `{"version":1,"network":{"rpcUrl":"http://localhost:8545","chainId":31337}}`,
		"label control char":     `{"version":1,"network":{"rpcUrl":"http://127.0.0.1:8545","chainId":31337,"label":"a\u0007b"}}`,
		"remote simulator":       `{"version":1,"simulator":"http://10.0.0.2:8547"}`,
		"remote tor":             `{"version":1,"tor":"10.0.0.2:9050"}`,
		"helios without sepolia": `{"version":1,"helios":true,"network":{"rpcUrl":"http://127.0.0.1:8545","chainId":31337}}`,
		"helios alone":           `{"version":1,"helios":true}`,
		"low detector port":      `{"version":1,"detector":{"port":80}}`,
		"remote search":          `{"version":1,"searchUrl":"https://search.example.org"}`,
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			if f, err := ParseSetupFile([]byte(in)); err == nil {
				t.Fatalf("ParseSetupFile(%s) = %+v, want an error", in, f)
			}
		})
	}
	big := `{"version":1,"network":{"label":"` + strings.Repeat("a", MaxSetupFileBytes) + `"}}`
	if _, err := ParseSetupFile([]byte(big)); err == nil {
		t.Fatal("an oversized setup file was accepted")
	}
}

func TestParseSetupFileAcceptsEveryService(t *testing.T) {
	in := `{"version":1,
	  "network":{"rpcUrl":"http://127.0.0.1:8546","chainId":11155111,"label":"Sepolia through Helios"},
	  "helios":true,"simulator":"http://127.0.0.1:8547","tor":"127.0.0.1:9050",
	  "detector":{"port":42873,"tokenFile":"/x/pairing-token"},"searchUrl":"http://127.0.0.1:8888"}`
	f, err := ParseSetupFile([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if got := len(setupLines(f)); got != 6 {
		t.Fatalf("setup lines = %d, want 6", got)
	}
	empty, err := ParseSetupFile([]byte(`{"version":1,"network":{"rpcUrl":"http://127.0.0.1:8545","chainId":31337}}`))
	if err != nil || empty.Network.Label != "Network on this computer" {
		t.Fatalf("default label = %+v, %v", empty.Network, err)
	}
}

// The WebView must not reach ApplySetup: it would pair a detector without the native prompt.
func TestApplySetupIsNotARouterMethod(t *testing.T) {
	h := newTestHarness(t)
	if _, ok := NewRouter(h.api).handlers["ApplySetup"]; ok {
		t.Fatal("ApplySetup is registered in the router")
	}
}

func TestApplySetupDeclinedChangesNothing(t *testing.T) {
	ctx := context.Background()
	h, reader := newPresetHarness(t)
	h.prompter.confirmAllow = false
	before, _ := h.store.GetSettings(ctx)
	f := SetupFile{Version: 1, Network: &SetupNetwork{RPCURL: "http://127.0.0.1:8545", ChainID: 31337, Label: "Anvil"}, Tor: "127.0.0.1:9050"}
	rep, err := ApplySetup(ctx, h.api, f, nil)
	if err != nil || !rep.Declined || len(rep.Applied) != 0 {
		t.Fatalf("declined setup = %+v, %v", rep, err)
	}
	if n := len(reader.probes()); n != 0 {
		t.Fatalf("a declined setup tested %d networks", n)
	}
	if after, _ := h.store.GetSettings(ctx); after.ActiveRPCID != before.ActiveRPCID || after.TorMode != before.TorMode {
		t.Fatalf("a declined setup changed settings: %+v -> %+v", before, after)
	}
}

func TestApplySetupSavesEveryServiceAfterOneDialog(t *testing.T) {
	ctx := context.Background()
	h, reader := newPresetHarness(t)
	key := bytes.Repeat([]byte{7}, 32)
	_, port := startProtocolHelper(t, key)
	f := SetupFile{
		Version:   1,
		Network:   &SetupNetwork{RPCURL: "http://127.0.0.1:8545", ChainID: 31337, Label: "Anvil on this computer"},
		Simulator: "http://127.0.0.1:8547",
		Tor:       "127.0.0.1:9050",
		Detector:  &SetupDetector{Port: port},
		SearchURL: "http://127.0.0.1:8888",
	}
	rep, err := ApplySetup(ctx, h.api, f, []byte(hex.EncodeToString(key)+"\n"))
	if err != nil || rep.Declined || len(rep.Failed) != 0 {
		t.Fatalf("setup = %+v, %v", rep, err)
	}
	if n := confirmCount(h.prompter); n != 1 {
		t.Fatalf("setup opened %d dialogs, want exactly 1", n)
	}
	if n := len(h.prompter.secretReqs); n != 0 {
		t.Fatalf("setup opened %d secret prompts, want none", n)
	}
	detail := h.prompter.confirmReqs[0].Detail
	for _, want := range []string{"http://127.0.0.1:8545", "http://127.0.0.1:8547", "127.0.0.1:9050", fmt.Sprintf("127.0.0.1:%d", port), "http://127.0.0.1:8888"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("dialog detail %q does not name %s", detail, want)
		}
	}
	if got := reader.probes(); len(got) != 1 || got[0] != "http://127.0.0.1:8545" {
		t.Fatalf("network tests = %v, want one of http://127.0.0.1:8545", got)
	}

	settings, _ := h.store.GetSettings(ctx)
	if settings.TorMode != store.ModeOwn || settings.TorSOCKSAddr != "127.0.0.1:9050" {
		t.Fatalf("Tor = %s %q", settings.TorMode, settings.TorSOCKSAddr)
	}
	active, err := h.store.GetRPCProfile(ctx, settings.ActiveRPCID)
	if err != nil || active.ChainID != core.ChainID(31337) || active.SafeOrigin != "http://127.0.0.1:8545" {
		t.Fatalf("active network = %+v, %v", active, err)
	}
	cfg, _ := h.api.executionStore.GetExecutionConfig(ctx)
	if cfg.SimMode != store.ModeOwn || cfg.SimAnvilURL != "http://127.0.0.1:8547" || cfg.SearchURL != "http://127.0.0.1:8888" {
		t.Fatalf("execution config = %+v", cfg)
	}
	view, err := h.api.GetPrivacyDetector(ctx, GetPrivacyDetectorRequest{})
	if err != nil || view.Mode != store.ModeOwn || !view.Paired || view.Port != port {
		t.Fatalf("detector = %+v, %v", view, err)
	}
}

// A setting that fails is reported, and the others are still saved.
func TestApplySetupReportsAFailureAndKeepsGoing(t *testing.T) {
	ctx := context.Background()
	h, _ := newPresetHarness(t)
	_, port := startProtocolHelper(t, bytes.Repeat([]byte{7}, 32))
	f := SetupFile{Version: 1, Tor: "127.0.0.1:9050", Detector: &SetupDetector{Port: port}}
	rep, err := ApplySetup(ctx, h.api, f, []byte(strings.Repeat("ab", 32)))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Failed) != 1 || rep.Failed[0].Item != "detector" {
		t.Fatalf("failures = %+v, want only the detector", rep.Failed)
	}
	if len(rep.Applied) != 1 || rep.Applied[0] != "tor" {
		t.Fatalf("applied = %v, want tor", rep.Applied)
	}
	if view, _ := h.api.GetPrivacyDetector(ctx, GetPrivacyDetectorRequest{}); view.Paired {
		t.Fatal("a wrong token paired the detector")
	}
}
