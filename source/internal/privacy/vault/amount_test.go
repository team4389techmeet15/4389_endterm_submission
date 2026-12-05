package vault_test

import (
	"errors"
	"strings"
	"testing"

	"accesslayer/internal/privacy/vault"
)

// Equal typed digits keep one handle in a conversation, and every chain amount gets a fresh
// handle, so two chain handles never show that two chain amounts are equal.
func TestAmountHandlesPerValue(t *testing.T) {
	v, err := vault.New("conv-amt")
	if err != nil {
		t.Fatal(err)
	}
	typed := make([]vault.TrustedRef, 2)
	chain := make([]vault.ExternalRef, 2)
	for i := range 2 {
		if typed[i], err = v.RegisterTypedAmount("5", 1, 10); err != nil {
			t.Fatalf("RegisterTypedAmount: %v", err)
		}
		if chain[i], err = v.RegisterExternalAmount("250.12 USDC", 1, 10); err != nil {
			t.Fatalf("RegisterExternalAmount: %v", err)
		}
	}
	handles := []string{typed[0].Handle(), chain[0].Handle(), typed[1].Handle(), chain[1].Handle()}
	if want := []string{"[AMT_1]", "[AMT_2]", "[AMT_1]", "[AMT_3]"}; strings.Join(handles, " ") != strings.Join(want, " ") {
		t.Fatalf("handles = %v, want %v from the global counter", handles, want)
	}

	check := func(v *vault.Vault) {
		t.Helper()
		for _, ref := range typed {
			got, ok := v.LookupTrustedHandle(ref.Handle())
			if !ok {
				t.Fatalf("typed %s not found as trusted", ref.Handle())
			}
			if e, err := v.ResolveTrusted(got); err != nil || e.Kind != vault.KindAmount || e.CanonicalValue != "5" || e.TurnSeq != 1 {
				t.Fatalf("typed %s = %+v %v", ref.Handle(), e, err)
			}
			if _, ok := v.LookupExternalHandle(ref.Handle()); ok {
				t.Fatalf("typed %s found as external", ref.Handle())
			}
		}
		for _, ref := range chain {
			got, ok := v.LookupExternalHandle(ref.Handle())
			if !ok {
				t.Fatalf("chain %s not found as external", ref.Handle())
			}
			if e, err := v.ResolveExternal(got); err != nil || e.Kind != vault.KindAmount || e.CanonicalValue != "250.12 USDC" {
				t.Fatalf("chain %s = %+v %v", ref.Handle(), e, err)
			}
			if _, ok := v.LookupTrustedHandle(ref.Handle()); ok {
				t.Fatalf("chain %s found as trusted", ref.Handle())
			}
		}
	}
	check(v)

	snap := v.Snapshot()
	loaded, err := vault.Load("conv-amt", snap.NextSeq, snap.Entries)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	check(loaded)
	if again, err := loaded.RegisterTypedAmount("5", 2, 20); err != nil || again.Handle() != "[AMT_1]" {
		t.Fatalf("an equal typed amount after Load = %q %v, want [AMT_1] again", again.Handle(), err)
	}
	if e, ok := loaded.Entry("[AMT_1]"); !ok || e.TurnSeq != 2 {
		t.Fatalf("reused typed amount = %+v, want turn 2", e)
	}
	if again, err := loaded.RegisterExternalAmount("250.12 USDC", 2, 20); err != nil || again.Handle() != "[AMT_4]" {
		t.Fatalf("an equal chain amount after Load = %q %v, want the fresh [AMT_4]", again.Handle(), err)
	}
	if again, err := loaded.RegisterTypedAmount("6", 2, 20); err != nil || again.Handle() != "[AMT_5]" {
		t.Fatalf("a new typed amount after Load = %q %v, want the fresh [AMT_5]", again.Handle(), err)
	}
}

