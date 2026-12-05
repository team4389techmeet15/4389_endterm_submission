package app

import (
	"context"
	"errors"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

var bobSmithAddr = core.Address{0xb0, 0xb5}

// bindingScope screens raw as turn 1 of a new conversation on a Sepolia wallet, and returns
// the turn's tool scope before any alias is bound.
func bindingScope(t *testing.T, h *testHarness, raw string) *toolScope {
	t.Helper()
	ctx := t.Context()
	if err := h.store.UpsertRPCProfile(ctx, store.RPCProfile{
		ID: "sepolia", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: "http://127.0.0.1:8545",
		SecretRef: "00000000000000000000000000000001", CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SetWatchAddress(ctx, SetWatchAddressRequest{Address: (core.Address{0x12}).Checksum()}); err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)
	detector := &lexiconDetector{surfaces: map[string]vault.Kind{"Bob": vault.KindPerson}}
	coord, res, err := h.api.screenUserTurnResult(ctx, conv, 1, raw, nil, detector, true)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := h.api.buildInventory(ctx, coord, res.Text)
	if err != nil {
		t.Fatal(err)
	}
	s := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: res.Text, seq: 1,
		ingress: IngressTurn{ScreenedText: res.Text, Spans: res.Spans, Inventory: inv}}
	return s
}

func contactID(t *testing.T, h *testHarness, label string) string {
	t.Helper()
	cs, err := h.store.ListContacts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		if c.Label == label {
			return c.ID
		}
	}
	t.Fatalf("no contact %q", label)
	return ""
}

// replaceContact deletes the contact saved as label and saves label again at addr.
func replaceContact(t *testing.T, h *testHarness, label string, addr core.Address) {
	t.Helper()
	ctx := context.Background()
	if _, err := h.api.DeleteContact(ctx, DeleteContactRequest{ID: contactID(t, h, label)}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: label, Address: addr.Checksum()}); err != nil {
		t.Fatal(err)
	}
}

func TestBindingsAreStoredAtTurnStart(t *testing.T) {
	ctx := t.Context()
	f := newAliasFixture(t)
	f.contact(t, "Alice", aliceAddr)
	done := sendAndWait(t, f.h, f.conv, "send 5 USDC to Alice", "r")
	turns, err := f.h.store.ListTurns(ctx, f.conv)
	if err != nil || len(turns) != 1 {
		t.Fatalf("turn %+v: ListTurns = %+v %v", done, turns, err)
	}
	// Unique saved contact "Alice" is emitted directly as [CONTACT_N] in the session vault.
	contactHandle := vault.ContactHandleRe.FindString(turns[0].ScreenedUserText)
	if contactHandle == "" {
		t.Fatalf("screened user text = %q, want direct [CONTACT_N] handle", turns[0].ScreenedUserText)
	}
	coord, err := thread.Open(ctx, f.h.store, f.conv, thread.Config{})
	if err != nil {
		t.Fatal(err)
	}
	ref, ok := coord.LookupTrustedHandle(contactHandle)
	if !ok || ref.Kind() != vault.KindContact {
		t.Fatalf("handle %q is not a trusted contact", contactHandle)
	}
	e, err := coord.ResolveTrusted(ref)
	if err != nil {
		t.Fatal(err)
	}
	if a, err := e.Address(); err != nil || a != aliceAddr || e.DisplayLabel != "Alice" || !e.EntityID.Valid() {
		t.Fatalf("bound entry = %+v, %v", e, err)
	}
}

