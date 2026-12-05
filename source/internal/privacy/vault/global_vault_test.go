package vault_test

import (
	"errors"
	"slices"
	"testing"

	"accesslayer/internal/privacy/vault"
)

func TestStandingAmountsProjectEntityAndCanonicalizeForMemory(t *testing.T) {
	walletAddr := mustAddr(t, "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed")
	momAddr := mustAddr(t, "0x71C7656EC7ab88b098defB751B7401B5f6d8976F")
	extAddr := mustAddr(t, "0xE7f5dF00644c7b4fA4e2daae4Fa8965cCe4b33f5")

	entWallet := vault.GlobalEntity{
		ID:             "ent_w_wallet01",
		Kind:           "wallet",
		Label:          "My Wallet",
		CanonicalValue: walletAddr.Checksum(),
	}
	entMom := vault.GlobalEntity{
		ID:             "ent_c_mom00001",
		Kind:           "contact",
		Label:          "Mom",
		CanonicalValue: momAddr.Checksum(),
		GenericRole:    "mom",
		ContactID:      "c-mom",
	}
	entRent := vault.GlobalEntity{
		ID:             "ent_a_rent0001",
		Kind:           "amount",
		Label:          "monthly rent",
		CanonicalValue: "1200 USDC",
		MetaJSON:       `{"asset":"USDC","decimals":6,"base_units":"1200000000","origin":"standing"}`,
	}

	v, err := vault.New("conv-1")
	if err != nil {
		t.Fatal(err)
	}

	// Project wallet, contact, and standing amount.
	wRef, err := v.ProjectEntity(entWallet, 1, 100)
	if err != nil || wRef.Handle() != "[MY_WALLET]" {
		t.Fatalf("ProjectEntity(wallet) = %v, %v", wRef, err)
	}
	cRef, err := v.ProjectEntity(entMom, 1, 101)
	if err != nil || cRef.Handle() != "[CONTACT_2]" {
		t.Fatalf("ProjectEntity(contact) = %v, %v", cRef, err)
	}
	aRef, err := v.ProjectEntity(entRent, 1, 102)
	if err != nil || aRef.Handle() != "[AMT_3]" {
		t.Fatalf("ProjectEntity(amount) = %v, %v", aRef, err)
	}

	// Idempotent projection inside the same conversation reuses the exact handles.
	aRefAgain, err := v.ProjectEntity(entRent, 2, 200)
	if err != nil || aRefAgain.Handle() != aRef.Handle() {
		t.Fatalf("second ProjectEntity(amount) = %v, %v; want %s", aRefAgain, err, aRef.Handle())
	}
	eRent, err := v.ResolveTrusted(aRef)
	if err != nil || eRent.CanonicalValue != "1200 USDC" || eRent.EntityID != entRent.ID || eRent.DisplayLabel != "monthly rent" || eRent.SourceOrigin != vault.OriginGlobalMemory {
		t.Fatalf("resolved standing amount = %+v, %v", eRent, err)
	}

	// CanonicalizeForMemory maps [MY_WALLET], [CONTACT_2], and standing [AMT_3] -> {{ent_*}}.
	canon, ids, err := v.CanonicalizeForMemory("Monthly rent from [MY_WALLET] to [CONTACT_2] is [AMT_3].")
	if err != nil {
		t.Fatalf("CanonicalizeForMemory: %v", err)
	}
	wantCanon := "Monthly rent from {{ent_w_wallet01}} to {{ent_c_mom00001}} is {{ent_a_rent0001}}."
	if canon != wantCanon {
		t.Fatalf("canon = %q, want %q", canon, wantCanon)
	}
	wantIDs := []vault.EntityID{"ent_w_wallet01", "ent_c_mom00001", "ent_a_rent0001"}
	if !slices.Equal(ids, wantIDs) {
		t.Fatalf("ids = %v, want %v", ids, wantIDs)
	}

	// CanonicalizeForMemory rejects [EXT_*], session-only handles without EntityID, aliases, and markers.
	extRef, err := v.RegisterExternalAddress(extAddr, 2, 201)
	if err != nil {
		t.Fatal(err)
	}
	typedRef, err := v.RegisterTypedAmount("50", 2, 202)
	if err != nil {
		t.Fatal(err)
	}
	personHandle, err := v.RegisterAlias(vault.KindPerson, "Bob", 2, 203)
	if err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]string{
		"external address": "Send to " + extRef.Handle(),
		"session-only amt": "Send " + typedRef.Handle(),
		"unbound person":   "Pay " + personHandle,
		"unknown handle":   "Pay [CONTACT_99]",
		"system marker":    "Note [REDACTED_SECRET]",
	} {
		if _, _, err := v.CanonicalizeForMemory(bad); !errors.Is(err, vault.ErrUntrustedForMemory) {
			t.Errorf("%s (%q): err = %v, want ErrUntrustedForMemory", name, bad, err)
		}
	}

	// Snapshot + Load round-trip preserves entity_id, display_label, source_origin, amount_meta.
	snap := v.Snapshot()
	reloaded, err := vault.Load("conv-1", snap.NextSeq, snap.Entries)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, ok := reloaded.LookupByEntityID(entRent.ID); !ok || got.Handle != "[AMT_3]" || got.CanonicalValue != "1200 USDC" {
		t.Fatalf("LookupByEntityID after Load = %+v, %v", got, ok)
	}
	if got, ok := reloaded.LookupAlias(personHandle); !ok || got.DisplayLabel != "Bob" {
		t.Fatalf("person DisplayLabel after Load = %+v, %v", got, ok)
	}
}

