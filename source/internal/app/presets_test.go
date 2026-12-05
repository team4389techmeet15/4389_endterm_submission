package app

import (
	"context"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/store"
)

// presetProbeReader records which server and chain each RPC test reached.
type presetProbeReader struct {
	mockChainReader
	mu      sync.Mutex
	origins []string
	chains  []core.ChainID
	err     error
}

func (r *presetProbeReader) ProbeRPC(ctx context.Context, ep *egress.RPCEndpoint, expected core.ChainID) (RPCProbeResult, error) {
	r.mu.Lock()
	r.origins = append(r.origins, ep.SafeOrigin())
	r.chains = append(r.chains, expected)
	err := r.err
	r.mu.Unlock()
	if err != nil {
		return RPCProbeResult{}, err
	}
	return r.mockChainReader.ProbeRPC(ctx, ep, expected)
}

func (r *presetProbeReader) probes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.origins...)
}

func newPresetHarness(t *testing.T) (*testHarness, *presetProbeReader) {
	t.Helper()
	h := newTestHarness(t)
	reader := &presetProbeReader{}
	h.api.chainReader = reader
	return h, reader
}

func confirmCount(p *mockPrompter) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.confirmReqs)
}

func TestNetworkPresetsResolveToConstants(t *testing.T) {
	ctx := context.Background()
	const publicURL = "https://ethereum-sepolia-rpc.publicnode.com"
	if got := networkPresets[PresetSepoliaPublic]; got.url != publicURL || got.chainID != core.Sepolia {
		t.Fatalf("sepolia-public resolves to %q on chain %d, want %q on Sepolia", got.url, got.chainID, publicURL)
	}
	if len(networkPresets) != 1 {
		t.Fatalf("networkPresets has %d entries; only sepolia-public has a fixed address", len(networkPresets))
	}

	h, reader := newPresetHarness(t)
	res, err := h.api.ActivateNetworkPreset(ctx, ActivateNetworkPresetRequest{Preset: PresetSepoliaPublic})
	if err != nil || !res.Activated || res.Profile == nil {
		t.Fatalf("ActivateNetworkPreset = %+v, %v", res, err)
	}
	p := res.Profile
	if p.SafeOrigin != publicURL || p.ChainID != uint64(core.Sepolia) || !p.IsActive {
		t.Fatalf("profile = %+v, want the active Sepolia profile on %s", p, publicURL)
	}
	if got := reader.probes(); len(got) != 1 || got[0] != publicURL || reader.chains[0] != core.Sepolia {
		t.Fatalf("RPC tests reached %v on %v, want one test of %s on Sepolia", got, reader.chains, publicURL)
	}
	stored, err := h.store.GetRPCProfile(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	rawURL, err := h.api.loadChainURL(ctx, stored)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawURL) != publicURL {
		t.Fatalf("Keychain holds %q, want the preset constant %q", rawURL, publicURL)
	}

	// Picking the preset again updates its own profile and adds no second row.
	again, err := h.api.ActivateNetworkPreset(ctx, ActivateNetworkPresetRequest{Preset: PresetSepoliaPublic})
	if err != nil || !again.Activated || again.Profile == nil || again.Profile.ID != p.ID {
		t.Fatalf("second ActivateNetworkPreset = %+v, %v; want the same profile %s", again, err, p.ID)
	}
	if rpcs, _ := h.store.ListRPCProfiles(ctx); len(rpcs) != 1 {
		t.Fatalf("%d saved networks after picking the preset twice, want 1", len(rpcs))
	}
}