func TestPrefixLabelDoesNotBind(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	for label, addr := range map[string]core.Address{"Bob": aliceAddr, "Bob Smith": bobSmithAddr} {
		if _, err := h.api.AddContact(ctx, AddContactRequest{Label: label, Address: addr.Checksum()}); err != nil {
			t.Fatal(err)
		}
	}
	raw := "send 5 USDC to Bob"
	s := bindingScope(t, h, raw)
	person := personRe.FindString(s.screened)
	if person == "" {
		t.Fatalf("screened = %q, want the ambiguous name left to the detector", s.screened)
	}
	bound, err := h.api.bindAliases(ctx, s.privacy, s.screened, s.ingress.Inventory, s.seq, nil)
	if err != nil || bound[person].Matches != 2 || !bound[person].Contact.IsZero() {
		t.Fatalf("bindAliases = %+v, %v", bound, err)
	}
	recs, err := s.bindTurnAliases(ctx, raw, nil)
	if err != nil || len(recs) != 1 || recs[0].Alias != person || recs[0].Bound != "" || recs[0].Surface != "Bob" {
		t.Fatalf("records = %+v, %v", recs, err)
	}

	// The user's choice in Go binds that contact, and "Someone else" binds nothing.
	recs, err = s.bindTurnAliases(ctx, raw, map[string]string{"bob": contactID(t, h, "Bob Smith")})
	if err != nil || len(recs) != 1 || recs[0].Bound == "" || recs[0].Label != "Bob Smith" || recs[0].Surface != "Bob" {
		t.Fatalf("records with a choice = %+v, %v", recs, err)
	}
	if addr, err := s.readAccount(ctx, person, nil); err != nil || addr != bobSmithAddr {
		t.Fatalf("chosen contact reads %s, %v", addr.Checksum(), err)
	}
	recs, err = s.bindTurnAliases(ctx, raw, map[string]string{"bob": ""})
	if err != nil || len(recs) != 1 || recs[0].Bound != "" || s.aliasBindings[person].Matches != 0 {
		t.Fatalf("records for someone else = %+v, binding %+v, %v", recs, s.aliasBindings[person], err)
	}
	// A saved contact whose label does not match the name is no answer, whoever sent it.
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Carol", Address: otherAddr.Checksum()}); err != nil {
		t.Fatal(err)
	}
	recs, err = s.bindTurnAliases(ctx, raw, map[string]string{"bob": contactID(t, h, "Carol")})
	if err != nil || len(recs) != 1 || recs[0].Bound != "" || !s.aliasBindings[person].Contact.IsZero() {
		t.Fatalf("records for a contact that is not a candidate = %+v, %v", recs, err)
	}
}

func TestReadOfBoundAliasUsesTurnBinding(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Alice", Address: aliceAddr.Checksum()}); err != nil {
		t.Fatal(err)
	}
	raw := "Show Alice's balance"
	s := bindingScope(t, h, raw)
	contactHandle := vault.ContactHandleRe.FindString(s.screened)
	if contactHandle == "" {
		t.Fatalf("screened = %q, want direct [CONTACT_N]", s.screened)
	}
	if _, err := s.bindTurnAliases(ctx, raw, nil); err != nil {
		t.Fatal(err)
	}
	addr, err := s.readAccount(ctx, contactHandle, nil)
	if err != nil || addr != aliceAddr {
		t.Fatalf("readAccount(%s) = %s, %v; want %s", contactHandle, addr.Checksum(), err, aliceAddr.Checksum())
	}
	// If the contact is replaced/deleted after turn start, Resolver.ResolveReadAccount
	// enforces live global_entities consistency and refuses the stale snapshot.
	replaceContact(t, h, "Alice", otherAddr)
	var denied deniedError
	if _, err := s.readAccount(ctx, contactHandle, nil); !errors.As(err, &denied) || denied.code != "account_changed" {
		t.Fatalf("readAccount after contact mutation = %v, want the account_changed denial", err)
	}

	// An unbound [PERSON_N] alias reads nothing without a turn binding.
	for label, a := range map[string]core.Address{"Bob": aliceAddr, "Bob Smith": bobSmithAddr} {
		if _, err := h.api.AddContact(ctx, AddContactRequest{Label: label, Address: a.Checksum()}); err != nil {
			t.Fatal(err)
		}
	}
	s2 := bindingScope(t, h, "Show Bob's balance")
	person := personRe.FindString(s2.screened)
	if person == "" {
		t.Fatalf("screened = %q, want [PERSON_N]", s2.screened)
	}
	var recErr turn.RecoverableError
	if _, err := s2.readAccount(ctx, person, nil); !errors.As(err, &recErr) || recErr.Code != "untrusted_handle" {
		t.Fatalf("readAccount of an unbound alias = %v, want RecoverableError(untrusted_handle)", err)
	}
}

