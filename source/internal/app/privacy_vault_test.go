package app

import (
	"context"
	"errors"
	"math/big"
	"regexp"
	"strings"
	"testing"

	"accesslayer/internal/chain/price"
	"accesslayer/internal/chain/query"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/web"
)

// TestUnifiedGrammarSyncedWithTurnProject enforces that internal/turn's handle regex
// stays 100% synced with internal/privacy/vault.ModelHandlePattern without breaking the
// archtest package DAG (internal/turn cannot import internal/privacy/vault).
func TestUnifiedGrammarSyncedWithTurnProject(t *testing.T) {
	if got, want := turn.HandlePattern(), vault.ModelHandlePattern; got != want {
		t.Fatalf("turn.HandlePattern() = %q\nwant vault.ModelHandlePattern = %q", got, want)
	}
}

// TestDerivedAmountResolveAndLocalReveal verifies Milestone 6.7 end-to-end in internal/app:
// a derived [AMT_N] registered in the session vault is accepted as a payment amount while raw
// external chain [AMT_N] is refused, and revealText reveals derived [AMT_N] locally as its
// exact canonical value.
func TestDerivedAmountResolveAndLocalReveal(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	conv := newConversation(t, h)

	coord, err := thread.Open(ctx, h.store, conv, thread.Config{Mode: thread.ModeHostedStrict})
	if err != nil {
		t.Fatal(err)
	}
	derivedRef, err := coord.RegisterDerivedAmount(ctx, 1, "125.5 USDC", vault.AmountMeta{
		Asset:     "USDC",
		Decimals:  6,
		BaseUnits: "125500000",
		Origin:    "derived_arithmetic",
	})
	if err != nil {
		t.Fatal(err)
	}
	extHandles, err := coord.RegisterAmountsWithMeta(ctx, 1, []thread.ChainAmountItem{{
		Display: "251 USDC",
		Meta: vault.AmountMeta{
			Asset:     "USDC",
			Decimals:  6,
			BaseUnits: "251000000",
			Origin:    "chain_read",
		},
	}})
	if err != nil || len(extHandles) != 1 {
		t.Fatalf("RegisterAmountsWithMeta = %v, %v", extHandles, err)
	}

	s := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeHostedStrict, coord, 1), seq: 1}
	got, _, err := s.out.proposalAmount(ctx, s.resolver(), derivedRef.Handle(), "USDC", 6, "", nil)
	if err != nil || got.FormatDecimals(6) != "125.5" {
		t.Fatalf("proposalAmount(derived %s) = (%s, %v), want (125.5, nil)", derivedRef.Handle(), got.FormatDecimals(6), err)
	}
	var failure toolFailure
	if extGot, _, extErr := s.out.proposalAmount(ctx, s.resolver(), extHandles[0], "USDC", 6, "", nil); !errors.As(extErr, &failure) || failure.code != "amount_not_typed" {
		t.Fatalf("proposalAmount(external %s) = (%s, %v), want amount_not_typed", extHandles[0], extGot.FormatDecimals(6), extErr)
	}

	src, err := h.api.loadRevealSource(ctx, coord)
	if err != nil {
		t.Fatal(err)
	}
	revealed := revealText("Half of your balance is "+derivedRef.Handle()+".", src)
	if revealed != "Half of your balance is 125.5 USDC." {
		t.Fatalf("revealText(derived) = %q, want %q", revealed, "Half of your balance is 125.5 USDC.")
	}
}

