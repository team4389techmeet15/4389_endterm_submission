package app

import (
	"testing"

	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
)

// With a hosted default model, name protection is always on: turning the detector off is
// refused, and a detector found off (an older saved state) is turned on again.
func TestHostedDefaultKeepsPrivacyProtectionOn(t *testing.T) {
	f := newFollowFixture(t, true)
	ctx := t.Context()
	if _, err := f.h.api.SetServiceMode(ctx, SetServiceModeRequest{Service: ServiceDetector, Mode: store.ModeOff}); apiCode(err) != "detector_required" {
		t.Fatalf("turning protection off with a hosted default = %v", err)
	}
	setDetectorOff(t, f)
	f.h.api.ensureHostedDetector(ctx)
	if det, err := f.h.store.GetDetectorConfig(ctx); err != nil || det.Mode != store.ModeIncluded {
		t.Fatalf("detector after ensureHostedDetector = %+v, %v", det, err)
	}
}

// With a model on this Mac as the default, protection stays the user's choice.
func TestLocalDefaultLeavesPrivacyProtectionAlone(t *testing.T) {
	f := newFollowFixture(t, false)
	ctx := t.Context()
	setDetectorOff(t, f)
	f.h.api.ensureHostedDetector(ctx)
	if det, err := f.h.store.GetDetectorConfig(ctx); err != nil || det.Mode != store.ModeOff {
		t.Fatalf("detector with a local default = %+v, %v", det, err)
	}
}

func setDetectorOff(t *testing.T, f *followFixture) {
	t.Helper()
	det, err := f.h.store.GetDetectorConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	det.Mode = store.ModeOff
	if err := f.h.store.SetDetectorConfig(t.Context(), det); err != nil {
		t.Fatal(err)
	}
}

// Payments are always checked: Off is "RPC provider (remote)", which asks first and turns the
// provider fallback on; a local choice turns it off; and Off saved with no fallback becomes
// Included at startup.
func TestPaymentCheckAlwaysHasAChecker(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	withFakeHelperHost(t, h)
	exec := func() executionstore.ExecutionConfig {
		t.Helper()
		cfg, err := h.api.executionStore.GetExecutionConfig(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	h.prompter.confirmAllow = false
	if _, err := h.api.SetServiceMode(ctx, SetServiceModeRequest{Service: ServiceSim, Mode: store.ModeOff}); apiCode(err) != "canceled" {
		t.Fatalf("declined provider choice = %v", err)
	}
	if cfg := exec(); cfg.SimMode != store.ModeIncluded || cfg.AllowRPCSimulationFallback {
		t.Fatalf("after decline: %+v", cfg)
	}
	h.prompter.confirmAllow = true
	if _, err := h.api.SetServiceMode(ctx, SetServiceModeRequest{Service: ServiceSim, Mode: store.ModeOff}); err != nil {
		t.Fatal(err)
	}
	if cfg := exec(); cfg.SimMode != store.ModeOff || !cfg.AllowRPCSimulationFallback {
		t.Fatalf("provider choice saved %+v", cfg)
	}
	if _, err := h.api.SetExecutionConfig(ctx, executionConfigView{}); apiCode(err) != "simulator_required" {
		t.Fatalf("fallback off with the simulator off = %v", err)
	}
	if _, err := h.api.SetServiceMode(ctx, SetServiceModeRequest{Service: ServiceSim, Mode: store.ModeIncluded}); err != nil {
		t.Fatal(err)
	}
	if cfg := exec(); cfg.SimMode != store.ModeIncluded || cfg.AllowRPCSimulationFallback {
		t.Fatalf("local choice saved %+v", cfg)
	}
	cfg := exec()
	cfg.SimMode = store.ModeOff
	if err := h.api.executionStore.SetExecutionConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	h.api.ensurePaymentCheck(ctx)
	if cfg := exec(); cfg.SimMode != store.ModeIncluded {
		t.Fatalf("saved Off with no fallback stayed %q", cfg.SimMode)
	}
}

// Startup repairs an older saved state without a helper host and without applying services
// itself, so it never waits on the host.
func TestStartupRepairsProtectionWithoutAHelperHost(t *testing.T) {
	f := newFollowFixture(t, true)
	setDetectorOff(t, f)
	f.h.api.helperHost = nil
	SyncStartupServices(t.Context(), f.h.api)
	if det, err := f.h.store.GetDetectorConfig(t.Context()); err != nil || det.Mode != store.ModeIncluded {
		t.Fatalf("detector after startup = %+v, %v", det, err)
	}
}
