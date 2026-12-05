package app

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/chain/query"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
)

func designatorCode(delegate core.Address) string {
	return "0xef0100" + hex.EncodeToString(delegate[:])
}

func TestUnknownDelegateWarns(t *testing.T) {
	delegator := registry.FrameworkAddress(registry.EIP7702StatelessDeleGator)
	unknown := core.Address{0xba, 0xd0, 19: 0x01}
	for name, tc := range map[string]struct {
		code     string
		want     AccountSafetyView
		delegate core.Address
	}{
		"framework delegator": {designatorCode(delegator), AccountSafetyView{DelegateKnown: true, DelegateName: registry.EIP7702StatelessDeleGator, Warnings: []string{}}, delegator},
		"unknown delegate":    {designatorCode(unknown), AccountSafetyView{Warnings: []string{warnUnknownDelegate}}, unknown},
		"no code":             {"0x", AccountSafetyView{Warnings: []string{}}, core.Address{}},
		"contract account":    {"0x6080604052", AccountSafetyView{ContractCode: true, Warnings: []string{}}, core.Address{}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTestHarness(t)
			serveAccountWorld(t, h, &accountWorld{
				head: makeFreshTestHeaderJSON(t, 4_242, uint64(h.clock().Unix())-5),
				code: map[core.Address]string{accountOwner: tc.code},
			})
			got, err := h.api.GetAccountSafety(core.WithRef(t.Context(), "safety"), GetAccountSafetyRequest{})
			if err != nil {
				t.Fatal(err)
			}
			want := tc.want
			want.ChainID, want.Account, want.CheckedAtBlock = core.Anvil, accountOwner.Checksum(), 4_242
			if !tc.delegate.IsZero() {
				want.Delegate = tc.delegate.Checksum()
			}
			if got.ChainID != want.ChainID || got.Account != want.Account || got.CheckedAtBlock != want.CheckedAtBlock ||
				got.Delegate != want.Delegate || got.DelegateName != want.DelegateName || got.DelegateKnown != want.DelegateKnown ||
				got.ContractCode != want.ContractCode || !slices.Equal(got.Warnings, want.Warnings) {
				t.Fatalf("view = %+v\nwant %+v", got, want)
			}
		})
	}
}

func TestLookalikeSenderFlagged(t *testing.T) {
	h := newTestHarness(t)
	owner := core.Address{0x32, 0x10, 19: 0x55}
	contact := core.Address{0x5e, 0x11, 0x22, 19: 0x44}
	paid := core.Address{0x77, 0x01, 0x22, 19: 0x99}
	if err := h.store.AddContact(t.Context(), store.Contact{ID: "c1", Label: "Alice", LabelKey: "alice", Address: contact.Checksum(), ConfirmedAtMs: 1, CreatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	insertLedgerPayment(t, h, core.Anvil, owner, paid)
	like := func(a core.Address) core.Address { a[9] ^= 0x0f; return a }
	result := query.Result{Kind: query.KindActivity, Transactions: []query.Transaction{
		{Hash: "0x01", From: like(contact), To: owner, Asset: "USDC", Flags: []string{query.FlagZeroValue}},
		{Hash: "0x02", From: like(paid), To: owner, Asset: "ETH"},
		{Hash: "0x03", From: like(owner), To: owner, Asset: "ETH"},
		{Hash: "0x04", From: contact, To: owner, Asset: "ETH"},
		{Hash: "0x05", From: owner, To: like(contact), Asset: "ETH"},
		{Hash: "0x06", From: core.Address{0x99}, To: owner, Asset: "ETH"},
	}}
	if err := h.api.flagLookalikeSenders(t.Context(), core.Anvil, owner, &result); err != nil {
		t.Fatal(err)
	}
	want := [][]string{{query.FlagZeroValue, flagLookalikeSender}, {flagLookalikeSender}, {flagLookalikeSender}, nil, nil, nil}
	for i, tx := range result.Transactions {
		if !slices.Equal(tx.Flags, want[i]) {
			t.Errorf("%s flags = %v, want %v", tx.Hash, tx.Flags, want[i])
		}
	}
	// Another chain has no earlier recipients, so the ledger row does not count there.
	other := query.Result{Transactions: []query.Transaction{{Hash: "0x07", From: like(paid), To: owner}}}
	if err := h.api.flagLookalikeSenders(t.Context(), core.Sepolia, owner, &other); err != nil || other.Transactions[0].Flags != nil {
		t.Fatalf("Sepolia flags = %v, %v", other.Transactions[0].Flags, err)
	}

	// The model sees the flags at the end of the row.
	scope, _ := accountReadScope(t, &accountWorld{}, "show my activity")
	raw, err := scope.screenChainResult(t.Context(), query.Request{Kind: query.KindActivity}, query.Result{Transactions: result.Transactions[:1]})
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ Transactions []string }
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Transactions) != 1 ||
		!strings.HasSuffix(out.Transactions[0], "; flags: zero_value, lookalike_sender") {
		t.Fatalf("model rows = %s, %v", raw, err)
	}
}

