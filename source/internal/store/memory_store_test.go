package store

import (
	"context"
	"errors"
	"testing"
)

func TestPreferencesRoundTripAndClear(t *testing.T) {
	ctx := context.Background()
	s, _ := openTurnStore(t)
	if p, err := s.GetPreferences(ctx); err != nil || p != (Preferences{}) {
		t.Fatalf("empty preferences = %+v, %v", p, err)
	}
	if err := s.SetPreference(ctx, PrefDefaultAsset, "USDC", PrefSourceChat, 10); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPreference(ctx, PrefReplyLength, "short", PrefSourceSettings, 20); err != nil {
		t.Fatal(err)
	}
	p, err := s.GetPreferences(ctx)
	if err != nil || p != (Preferences{DefaultAsset: "USDC", DefaultAssetUpdatedMs: 10, ReplyLength: "short", ReplyLengthUpdatedMs: 20, Source: PrefSourceSettings}) {
		t.Fatalf("preferences = %+v, %v", p, err)
	}
	// An empty value clears one preference and keeps the other.
	if err := s.SetPreference(ctx, PrefDefaultAsset, "", PrefSourceSettings, 30); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.GetPreferences(ctx); p.DefaultAsset != "" || p.DefaultAssetUpdatedMs != 0 || p.ReplyLength != "short" {
		t.Fatalf("after clearing one = %+v", p)
	}
	for _, bad := range []struct{ key, value, source string }{
		{"pin", "1234", PrefSourceSettings},
		{PrefReplyLength, "long", PrefSourceSettings},
		{PrefDefaultAsset, "US DC", PrefSourceSettings},
		{PrefDefaultAsset, "USDC", "web"},
	} {
		if err := s.SetPreference(ctx, bad.key, bad.value, bad.source, 40); !errors.Is(err, ErrInvalidPreference) {
			t.Fatalf("%+v saved: %v", bad, err)
		}
	}
	// A batch with one bad change saves none of them.
	if err := s.SetPreferences(ctx, []PreferenceChange{{Key: PrefReplyLength, Value: "normal"}, {Key: PrefDefaultAsset, Value: "US DC"}}, PrefSourceSettings, 50); !errors.Is(err, ErrInvalidPreference) {
		t.Fatalf("bad batch saved: %v", err)
	}
	if p, _ := s.GetPreferences(ctx); p.ReplyLength != "short" {
		t.Fatalf("bad batch changed %+v", p)
	}
	if err := s.SetPreferences(ctx, []PreferenceChange{{Key: PrefReplyLength, Value: "normal"}, {Key: PrefDefaultAsset, Value: "DAI"}}, PrefSourceSettings, 60); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.GetPreferences(ctx); p.ReplyLength != "normal" || p.DefaultAsset != "DAI" {
		t.Fatalf("batch saved %+v", p)
	}
	if err := s.ClearPreferences(ctx); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.GetPreferences(ctx); p != (Preferences{}) {
		t.Fatalf("after clear = %+v", p)
	}
}