// A vault from before typed amounts were reused can hold one typed value under several
// handles. After Load, the earliest of them is reused, whatever the entry order.
func TestEarlierEqualTypedAmountsReuseTheFirstHandle(t *testing.T) {
	entry := func(seq int, handle string) vault.Entry {
		return vault.Entry{SeqNum: seq, Handle: handle, TrustClass: vault.TrustTrusted, Kind: vault.KindAmount, CanonicalValue: "5", TurnSeq: 1, CreatedAtMs: 10}
	}
	v, err := vault.Load("conv-amt", 4, []vault.Entry{entry(3, "[AMT_3]"), entry(1, "[AMT_1]")})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if ref, err := v.RegisterTypedAmount("5", 2, 20); err != nil || ref.Handle() != "[AMT_1]" {
		t.Fatalf("RegisterTypedAmount = %q %v, want the earliest [AMT_1]", ref.Handle(), err)
	}
	if snap := v.Snapshot(); snap.NextSeq != 4 || len(snap.Entries) != 2 {
		t.Fatalf("snapshot = next %d, %d entries, want 4 and 2", snap.NextSeq, len(snap.Entries))
	}
}

func TestAmountValueFormat(t *testing.T) {
	v, err := vault.New("conv-amt")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"<b>1</b> ETH", "1e5 ETH", "5.", "-5", "", " 5", "5 ", "5\n", "٥"} {
		if _, err := v.RegisterExternalAmount(bad, 1, 1); !errors.Is(err, vault.ErrInvalidValue) {
			t.Errorf("RegisterExternalAmount(%q) = %v, want ErrInvalidValue", bad, err)
		}
		if _, err := v.RegisterTypedAmount(bad, 1, 1); !errors.Is(err, vault.ErrInvalidValue) {
			t.Errorf("RegisterTypedAmount(%q) = %v, want ErrInvalidValue", bad, err)
		}
	}
	for _, bad := range []string{"1,000.50", "0.0137", "250.10 USDC", "01 ETH", "1 $", strings.Repeat("1", 120) + " USDCUSDCUSDCUSDC"} {
		if _, err := v.RegisterExternalAmount(bad, 1, 1); !errors.Is(err, vault.ErrInvalidValue) {
			t.Errorf("RegisterExternalAmount(%q) = %v, want ErrInvalidValue", bad, err)
		}
	}
	for _, bad := range []string{"250.12 USDC", "0 ETH", "1,,000", ".5", strings.Repeat("9", 65)} {
		if _, err := v.RegisterTypedAmount(bad, 1, 1); !errors.Is(err, vault.ErrInvalidValue) {
			t.Errorf("RegisterTypedAmount(%q) = %v, want ErrInvalidValue", bad, err)
		}
	}
	if _, err := v.RegisterTypedAmount("5", -1, 1); !errors.Is(err, vault.ErrInvalidValue) {
		t.Errorf("negative turn_seq = %v, want ErrInvalidValue", err)
	}
	if snap := v.Snapshot(); snap.NextSeq != 1 || len(snap.Entries) != 0 {
		t.Fatalf("a refused amount used the counter: %+v", snap)
	}

	for _, good := range []string{"250.12 USDC", "0 ETH", "0.000001 WETH", strings.Repeat("1", 111) + " USDCUSDCUSDCUSDC"} {
		if _, err := v.RegisterExternalAmount(good, 1, 1); err != nil {
			t.Errorf("RegisterExternalAmount(%q) = %v", good, err)
		}
	}
	for _, good := range []string{"1,000.50", "0.0137", "5", "007", strings.Repeat("9", 64)} {
		if _, err := v.RegisterTypedAmount(good, 1, 1); err != nil {
			t.Errorf("RegisterTypedAmount(%q) = %v", good, err)
		}
	}

	// Load checks each stored amount against the form of its own trust class.
	for name, e := range map[string]vault.Entry{
		"typed form stored as chain": {SeqNum: 1, Handle: "[AMT_1]", TrustClass: vault.TrustExternal, Kind: vault.KindAmount, CanonicalValue: "1,000.50"},
		"chain form stored as typed": {SeqNum: 1, Handle: "[AMT_1]", TrustClass: vault.TrustTrusted, Kind: vault.KindAmount, CanonicalValue: "250.12 USDC"},
		"alias-class amount":         {SeqNum: 1, Handle: "[AMT_1]", TrustClass: vault.TrustAlias, Kind: vault.KindAmount, CanonicalValue: "5"},
		"amount with another handle": {SeqNum: 1, Handle: "[ADDR_1]", TrustClass: vault.TrustTrusted, Kind: vault.KindAmount, CanonicalValue: "5"},
	} {
		if _, err := vault.Load("conv-amt", 2, []vault.Entry{e}); !errors.Is(err, vault.ErrInvalidSnapshot) {
			t.Errorf("Load %s = %v, want ErrInvalidSnapshot", name, err)
		}
	}
}