func TestFirstRecipientWarning(t *testing.T) {
	payee := core.Address{0xab, 0xcd, 0x01}
	h, _ := newGroundingFixture(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		msgs := chatMessages(t, body)
		handle := vault.TrustedAddressHandleRe.FindString(msgs[len(msgs)-1])
		args := oneTransfer(handle, "1", "ETH", "")
		writeSSE(w, `{"tool":"`+draftTransferTool+`","args":`+string(args)+`}`)
	})
	done := sendAndWait(t, h, newConversation(t, h), "Send 1 ETH to "+payee.Checksum(), "first")
	if done.State != "proposed" {
		t.Fatalf("turn = %+v", done)
	}
	profile, err := h.store.GetRPCProfile(t.Context(), "grounding")
	if err != nil {
		t.Fatal(err)
	}
	warnings := func() []string {
		t.Helper()
		member, _, err := h.api.paymentMember(t.Context(), profile, turnDraft(t, h, done.TurnID))
		if err != nil {
			t.Fatal(err)
		}
		return member.Warnings
	}
	if got := warnings(); !slices.Equal(got, []string{warnFirstRecipient}) {
		t.Fatalf("new recipient warnings = %v", got)
	}
	view := toReviewView(reviewWithMemberWarnings(warnFirstRecipient))
	if !slices.Equal(view.WarningCodes, []string{warnFirstRecipient}) || view.Warnings[0] != safetyWarningText[warnFirstRecipient] {
		t.Fatalf("review view = %q, %q", view.Warnings, view.WarningCodes)
	}

	// A settled payment to another address on another chain does not count.
	insertLedgerPayment(t, h, core.Sepolia, core.Address{0x12}, payee)
	insertLedgerPayment(t, h, core.Anvil, core.Address{0x12}, core.Address{0x11, 0x22, 19: 0x33})
	if got := warnings(); !slices.Equal(got, []string{warnFirstRecipient}) {
		t.Fatalf("warnings with unrelated ledger rows = %v", got)
	}
	// A saved contact removes the warning.
	if err := h.store.AddContact(t.Context(), store.Contact{ID: "c1", Label: "Bob", LabelKey: "bob", Address: payee.Checksum(), ConfirmedAtMs: 1, CreatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	if got := warnings(); len(got) != 0 {
		t.Fatalf("contact warnings = %v", got)
	}
	if err := h.store.DeleteContact(t.Context(), "c1"); err != nil {
		t.Fatal(err)
	}
	// So does a settled earlier payment from this sender on this chain.
	insertLedgerPayment(t, h, core.Anvil, core.Address{0x12}, payee)
	if got := warnings(); len(got) != 0 {
		t.Fatalf("paid-before warnings = %v", got)
	}
}
