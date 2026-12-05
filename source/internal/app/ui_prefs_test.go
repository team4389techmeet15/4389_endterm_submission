package app

import (
	"strings"
	"testing"
)

func TestUIPreferencesDefaultsAndRoundTrip(t *testing.T) {
	h := newTestHarness(t)
	got, err := h.api.GetUIPreferences(t.Context(), GetUIPreferencesRequest{})
	if err != nil || got != (UIPreferences{Theme: "dark", LastView: "agent"}) {
		t.Fatalf("defaults = %+v, %v", got, err)
	}
	want := UIPreferences{Theme: "light", LastView: "contacts"}
	if saved, err := h.api.SetUIPreferences(t.Context(), want); err != nil || saved != want {
		t.Fatalf("SetUIPreferences = %+v, %v", saved, err)
	}
	if got, err = h.api.GetUIPreferences(t.Context(), GetUIPreferencesRequest{}); err != nil || got != want {
		t.Fatalf("after save = %+v, %v", got, err)
	}
}

func TestUIPreferencesRejectsUnknownValues(t *testing.T) {
	h := newTestHarness(t)
	for _, p := range []UIPreferences{{Theme: "blue", LastView: "agent"}, {Theme: "dark", LastView: "connect"}, {}} {
		if _, err := h.api.SetUIPreferences(t.Context(), p); err == nil || !strings.Contains(err.Error(), "invalid_ui_preference") {
			t.Errorf("SetUIPreferences(%+v) err = %v, want invalid_ui_preference", p, err)
		}
	}
	if got, _ := h.api.GetUIPreferences(t.Context(), GetUIPreferencesRequest{}); got != (UIPreferences{Theme: "dark", LastView: "agent"}) {
		t.Fatalf("a refused value was saved: %+v", got)
	}
}