// A contact's payment asset is saved for a saved contact only, in the same all-or-nothing
// batch as the other preferences; deleting the contact deletes it, and ClearPreferences
// forgets it.
func TestContactAssetsRoundTripCascadeAndClear(t *testing.T) {
	ctx := context.Background()
	s, _ := openTurnStore(t)
	for _, c := range []Contact{
		{ID: "c-ram", Label: "Ram", LabelKey: "ram", Address: "0x1111111111111111111111111111111111111111", ConfirmedAtMs: 1, CreatedAtMs: 1, Source: "settings"},
		{ID: "c-mohan", Label: "Mohan", LabelKey: "mohan", Address: "0x2222222222222222222222222222222222222222", ConfirmedAtMs: 1, CreatedAtMs: 1, Source: "settings"},
	} {
		if err := s.AddContact(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	ram, mohan := GlobalContactEntityID("c-ram"), GlobalContactEntityID("c-mohan")
	if err := s.SetPreferences(ctx, []PreferenceChange{
		{Key: PrefContactAsset, ContactID: ram, Value: "USDC"},
		{Key: PrefContactAsset, ContactID: mohan, Value: "ETH"},
	}, PrefSourceChat, 10); err != nil {
		t.Fatal(err)
	}
	got, err := s.ContactAssets(ctx)
	if err != nil || len(got) != 2 || got[ram] != (ContactAsset{ContactID: ram, Asset: "USDC", Source: PrefSourceChat, UpdatedMs: 10}) || got[mohan].Asset != "ETH" {
		t.Fatalf("contact assets = %+v, %v", got, err)
	}
	// A change for an entity that is not a saved contact, or of a bad shape, saves nothing of
	// its batch.
	for _, bad := range []PreferenceChange{
		{Key: PrefContactAsset, ContactID: "ent_nobody", Value: "DAI"},
		{Key: PrefContactAsset, ContactID: ram, Value: "US DC"},
		{Key: PrefContactAsset, ContactID: "not-an-id", Value: "DAI"},
	} {
		err := s.SetPreferences(ctx, []PreferenceChange{{Key: PrefDefaultAsset, Value: "DAI"}, bad}, PrefSourceSettings, 20)
		if !errors.Is(err, ErrInvalidPreference) {
			t.Fatalf("bad change %+v: %v", bad, err)
		}
	}
	if p, _ := s.GetPreferences(ctx); p.DefaultAsset != "" {
		t.Fatalf("a refused batch saved %+v", p)
	}
	if err := s.SetPreferences(ctx, []PreferenceChange{{Key: PrefContactAsset, ContactID: mohan, Value: ""}}, PrefSourceSettings, 30); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ContactAssets(ctx); len(got) != 1 || got[mohan].Asset != "" {
		t.Fatalf("after clearing one = %+v", got)
	}
	if err := s.DeleteContact(ctx, "c-ram"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ContactAssets(ctx); len(got) != 0 {
		t.Fatalf("a deleted contact kept its asset: %+v", got)
	}
	if err := s.SetPreferences(ctx, []PreferenceChange{{Key: PrefContactAsset, ContactID: mohan, Value: "ETH"}, {Key: PrefReplyLength, Value: "short"}}, PrefSourceSettings, 40); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearPreferences(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ContactAssets(ctx); len(got) != 0 {
		t.Fatalf("ClearPreferences kept %+v", got)
	}
	if p, _ := s.GetPreferences(ctx); p != (Preferences{}) {
		t.Fatalf("ClearPreferences kept %+v", p)
	}
}

// A stated context window is kept per connection and model, replaced by a later one, and
// deleted with its connection.
func TestModelContextWindowsAreKept(t *testing.T) {
	ctx := context.Background()
	s, _ := openTurnStore(t)
	conns, err := s.ListModelConnections(ctx)
	if err != nil || len(conns) == 0 {
		t.Fatalf("connections = %v, %v", conns, err)
	}
	id := conns[0].ID
	if w, err := s.ModelContextWindow(ctx, id, "m"); err != nil || w != 0 {
		t.Fatalf("unknown window = %d, %v", w, err)
	}
	if err := s.SetModelContextWindow(ctx, id, "m", 8192, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.SetModelContextWindow(ctx, id, "m", 16384, 2); err != nil {
		t.Fatal(err)
	}
	if w, err := s.ModelContextWindow(ctx, id, "m"); err != nil || w != 16384 {
		t.Fatalf("window = %d, %v", w, err)
	}
	if err := s.SetModelContextWindow(ctx, id, "m", 0, 3); err == nil {
		t.Fatal("a zero window was kept")
	}
	if err := s.SetModelContextWindow(ctx, "no-such-connection", "m", 8192, 4); err == nil {
		t.Fatal("a window was kept for a connection that does not exist")
	}
}

func TestUIPreferencesDefaultRoundTripAndClosedLists(t *testing.T) {
	ctx := context.Background()
	s, _ := openTurnStore(t)
	if p, err := s.GetUIPreferences(ctx); err != nil || p != DefaultUIPreferences {
		t.Fatalf("defaults = %+v, %v", p, err)
	}
	want := UIPreferences{Theme: "light", LastView: "wallet"}
	if err := s.SetUIPreferences(ctx, want, 10); err != nil {
		t.Fatal(err)
	}
	if p, err := s.GetUIPreferences(ctx); err != nil || p != want {
		t.Fatalf("saved = %+v, %v", p, err)
	}
	if err := s.SetUIPreferences(ctx, UIPreferences{Theme: "blue", LastView: "agent"}, 20); !errors.Is(err, ErrInvalidUIPreference) {
		t.Fatalf("theme blue err = %v", err)
	}
	// The table refuses a value that skips the Go check.
	if _, err := s.db.ExecContext(ctx, `UPDATE ui_preferences SET last_view = 'connect'`); err == nil {
		t.Fatal("the table accepted last_view connect")
	}
}