// startTestTurn writes a running turn row for id, so a proposal can be saved against it.
func startTestTurn(t *testing.T, h *testHarness, conv, id, screened string) {
	t.Helper()
	start := store.TurnStart{
		ConversationID: conv,
		User:           store.Message{Role: store.RoleUser, TurnID: id, Text: screened, Status: store.StatusComplete, CreatedAtMs: 1, UpdatedAtMs: 1},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: id, Status: store.StatusStreaming, CreatedAtMs: 1, UpdatedAtMs: 1},
		Turn:           &store.NewTurn{ConfigHash: "test", ScreenedUserText: screened},
	}
	if c, err := h.store.GetConversation(t.Context(), conv); err == nil && c.DestinationFingerprint == "" {
		if err := h.store.UpsertModelConnection(t.Context(), store.ModelConnection{
			ID: "model", Label: "Local", Adapter: "openai", Preset: "llama-server", SafeOrigin: "http://127.0.0.1:9",
			BaseURL: "http://127.0.0.1:9/v1", ModelID: "qwen", AuthKind: store.AuthNone, CreatedAtMs: 1, UpdatedAtMs: 1,
		}, false); err != nil {
			t.Fatal(err)
		}
		start.Bind = &store.ConversationBinding{ConnectionID: "model", Fingerprint: "test", Label: "test"}
	}
	if _, _, err := h.store.StartTurn(t.Context(), start); err != nil {
		t.Fatal(err)
	}
}

// proposed ends a test turn in the proposed state, as the engine does after a proposal.
func proposed(t *testing.T, h *testHarness, id string) {
	t.Helper()
	if err := h.store.FinishTurn(t.Context(), store.TurnFinish{TurnID: id, Status: store.StatusComplete, State: store.TurnProposed, NowMs: 2}); err != nil {
		t.Fatal(err)
	}
}

func TestProposalUsesTheTurnBindings(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Alice", Address: aliceAddr.Checksum()}); err != nil {
		t.Fatal(err)
	}
	raw := "Send 5 USDC to Alice"
	s := bindingScope(t, h, raw)
	if _, err := s.catalog(ctx); err != nil {
		t.Fatal(err)
	}
	contactHandle := vault.ContactHandleRe.FindString(s.screened)
	if contactHandle == "" {
		t.Fatalf("screened = %q, want direct [CONTACT_N]", s.screened)
	}
	args := oneTransfer(contactHandle, "5", "USDC", "")

	conv := s.privacy.ConversationID()
	s.turnID = "turn_bound"
	startTestTurn(t, h, conv, s.turnID, s.screened)
	if _, err := s.draftTransfer(ctx, args); err != nil {
		t.Fatal(err)
	}
	proposed(t, h, s.turnID)
	_, action, err := h.api.reloadPayment(ctx, turnDraft(t, h, s.turnID))
	if err != nil || action.Proposal.Kind != "admit" || action.Recipient != contactHandle || action.Payment.To != aliceAddr {
		t.Fatalf("admitted %+v (recipient %s), %v; want %s", action.Proposal, action.Recipient, err, contactHandle)
	}

	// An ambiguous/unbound [PERSON_N] with no turn binding stays unverified and is refused.
	for label, a := range map[string]core.Address{"Bob": {0xb0, 0xb1}, "Bob Smith": bobSmithAddr} {
		if _, err := h.api.AddContact(ctx, AddContactRequest{Label: label, Address: a.Checksum()}); err != nil {
			t.Fatal(err)
		}
	}
	s2 := bindingScope(t, h, "Send 5 USDC to Bob")
	if _, err := s2.catalog(ctx); err != nil {
		t.Fatal(err)
	}
	person := personRe.FindString(s2.screened)
	args2 := oneTransfer(person, "5", "USDC", "")
	s2.aliasBindings = map[string]aliasBinding{}
	s2.turnID = "turn_unbound"
	startTestTurn(t, h, s2.privacy.ConversationID(), s2.turnID, s2.screened)
	var recErr turn.RecoverableError
	if _, err := s2.draftTransfer(ctx, args2); !errors.As(err, &recErr) || recErr.Code != "recipient_untrusted" {
		t.Fatalf("propose(%s) = %v, want recipient_untrusted RecoverableError", person, err)
	}
	if _, err := h.store.DraftIDForTurn(ctx, s2.turnID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unbound proposal should not save a draft, err = %v", err)
	}
}