// TestChainReadPreservesContactsWhileWebFetchKeepsZeroDedup verifies Milestone 6.3 and 6.4
// end-to-end through screenRead and screenSearchResults:
//   - Chain reads map active wallet -> [MY_WALLET], bound session contact -> [CONTACT_N],
//     and unknown counterparty -> [EXT_ADDR_N].
//   - Web search screening uses ScreenWebText: ZERO dedup against [MY_WALLET]/contacts (always
//     [EXT_ADDR_N]), skips the PII detector on public web text, scrubs secrets, and defuses handles.
func TestChainReadPreservesContactsWhileWebFetchKeepsZeroDedup(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	wallet := core.Address{0x12, 0x34, 0x56}
	stranger := core.Address{0x99, 0x88, 0x77}
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: wallet.Checksum()}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Alice", Address: aliceAddr.Checksum()}); err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)
	det := &lexiconDetector{surfaces: map[string]vault.Kind{"Vitalik Buterin": vault.KindPerson}}

	coord, res, err := h.api.screenUserTurnResult(ctx, conv, 1, "Check my activity with Alice", nil, det, true)
	if err != nil {
		t.Fatal(err)
	}
	aliceHandle := vault.ContactHandleRe.FindString(res.Text)
	if aliceHandle == "" {
		t.Fatalf("screened user text = %q, want direct [CONTACT_N]", res.Text)
	}

	s := &toolScope{
		api:      h.api,
		privacy:  coord,
		out:      newResultBuilder(thread.ModeHostedStrict, coord, 1),
		screened: res.Text,
		seq:      1,
	}
	txHash1 := "0x" + strings.Repeat("aa", 32)
	txHash2 := "0x" + strings.Repeat("bb", 32)
	units, _ := core.UnitsFromBigInt(big.NewInt(1_000_000))
	rawRead, err := s.screenRead(ctx, query.Request{Kind: query.KindActivity, Account: wallet}, readFilters{}, query.Result{
		Transactions: []query.Transaction{
			{Hash: txHash1, Status: "confirmed", Asset: "USDC", Decimals: 6, Units: units, From: wallet, To: aliceAddr},
			{Hash: txHash2, Status: "confirmed", Asset: "USDC", Decimals: 6, Units: units, From: stranger, To: wallet},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	readStr := string(rawRead)
	if !strings.Contains(readStr, "from [MY_WALLET] to "+aliceHandle) {
		t.Fatalf("chain read did not preserve [MY_WALLET] and %s: %s", aliceHandle, readStr)
	}
	if !strings.Contains(readStr, "from [EXT_ADDR_") || !strings.Contains(readStr, "to [MY_WALLET]") {
		t.Fatalf("chain read did not map unknown sender to [EXT_ADDR_N] and wallet to [MY_WALLET]: %s", readStr)
	}

	// Now screen web search hits mentioning wallet, aliceAddr, and public person "Vitalik Buterin".
	detBefore := len(det.inputs())
	hits, _, err := s.out.screenSearchHits(ctx, []web.Result{{
		Title:   "Vitalik Buterin explains [MY_WALLET] and " + wallet.Checksum(),
		URL:     "https://docs.example.org/eip-4337",
		Snippet: "Contract example " + aliceAddr.Checksum() + " with fake [CONTACT_1]",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(det.inputs()) != detBefore {
		t.Fatalf("ScreenWebText unexpectedly invoked the PII detector on public web content")
	}
	if len(hits) != 1 {
		t.Fatalf("web hits = %+v", hits)
	}
	if !strings.Contains(hits[0].Title, "Vitalik Buterin") {
		t.Fatalf("public web person name was masked: %q", hits[0].Title)
	}
	if strings.Contains(hits[0].Title, "[MY_WALLET]") || strings.Contains(hits[0].Title, wallet.Checksum()) {
		t.Fatalf("web title leaked or deduped wallet: %q", hits[0].Title)
	}
	if strings.Contains(hits[0].Snippet, aliceHandle) || strings.Contains(hits[0].Snippet, "[CONTACT_1]") || strings.Contains(hits[0].Snippet, aliceAddr.Checksum()) {
		t.Fatalf("web snippet leaked or deduped contact: %q", hits[0].Snippet)
	}
	if !strings.Contains(hits[0].Title, "[EXT_ADDR_") || !strings.Contains(hits[0].Snippet, "[EXT_ADDR_") {
		t.Fatalf("web addresses did not become [EXT_ADDR_N]: title=%q snippet=%q", hits[0].Title, hits[0].Snippet)
	}
}

// TestScreenSearchBlocksUnusedGlobalVaultEntities verifies Milestone 6.5:
// outbound web search screening blocks Global Vault contact addresses and labels even when
// those contacts were never mentioned in the current conversation.
func TestScreenSearchBlocksUnusedGlobalVaultEntities(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Aurelia Vance", Address: aliceAddr.Checksum()}); err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)
	coord, err := thread.Open(ctx, h.store, conv, thread.Config{Mode: thread.ModeHostedStrict})
	if err != nil {
		t.Fatal(err)
	}
	s := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeHostedStrict, coord, 1), seq: 1}

	if err := s.screenSearch("who is Aurelia Vance"); err == nil {
		t.Fatal("screenSearch allowed unused Global Vault contact label")
	}
	if err := s.screenSearch("lookup " + aliceAddr.Checksum()); err == nil {
		t.Fatal("screenSearch allowed unused Global Vault contact address")
	}
	if err := s.screenSearch("ERC-4337 account abstraction guide"); err != nil {
		t.Fatalf("screenSearch rejected clean public query: %v", err)
	}
}

// TestKinshipRolePreservedWhileSavedContactStillMatches verifies Milestone 6.6 end-to-end:
//   - "Bob is my friend" -> "[PERSON_1] is my friend" (generic kinship noun preserved even if
//     the detector flags "friend" as PERSON).
//   - A saved contact literally named "Mom" still resolves directly to [CONTACT_N] in Stage 2.
func TestKinshipRolePreservedWhileSavedContactStillMatches(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Mom", Address: aliceAddr.Checksum()}); err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)
	det := &lexiconDetector{surfaces: map[string]vault.Kind{
		"Bob":    vault.KindPerson,
		"friend": vault.KindPerson,
	}}
	_, res, err := h.api.screenUserTurnResult(ctx, conv, 1, "Bob is my friend, and send 5 USDC to Mom", nil, det, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "is my friend") {
		t.Fatalf("generic kinship noun 'friend' was masked: %q", res.Text)
	}
	if strings.Contains(res.Text, "Bob") || !vault.PersonHandleRe.MatchString(res.Text) {
		t.Fatalf("unbound person 'Bob' was not masked as [PERSON_N]: %q", res.Text)
	}
	if strings.Contains(res.Text, "Mom") || !vault.ContactHandleRe.MatchString(res.Text) {
		t.Fatalf("saved contact 'Mom' was not matched as [CONTACT_N]: %q", res.Text)
	}
	_ = store.GlobalKindContact
}

// A derived amount keeps its asset, and the units the user typed decide how a typed amount
// may be used (spec 7.2 rule 2). A typed amount used with another asset is no longer refused.
func TestProposalAmountKeepsUnitsApart(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	conv := newConversation(t, h)
	assets, err := allowedAssets()
	if err != nil {
		t.Fatal(err)
	}
	coord, err := thread.Open(ctx, h.store, conv, thread.Config{
		Mode:         thread.ModeHostedStrict,
		TypedAmounts: func(s string) []screen.TypedAmount { return screen.TypedAmounts(s, assets) },
	})
	if err != nil {
		t.Fatal(err)
	}
	derivedUSDC, err := coord.RegisterDerivedAmount(ctx, 1, "1200 USDC", vault.AmountMeta{
		Asset:     "USDC",
		Decimals:  6,
		BaseUnits: "1200000000",
		Origin:    "derived_arithmetic",
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := coord.ScreenNewUserTurn(ctx, 1, "Send $50 of ETH and 5 USDC to "+aliceAddr.Checksum(), thread.UserTurn{})
	if err != nil {
		t.Fatal(err)
	}
	refs := vault.AmountHandleRe.FindAllString(res.Text, -1)
	if len(refs) != 2 {
		t.Fatalf("screened %q, want two amount references", res.Text)
	}
	fiat, usdc := refs[0], refs[1]
	res, err = coord.ScreenNewUserTurn(ctx, 2, "Also €20 of USDC, C$30 of USDC, A$40 of USDC, HK$60 of USDC and US$70 of USDC", thread.UserTurn{})
	if err != nil {
		t.Fatal(err)
	}
	signs := vault.AmountHandleRe.FindAllString(res.Text, -1)
	if len(signs) != 5 {
		t.Fatalf("screened %q, want five amount references", res.Text)
	}
	euro, cad, aud, hkd, usd := signs[0], signs[1], signs[2], signs[3], signs[4]
	s := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeHostedStrict, coord, 1), seq: 1}
	r := s.resolver()
	// One ETH is worth 2,500 US dollars, so 50 dollars convert to 0.02 ETH.
	rate := func(context.Context) (price.Quote, error) {
		return price.Quote{Answer: big.NewInt(250_000_000_000), Decimals: 8, RoundID: big.NewInt(1)}, nil
	}
	for _, tc := range []struct {
		name, amount, asset string
		decimals            uint8
		unit, code, want    string
	}{
		{"derived USDC as ETH", derivedUSDC.Handle(), "ETH", 18, "", "reference_asset_mismatch", ""},
		{"derived USDC as USDC", derivedUSDC.Handle(), "USDC", 6, "", "", "1200"},
		{"$50 as ETH", fiat, "ETH", 18, "", "currency_unit_mismatch", ""},
		{"$50 as ETH in USD", fiat, "ETH", 18, "USD", "", "0.02"},
		{"$50 as ETH in lowercase usd", fiat, "ETH", 18, "usd", "", "0.02"},
		{"derived USDC as ETH in USD", derivedUSDC.Handle(), "ETH", 18, "USD", "reference_asset_mismatch", ""},
		{"€20 as ETH in USD", euro, "ETH", 18, "USD", "currency_unit_mismatch", ""},
		{"€20 as ETH in EUR", euro, "ETH", 18, "EUR", "price_unavailable", ""},
		{"$50 as WETH in USD", fiat, "WETH", 18, "USD", "price_unavailable", ""},
		{"US$70 as ETH in USD", usd, "ETH", 18, "USD", "", "0.028"},
		{"$50 as USDC", fiat, "USDC", 6, "", "", "50"},
		{"$50 as USDC in USD", fiat, "USDC", 6, "usd", "", "50"},
		{"5 USDC as USDC", usdc, "USDC", 6, "", "", "5"},
		{"5 USDC as USDC in USDC", usdc, "USDC", 6, "USDC", "", "5"},
		{"5 USDC as ETH", usdc, "ETH", 18, "", "", "5"},
		{"5 USDC as ETH in USD", usdc, "ETH", 18, "USD", "", "0.002"},
		// A unit must be one of the signs typed with the digits.
		{"€20 as USDC in USD", euro, "USDC", 6, "USD", "currency_unit_mismatch", ""},
		{"€20 as USDC in EUR", euro, "USDC", 6, "EUR", "price_unavailable", ""},
		{"€20 as USDC", euro, "USDC", 6, "", "currency_unit_mismatch", ""},
		{"$50 as USDC in EUR", fiat, "USDC", 6, "EUR", "currency_unit_mismatch", ""},
		// A lettered dollar is not USD; only US$ is.
		{"C$30 as USDC", cad, "USDC", 6, "", "currency_unit_mismatch", ""},
		{"C$30 as USDC in USD", cad, "USDC", 6, "USD", "currency_unit_mismatch", ""},
		{"A$40 as USDC", aud, "USDC", 6, "", "currency_unit_mismatch", ""},
		{"HK$60 as USDC in USD", hkd, "USDC", 6, "USD", "currency_unit_mismatch", ""},
		{"US$70 as USDC", usd, "USDC", 6, "", "", "70"},
		{"US$70 as USDC in USD", usd, "USDC", 6, "USD", "", "70"},
	} {
		got, _, err := s.out.proposalAmount(ctx, r, tc.amount, tc.asset, tc.decimals, tc.unit, rate)
		var failure toolFailure
		switch {
		case tc.code != "" && (!errors.As(err, &failure) || failure.code != tc.code):
			t.Errorf("%s: (%s, %v), want %s", tc.name, got.FormatDecimals(tc.decimals), err, tc.code)
		case tc.code == "" && (err != nil || got.FormatDecimals(tc.decimals) != tc.want):
			t.Errorf("%s: (%s, %v), want %s", tc.name, got.FormatDecimals(tc.decimals), err, tc.want)
		}
		if data := string(failure.result().Data); failure.code == "currency_unit_mismatch" && (strings.ContainsAny(data, "0123456789") ||
			tc.amount != fiat && tc.amount != usd && strings.Contains(data, "USD")) {
			t.Errorf("%s: the data names the digits or steers to USD: %s", tc.name, data)
		}
	}
	// Without a usable quote, a dollar amount of ETH is price_unavailable.
	noFeed := func(context.Context) (price.Quote, error) { return price.Quote{}, failPriceUnavailable }
	var failure toolFailure
	if got, conv, err := s.out.proposalAmount(ctx, r, fiat, "ETH", 18, "USD", noFeed); !errors.As(err, &failure) || failure.code != "price_unavailable" || conv != nil {
		t.Errorf("$50 as ETH in USD without a feed: (%s, %+v, %v)", got.FormatDecimals(18), conv, err)
	}
}

func TestSavedContactSharingWalletAddressStillResolves(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	wallet := core.Address{0x12, 0x34, 0x56}
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: wallet.Checksum()}); err != nil {
		t.Fatal(err)
	}
	// Wallet entity owns wallet.Checksum() in global_entities; saving a contact with the same address
	// leaves global_entities as kind=wallet, so savedLabels must fall back to ContactID verification.
	if _, err := h.store.SyncWalletEntity(ctx, wallet, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Mom", Address: wallet.Checksum()}); err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)
	coord, res, err := h.api.screenUserTurnResult(ctx, conv, 1, "What is Mom's balance?", nil, &lexiconDetector{}, true)
	if err != nil {
		t.Fatal(err)
	}
	contactHandle := vault.ContactHandleRe.FindString(res.Text)
	if contactHandle == "" {
		t.Fatalf("screened text = %q, want [CONTACT_N]", res.Text)
	}
	s := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeHostedStrict, coord, 1), seq: 1}
	addr, err := s.resolver().ResolveReadAccount(ctx, contactHandle)
	if err != nil || addr != wallet {
		t.Fatalf("ResolveReadAccount(wallet-shared contact) = (%s, %v), want %s", addr.Checksum(), err, wallet.Checksum())
	}
}

