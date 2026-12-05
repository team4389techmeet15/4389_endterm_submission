package app

import (
	"cmp"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
)

// proposeNamed stores a proposal turn like propose, screened as a hosted turn screens
// "send 0.5 ETH to Bob Smith from savings": the typed amount becomes a reference, the saved
// label a contact alias bound to its contact, and "savings" a wallet alias bound to
// [MY_WALLET]. It returns the handles of the amount and the two aliases.
func (f *mandateFixture) proposeNamed(t *testing.T, turnID, contactID string, to core.Address, amount uint64) (store.Draft, chain.Payment, [3]string) {
	t.Helper()
	ctx := t.Context()
	f.seq++
	assets, err := allowedAssets()
	if err != nil {
		t.Fatal(err)
	}
	privacy, err := thread.Open(ctx, f.h.store, f.conv, thread.Config{
		Clock: f.h.clock, SavedLabels: f.h.api.savedLabels,
		Detector:     &lexiconDetector{surfaces: map[string]vault.Kind{"savings": vault.KindPerson}},
		TypedAmounts: func(s string) []screen.TypedAmount { return screen.TypedAmounts(s, assets) },
	})
	if err != nil {
		t.Fatal(err)
	}
	const typed = "send 0.5 ETH to Bob Smith from savings"
	res, err := privacy.ScreenNewUserTurn(ctx, f.seq, typed, thread.UserTurn{Wallet: f.sender})
	if err != nil {
		t.Fatal(err)
	}
	contact, err := privacy.RegisterTrustedContact(ctx, to, contactID, f.seq)
	if err != nil {
		t.Fatal(err)
	}
	var handles [3]string
	for i, re := range []string{`\[AMT_[0-9]+\]`, `\[CONTACT_[0-9]+\]`, `\[PERSON_[0-9]+\]`} {
		if handles[i] = regexp.MustCompile(re).FindString(res.Text); handles[i] == "" {
			t.Fatalf("screened text %q has no %s", res.Text, re)
		}
	}
	f.handle[turnID] = contact.Handle()
	start := store.TurnStart{
		ConversationID: f.conv,
		User:           store.Message{Role: store.RoleUser, TurnID: turnID, Text: typed, Status: store.StatusComplete, CreatedAtMs: 100 + int64(f.seq), UpdatedAtMs: 100},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: turnID, Status: store.StatusStreaming, CreatedAtMs: 100, UpdatedAtMs: 100},
		Turn:           &store.NewTurn{ConfigHash: "cfg", ScreenedUserText: res.Text},
	}
	if !f.bound[f.conv] {
		start.Bind = &store.ConversationBinding{ConnectionID: "m1", Fingerprint: "fp1", Label: "local"}
		f.bound[f.conv] = true
	}
	if _, _, err := f.h.store.StartTurn(ctx, start); err != nil {
		t.Fatal(err)
	}
	p := chain.Payment{ChainID: core.Anvil, From: f.sender, To: to, Asset: "ETH", Amount: core.UnitsFromUint64(amount), Decimals: 18}
	blob, err := json.Marshal(admittedPayment{
		Proposal: paymentProposal{ID: turnID, Kind: "admit", Mode: "send", Tier: "reviewed", Asset: "ETH", Amount: p.Amount.FormatDecimals(18), Recipient: to.Checksum()},
		Payment:  &p, Recipient: contact.Handle(), ContactID: contactID, ProfileID: f.rp.ID, ProfileAt: f.rp.UpdatedAtMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.store.SaveDraft(ctx, turnID, turnID, blob, 100); err != nil {
		t.Fatal(err)
	}
	if err := f.h.store.FinishTurn(ctx, store.TurnFinish{TurnID: turnID, Status: store.StatusComplete, State: store.TurnProposed, NowMs: 101}); err != nil {
		t.Fatal(err)
	}
	row, err := f.h.store.GetDraft(ctx, turnID)
	if err != nil {
		t.Fatal(err)
	}
	return row, p, handles
}

// The legend of a hosted turn's record resolves the typed amount reference and the naming
// alias of the stored request text from that turn's own rows. An alias bound to [MY_WALLET]
// gets no value there, and the stored text keeps its handles.
func TestRecordLegendResolvesTypedAmountsAndNames(t *testing.T) {
	ctx := t.Context()
	f := newMandateFixture(t)
	to := core.Address{0x22}
	if err := f.h.store.AddContact(ctx, store.Contact{ID: "c-bob", Label: "Bob Smith", LabelKey: vault.NormalizeAlias("Bob Smith"), Address: to.Checksum(), ConfirmedAtMs: 1, CreatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	in, p, h := f.proposeNamed(t, "turn_one", "c-bob", to, 7)
	rev := f.review(t, "rev-one", nil, []store.Draft{in}, []chain.Payment{p})
	_ = f.approve(t, rev, false)
	rec, err := f.h.api.GetActionRecord(ctx, GetActionRecordRequest{Scope: "turn_one"})
	if err != nil {
		t.Fatal(err)
	}
	if asked := onlyMandate(t, rec).Asked[0].Entry.Text; asked != "send "+h[0]+" ETH to "+h[1]+" from "+h[2] {
		t.Fatalf("stored request text = %q", asked)
	}
	want := []HandleValue{
		{Handle: h[0], Value: "0.5", Turn: "turn_one"},
		{Handle: h[1], Value: to.Checksum(), Turn: "turn_one"},
		{Handle: "[MY_WALLET]", Value: f.sender.Checksum(), Turn: "turn_one"},
	}
	slices.SortFunc(want, func(x, y HandleValue) int {
		return cmp.Or(strings.Compare(x.Turn, y.Turn), strings.Compare(x.Handle, y.Handle))
	})
	if !slices.Equal(rec.Handles, want) {
		t.Fatalf("handles = %+v\nwant %+v", rec.Handles, want)
	}
}
