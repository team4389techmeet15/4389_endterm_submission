package vault_test

import (
	"errors"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/vault"
)

func mustAddr(t *testing.T, raw string) core.Address {
	t.Helper()
	a, err := core.ParseAddress(raw)
	if err != nil {
		t.Fatalf("ParseAddress(%q): %v", raw, err)
	}
	return a
}

func TestGlobalMonotonicCounterAndExtStripFailsClosed(t *testing.T) {
	v, err := vault.New("conv-1")
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}

	addr1 := mustAddr(t, "0x71c7656ec7ab88b098defb751b7401b5f6d8976f")
	addr2 := mustAddr(t, "0x5aaeb6053f3e94c9b9a09f33669435e7ef1beaed")
	tx1 := "0x" + strings.Repeat("a1", 32)
	tx2 := "0x" + strings.Repeat("b2", 32)

	r1, err := v.RegisterTrustedAddress(addr1, 1, 100)
	if err != nil || r1.Handle() != "[ADDR_1]" || r1.SeqNum() != 1 || r1.Kind() != vault.KindAddress {
		t.Fatalf("r1 = %+v, err=%v; want [ADDR_1] seq=1", r1, err)
	}

	r2, err := v.RegisterExternalAddress(addr2, 1, 101)
	if err != nil || r2.Handle() != "[EXT_ADDR_2]" || r2.SeqNum() != 2 || r2.Kind() != vault.KindAddress {
		t.Fatalf("r2 = %+v, err=%v; want [EXT_ADDR_2] seq=2", r2, err)
	}

	r3, err := v.RegisterTrustedURL("https://sepolia.etherscan.io/address/test", 1, 102)
	if err != nil || r3.Handle() != "[URL_3]" || r3.SeqNum() != 3 || r3.Kind() != vault.KindURL {
		t.Fatalf("r3 = %+v, err=%v; want [URL_3] seq=3", r3, err)
	}

	r4, err := v.RegisterExternalURL("https://example.org/phish", 1, 103)
	if err != nil || r4.Handle() != "[EXT_URL_4]" || r4.SeqNum() != 4 || r4.Kind() != vault.KindURL {
		t.Fatalf("r4 = %+v, err=%v; want [EXT_URL_4] seq=4", r4, err)
	}

	r5, err := v.RegisterTrustedTx(tx1, 2, 104)
	if err != nil || r5.Handle() != "[TX_5]" || r5.SeqNum() != 5 || r5.Kind() != vault.KindTx {
		t.Fatalf("r5 = %+v, err=%v; want [TX_5] seq=5", r5, err)
	}

	r6, err := v.RegisterExternalTx(tx2, 2, 105)
	if err != nil || r6.Handle() != "[EXT_TX_6]" || r6.SeqNum() != 6 || r6.Kind() != vault.KindTx {
		t.Fatalf("r6 = %+v, err=%v; want [EXT_TX_6] seq=6", r6, err)
	}

	// Stripping "EXT_" from "[EXT_ADDR_2]" yields "[ADDR_2]", which MUST NOT exist.
	if _, ok := v.LookupTrustedHandle("[ADDR_2]"); ok {
		t.Fatal("stripped handle [ADDR_2] unexpectedly resolved in trusted namespace")
	}
	if _, ok := v.LookupExternalHandle("[ADDR_2]"); ok {
		t.Fatal("stripped handle [ADDR_2] unexpectedly resolved in external namespace")
	}
	if v.HasHandle("[ADDR_2]") || v.HasHandle("[URL_4]") || v.HasHandle("[TX_6]") {
		t.Fatal("stripped external handles unexpectedly exist in vault")
	}

	// Deduplication within the same (trust_class, kind, value) reuses the handle without advancing seq.
	r1Again, err := v.RegisterTrustedAddress(addr1, 3, 200)
	if err != nil || r1Again.Handle() != "[ADDR_1]" || r1Again.SeqNum() != 1 {
		t.Fatalf("re-registering trusted addr1 = %+v, %v; want [ADDR_1]", r1Again, err)
	}
	e1, err := v.ResolveTrusted(r1Again)
	if err != nil || e1.TurnSeq != 3 {
		t.Fatalf("expected TurnSeq advanced to 3 on reuse, got %+v err=%v", e1, err)
	}

	// Registering addr1 as external MUST NOT reuse trusted [ADDR_1]; it gets a fresh external seq.
	r1Ext, err := v.RegisterExternalAddress(addr1, 3, 201)
	if err != nil || r1Ext.Handle() != "[EXT_ADDR_7]" || r1Ext.SeqNum() != 7 {
		t.Fatalf("same address in external scope = %+v, %v; want [EXT_ADDR_7]", r1Ext, err)
	}
}

