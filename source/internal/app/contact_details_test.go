package app

import (
	"strings"
	"testing"

	"accesslayer/internal/core"
)

func TestContactDetailsAndEditsPreserveConfirmation(t *testing.T) {
	h := newTestHarness(t)
	ctx := t.Context()
	original := core.Address{0x72, 0x01}
	response, err := h.api.AddContact(ctx, AddContactRequest{Label: "Alice", Address: original.Checksum(), Note: "Dinner split", Favourite: true})
	if err != nil || len(response.Contacts) != 1 {
		t.Fatalf("add: %+v %v", response, err)
	}
	c := response.Contacts[0]
	if c.Note != "Dinner split" || !c.Favourite {
		t.Fatalf("details not saved: %+v", c)
	}
	h.prompter.confirmAllow = false
	response, err = h.api.UpdateContact(ctx, AddContactRequest{ID: c.ID, Label: c.Label, Address: c.Address, Note: "Travel split", Favourite: false})
	if err != nil || response.Contacts[0].Note != "Travel split" || response.Contacts[0].Favourite {
		t.Fatalf("metadata: %+v %v", response, err)
	}
	replacement := core.Address{0x43, 0x10}
	_, err = h.api.UpdateContact(ctx, AddContactRequest{ID: c.ID, Label: "Alice updated", Address: replacement.Checksum()})
	if apiCode(err) != "canceled" {
		t.Fatalf("recipient edit bypassed confirmation: %v", err)
	}
	response, err = h.api.ListContacts(ctx, ListContactsRequest{})
	if err != nil || response.Contacts[0].Address != original.Checksum() || response.Contacts[0].Label != "Alice" {
		t.Fatalf("declined edit changed recipient: %+v %v", response, err)
	}
	h.prompter.confirmAllow = true
	response, err = h.api.UpdateContact(ctx, AddContactRequest{ID: c.ID, Label: "Alice updated", Address: replacement.Checksum(), Note: "Saved locally"})
	if err != nil || response.Contacts[0].ID != c.ID || response.Contacts[0].Address != replacement.Checksum() {
		t.Fatalf("edit: %+v %v", response, err)
	}
	entity, err := h.store.GetGlobalEntityByAddress(ctx, replacement.Checksum())
	if err != nil || entity.Label != "Alice updated" || strings.Contains(entity.MetaJSON, "Saved locally") {
		t.Fatalf("private alias sync: %+v %v", entity, err)
	}
	_, err = h.api.UpdateContact(ctx, AddContactRequest{ID: "missing", Label: "Alice", Address: original.Checksum()})
	if apiCode(err) != "not_found" {
		t.Fatalf("unknown ID: %v", err)
	}
}

func TestPaymentRequestUsesTheCurrentWalletAndExactTokenUnits(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	wallet, err := h.store.GetWalletState(t.Context())
	if err != nil || wallet == nil {
		t.Fatalf("wallet: %v", err)
	}
	for _, tc := range []struct{ asset, amount, want string }{
		{"ETH", "0.010000000000000001", "ethereum:" + wallet.Address.Checksum() + "@11155111?value=10000000000000001"},
		{"USDC", "25.000001", "ethereum:0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238@11155111/transfer?address=" + wallet.Address.Checksum() + "&uint256=25000001"},
	} {
		got, err := h.api.CreatePaymentRequest(t.Context(), CreatePaymentRequestRequest{Asset: tc.asset, Amount: tc.amount})
		if err != nil || got.URL != tc.want {
			t.Fatalf("%s request: %+v %v", tc.asset, got, err)
		}
	}
	for _, amount := range []string{"0", "-1", "1e3", "0.0000001"} {
		_, err := h.api.CreatePaymentRequest(t.Context(), CreatePaymentRequestRequest{Asset: "USDC", Amount: amount})
		if apiCode(err) != "invalid_amount" {
			t.Fatalf("accepted %s: %v", amount, err)
		}
	}
}

func TestContactENSResolvesBeforeConfirmationAndPinsTheSavedAddress(t *testing.T) {
	w := &accountWorld{ens: map[string]ensRecord{"alice.eth": {addr: aliceENS, primary: "alice.eth"}}}
	h, _, _ := newENSFixture(t, w, false, nil)
	var shown ConfirmRequest
	h.prompter.onConfirm = func(req ConfirmRequest) { shown = req }
	response, err := h.api.AddContact(t.Context(), AddContactRequest{Label: "Alice", Address: "Alice.eth", Note: "Dinner"})
	if err != nil || len(response.Contacts) != 1 {
		t.Fatalf("ENS save: %+v %v", response, err)
	}
	c := response.Contacts[0]
	if c.Address != aliceENS.Checksum() || c.ENS != "alice.eth" || !strings.Contains(shown.Message, aliceENS.Checksum()) || !strings.Contains(shown.Detail, "alice.eth resolved through") {
		t.Fatalf("ENS binding or confirmation: %+v %+v", c, shown)
	}
	_, err = h.api.AddContact(t.Context(), AddContactRequest{Label: "Unresolved", Address: "missing.eth"})
	if apiCode(err) != "name_not_found" {
		t.Fatalf("saved unresolved ENS: %v", err)
	}
}
