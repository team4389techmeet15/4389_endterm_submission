package store

import (
	"context"
	"errors"
	"testing"
)

// An address's payment asset is saved for any well-formed address, saved contact or not.
// A second save replaces it, "" clears it, a bad change saves nothing of its batch, and
// ClearPreferences forgets it.
func TestAddressAssetsRoundTripAndClear(t *testing.T) {
	ctx := context.Background()
	s, _ := openTurnStore(t)
	const addr = "0xAbCdEf0123456789aBcDeF0123456789AbCdEf01"
	if err := s.SetPreferences(ctx, []PreferenceChange{{Key: PrefAddressAsset, Address: addr, Value: "DAI"}}, PrefSourceChat, 10); err != nil {
		t.Fatal(err)
	}
	got, err := s.AddressAssets(ctx)
	want := AddressAsset{Address: addr, Asset: "DAI", Source: PrefSourceChat, UpdatedMs: 10}
	if err != nil || len(got) != 1 || got["0xabcdef0123456789abcdef0123456789abcdef01"] != want {
		t.Fatalf("address assets = %+v, %v", got, err)
	}
	if err := s.SetPreferences(ctx, []PreferenceChange{{Key: PrefAddressAsset, Address: addr, Value: "USDC"}}, PrefSourceSettings, 20); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.AddressAssets(ctx); len(got) != 1 || got["0xabcdef0123456789abcdef0123456789abcdef01"].Asset != "USDC" {
		t.Fatalf("after replace = %+v", got)
	}
	for _, bad := range []PreferenceChange{
		{Key: PrefAddressAsset, Address: "0x1234", Value: "DAI"},
		{Key: PrefAddressAsset, Address: "0xZZCdEf0123456789aBcDeF0123456789AbCdEf01", Value: "DAI"},
		{Key: PrefAddressAsset, Address: addr, Value: "US DC"},
	} {
		err := s.SetPreferences(ctx, []PreferenceChange{{Key: PrefDefaultAsset, Value: "DAI"}, bad}, PrefSourceSettings, 30)
		if !errors.Is(err, ErrInvalidPreference) {
			t.Fatalf("bad change %+v: %v", bad, err)
		}
	}
	if p, _ := s.GetPreferences(ctx); p.DefaultAsset != "" {
		t.Fatalf("a refused batch saved the default asset %q", p.DefaultAsset)
	}
	if err := s.SetPreferences(ctx, []PreferenceChange{{Key: PrefAddressAsset, Address: addr, Value: ""}}, PrefSourceSettings, 40); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.AddressAssets(ctx); len(got) != 0 {
		t.Fatalf("after clear = %+v", got)
	}
	if err := s.SetPreferences(ctx, []PreferenceChange{{Key: PrefAddressAsset, Address: addr, Value: "DAI"}}, PrefSourceChat, 50); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearPreferences(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.AddressAssets(ctx); len(got) != 0 {
		t.Fatalf("after ClearPreferences = %+v", got)
	}
}