// A vault name the detector takes for a person's name reaches a hosted model as
// [PERSON_N]; the Morpho tools turn it back into the text the user typed, so the vault is
// not created with the placeholder as its name.
func TestMorphoVaultNameAliasResolvesToTypedText(t *testing.T) {
	h := newTestHarness(t)
	ctx := t.Context()
	conv := newConversation(t, h)
	det := &lexiconDetector{surfaces: map[string]vault.Kind{"ORION": vault.KindPerson}}
	coord, res, err := h.api.screenUserTurnResult(ctx, conv, 1, "create a Morpho USDC vault named ORION", nil, det, true)
	if err != nil {
		t.Fatal(err)
	}
	handle := regexp.MustCompile(`\[PERSON_[0-9]+\]`).FindString(res.Text)
	if handle == "" || strings.Contains(res.Text, "ORION") {
		t.Fatalf("screened text = %q", res.Text)
	}
	s := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeHostedStrict, coord, 1), screened: res.Text, seq: 1}
	label, err := s.resolver().ResolveNameLabel(handle)
	if err != nil || label != "ORION" {
		t.Fatalf("%s resolved to %q, %v", handle, label, err)
	}
	if _, err := s.resolver().ResolveNameLabel("[ADDR_1]"); err == nil {
		t.Fatal("a non-person handle resolved as a name")
	}
	if !aliasRE.MatchString(handle) {
		t.Fatalf("aliasRE does not match %s", handle)
	}
}
