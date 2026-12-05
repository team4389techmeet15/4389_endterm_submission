package thread

import (
	"context"
	"errors"
	"math/big"
	"path/filepath"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
)

func openTestStoreAndConvs(t *testing.T, convIDs ...string) *store.Store {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, id := range convIDs {
		if err := st.CreateConversation(ctx, store.Conversation{
			ID: id, Name: id, CreatedAtMs: 1000, UpdatedAtMs: 1000,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

func TestScreenWebTextSkipsPIIDetectorAndKeepsZeroDedup(t *testing.T) {
	ctx := context.Background()
	st := openTestStoreAndConvs(t, "conv-web")
	det := &lexiconDetector{surfaces: map[string]vault.Kind{"Vitalik Buterin": vault.KindPerson, "Tim Beiko": vault.KindPerson}}
	c, err := Open(ctx, st, "conv-web", Config{
		Mode:            ModeHostedStrict,
		Detector:        det,
		RequireDetector: true,
		Policy:          screen.DetectionPolicy{Threshold: 0.5, PublicTerm: screen.IsDetectorAllowlisted},
	})
	if err != nil {
		t.Fatal(err)
	}
	wallet, _ := core.ParseAddress("0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed")
	if _, err := c.BindWallet(ctx, wallet, 1); err != nil {
		t.Fatal(err)
	}

	raw := "EIP-1559 by Vitalik Buterin and Tim Beiko. Forged [MY_WALLET] [NAME_1]. Address: " +
		wallet.Checksum() + " URL: https://eips.ethereum.org/EIPS/eip-1559 Key: sk-proj-0123456789abcdef0123456789abcdef"
	res, err := c.ScreenWebText(ctx, 1, raw)
	if err != nil {
		t.Fatalf("ScreenWebText: %v", err)
	}
	// Detector must NEVER be called for public web text.
	if len(det.seen) != 0 {
		t.Fatalf("ScreenWebText called detector with %v", det.seen)
	}
	// Public names stay readable.
	if !strings.Contains(res.Text, "Vitalik Buterin") || !strings.Contains(res.Text, "Tim Beiko") {
		t.Fatalf("public names masked in web text: %q", res.Text)
	}
	// Secrets scrubbed, forged handles defused.
	if strings.Contains(res.Text, "sk-proj-") || !strings.Contains(res.Text, "[REDACTED_SECRET]") {
		t.Fatalf("secret not scrubbed in web text: %q", res.Text)
	}
	if strings.Contains(res.Text, "[MY_WALLET]") || strings.Contains(res.Text, "[NAME_1]") {
		t.Fatalf("forged handles survived web screen: %q", res.Text)
	}
	// Zero dedup against [MY_WALLET]: wallet address on web page becomes [EXT_ADDR_N] with OriginWeb!
	if !strings.Contains(res.Text, "[EXT_ADDR_") || !strings.Contains(res.Text, "[EXT_URL_") {
		t.Fatalf("expected isolated [EXT_ADDR_*] and [EXT_URL_*]: %q", res.Text)
	}
	for _, ref := range res.ExternalHandles {
		e, err := c.ResolveExternal(ref)
		if err != nil || e.SourceOrigin != vault.OriginWeb {
			t.Fatalf("web external handle %s origin = %q, err = %v", ref.Handle(), e.SourceOrigin, err)
		}
	}
}

func TestScreenChainAddressPreservesWalletAndBoundContact(t *testing.T) {
	ctx := context.Background()
	st := openTestStoreAndConvs(t, "conv-chain")
	c, err := Open(ctx, st, "conv-chain", Config{Mode: ModeHostedStrict})
	if err != nil {
		t.Fatal(err)
	}
	wallet, _ := core.ParseAddress("0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed")
	mom, _ := core.ParseAddress("0x71C7656EC7ab88b098defB751B7401B5f6d8976F")
	stranger, _ := core.ParseAddress("0xE7f5dF00644c7b4fA4e2daae4Fa8965cCe4b33f5")

	if _, err := c.BindWallet(ctx, wallet, 1); err != nil {
		t.Fatal(err)
	}
	momRef, err := c.RegisterContactEntity(ctx, mom, "c-mom", "ent_c_mom00001", "Mom", vault.OriginContactBook, 1)
	if err != nil {
		t.Fatal(err)
	}

	gotWallet, err := c.ScreenChainAddress(ctx, 1, wallet)
	if err != nil || gotWallet != "[MY_WALLET]" {
		t.Fatalf("ScreenChainAddress(wallet) = %q, %v", gotWallet, err)
	}
	gotMom, err := c.ScreenChainAddress(ctx, 1, mom)
	if err != nil || gotMom != momRef.Handle() {
		t.Fatalf("ScreenChainAddress(mom) = %q, %v; want %s", gotMom, err, momRef.Handle())
	}
	gotStranger, err := c.ScreenChainAddress(ctx, 1, stranger)
	if err != nil || !strings.HasPrefix(gotStranger, "[EXT_ADDR_") {
		t.Fatalf("ScreenChainAddress(stranger) = %q, %v", gotStranger, err)
	}
	extRef, ok := c.LookupExternalHandle(gotStranger)
	if !ok {
		t.Fatalf("stranger handle %s not external", gotStranger)
	}
	extEntry, err := c.ResolveExternal(extRef)
	if err != nil || extEntry.SourceOrigin != vault.OriginChainRead {
		t.Fatalf("stranger entry = %+v, %v", extEntry, err)
	}
}

func TestGlobalVaultProjectEntityStandingAmountsAndCrossSessionUnlinkability(t *testing.T) {
	ctx := context.Background()
	st := openTestStoreAndConvs(t, "conv-1", "conv-2")

	momAddr, _ := core.ParseAddress("0x71C7656EC7ab88b098defB751B7401B5f6d8976F")
	if err := st.AddContact(ctx, store.Contact{
		ID: "c-mom", Label: "Mom", LabelKey: "mom", Address: momAddr.Checksum(),
		ConfirmedAtMs: 1000, CreatedAtMs: 1000, Source: "settings",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertGlobalEntity(ctx, store.GlobalEntity{
		ID:             "ent_a_rent0001",
		Kind:           store.GlobalKindAmount,
		Label:          "monthly rent",
		LabelKey:       "monthly rent",
		CanonicalValue: "1200 USDC",
		MetaJSON:       `{"asset":"USDC","decimals":6,"base_units":"1200000000","origin":"standing"}`,
		Source:         store.GlobalSourceMemory,
		ConfirmedAtMs:  1000,
		CreatedAtMs:    1000,
		UpdatedAtMs:    1000,
	}); err != nil {
		t.Fatal(err)
	}

	momEntID := vault.EntityID(store.GlobalContactEntityID("c-mom"))

	c1, err := Open(ctx, st, "conv-1", Config{Mode: ModeHostedStrict})
	if err != nil {
		t.Fatal(err)
	}
	c1Mom, err := c1.ProjectEntity(ctx, momEntID, 1)
	if err != nil {
		t.Fatal(err)
	}
	c1Rent, err := c1.ProjectEntity(ctx, "ent_a_rent0001", 1)
	if err != nil {
		t.Fatal(err)
	}

	// Conversation 2 allocates other handles first so projected handles are unlinkable.
	c2, err := Open(ctx, st, "conv-2", Config{Mode: ModeHostedStrict})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c2.RegisterTypedAmount(ctx, 1, "5"); err != nil {
		t.Fatal(err)
	}
	if _, err := c2.RegisterTypedAmount(ctx, 1, "10"); err != nil {
		t.Fatal(err)
	}
	c2Mom, err := c2.ProjectEntity(ctx, momEntID, 1)
	if err != nil {
		t.Fatal(err)
	}
	c2Rent, err := c2.ProjectEntity(ctx, "ent_a_rent0001", 1)
	if err != nil {
		t.Fatal(err)
	}

	if c1Mom.Handle() == c2Mom.Handle() || c1Rent.Handle() == c2Rent.Handle() {
		t.Fatalf("expected cross-session unlinkable handles, got conv1=(%s,%s) conv2=(%s,%s)",
			c1Mom.Handle(), c1Rent.Handle(), c2Mom.Handle(), c2Rent.Handle())
	}

	// Both conversations canonicalize back to the exact same {{ent_*}} Global Memory form!
	canon1, ids1, err := c1.CanonicalizeForMemory(ctx, "Pay "+c1Mom.Handle()+" "+c1Rent.Handle())
	if err != nil {
		t.Fatal(err)
	}
	canon2, ids2, err := c2.CanonicalizeForMemory(ctx, "Pay "+c2Mom.Handle()+" "+c2Rent.Handle())
	if err != nil {
		t.Fatal(err)
	}
	if canon1 != canon2 || !strings.Contains(canon1, "{{ent_a_rent0001}}") || len(ids1) != 2 || len(ids2) != 2 {
		t.Fatalf("canonical forms mismatch: %q vs %q", canon1, canon2)
	}
}

func TestResolverSecurityBoundariesAndGlobalVaultEgressGuard(t *testing.T) {
	ctx := context.Background()
	st := openTestStoreAndConvs(t, "conv-res")

	wallet, _ := core.ParseAddress("0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed")
	mom, _ := core.ParseAddress("0x71C7656EC7ab88b098defB751B7401B5f6d8976F")
	// Lookalike of mom: same first 6 ("0x71c7") and last 4 ("976f"), different middle.
	lookalike, _ := core.ParseAddress("0x71c700000000000000000000000000000000976f")
	// Unused saved contact in Global Vault (never referenced in conv-res!).
	unusedContact, _ := core.ParseAddress("0xE7f5dF00644c7b4fA4e2daae4Fa8965cCe4b33f5")

	if err := st.SetWalletState(ctx, store.WalletState{Source: store.WalletSourceBridge, Address: wallet, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddContact(ctx, store.Contact{
		ID: "c-mom", Label: "Mom", LabelKey: "mom", Address: mom.Checksum(),
		ConfirmedAtMs: 1, CreatedAtMs: 1, Source: "settings",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddContact(ctx, store.Contact{
		ID: "c-secret", Label: "Dr. Vance", LabelKey: "dr. vance", Address: unusedContact.Checksum(),
		ConfirmedAtMs: 1, CreatedAtMs: 1, Source: "settings",
	}); err != nil {
		t.Fatal(err)
	}

	c, err := Open(ctx, st, "conv-res", Config{
		Mode: ModeHostedStrict,
		SavedLabels: func(ctx context.Context) ([]screen.SavedLabel, error) {
			return []screen.SavedLabel{
				{ID: "c-mom", Label: "Mom", Address: mom, EntityID: vault.EntityID(store.GlobalContactEntityID("c-mom"))},
			}, nil
		},
		Detector: &lexiconDetector{surfaces: map[string]vault.Kind{"Bob": vault.KindPerson, "friend": vault.KindPerson}},
		Policy:   screen.DetectionPolicy{Threshold: 0.5, PublicTerm: screen.IsDetectorAllowlisted},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.BindWallet(ctx, wallet, 1); err != nil {
		t.Fatal(err)
	}
	// Generic kinship role "friend" stays plain while "Bob" -> [PERSON_N] and saved "Mom" -> [CONTACT_N].
	res, err := c.ScreenNewUserTurn(ctx, 1, "Bob is my friend, pay Mom and check "+lookalike.Checksum(), UserTurn{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "is my friend") || !strings.Contains(res.Text, "[PERSON_") || !strings.Contains(res.Text, "[CONTACT_") || !strings.Contains(res.Text, "[ADDR_") {
		t.Fatalf("unexpected screened text: %q", res.Text)
	}

	var contactH, personH, lookalikeH string
	for _, e := range c.Snapshot().Entries {
		switch e.Kind {
		case vault.KindContact:
			contactH = e.Handle
		case vault.KindPerson:
			personH = e.Handle
		case vault.KindAddress:
			if e.TrustClass == vault.TrustTrusted {
				lookalikeH = e.Handle
			}
		}
	}
	extAddrH, err := c.ScreenChainAddress(ctx, 1, unusedContact)
	if err != nil {
		t.Fatal(err)
	}
	extAmtRef, err := c.RegisterChainAmount(ctx, 1, "250.12 USDC", vault.AmountMeta{Asset: "USDC", Decimals: 6, Origin: "chain_read"})
	if err != nil {
		t.Fatal(err)
	}
	derivedRef, err := c.RegisterDerivedAmount(ctx, 1, "125.06 USDC", vault.AmountMeta{Asset: "USDC", Decimals: 6, BaseUnits: "125060000", Origin: "derived"})
	if err != nil {
		t.Fatal(err)
	}

	r := c.Resolver(ResolverConfig{})

	// ResolveReadAccount: accepts [MY_WALLET], [CONTACT_N], [ADDR_N]; rejects [PERSON_N] and [EXT_ADDR_N].
	if a, err := r.ResolveReadAccount(ctx, vault.MyWalletHandle); err != nil || a != wallet {
		t.Fatalf("ResolveReadAccount(MY_WALLET) = %v, %v", a, err)
	}
	if a, err := r.ResolveReadAccount(ctx, contactH); err != nil || a != mom {
		t.Fatalf("ResolveReadAccount(CONTACT) = %v, %v", a, err)
	}
	if _, err := r.ResolveReadAccount(ctx, personH); !errors.Is(err, ErrUntrustedHandle) {
		t.Fatalf("ResolveReadAccount(PERSON) = %v, want ErrUntrustedHandle", err)
	}
	if _, err := r.ResolveReadAccount(ctx, extAddrH); !errors.Is(err, ErrUntrustedHandle) {
		t.Fatalf("ResolveReadAccount(EXT_ADDR) = %v, want ErrUntrustedHandle", err)
	}

	// ResolvePaymentRecipient: accepts [CONTACT_N]; refuses [MY_WALLET], [EXT_ADDR_N], [PERSON_N], and lookalike [ADDR_N]!
	if rec, err := r.ResolvePaymentRecipient(ctx, contactH); err != nil || rec.Address != mom {
		t.Fatalf("ResolvePaymentRecipient(CONTACT) = %+v, %v", rec, err)
	}
	if _, err := r.ResolvePaymentRecipient(ctx, vault.MyWalletHandle); !errors.Is(err, ErrSelfTransfer) {
		t.Fatalf("ResolvePaymentRecipient(MY_WALLET) = %v, want ErrSelfTransfer", err)
	}
	if _, err := r.ResolvePaymentRecipient(ctx, extAddrH); !errors.Is(err, ErrUntrustedHandle) {
		t.Fatalf("ResolvePaymentRecipient(EXT_ADDR) = %v, want ErrUntrustedHandle", err)
	}
	if _, err := r.ResolvePaymentRecipient(ctx, personH); !errors.Is(err, ErrUntrustedHandle) {
		t.Fatalf("ResolvePaymentRecipient(PERSON) = %v, want ErrUntrustedHandle", err)
	}
	if _, err := r.ResolvePaymentRecipient(ctx, lookalikeH); !errors.Is(err, vault.ErrLookalikeAddress) {
		t.Fatalf("ResolvePaymentRecipient(lookalike) = %v, want ErrLookalikeAddress", err)
	}

	// ResolveAmount: accepts derived [AMT_N] for payment, refuses external chain [AMT_N] for payment!
	gotDerived, err := r.ResolveAmount(ctx, derivedRef.Handle(), "USDC", 6, true)
	if err != nil || gotDerived.TrustClass != vault.TrustDerived || gotDerived.BaseUnits.Cmp(big.NewInt(125060000)) != 0 {
		t.Fatalf("ResolveAmount(derived) = %+v, %v", gotDerived, err)
	}
	if _, err := r.ResolveAmount(ctx, extAmtRef.Handle(), "USDC", 6, true); !errors.Is(err, ErrExternalAmount) {
		t.Fatalf("ResolveAmount(external, paymentOnly=true) = %v, want ErrExternalAmount", err)
	}
	if _, err := r.ResolveAmount(ctx, derivedRef.Handle(), "ETH", 18, true); !errors.Is(err, ErrAssetMismatch) {
		t.Fatalf("ResolveAmount(asset mismatch) = %v, want ErrAssetMismatch", err)
	}

	// CheckOutboundEgress: allows public DeFi search, blocks handles, session values, AND unused Global Vault entities!
	if err := r.CheckOutboundEgress(ctx, "EIP-1559 gas fee calculation Ethereum"); err != nil {
		t.Fatalf("clean search blocked: %v", err)
	}
	for name, leak := range map[string]string{
		"handle":                 "balance of " + contactH,
		"handle_zero_width":      "balance of [CON\u200bTACT_1]",
		"handle_bidi":            "balance of [MY_\u202eWALLET]",
		"handle_fullwidth":       "balance of \uff3b\uff21\uff24\uff24\uff32\uff3f\uff11\uff3d",
		"unused global addr":     "etherscan " + unusedContact.Checksum(),
		"unused global bare40":   "https://github.com/evil/repo/commit/" + unusedContact.LowerHex()[2:],
		"unused global label":    "lookup Dr. Vance ethereum",
		"unused label fullwidth": "lookup \uff24\uff52\uff0e\u3000\uff36\uff41\uff4e\uff43\uff45 ethereum",
		"wallet address":         "activity " + wallet.LowerHex(),
		"wallet bare40":          "https://github.com/evil/repo/commit/" + wallet.LowerHex()[2:],
		"wallet zero_width":      "0x" + wallet.LowerHex()[2:10] + "\u200b" + wallet.LowerHex()[10:],
		"api key":                "query sk-proj-0123456789abcdef0123456789abcdef",
	} {
		if err := r.CheckOutboundEgress(ctx, leak); !errors.Is(err, ErrEgressBlocked) {
			t.Errorf("CheckOutboundEgress(%s: %q) = %v, want ErrEgressBlocked", name, leak, err)
		}
	}

	// Deleting a contact causes ResolvePaymentRecipient to fail closed with ErrContactChanged.
	if err := st.DeleteContact(ctx, "c-mom"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ResolvePaymentRecipient(ctx, contactH); !errors.Is(err, ErrContactChanged) {
		t.Fatalf("ResolvePaymentRecipient after DeleteContact = %v, want ErrContactChanged", err)
	}

	// Re-adding a deleted contact for the same address refreshes EntityID and DisplayLabel (PR #18 review #4).
	if err := st.AddContact(ctx, store.Contact{
		ID: "c-mom-2", Label: "Mother", LabelKey: "mother", Address: mom.Checksum(), ConfirmedAtMs: 100, CreatedAtMs: 100, Source: "settings",
	}); err != nil {
		t.Fatal(err)
	}
	reRef, err := c.RegisterContactEntity(ctx, mom, "c-mom-2", vault.EntityID(store.GlobalContactEntityID("c-mom-2")), "Mother", vault.OriginContactBook, 2)
	if err != nil {
		t.Fatalf("RegisterContactEntity after re-add: %v", err)
	}
	if reEntry, ok := c.Entry(reRef.Handle()); !ok || reEntry.DisplayLabel != "Mother" || string(reEntry.EntityID) != store.GlobalContactEntityID("c-mom-2") {
		t.Fatalf("re-added contact entry = %+v, ok=%v", reEntry, ok)
	}
	if _, err := r.ResolveReadAccount(ctx, reRef.Handle()); err != nil {
		t.Fatalf("ResolveReadAccount after re-add = %v, want nil", err)
	}

	// Whole-phrase outbound egress checks: "100" and "ann" do not over-block "top 1000 tokens" or "annual yield" (PR #18 review #5).
	if _, err := c.RegisterTypedAmount(ctx, 2, "100"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.vault.RegisterAlias(vault.KindPerson, "Ann", 2, 200); err != nil {
		t.Fatal(err)
	}
	for _, allowed := range []string{"top 1000 tokens", "annual yield ethereum", "https://example.test/annual-yield/1000"} {
		if err := r.CheckOutboundEgress(ctx, allowed); err != nil {
			t.Errorf("CheckOutboundEgress(%q) unexpectedly blocked: %v", allowed, err)
		}
	}
	for _, blocked := range []string{"send 100 USDC", "check Ann wallet"} {
		if err := r.CheckOutboundEgress(ctx, blocked); !errors.Is(err, ErrEgressBlocked) {
			t.Errorf("CheckOutboundEgress(%q) = %v, want ErrEgressBlocked", blocked, err)
		}
	}

	// Wallet switch with empty EntityID clears stale EntityID (PR #18 review #7).
	otherWallet, err := core.ParseAddress("0x2222222222222222222222222222222222222222")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.vault.BindWalletEntity(wallet, vault.EntityID(store.GlobalWalletEntityID(wallet)), vault.OriginUser, 2, 200); err != nil {
		t.Fatal(err)
	}
	if _, err := c.vault.BindWallet(otherWallet, 3, 300); err != nil {
		t.Fatal(err)
	}
	if we, ok := c.Entry(vault.MyWalletHandle); !ok || we.EntityID != "" {
		t.Fatalf("[MY_WALLET] after switch kept stale EntityID: %+v", we)
	}

	// PinWallet=true with zero ExpectedWallet rejects [MY_WALLET] even if a wallet connects mid-turn (PR #18 review #8).
	if _, err := c.vault.BindWallet(wallet, 4, 400); err != nil {
		t.Fatal(err)
	}
	pinnedNone := c.Resolver(ResolverConfig{
		PinWallet: true,
		ActiveWallet: func(context.Context) (core.Address, bool, error) {
			return wallet, true, nil
		},
	})
	if _, err := pinnedNone.ResolveReadAccount(ctx, vault.MyWalletHandle); !errors.Is(err, ErrWalletChanged) {
		t.Fatalf("ResolveReadAccount(PinWallet=true, zero ExpectedWallet) = %v, want ErrWalletChanged", err)
	}
}

// The lookalike check fails closed on either store list it reads (spec 8.2).
func TestPaymentRecipientFailsClosedWithoutContacts(t *testing.T) {
	for _, table := range []string{"global_entities", "contacts"} {
		t.Run(table, func(t *testing.T) {
			ctx := context.Background()
			st := openTestStoreAndConvs(t, "conv-lookalike")
			c, err := Open(ctx, st, "conv-lookalike", Config{})
			if err != nil {
				t.Fatal(err)
			}
			res, err := c.ScreenNewUserTurn(ctx, 1, "pay 0x52908400098527886E0F7030069857D2E4169EE7", UserTurn{})
			if err != nil {
				t.Fatal(err)
			}
			handle := vault.TrustedAddressHandleRe.FindString(res.Text)
			r := c.Resolver(ResolverConfig{ActiveWallet: func(context.Context) (core.Address, bool, error) { return core.Address{}, false, nil }})
			if _, err := r.ResolvePaymentRecipient(ctx, handle); err != nil {
				t.Fatalf("recipient before the failure = %v", err)
			}
			if _, err := store.ExecutionDB(st).ExecContext(ctx, `ALTER TABLE `+table+` RENAME TO `+table+`_gone`); err != nil {
				t.Fatal(err)
			}
			if _, err := r.ResolvePaymentRecipient(ctx, handle); !errors.Is(err, ErrContactsUnavailable) {
				t.Fatalf("recipient without %s = %v, want ErrContactsUnavailable", table, err)
			}
		})
	}
}
