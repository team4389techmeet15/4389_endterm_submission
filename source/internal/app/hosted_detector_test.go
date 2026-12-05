package app

import (
	"testing"

	"accesslayer/internal/store"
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
