package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
)

// bobFixture saves "Bob" and "Bob Smith" on a Sepolia wallet whose detector also knows Bob.
func bobFixture(t *testing.T) *aliasFixture {
	t.Helper()
	f := newAliasFixture(t)
	f.det.mu.Lock()
	f.det.surfaces["Bob"] = vault.KindPerson
	f.det.mu.Unlock()
	f.contact(t, "Bob", aliceAddr)
	f.contact(t, "Bob Smith", bobSmithAddr)
	return f
}

func (f *aliasFixture) send(t *testing.T, text, reqID string, choices ...LabelChoice) (SendChatResponse, error) {
	t.Helper()
	return f.h.api.SendChat(context.Background(), SendChatRequest{ConversationID: f.conv, Text: text, RequestID: reqID, Choices: choices})
}

func (f *aliasFixture) assertNothingStarted(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if n := len(f.llama.requests()); n != 0 {
		t.Fatalf("%d model requests before the contact choice", n)
	}
	turns, err := f.h.store.ListTurns(ctx, f.conv)
	if err != nil || len(turns) != 0 {
		t.Fatalf("turns = %+v, %v", turns, err)
	}
	msgs, err := f.h.store.ListMessages(ctx, f.conv)
	if err != nil || len(msgs) != 0 {
		t.Fatalf("messages = %+v, %v", msgs, err)
	}
}

func TestAmbiguousNameAsksBeforeAnyModelCall(t *testing.T) {
	f := bobFixture(t)
	res, err := f.send(t, "send 5 USDC to Bob", "r1")
	if err != nil {
		t.Fatal(err)
	}
	f.assertNothingStarted(t)
	c := res.ContactChoice
	if c == nil || res.TurnID != "" || c.Mention != "Bob" || len(c.Options) != 2 {
		t.Fatalf("response = %+v, choice %+v", res, c)
	}
	want := map[string]string{"Bob": aliceAddr.Checksum(), "Bob Smith": bobSmithAddr.Checksum()}
	for _, o := range c.Options {
		if want[o.Label] != o.Address || o.ContactID != contactID(t, f.h, o.Label) {
			t.Fatalf("option = %+v", o)
		}
	}
}

func TestContactChoiceBindsTheChosenContact(t *testing.T) {
	ctx := t.Context()
	f := bobFixture(t)
	smith := contactID(t, f.h, "Bob Smith")
	done := f.sendChosen(t, "send 5 USDC to Bob", "chosen", LabelChoice{Mention: "Bob", ContactID: smith})
	turns, err := f.h.store.ListTurns(ctx, f.conv)
	if err != nil || len(turns) != 1 {
		t.Fatalf("turn %+v: turns %+v, %v", done, turns, err)
	}
	f.assertWireClean(t, aliceAddr.Checksum()[2:], bobSmithAddr.Checksum()[2:], "Bob")
	if !strings.Contains(f.llama.requests()[0], "[CONTACT_") {
		t.Fatalf("the chosen name did not reach the model as a direct [CONTACT_N] handle:\n%s", f.llama.requests()[0])
	}
	handle := vault.ContactHandleRe.FindString(turns[0].ScreenedUserText)
	if handle == "" {
		t.Fatalf("screened text %q missing [CONTACT_N]", turns[0].ScreenedUserText)
	}
	_, entries, err := f.h.store.LoadVaultEntries(ctx, f.conv)
	if err != nil {
		t.Fatal(err)
	}
	var matched *store.VaultEntry
	for i := range entries {
		if entries[i].Handle == handle {
			matched = &entries[i]
			break
		}
	}
	if matched == nil || matched.CanonicalValue != bobSmithAddr.Checksum() || matched.DisplayLabel != "Bob Smith" || matched.ContactID != smith {
		t.Fatalf("vault entry for %s = %+v", handle, matched)
	}
}

// sendChosen sends text with choices and waits for the turn to end.
func (f *aliasFixture) sendChosen(t *testing.T, text, reqID string, choices ...LabelChoice) ChatDoneNotice {
	t.Helper()
	res, err := f.send(t, text, reqID, choices...)
	if err != nil || res.ContactChoice != nil || res.TurnID == "" {
		t.Fatalf("SendChat with choices = %+v, %v", res, err)
	}
	return f.h.notifier.waitDone(t)
}

func TestSomeoneElseBindsNothing(t *testing.T) {
	ctx := t.Context()
	f := bobFixture(t)
	f.sendChosen(t, "send 5 USDC to Bob", "chosen", LabelChoice{Mention: "bob", ContactID: ""})
	turns, err := f.h.store.ListTurns(ctx, f.conv)
	if err != nil || len(turns) != 1 {
		t.Fatalf("turns = %+v, %v", turns, err)
	}
	recs := turns[0].AliasBindings
	if len(recs) != 1 || recs[0].Bound != "" || recs[0].Surface != "Bob" || !strings.HasPrefix(recs[0].Alias, "[PERSON_") {
		t.Fatalf("records = %+v", recs)
	}
	if len(f.llama.requests()) != 1 {
		t.Fatalf("%d model requests, want 1", len(f.llama.requests()))
	}
}

