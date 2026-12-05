package app

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
)

// revealLookup serves entries from memory, as Coordinator.Entry does.
func revealLookup(entries ...vault.Entry) func(string) (vault.Entry, bool) {
	byHandle := make(map[string]vault.Entry, len(entries))
	for _, e := range entries {
		byHandle[e.Handle] = e
	}
	return func(h string) (vault.Entry, bool) {
		e, ok := byHandle[h]
		return e, ok
	}
}

func TestRevealTextShowsValuesOnlyForKnownHandles(t *testing.T) {
	wallet, alice, stranger := core.Address{0x32}, core.Address{0xa1, 0x1c, 0xe0}, core.Address{0x77}
	hash := "0x" + strings.Repeat("ab", 32)
	src := revealSource{
		lookup: revealLookup(
			vault.Entry{Handle: "[AMT_1]", Kind: vault.KindAmount, TrustClass: vault.TrustExternal, CanonicalValue: "250.12 USDC"},
			vault.Entry{Handle: vault.MyWalletHandle, Kind: vault.KindWallet, TrustClass: vault.TrustTrusted, CanonicalValue: wallet.Checksum()},
			vault.Entry{Handle: "[CONTACT_2]", Kind: vault.KindContact, TrustClass: vault.TrustTrusted, CanonicalValue: alice.Checksum(), DisplayLabel: "Alice", ContactID: "c-alice"},
			vault.Entry{Handle: "[EXT_ADDR_2]", Kind: vault.KindAddress, TrustClass: vault.TrustExternal, CanonicalValue: alice.Checksum()},
			vault.Entry{Handle: "[EXT_ADDR_3]", Kind: vault.KindAddress, TrustClass: vault.TrustExternal, CanonicalValue: stranger.Checksum()},
			vault.Entry{Handle: "[ADDR_4]", Kind: vault.KindAddress, TrustClass: vault.TrustTrusted, CanonicalValue: stranger.Checksum()},
			vault.Entry{Handle: "[EXT_URL_5]", Kind: vault.KindURL, TrustClass: vault.TrustExternal, CanonicalValue: "https://example.org/a"},
			vault.Entry{Handle: "[PERSON_6]", Kind: vault.KindPerson, TrustClass: vault.TrustAlias, CanonicalValue: "bob"},
			vault.Entry{Handle: "[EMAIL_7]", Kind: vault.KindEmail, TrustClass: vault.TrustAlias, CanonicalValue: "bob@mail.test"},
			vault.Entry{Handle: "[EXT_TX_8]", Kind: vault.KindTx, TrustClass: vault.TrustExternal, CanonicalValue: hash},
			vault.Entry{Handle: "[AMT_9]", Kind: vault.KindAmount, TrustClass: vault.TrustExternal, CanonicalValue: "0.0213 ETH"},
			vault.Entry{Handle: "[URL_10]", Kind: vault.KindURL, TrustClass: vault.TrustTrusted, CanonicalValue: "https://example.org/b"},
			vault.Entry{Handle: "[TX_11]", Kind: vault.KindTx, TrustClass: vault.TrustTrusted, CanonicalValue: hash},
			vault.Entry{Handle: "[AMT_12]", Kind: vault.KindAmount, TrustClass: vault.TrustTrusted, CanonicalValue: "0.02"},
			vault.Entry{Handle: "[CONTACT_13]", Kind: vault.KindContact, TrustClass: vault.TrustTrusted, CanonicalValue: stranger.Checksum(), ContactID: "deleted"},
			vault.Entry{Handle: "[AMT_14]", Kind: vault.KindAmount, TrustClass: vault.TrustDerived, CanonicalValue: "100 USDC", AmountMeta: `{"asset":"USDC","decimals":6,"base_units":"100000000","origin":"derived_arithmetic"}`},
			vault.Entry{Handle: "[NAME_15]", Kind: vault.KindENSName, TrustClass: vault.TrustTrusted, CanonicalValue: "alice.eth"},
		),
		own:    map[core.Address]bool{wallet: true},
		labels: map[core.Address]string{alice: "Alice"},
	}
	// "0.0213 ETH" rounds to "~0.02 ETH" for a hosted model under both the two-decimal and the
	// one-digit balance rules, so these cases hold whichever rule FormatBalanceForModel uses.
	for _, tc := range []struct{ text, want string }{
		{"You have [AMT_1].", "You have 250.12 USDC."},
		{"You sent [AMT_1] USDC.", "You sent 250.12 USDC."},
		{"You sent [AMT_1] usdc.", "You sent 250.12 USDC."},
		{"You sent [AMT_1] USDCX.", "You sent 250.12 USDC USDCX."},
		{"You have ~0.02 ETH [AMT_9].", "You have 0.0213 ETH."},
		{"You have about 0.02 eth [AMT_9].", "You have about 0.0213 ETH."},
		// The one-digit balance rule of the read path shows "250.12 USDC" as "~300 USDC".
		{"You have ~300 USDC [AMT_1].", "You have 250.12 USDC."},
		{"You have 10.02 ETH [AMT_9].", "You have 10.02 ETH 0.0213 ETH."},
		{"Send [AMT_12] ETH.", "Send 0.02 ETH."},
		{"You typed [AMT_12] (exact).", "You typed 0.02 (exact)."},
		{"Computed [AMT_14] for [NAME_15].", "Computed 100 USDC for alice.eth."},
		{"[AMT_99] and [UNKNOWN_HANDLE: AMT_98] and [external] stay.", "(amount unavailable) and (amount unavailable) and [external] stay."},
		{"[EXT_TX_8]: from [MY_WALLET] to [CONTACT_2].", hash + ": from your wallet (" + wallet.Checksum() + ") to Alice."},
		// F6: redundant "your wallet " before [MY_WALLET] is deduplicated cleanly.
		{"Send from your wallet [MY_WALLET].", "Send from your wallet (" + wallet.Checksum() + ")."},
		{"Your wallet [MY_WALLET] is ready.", "Your wallet (" + wallet.Checksum() + ") is ready."},
		// An external address equal to a contact still gets no contact label.
		{"External [EXT_ADDR_2] shows unverified.", "External " + alice.Checksum() + " (not verified) shows unverified."},
		{"From [EXT_ADDR_3] via [EXT_URL_5].", "From " + stranger.Checksum() + " (not verified) via example[.]org/a (not verified)."},
		{"You typed [ADDR_4] and [URL_10] for [TX_11].", "You typed " + stranger.Checksum() + " and https://example.org/b for " + hash + "."},
		{"Old contact [CONTACT_13].", "Old contact " + stranger.Checksum() + "."},
		{"Ask [PERSON_6] at [EMAIL_7].", "Ask bob at [EMAIL_7]."},
	} {
		if got := revealText(tc.text, src); got != tc.want {
			t.Errorf("revealText(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

func TestRevealShowsPagesAndExampleHandlesInWords(t *testing.T) {
	pages := map[int]store.WebPage{
		1: {ConversationID: "c", N: 1, Kind: store.WebPageFetched, SourceRef: "[EXT_URL_5]"},
		2: {ConversationID: "c", N: 2, Kind: store.WebPageSearch},
		3: {ConversationID: "c", N: 3, Kind: store.WebPageFetched, SourceRef: "[URL_9]"},
	}
	src := revealSource{
		lookup: revealLookup(
			vault.Entry{Handle: "[EXT_URL_5]", Kind: vault.KindURL, TrustClass: vault.TrustExternal, CanonicalValue: "https://example.org/a"},
			vault.Entry{Handle: "[EXT_URL_6]", Kind: vault.KindURL, TrustClass: vault.TrustExternal, CanonicalValue: "https://docs.uniswap.org/v3"},
			vault.Entry{Handle: "[EXT_URL_7]", Kind: vault.KindURL, TrustClass: vault.TrustExternal, CanonicalValue: "https://drainer.example/claim"},
		),
		page: func(n int) (store.WebPage, bool) {
			p, ok := pages[n]
			return p, ok
		},
		urlTrust: func(host string) (trusted, flagged bool) {
			switch host {
			case "docs.uniswap.org":
				return true, false
			case "drainer.example":
				return false, true
			default:
				return false, false
			}
		},
	}
	for _, tc := range []struct{ text, want string }{
		{"[PAGE_1] lists two invoices.", "example[.]org/a (not verified) lists two invoices."},
		{"Trusted [EXT_URL_6].", "Trusted https://docs.uniswap.org/v3."},
		{"Phishing [EXT_URL_7].", "Phishing drainer[.]example" + screen.FlaggedSiteNote + "."},
		{"See [PAGE_2].", "See the search results."},
		{"[PAGE_3] and [PAGE_7].", "the page and an earlier page."},
		{"Give me [UNKNOWN_HANDLE: CONTACT_N] or [UNKNOWN_HANDLE: ADDR_N].", "Give me a saved contact or an address."},
		{"Use [UNKNOWN_HANDLE: EXT_ADDR_X] and [UNKNOWN_HANDLE: ZK_ADDR_N].", "Use an address from a web page and a private address."},
		// An invented numbered handle stays visible, so the user sees the model made it up.
		{"Pay [UNKNOWN_HANDLE: CONTACT_9].", "Pay [UNKNOWN_HANDLE: CONTACT_9]."},
		{"Send [UNKNOWN_HANDLE: AMT_N].", "Send (amount unavailable)."},
	} {
		if got := revealText(tc.text, src); got != tc.want {
			t.Errorf("revealText(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
	// With no page reader, a page handle stays as it is.
	if got := revealText("[PAGE_1]", revealSource{}); got != "[PAGE_1]" {
		t.Errorf("revealText without pages = %q", got)
	}
}

func TestRevealUnavailableAmountsNeverGuessAValue(t *testing.T) {
	src := revealSource{lookup: revealLookup(vault.Entry{
		Handle: "[AMT_1]", Kind: vault.KindAmount, CanonicalValue: "10 USDC",
	})}
	for _, token := range []string{"[AMOUNT_RED]", "[AMOUNT_REDACTED]", "[amt_red]", "[AMT_99]", "[UNKNOWN_HANDLE: AMT_99]"} {
		text := "Try swapping " + token + " USDC."
		want := "Try swapping (amount unavailable) USDC."
		for _, source := range []revealSource{src, {}} {
			if got := revealText(text, source); got != want {
				t.Errorf("revealText(%q) = %q, want %q", text, got, want)
			}
		}
	}
}

func TestTurnRevealerKeepsAmountsWhenLabelsCannotLoad(t *testing.T) {
	h := newTestHarness(t)
	coord, err := thread.Open(t.Context(), h.store, newConversation(t, h), thread.Config{})
	if err != nil {
		t.Fatal(err)
	}
	handles, err := coord.RegisterAmounts(t.Context(), 1, []string{"10 USDC"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r, err := h.api.newTurnRevealer(ctx, coord, nil)
	if err == nil || r == nil {
		t.Fatalf("newTurnRevealer = %v, %v; want a usable revealer and the label error", r, err)
	}
	if got := r.done("Try swapping " + handles[0] + "."); got != "Try swapping 10 USDC." {
		t.Fatalf("reply = %q", got)
	}
}

func TestRevealHistoryWithUnavailableVaultLeavesUserTextIntact(t *testing.T) {
	h := newTestHarness(t)
	conv := newConversation(t, h)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	msgs := []store.Message{{Role: store.RoleUser}, {Role: store.RoleAssistant}}
	views := []MessageView{{Text: "What is [AMOUNT_RED]?"}, {Text: "Try [AMOUNT_RED] USDC or [AMT_1] ETH."}}
	got := h.api.revealMessages(ctx, conv, msgs, views)
	if got[0].Text != "What is [AMOUNT_RED]?" || got[1].Text != "Try (amount unavailable) USDC or (amount unavailable) ETH." {
		t.Fatalf("history = %+v", got)
	}
}

func TestRevealAmountsSurviveIndependentLabelStoreFailures(t *testing.T) {
	for _, table := range []string{"wallet_state", "contacts"} {
		t.Run(table, func(t *testing.T) {
			h := newTestHarness(t)
			conv := newConversation(t, h)
			coord, err := thread.Open(t.Context(), h.store, conv, thread.Config{})
			if err != nil {
				t.Fatal(err)
			}
			handles, err := coord.RegisterAmounts(t.Context(), 1, []string{"10 USDC"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.ExecutionDB(h.store).ExecContext(t.Context(), "ALTER TABLE "+table+" RENAME TO missing_labels"); err != nil {
				t.Fatal(err)
			}
			r, err := h.api.newTurnRevealer(t.Context(), coord, nil)
			if err == nil || r == nil {
				t.Fatalf("newTurnRevealer = %v, %v", r, err)
			}
			text := "Try swapping " + handles[0] + " USDC."
			want := "Try swapping 10 USDC."
			if got := r.delta(text); got != want {
				t.Fatalf("stream = %q, want %q", got, want)
			}
			shown := h.api.revealMessages(t.Context(), conv, []store.Message{{Role: store.RoleAssistant}}, []MessageView{{Text: text}})
			if shown[0].Text != want {
				t.Fatalf("history = %q, want %q", shown[0].Text, want)
			}
		})
	}
}

func TestRevealNeverLabelsALookalike(t *testing.T) {
	alice := core.Address{0xa1, 0x1c, 0xe0}
	lookalike := alice
	lookalike[10] = 0x01
	if !vault.IsLookalikeAddress(lookalike, alice) {
		t.Fatalf("%s is not a lookalike of %s", lookalike.Checksum(), alice.Checksum())
	}
	src := revealSource{
		lookup: revealLookup(vault.Entry{Handle: "[EXT_ADDR_2]", Kind: vault.KindAddress, TrustClass: vault.TrustExternal, CanonicalValue: lookalike.Checksum()}),
		own:    map[core.Address]bool{},
		labels: map[core.Address]string{alice: "Alice"},
	}
	want := "Pay " + lookalike.Checksum() + " (not verified: it looks like Alice's address but is different; check every character) now."
	if got := revealText("Pay [EXT_ADDR_2] now.", src); got != want {
		t.Fatalf("a lookalike external address revealed as %q, want %q", got, want)
	}
}

func TestRevealNameAliasUsesItsTurnRecord(t *testing.T) {
	atBind, now := core.Address{0xb0, 0xb0, 19: 0x0a}, core.Address{0xb0, 0xb0, 19: 0x0b}
	lookup := revealLookup(
		vault.Entry{Handle: "[PERSON_1]", Kind: vault.KindPerson, TrustClass: vault.TrustAlias, CanonicalValue: "bob", DisplayLabel: "Bob"},
		vault.Entry{Handle: "[CONTACT_3]", Kind: vault.KindContact, TrustClass: vault.TrustTrusted, CanonicalValue: atBind.Checksum(), DisplayLabel: "Bob Smith", ContactID: "c-1"},
	)
	// The contact was edited after the turn: "Bob Smith" is saved at another address now.
	labels := map[core.Address]string{now: "Bob Smith"}
	for _, tc := range []struct {
		name string
		rec  []store.AliasBinding
		want string
	}{
		{"bound", []store.AliasBinding{{Alias: "[PERSON_1]", Surface: "Bob", Bound: "[CONTACT_3]", Label: "Bob Smith"}}, "Pay Bob Smith"},
		{"left unbound", []store.AliasBinding{{Alias: "[PERSON_1]", Surface: "Bob"}}, "Pay Bob"},
		{"no record uses pinned DisplayLabel", nil, "Pay Bob"},
	} {
		src := revealSource{lookup: lookup, own: map[core.Address]bool{}, labels: labels, bindings: bindingsByAlias(tc.rec)}
		if got := revealText("Pay [PERSON_1]", src); got != tc.want {
			t.Errorf("%s: revealed %q, want %q", tc.name, got, tc.want)
		}
	}
	// Direct [CONTACT_3] uses its pinned DisplayLabel even after contact edit; the address
	// shows only where a payment or a save is approved.
	src := revealSource{lookup: lookup, own: map[core.Address]bool{}, labels: labels}
	if got := revealText("Pay [CONTACT_3]", src); got != "Pay Bob Smith" {
		t.Errorf("direct contact revealed %q", got)
	}
}

func TestTurnRevealerReadsNoStoreAfterStart(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	conv := newConversation(t, h)
	alice := core.Address{0xa1, 0x1c, 0xe0}
	coord, err := thread.Open(ctx, h.store, conv, thread.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := coord.ScreenNewUserTurn(ctx, 1, "pay "+alice.Checksum(), thread.UserTurn{}); err != nil || res.Text != "pay [ADDR_1]" {
		t.Fatalf("screened %q, %v", res.Text, err)
	}
	saved, err := h.api.AddContact(ctx, AddContactRequest{Label: "Alice", Address: alice.Checksum()})
	if err != nil {
		t.Fatal(err)
	}
	r, err := h.api.newTurnRevealer(ctx, coord, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.DeleteContact(ctx, DeleteContactRequest{ID: saved.Contacts[0].ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.DeleteConversation(ctx, DeleteConversationRequest{ConversationID: conv}); err != nil {
		t.Fatal(err)
	}
	if _, rows, err := h.store.LoadVaultEntries(ctx, conv); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the store still holds the vault: %d rows, %v", len(rows), err)
	}
	if got, want := r.delta("[ADDR_1]"), "Alice"; got != want {
		t.Fatalf("delta = %q, want %q", got, want)
	}
}

func TestRevealDeltaHoldsAmountTail(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	coord, err := thread.Open(ctx, h.store, newConversation(t, h), thread.Config{})
	if err != nil {
		t.Fatal(err)
	}
	handles, err := coord.RegisterAmounts(ctx, 1, []string{"0.0213 ETH"})
	if err != nil {
		t.Fatal(err)
	}
	amt := handles[0]
	for _, deltas := range [][]string{
		{"Your ETH balance is ~0.02 ETH ", amt + "."},
		{"Your ETH balance is ", "~0.02 ", "ETH ", amt + " today."},
		{"You have ", amt + " ", "ETH now."},
		{"That is 5 USDC ", "more than before."},
	} {
		r, err := h.api.newTurnRevealer(ctx, coord, nil)
		if err != nil {
			t.Fatal(err)
		}
		var shown strings.Builder
		for _, d := range deltas {
			shown.WriteString(r.delta(d))
		}
		want := r.done(strings.Join(deltas, ""))
		if shown.String() != want || strings.Contains(want, "~0.02") || strings.Contains(want, "ETH ETH") {
			t.Errorf("deltas %q showed %q, final text %q", deltas, shown.String(), want)
		}
	}
	r, err := h.api.newTurnRevealer(ctx, coord, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.delta("about 7 USDC "); got != "about " {
		t.Errorf("the amount tail was shown before its handle could arrive: %q", got)
	}
	if got := r.done("final"); got != "final" {
		t.Errorf("done = %q", got)
	}
	if got := r.delta("next turn."); got != "next turn." {
		t.Errorf("a held segment outlived its turn: %q", got)
	}
}

func TestRevealAfterReloadMatchesLive(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	wallet, typed := core.Address{0x32}, core.Address{0xb0, 0xb5, 19: 0x01}
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: wallet.Checksum()}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Robert Smith", Address: typed.Checksum()}); err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)
	det := &lexiconDetector{surfaces: map[string]vault.Kind{"Bob": vault.KindPerson, "bob@mail.test": vault.KindEmail}}
	userText := "Pay Bob at bob@mail.test, wallet " + typed.Checksum() + ", per https://example.org/a"
	coord, res, err := h.api.screenUserTurnResult(ctx, conv, 1, userText, nil, det, false)
	if err != nil {
		t.Fatal(err)
	}
	find := func(pattern string) string {
		t.Helper()
		handle := regexp.MustCompile(pattern).FindString(res.Text)
		if handle == "" {
			t.Fatalf("screened text %q has no %s", res.Text, pattern)
		}
		return handle
	}
	person, email := find(`\[PERSON_[0-9]+\]`), find(`\[EMAIL_[0-9]+\]`)
	addr, url := find(`\[(?:ADDR|CONTACT)_[0-9]+\]`), find(`\[URL_[0-9]+\]`)
	amounts, err := coord.RegisterAmounts(ctx, 1, []string{"250.12 USDC"})
	if err != nil {
		t.Fatal(err)
	}
	bindings := []store.AliasBinding{{Alias: person, Surface: "Bob", Bound: addr, Label: "Robert Smith"}}
	reply := "Pay " + person + " at " + email + " from [MY_WALLET]: " + amounts[0] + " to " + addr + ", see " + url + " and [EXT_ADDR_99]."

	if err := h.store.UpsertModelConnection(ctx, store.ModelConnection{
		ID: "m", Label: "Local", Adapter: "openai", Preset: "llama-server", SafeOrigin: "http://127.0.0.1:9",
		BaseURL: "http://127.0.0.1:9/v1", ModelID: "fixture", AuthKind: store.AuthNone, CreatedAtMs: 1, UpdatedAtMs: 1,
	}, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.store.StartTurn(ctx, store.TurnStart{
		ConversationID: conv,
		User:           store.Message{Role: store.RoleUser, TurnID: "turn_1", Text: userText, Status: store.StatusComplete, CreatedAtMs: 2, UpdatedAtMs: 2},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: "turn_1", Status: store.StatusStreaming, CreatedAtMs: 2, UpdatedAtMs: 2},
		Turn:           &store.NewTurn{ConfigHash: "h", ScreenedUserText: res.Text, AliasBindings: bindings},
		Bind:           &store.ConversationBinding{ConnectionID: "m", Fingerprint: "fp", Label: "Local"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.FinishTurn(ctx, store.TurnFinish{TurnID: "turn_1", Text: reply, Status: store.StatusComplete, State: store.TurnAnswered, NowMs: 3}); err != nil {
		t.Fatal(err)
	}

	r, err := h.api.newTurnRevealer(ctx, coord, bindings)
	if err != nil {
		t.Fatal(err)
	}
	live := r.done(reply)
	want := "Pay Robert Smith at bob@mail.test from your wallet (" + wallet.Checksum() + "): 250.12 USDC to Robert Smith, see https://example.org/a and [EXT_ADDR_99]."
	if live != want {
		t.Fatalf("live reveal = %q, want %q", live, want)
	}
	msgs, err := h.store.ListMessages(ctx, conv)
	if err != nil {
		t.Fatal(err)
	}
	views := make([]MessageView, 0, len(msgs))
	for _, m := range msgs {
		views = append(views, toMessageView(m))
	}
	views = h.api.revealMessages(ctx, conv, msgs, views)
	if len(views) != 2 || views[0].Text != userText || views[1].Text != live {
		t.Fatalf("reloaded views = %+v, want the user text and %q", views, live)
	}
	if msgs[1].Text != reply {
		t.Fatalf("the stored reply changed: %q", msgs[1].Text)
	}
}