func TestTrustClassIsolationAndUnmintedRefRejection(t *testing.T) {
	v1, err := vault.New("conv-a")
	if err != nil {
		t.Fatal(err)
	}
	v2, err := vault.New("conv-b")
	if err != nil {
		t.Fatal(err)
	}

	walletAddr := mustAddr(t, "0x5aaeb6053f3e94c9b9a09f33669435e7ef1beaed")
	otherAddr := mustAddr(t, "0x71c7656ec7ab88b098defb751b7401b5f6d8976f")

	wRef, err := v1.BindWallet(walletAddr, 0, 10)
	if err != nil || wRef.Handle() != vault.MyWalletHandle || wRef.Kind() != vault.KindWallet {
		t.Fatalf("BindWallet = %+v, %v", wRef, err)
	}

	// Typing our own wallet address in trusted input maps to [MY_WALLET].
	selfRef, err := v1.RegisterTrustedAddress(walletAddr, 1, 11)
	if err != nil || selfRef.Handle() != vault.MyWalletHandle {
		t.Fatalf("trusted self address = %+v, %v; want [MY_WALLET]", selfRef, err)
	}

	// External text mentioning the user's wallet address MUST NOT map to [MY_WALLET].
	extWalletRef, err := v1.RegisterExternalAddress(walletAddr, 1, 12)
	if err != nil || extWalletRef.Handle() == vault.MyWalletHandle || !strings.HasPrefix(extWalletRef.Handle(), "[EXT_ADDR_") {
		t.Fatalf("external wallet mention leaked trusted handle: %+v, err=%v", extWalletRef, err)
	}

	// LookupTrustedHandle NEVER resolves an external handle; LookupExternalHandle NEVER resolves a trusted handle.
	if _, ok := v1.LookupTrustedHandle(extWalletRef.Handle()); ok {
		t.Fatalf("LookupTrustedHandle resolved external handle %s", extWalletRef.Handle())
	}
	if _, ok := v1.LookupExternalHandle(vault.MyWalletHandle); ok {
		t.Fatal("LookupExternalHandle resolved [MY_WALLET]")
	}

	// Zero / unminted refs fail closed.
	var zeroTrusted vault.TrustedRef
	var zeroExternal vault.ExternalRef
	if _, err := v1.ResolveTrusted(zeroTrusted); !errors.Is(err, vault.ErrInvalidRef) {
		t.Fatalf("ResolveTrusted(zero) = %v, want ErrInvalidRef", err)
	}
	if _, err := v1.ResolveExternal(zeroExternal); !errors.Is(err, vault.ErrInvalidRef) {
		t.Fatalf("ResolveExternal(zero) = %v, want ErrInvalidRef", err)
	}
	if err := v1.TouchTrusted(zeroTrusted, 2); !errors.Is(err, vault.ErrInvalidRef) {
		t.Fatalf("TouchTrusted(zero) = %v, want ErrInvalidRef", err)
	}

	// Cross-conversation ref minted by v2 MUST fail closed on v1.
	v2Ref, err := v2.RegisterTrustedAddress(otherAddr, 1, 13)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v1.ResolveTrusted(v2Ref); !errors.Is(err, vault.ErrInvalidRef) {
		t.Fatalf("cross-conversation ResolveTrusted = %v, want ErrInvalidRef", err)
	}
	v2Ext, err := v2.RegisterExternalAddress(otherAddr, 1, 14)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v1.ResolveExternal(v2Ext); !errors.Is(err, vault.ErrInvalidRef) {
		t.Fatalf("cross-conversation ResolveExternal = %v, want ErrInvalidRef", err)
	}
}