func TestPresetActivationShowsNativeConfirm(t *testing.T) {
	ctx := context.Background()
	h, reader := newPresetHarness(t)

	h.prompter.confirmAllow = false
	keychainBefore := h.secrets.OpsCount()
	res, err := h.api.ActivateNetworkPreset(ctx, ActivateNetworkPresetRequest{Preset: PresetSepoliaPublic})
	if err != nil || res.Activated || res.Profile != nil {
		t.Fatalf("declined ActivateNetworkPreset = %+v, %v; want not activated", res, err)
	}
	if n := confirmCount(h.prompter); n != 1 {
		t.Fatalf("%d native dialogs, want 1", n)
	}
	dialog := h.prompter.lastConfirm()
	for _, want := range []string{"Sepolia", "https://ethereum-sepolia-rpc.publicnode.com"} {
		if !strings.Contains(dialog.Detail, want) {
			t.Fatalf("dialog detail %q does not name %q", dialog.Detail, want)
		}
	}
	if !strings.Contains(dialog.Message, sepoliaPublicNotice) {
		t.Fatalf("dialog message %q lacks the disclosure %q", dialog.Message, sepoliaPublicNotice)
	}
	// The dialog comes before any request, so a declined preset tells publicnode.com nothing.
	if got := reader.probes(); len(got) != 0 {
		t.Fatalf("a declined preset reached %v", got)
	}
	if got := h.secrets.OpsCount(); got != keychainBefore {
		t.Fatalf("a declined preset made %d Keychain calls", got-keychainBefore)
	}
	if rpcs, _ := h.store.ListRPCProfiles(ctx); len(rpcs) != 0 {
		t.Fatalf("a declined preset saved %d networks", len(rpcs))
	}

	h.prompter.confirmAllow = true
	res, err = h.api.ActivateNetworkPreset(ctx, ActivateNetworkPresetRequest{Preset: PresetSepoliaPublic})
	if err != nil || !res.Activated {
		t.Fatalf("approved ActivateNetworkPreset = %+v, %v", res, err)
	}
	if n := confirmCount(h.prompter); n != 2 {
		t.Fatalf("%d native dialogs after the approved try, want 2", n)
	}
	if got := reader.probes(); len(got) != 1 {
		t.Fatalf("an approved preset ran %d RPC tests, want 1", len(got))
	}
}

func TestPresetFailedTestStoresNothing(t *testing.T) {
	ctx := context.Background()
	h, reader := newPresetHarness(t)
	reader.err = read.ErrWrongChain
	keychainBefore := h.secrets.OpsCount()
	_, err := h.api.ActivateNetworkPreset(ctx, ActivateNetworkPresetRequest{Preset: PresetSepoliaPublic})
	if apiErrorCode(err) != "wrong_chain" {
		t.Fatalf("ActivateNetworkPreset with a failing test = %v, want wrong_chain", err)
	}
	if got := h.secrets.OpsCount(); got != keychainBefore {
		t.Fatalf("a failed test made %d Keychain calls", got-keychainBefore)
	}
	if rpcs, _ := h.store.ListRPCProfiles(ctx); len(rpcs) != 0 {
		t.Fatalf("a failed test saved %d networks", len(rpcs))
	}
}

// The public preset waits for bundled Tor like every other public request (design 3.3): while Tor
// starts, its RPC test fails with tor_down before an egress handle exists, and nothing is saved.
func TestPresetWaitsForBundledTor(t *testing.T) {
	ctx := context.Background()
	h, reader := newPresetHarness(t)
	host, _ := withFakeHelperHost(t, h)
	setTorMode(t, h, store.ModeIncluded, "")
	host.setServices(HostServiceStatus{Service: ServiceTor, State: "starting", Progress: 40})

	_, err := h.api.ActivateNetworkPreset(ctx, ActivateNetworkPresetRequest{Preset: PresetSepoliaPublic})
	requireCode(t, "ActivateNetworkPreset while Tor starts", err, "tor_down")
	if got := reader.probes(); len(got) != 0 {
		t.Fatalf("the RPC test reached %v while Tor starts", got)
	}
	if rpcs, _ := h.store.ListRPCProfiles(ctx); len(rpcs) != 0 {
		t.Fatalf("a preset saved %d networks while Tor starts", len(rpcs))
	}
}

func TestUnknownPresetRefused(t *testing.T) {
	ctx := context.Background()
	h, reader := newPresetHarness(t)
	for _, preset := range []NetworkPreset{"", "custom", "mainnet", "SEPOLIA-PUBLIC", " sepolia-public"} {
		if _, err := h.api.ActivateNetworkPreset(ctx, ActivateNetworkPresetRequest{Preset: preset}); apiErrorCode(err) != "unknown_preset" {
			t.Fatalf("preset %q = %v, want unknown_preset", preset, err)
		}
	}
	if n := confirmCount(h.prompter); n != 0 {
		t.Fatalf("unknown presets opened %d native dialogs", n)
	}
	if got := reader.probes(); len(got) != 0 {
		t.Fatalf("unknown presets reached %v", got)
	}
}