// A binding record changed on disk fails closed: every later send in the conversation and
// the turn's action record fail, while the conversation still opens with handles on screen.
func TestBadBindingRecordFailsLaterSends(t *testing.T) {
	ctx := t.Context()
	f := newAliasFixture(t)
	f.contact(t, "Alice", aliceAddr)
	done := sendAndWait(t, f.h, f.conv, "Tell Alice hello", "first")
	if _, err := store.ExecutionDB(f.h.store).ExecContext(ctx, `UPDATE turns SET alias_bindings = 'not json' WHERE id = ?`, done.TurnID); err != nil {
		t.Fatal(err)
	}
	calls := len(f.llama.requests())
	if res, err := f.send(t, "hello again", "second"); err == nil {
		t.Fatalf("a later send succeeded: %+v", res)
	}
	if n := len(f.llama.requests()); n != calls {
		t.Fatalf("%d model requests after the bad record, want %d", n, calls)
	}
	if _, err := f.h.api.GetActionRecord(ctx, GetActionRecordRequest{Scope: done.TurnID}); apiCode(err) != "record_read_failed" {
		t.Fatalf("GetActionRecord = %v, want record_read_failed", err)
	}
	conv, err := f.h.api.GetConversation(ctx, GetConversationRequest{ConversationID: f.conv})
	if err != nil || len(conv.Messages) != 2 {
		t.Fatalf("GetConversation = %+v, %v", conv, err)
	}
}

// A mention that only starts a longer saved label ("Bob" for "Bob Smith", with no "Bob")
// never binds a recipient on its own.
func TestPrefixOnlyLabelDoesNotBind(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Bob Smith", Address: bobSmithAddr.Checksum()}); err != nil {
		t.Fatal(err)
	}
	s := bindingScope(t, h, "send 5 USDC to Bob")
	person := personRe.FindString(s.screened)
	if person == "" {
		t.Fatalf("screened = %q, want the name left to the detector", s.screened)
	}
	bound, err := h.api.bindAliases(ctx, s.privacy, s.screened, s.ingress.Inventory, s.seq, nil)
	if err != nil || bound[person].Matches == 1 || !bound[person].Contact.IsZero() {
		t.Fatalf("bindAliases = %+v, %v", bound, err)
	}
}

// A [PERSON_N] the user bound in Go pays that contact's address, and a handle the model
// invents beside it is refused: it never falls back to the one bound contact.
func TestBoundAliasTranslatesAndInventedAliasIsRefused(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	for label, a := range map[string]core.Address{"Bob": {0xb0, 0xb1}, "Bob Smith": bobSmithAddr} {
		if _, err := h.api.AddContact(ctx, AddContactRequest{Label: label, Address: a.Checksum()}); err != nil {
			t.Fatal(err)
		}
	}
	raw := "Send 5 USDC to Bob"
	s := bindingScope(t, h, raw)
	if _, err := s.catalog(ctx); err != nil {
		t.Fatal(err)
	}
	person := personRe.FindString(s.screened)
	if _, err := s.bindTurnAliases(ctx, raw, map[string]string{"bob": contactID(t, h, "Bob Smith")}); err != nil || s.aliasBindings[person].Contact.IsZero() {
		t.Fatalf("bindings = %+v, %v", s.aliasBindings, err)
	}
	s.turnID = "turn_bound_alias"
	startTestTurn(t, h, s.privacy.ConversationID(), s.turnID, s.screened)
	if _, err := s.draftTransfer(ctx, oneTransfer(person, "5", "USDC", "")); err != nil {
		t.Fatalf("draft to the bound alias: %v", err)
	}
	proposed(t, h, s.turnID)
	_, action, err := h.api.reloadPayment(ctx, turnDraft(t, h, s.turnID))
	if err != nil || action.Payment.To != bobSmithAddr {
		t.Fatalf("bound alias paid %+v, %v; want %s", action.Payment, err, bobSmithAddr.Checksum())
	}

	s2 := bindingScope(t, h, raw)
	if _, err := s2.catalog(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.bindTurnAliases(ctx, raw, map[string]string{"bob": contactID(t, h, "Bob Smith")}); err != nil {
		t.Fatal(err)
	}
	s2.turnID = "turn_invented_alias"
	startTestTurn(t, h, s2.privacy.ConversationID(), s2.turnID, s2.screened)
	var recErr turn.RecoverableError
	if _, err := s2.draftTransfer(ctx, oneTransfer("[PERSON_99]", "5", "USDC", "")); !errors.As(err, &recErr) || recErr.Code != "recipient_untrusted" {
		t.Fatalf("invented alias = %v, want recipient_untrusted", err)
	}
}