func TestPromoteToTrustedAndLookalikePoisoningRefusal(t *testing.T) {
	v, err := vault.New("conv-promo")
	if err != nil {
		t.Fatal(err)
	}

	// Existing contact: 0x1234...aaaa...9876
	aliceAddr := mustAddr(t, "0x12340000000000000000000000000000aaaa9876")
	// Classic address-poisoning lookalike: different middle bytes, identical first 6 ("0x1234") and last 4 ("9876").
	poisonAddr := mustAddr(t, "0x1234ffffffffffffffffffffffffffffbbbb9876")
	// Safe distinct address: different prefix and suffix.
	bobAddr := mustAddr(t, "0x99990000000000000000000000000000cccc1111")

	if !vault.IsLookalikeAddress(poisonAddr, aliceAddr) {
		t.Fatal("expected IsLookalikeAddress(poison, alice) == true")
	}
	if vault.IsLookalikeAddress(aliceAddr, aliceAddr) {
		t.Fatal("exact same address must not be flagged as a lookalike")
	}
	if vault.IsLookalikeAddress(bobAddr, aliceAddr) {
		t.Fatal("unrelated address must not be flagged as a lookalike")
	}

	contacts := []vault.Contact{
		{ID: "contact-alice", Label: "Alice", Address: aliceAddr},
	}

	extPoison, err := v.RegisterExternalAddress(poisonAddr, 1, 100)
	if err != nil {
		t.Fatal(err)
	}
	extExactAlice, err := v.RegisterExternalAddress(aliceAddr, 1, 101)
	if err != nil {
		t.Fatal(err)
	}
	extBob, err := v.RegisterExternalAddress(bobAddr, 1, 102)
	if err != nil {
		t.Fatal(err)
	}

	// Missing UI promotion reason fails closed.
	if _, err := v.PromoteToTrusted(extBob, vault.UIPromotion{
		TargetKind: vault.KindAddress,
		TurnSeq:    1,
		NowMs:      103,
	}); !errors.Is(err, vault.ErrPromotionReasonRequired) {
		t.Fatalf("empty reason err = %v, want ErrPromotionReasonRequired", err)
	}

	// Promoting lookalike address to contact MUST fail closed with ErrLookalikeAddress.
	if _, err := v.PromoteToTrusted(extPoison, vault.UIPromotion{
		Reason:           "user clicked Save Contact in review panel",
		TargetKind:       vault.KindContact,
		ContactID:        "contact-fake-alice",
		ExistingContacts: contacts,
		TurnSeq:          2,
		NowMs:            104,
	}); !errors.Is(err, vault.ErrLookalikeAddress) {
		t.Fatalf("lookalike contact promotion err = %v, want ErrLookalikeAddress", err)
	}

	// Promoting lookalike address even as a plain trusted address MUST also fail closed.
	if _, err := v.PromoteToTrusted(extPoison, vault.UIPromotion{
		Reason:           "user clicked Trust Address",
		TargetKind:       vault.KindAddress,
		ExistingContacts: contacts,
		TurnSeq:          2,
		NowMs:            105,
	}); !errors.Is(err, vault.ErrLookalikeAddress) {
		t.Fatalf("lookalike address promotion err = %v, want ErrLookalikeAddress", err)
	}

	// Promoting exact match of Alice's saved address succeeds (not a lookalike).
	trustedAlice, err := v.PromoteToTrusted(extExactAlice, vault.UIPromotion{
		Reason:           "user verified invoice payee matches Alice",
		TargetKind:       vault.KindContact,
		ContactID:        "contact-alice",
		ExistingContacts: contacts,
		TurnSeq:          2,
		NowMs:            106,
	})
	if err != nil {
		t.Fatalf("exact contact promotion failed: %v", err)
	}
	if !strings.HasPrefix(trustedAlice.Handle(), "[CONTACT_") {
		t.Fatalf("expected [CONTACT_N], got %s", trustedAlice.Handle())
	}
	entryAlice, err := v.ResolveTrusted(trustedAlice)
	if err != nil || entryAlice.ContactID != "contact-alice" || entryAlice.TurnSeq != 2 {
		t.Fatalf("resolved promoted Alice = %+v, err=%v", entryAlice, err)
	}

	// Even with empty ExistingContacts, vault-stored contact Alice still blocks lookalike promotion!
	if _, err := v.PromoteToTrusted(extPoison, vault.UIPromotion{
		Reason:     "user clicked Trust Address without passing external list",
		TargetKind: vault.KindAddress,
		TurnSeq:    3,
		NowMs:      107,
	}); !errors.Is(err, vault.ErrLookalikeAddress) {
		t.Fatalf("lookalike vs vaulted contact err = %v, want ErrLookalikeAddress", err)
	}

	// Promoting unrelated Bob to contact issues a fresh [CONTACT_N] while keeping extBob intact.
	trustedBob, err := v.PromoteToTrusted(extBob, vault.UIPromotion{
		Reason:           "user saved Bob from review modal",
		TargetKind:       vault.KindContact,
		ContactID:        "contact-bob",
		ExistingContacts: contacts,
		TurnSeq:          3,
		NowMs:            108,
	})
	if err != nil {
		t.Fatalf("Bob promotion failed: %v", err)
	}
	if trustedBob.Handle() == extBob.Handle() || trustedBob.SeqNum() <= extBob.SeqNum() {
		t.Fatalf("promoted handle %+v must be a distinct newer seq than %+v", trustedBob, extBob)
	}
	if _, err := v.ResolveExternal(extBob); err != nil {
		t.Fatalf("original external handle should remain resolvable after promotion: %v", err)
	}
}

