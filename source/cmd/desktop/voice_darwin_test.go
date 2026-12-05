//go:build darwin

package main

import (
	"testing"

	"accesslayer/internal/app"
)

// The native engine list must decode into all four engines, available or not. An empty list
// hides the voice controls.
func TestVoiceEnginesDecode(t *testing.T) {
	engines := newDarwinShell(nil).Voice().VoiceEngines()
	want := []string{app.VoiceEngineAppleUS, app.VoiceEngineAppleIN, app.VoiceEngineAppleNew}
	if len(engines) != len(want) {
		t.Fatalf("got %d engines (%+v), want %d", len(engines), engines, len(want))
	}
	for i, e := range engines {
		if e.ID != want[i] || e.Label == "" {
			t.Errorf("engine %d = %+v, want id %s and a label", i, e, want[i])
		}
		if !e.Available && e.Reason == "" {
			t.Errorf("engine %s is unavailable with no reason", e.ID)
		}
	}
	for _, e := range engines {
		if !e.Live {
			t.Errorf("engine %s does not show text while speaking", e.ID)
		}
	}
}