func TestCrossSessionUnlinkability(t *testing.T) {
	momAddr := mustAddr(t, "0x71C7656EC7ab88b098defB751B7401B5f6d8976F")
	otherAddr := mustAddr(t, "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed")
	entMom := vault.GlobalEntity{
		ID:             "ent_c_mom00001",
		Kind:           "contact",
		Label:          "Mom",
		CanonicalValue: momAddr.Checksum(),
	}
	entRent := vault.GlobalEntity{
		ID:             "ent_a_rent0001",
		Kind:           "amount",
		Label:          "monthly rent",
		CanonicalValue: "1200 USDC",
	}

	v1, err := vault.New("conv-A")
	if err != nil {
		t.Fatal(err)
	}
	c1, err := v1.ProjectEntity(entMom, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	a1, err := v1.ProjectEntity(entRent, 1, 11)
	if err != nil {
		t.Fatal(err)
	}

	// Conversation B has other handles allocated first so the same global entities
	// get completely independent handle numbers.
	v2, err := vault.New("conv-B")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v2.RegisterTrustedAddress(otherAddr, 1, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := v2.RegisterTrustedURL("https://ethereum.org", 1, 11); err != nil {
		t.Fatal(err)
	}
	if _, err := v2.RegisterAlias(vault.KindPerson, "Charlie", 1, 12); err != nil {
		t.Fatal(err)
	}
	c2, err := v2.ProjectEntity(entMom, 1, 13)
	if err != nil {
		t.Fatal(err)
	}
	a2, err := v2.ProjectEntity(entRent, 1, 14)
	if err != nil {
		t.Fatal(err)
	}

	if c1.Handle() == c2.Handle() {
		t.Fatalf("expected independent contact handles across sessions, both got %s", c1.Handle())
	}
	if a1.Handle() == a2.Handle() {
		t.Fatalf("expected independent amount handles across sessions, both got %s", a1.Handle())
	}
	if c1.Handle() != "[CONTACT_1]" || c2.Handle() != "[CONTACT_4]" {
		t.Fatalf("handles = %s / %s, want [CONTACT_1] / [CONTACT_4]", c1.Handle(), c2.Handle())
	}
	if a1.Handle() != "[AMT_2]" || a2.Handle() != "[AMT_5]" {
		t.Fatalf("amount handles = %s / %s, want [AMT_2] / [AMT_5]", a1.Handle(), a2.Handle())
	}
}

func TestDerivedAmountAndENSNameRegistration(t *testing.T) {
	v, err := vault.New("conv-derived")
	if err != nil {
		t.Fatal(err)
	}
	nameRef, err := v.RegisterENSName("Alice.ETH", 1, 10)
	if err != nil || nameRef.Handle() != "[NAME_1]" {
		t.Fatalf("RegisterENSName = %v, %v", nameRef, err)
	}
	nameEntry, err := v.ResolveTrusted(nameRef)
	if err != nil || nameEntry.CanonicalValue != "alice.eth" || nameEntry.Kind != vault.KindENSName {
		t.Fatalf("resolved ENS entry = %+v, %v", nameEntry, err)
	}

	dRef, err := v.RegisterDerivedAmount("125.06 USDC", vault.AmountMeta{
		Asset:     "USDC",
		Decimals:  6,
		BaseUnits: "125060000",
		Origin:    "derived",
		Expr:      "0.5 * [AMT_2]",
		Inputs:    []string{"[AMT_2]"},
	}, 2, 20)
	if err != nil || dRef.Handle() != "[AMT_2]" {
		t.Fatalf("RegisterDerivedAmount = %v, %v", dRef, err)
	}
	// Derived amounts are compile-time isolated from TrustedRef and ExternalRef.
	if _, ok := v.LookupTrustedHandle(dRef.Handle()); ok {
		t.Fatalf("derived amount must not resolve as TrustedRef")
	}
	if _, ok := v.LookupExternalHandle(dRef.Handle()); ok {
		t.Fatalf("derived amount must not resolve as ExternalRef")
	}
	gotRef, ok := v.LookupDerivedAmountHandle(dRef.Handle())
	if !ok || gotRef != dRef {
		t.Fatalf("LookupDerivedAmountHandle = %v, %v", gotRef, ok)
	}
	entry, err := v.ResolveDerivedAmount(gotRef)
	if err != nil || entry.TrustClass != vault.TrustDerived || entry.SourceOrigin != vault.OriginCalc || entry.CanonicalValue != "125.06 USDC" {
		t.Fatalf("ResolveDerivedAmount = %+v, %v", entry, err)
	}
	meta, err := entry.ParsedAmountMeta()
	if err != nil || meta.Asset != "USDC" || meta.Decimals != 6 || meta.BaseUnits != "125060000" {
		t.Fatalf("ParsedAmountMeta = %+v, %v", meta, err)
	}

	// Reload preserves derived amount.
	snap := v.Snapshot()
	loaded, err := vault.Load("conv-derived", snap.NextSeq, snap.Entries)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if ref2, ok := loaded.LookupDerivedAmountHandle("[AMT_2]"); !ok {
		t.Fatalf("derived handle lost after Load")
	} else if e2, err := loaded.ResolveDerivedAmount(ref2); err != nil || e2.CanonicalValue != "125.06 USDC" {
		t.Fatalf("ResolveDerivedAmount after Load = %+v, %v", e2, err)
	}
}