func TestRegistryContractExclusionsTurnTrackingAndSnapshotRestore(t *testing.T) {
	v, err := vault.New("conv-excl")
	if err != nil {
		t.Fatal(err)
	}

	usdcContract := mustAddr(t, "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238")
	userAddr := mustAddr(t, "0x71c7656ec7ab88b098defb751b7401b5f6d8976f")

	v.ExcludeAddresses(usdcContract)
	if !v.IsRegistryContract(usdcContract) || v.IsRegistryContract(userAddr) {
		t.Fatal("IsRegistryContract check mismatch")
	}

	if _, err := v.RegisterTrustedAddress(usdcContract, 1, 100); !errors.Is(err, vault.ErrExcludedAddress) {
		t.Fatalf("RegisterTrustedAddress(registry) = %v, want ErrExcludedAddress", err)
	}
	if _, err := v.RegisterTrustedContact(usdcContract, "c1", 1, 100); !errors.Is(err, vault.ErrExcludedAddress) {
		t.Fatalf("RegisterTrustedContact(registry) = %v, want ErrExcludedAddress", err)
	}
	if _, err := v.RegisterExternalAddress(usdcContract, 1, 100); !errors.Is(err, vault.ErrExcludedAddress) {
		t.Fatalf("RegisterExternalAddress(registry) = %v, want ErrExcludedAddress", err)
	}
	if _, err := v.BindWallet(usdcContract, 1, 100); !errors.Is(err, vault.ErrExcludedAddress) {
		t.Fatalf("BindWallet(registry) = %v, want ErrExcludedAddress", err)
	}

	// Register one contact, snapshot, mutate, then restore to verify exact rollback.
	cRef, err := v.RegisterTrustedContact(userAddr, "contact-1", 1, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.TouchTrusted(cRef, 4); err != nil {
		t.Fatalf("TouchTrusted: %v", err)
	}
	cEntry, err := v.ResolveTrusted(cRef)
	if err != nil || cEntry.TurnSeq != 4 || cEntry.ContactID != "contact-1" {
		t.Fatalf("after TouchTrusted: %+v, err=%v", cEntry, err)
	}

	snap := v.Snapshot()
	if snap.NextSeq != 2 || len(snap.Entries) != 1 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	// Add extra entries after snapshot, then roll back.
	extRef, err := v.RegisterExternalURL("https://example.com/a", 5, 200)
	if err != nil {
		t.Fatal(err)
	}
	if !v.HasHandle(extRef.Handle()) {
		t.Fatalf("expected %s to exist before rollback", extRef.Handle())
	}
	if err := v.Restore(snap); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if v.HasHandle(extRef.Handle()) {
		t.Fatalf("expected %s to be rolled back after Restore", extRef.Handle())
	}
	// Static registry exclusions survive Restore.
	if !v.IsRegistryContract(usdcContract) {
		t.Fatal("registry exclusion lost after Restore")
	}

	// Load rejects tampered snapshots where trust_class mismatches handle prefix.
	badEntries := []vault.Entry{
		{
			SeqNum:         1,
			Handle:         "[ADDR_1]",
			TrustClass:     vault.TrustExternal,
			Kind:           vault.KindAddress,
			CanonicalValue: userAddr.Checksum(),
			TurnSeq:        1,
		},
	}
	if _, err := vault.Load("conv-bad", 2, badEntries); !errors.Is(err, vault.ErrInvalidSnapshot) {
		t.Fatalf("Load(mismatched trust/handle) = %v, want ErrInvalidSnapshot", err)
	}
}

func TestNormalizeAliasIsStableAndReloadable(t *testing.T) {
	for _, in := range []string{"İ́rem", "ᾴ", "Ana  Lind", "ANAÏS", "Zoë"} {
		n := vault.NormalizeAlias(in)
		if n != "" && vault.NormalizeAlias(n) != n {
			t.Errorf("%q: normalize is not stable: %q -> %q", in, n, vault.NormalizeAlias(n))
		}
		v, _ := vault.New("c")
		h, err := v.RegisterAlias(vault.KindPerson, in, 1, 1)
		if err != nil {
			continue // refused, never stored
		}
		if _, err := vault.Load("c", 2, v.Snapshot().Entries); err != nil {
			t.Errorf("%q: stored alias %s cannot be reloaded: %v", in, h, err)
		}
	}
}

const testZk = "0zk1qyk9nn28x0u3rwn5pknglda68wrn7gw6anjw8gg94mcj6eq5u48t7unpd9kx0h6c5ama02nutwtcqc979wnce0qwly4y7w4rls5cq040g7z8eagshxrw5m5vcdk"

func TestZkAddressHandles(t *testing.T) {
	v, err := vault.New("conv-zk")
	if err != nil {
		t.Fatal(err)
	}
	zk, err := core.ParseZkAddress(testZk)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := v.RegisterTrustedZkAddress(zk, 1, 10)
	if err != nil || tr.Handle() != "[ZK_ADDR_1]" {
		t.Fatalf("trusted = %v, %v", tr.Handle(), err)
	}
	again, _ := v.RegisterTrustedZkAddress(zk, 2, 11)
	if again.Handle() != tr.Handle() {
		t.Fatal("same 0zk address got a second handle")
	}
	ext, err := v.RegisterExternalZkAddress(zk, 2, 12)
	if err != nil || ext.Handle() != "[EXT_ZK_ADDR_2]" {
		t.Fatalf("external = %v, %v", ext.Handle(), err)
	}
	snap := v.Snapshot()
	loaded, err := vault.Load("conv-zk", snap.NextSeq, snap.Entries)
	if err != nil || len(loaded.Snapshot().Entries) != 2 {
		t.Fatalf("load: %v", err)
	}
	if _, err := v.RegisterTrustedZkAddress(core.ZkAddress{Raw: testZk[:len(testZk)-1] + "q"}, 1, 10); err == nil {
		t.Fatal("bad checksum accepted")
	}
}