// A saved label answered "Someone else" still reaches a hosted model as a [PERSON_N] alias
// that binds nothing, even when the detector does not know the name.
func TestSomeoneElseMasksTheLabelForAHostedModel(t *testing.T) {
	ctx := t.Context()
	f := newAmountFixture(t, true)
	for label, addr := range map[string]core.Address{"Bob": aliceAddr, "Bob Smith": bobSmithAddr} {
		if _, err := f.h.api.AddContact(ctx, AddContactRequest{Label: label, Address: addr.Checksum()}); err != nil {
			t.Fatal(err)
		}
	}
	res, err := f.h.api.SendChat(ctx, SendChatRequest{ConversationID: f.conv, Text: "Tell Bob the meeting moved.", RequestID: "else", Choices: []LabelChoice{{Mention: "Bob"}}})
	if err != nil || res.ContactChoice != nil || res.TurnID == "" {
		t.Fatalf("SendChat = %+v, %v", res, err)
	}
	f.h.notifier.waitDone(t)
	reqs := f.llama.requests()
	if len(reqs) != 1 {
		t.Fatalf("%d model requests, want 1", len(reqs))
	}
	if strings.Contains(reqs[0], "Bob") || !strings.Contains(reqs[0], "Tell [PERSON_") {
		t.Fatalf("hosted request:\n%s", reqs[0])
	}
	turns, err := f.h.store.ListTurns(ctx, f.conv)
	if err != nil || len(turns) != 1 {
		t.Fatalf("turns = %+v, %v", turns, err)
	}
	if strings.Contains(turns[0].ScreenedUserText, "Bob") {
		t.Fatalf("stored screened text = %q", turns[0].ScreenedUserText)
	}
	recs := turns[0].AliasBindings
	if len(recs) != 1 || recs[0].Bound != "" || recs[0].Surface != "Bob" || !strings.HasPrefix(recs[0].Alias, "[PERSON_") {
		t.Fatalf("records = %+v", recs)
	}
}

func TestForgedContactChoiceRefused(t *testing.T) {
	for name, choice := range map[string]func(f *aliasFixture) []LabelChoice{
		"unknown contact": func(*aliasFixture) []LabelChoice {
			return []LabelChoice{{Mention: "Bob", ContactID: "0000000000000000000000000000dead"}}
		},
		"saved contact not a candidate": func(f *aliasFixture) []LabelChoice {
			return []LabelChoice{{Mention: "Bob", ContactID: contactID(t, f.h, "Carol")}}
		},
		"mention not in the text": func(f *aliasFixture) []LabelChoice {
			return []LabelChoice{{Mention: "Alice", ContactID: contactID(t, f.h, "Bob")}}
		},
		"mention that is not unclear": func(*aliasFixture) []LabelChoice { return []LabelChoice{{Mention: "USDC"}} },
		"nine choices": func(*aliasFixture) []LabelChoice {
			out := make([]LabelChoice, 9)
			for i := range out {
				out[i] = LabelChoice{Mention: "Bob"}
			}
			return out
		},
		"mention over 128 bytes": func(*aliasFixture) []LabelChoice { return []LabelChoice{{Mention: strings.Repeat("b", 129)}} },
		"two answers for one mention": func(f *aliasFixture) []LabelChoice {
			return []LabelChoice{{Mention: "Bob", ContactID: contactID(t, f.h, "Bob")}, {Mention: "bob", ContactID: ""}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := bobFixture(t)
			f.contact(t, "Carol", otherAddr)
			_, err := f.send(t, "send 5 USDC to Bob", "forged", choice(f)...)
			if apiCode(err) != "invalid_params" {
				t.Fatalf("SendChat = %v, want invalid_params", err)
			}
			f.assertNothingStarted(t)
		})
	}
}

func TestUniqueExactLabelBindsWithoutAsking(t *testing.T) {
	f := newAliasFixture(t)
	f.contact(t, "Alice", aliceAddr)
	res, err := f.send(t, "send 5 USDC to Alice", "r")
	if err != nil || res.ContactChoice != nil || res.TurnID == "" {
		t.Fatalf("SendChat = %+v, %v", res, err)
	}
	f.h.notifier.waitDone(t)
	if len(f.llama.requests()) != 1 {
		t.Fatalf("%d model requests, want 1", len(f.llama.requests()))
	}
}

// Two contacts saved under one label are two candidates, and the choice picks one by ID.
func TestSameLabelTwoContactsAsks(t *testing.T) {
	f := newAliasFixture(t)
	f.contact(t, "Bob", aliceAddr)
	f.contact(t, "bob", core.Address{0xb0, 0x0b})
	res, err := f.send(t, "send 5 USDC to Bob", "r")
	if err != nil || res.ContactChoice == nil || len(res.ContactChoice.Options) != 2 {
		t.Fatalf("SendChat = %+v, %v", res, err)
	}
	f.assertNothingStarted(t)
}

// pairDetector pairs the real detector client with a loopback helper, so detector requests
// go through egress and the journal.
func (f *aliasFixture) pairDetector(t *testing.T) {
	t.Helper()
	f.h.api.detectorOverride = nil
	helper := &protocolHelper{key: bytes.Repeat([]byte{5}, 32)}
	srv := httptest.NewServer(helper)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	f.h.prompter.secretBytes = []byte(hex.EncodeToString(helper.key))
	// Pairing runs only in own mode.
	if err := f.h.store.SetDetectorConfig(t.Context(), store.DetectorConfig{Mode: store.ModeOwn, Port: port}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.api.PairPrivacyDetector(t.Context(), PairPrivacyDetectorRequest{Port: port}); err != nil {
		t.Fatal(err)
	}
}

// A send that ends in a contact choice calls no detector and keeps no vault row. So an
// abandoned choice leaves nothing behind, and the next turn's record counts only its own
// values. An answered send then calls the detector itself, and its record lists it.
func TestAskedSendCallsNoDetectorAndKeepsNothing(t *testing.T) {
	ctx := t.Context()
	f := newAliasFixture(t)
	f.pairDetector(t)
	f.contact(t, "Bob", aliceAddr)
	f.contact(t, "Bob Smith", bobSmithAddr)
	const asked = "Send 5 USDC to Bob and 1 USDC to " + typedPayee + " for payee.eth"
	ask := func(reqID string) {
		t.Helper()
		rows := egressScopes(t, f.h.store)
		entries, next := vaultSize(t, f.h.store, f.conv)
		res, err := f.send(t, asked, reqID)
		if err != nil || res.ContactChoice == nil {
			t.Fatalf("SendChat = %+v, %v", res, err)
		}
		if names, err := f.h.store.ListENSNames(ctx, f.conv); err != nil || len(names) != 0 {
			t.Fatalf("contact question retained ENS names: %v, %v", names, err)
		}
		if after := egressScopes(t, f.h.store); len(after) != len(rows) {
			t.Fatalf("the asked send wrote egress rows %v", after[len(rows):])
		}
		if e, n := vaultSize(t, f.h.store, f.conv); e != entries || n != next {
			t.Fatalf("the asked send changed the vault: %d entries, next %d; was %d, %d", e, n, entries, next)
		}
	}

	ask("asked-1")
	done := sendAndWait(t, f.h, f.conv, "hello there", "abandoned")
	rec, err := f.h.api.GetActionRecord(ctx, GetActionRecordRequest{Scope: done.TurnID})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(rec.StoredLocally, storedVaultText(1)) {
		t.Fatalf("the next turn's record counts other values: %q", rec.StoredLocally)
	}
	_, rows, err := f.h.store.LoadVaultEntries(ctx, f.conv)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if strings.EqualFold(r.CanonicalValue, typedPayee) {
			t.Fatalf("the vault keeps the address of the abandoned text: %+v", r)
		}
	}

	ask("asked-2")
	chosen := f.sendChosen(t, asked, "answered", LabelChoice{Mention: "Bob", ContactID: contactID(t, f.h, "Bob Smith")})
	if names, err := f.h.store.ListENSNames(ctx, f.conv); err != nil || len(names) != 1 || names[0].Name != "payee.eth" || names[0].Handle != "[NAME_1]" {
		t.Fatalf("answered turn ENS names: %v, %v", names, err)
	}
	rec, err = f.h.api.GetActionRecord(ctx, GetActionRecordRequest{Scope: chosen.TurnID})
	if err != nil {
		t.Fatal(err)
	}
	if d := partyOf(t, rec, "detect"); d.Attempts == 0 {
		t.Fatalf("the answered turn's record lists no detector request: %+v", rec.ReachedExternal)
	}
}

// A message with more ambiguous names than a request can answer is refused at once, before
// any detector or model call. Eight names still ask.
func TestTooManyAmbiguousNamesRefusedAtOnce(t *testing.T) {
	names := []string{"Ann", "Ben", "Cal", "Dan", "Eve", "Fay", "Gus", "Hal", "Ivo"}
	for _, n := range []int{8, 9} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			f := newAliasFixture(t)
			for i, name := range names[:n] {
				for k := range 2 {
					// Both ends of each address differ, so no two look alike.
					v := byte(2*i + k)
					var addr core.Address
					addr[0], addr[1], addr[18], addr[19] = 0x10+v, 0x50+v, 0x90+v, 0xd0+v
					f.contact(t, name, addr)
				}
			}
			res, err := f.send(t, "pay "+strings.Join(names[:n], ", "), "many")
			if n == 8 {
				if err != nil || res.ContactChoice == nil {
					t.Fatalf("SendChat = %+v, %v", res, err)
				}
			} else {
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.Code != "input_blocked" || apiErr.Message != "Too many names match saved contacts. Write the address or the full contact name for some of them." {
					t.Fatalf("SendChat = %+v, %v", res, err)
				}
			}
			f.assertNothingStarted(t)
			if seen := f.det.inputs(); seen != "" {
				t.Fatalf("the detector received %q", seen)
			}
		})
	}
}
