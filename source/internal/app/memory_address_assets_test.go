package app

import (
	"encoding/json"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
)

// The hook gives a bare amount the asset saved for a typed address that is no saved contact.
// A text that names no payee binds only when the user's earlier messages name exactly one
// payee, and takes that payee's saved asset, else the default asset.
func TestRememberedAmountFollowsTheTypedAddress(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	ctx := t.Context()
	assets, err := allowedAssets()
	if err != nil {
		t.Fatal(err)
	}
	saved, other := (core.Address{0xab, 0x0c}).Checksum(), (core.Address{0xab, 0x0d}).Checksum()
	if _, err := h.api.SetPreferences(ctx, SetPreferencesRequest{AddressAssets: map[string]string{saved: "LINK"}}); err != nil {
		t.Fatal(err)
	}
	// [ADDR_3] is a second handle for the saved address; [ADDR_9] no longer resolves.
	handles := map[string]string{"[ADDR_1]": saved, "[ADDR_2]": other, "[ADDR_3]": saved}
	payee := func(h string) (string, bool) { a, ok := handles[h]; return a, ok }
	check := func(label string, prior []string, cases map[string]string) {
		t.Helper()
		hook := h.api.rememberedAmountFunc(ctx, assets, prior)
		if hook == nil {
			t.Fatalf("%s: no hook with an address asset saved", label)
		}
		for text, want := range cases {
			got, ok := hook(text, payee)
			if (want == "") == ok || got.Asset != want {
				t.Errorf("%s: %q prior %v: got %+v ok=%v, want %q", label, text, prior, got, ok, want)
			}
		}
	}
	check("no default", nil, map[string]string{"Send 5 to [ADDR_1].": "LINK", "Send 5 to [ADDR_2].": "", "Pay 5.": ""})
	check("one typed payee", []string{"[ADDR_1]"}, map[string]string{"Pay 5.": "LINK", "Pay 5 to me.": "", "Send 5 to [ADDR_2].": ""})
	check("one payee by two handles", []string{"[ADDR_1]", "[ADDR_3]"}, map[string]string{"Pay 5.": "LINK"})
	check("two payees", []string{"[ADDR_1]", "[ADDR_2]"}, map[string]string{"Pay 5.": ""})
	check("an ENS name is a second payee", []string{"[NAME_1]", "[ADDR_1]"}, map[string]string{"Pay 5.": ""})
	check("a person is a second payee", []string{"[ADDR_1]", "[PERSON_1]"}, map[string]string{"Pay 5.": ""})
	check("a handle the vault lost", []string{"[ADDR_9]"}, map[string]string{"Pay 5.": ""})

	usdc := "USDC"
	if _, err := h.api.SetPreferences(ctx, SetPreferencesRequest{DefaultAsset: &usdc}); err != nil {
		t.Fatal(err)
	}
	check("with a default", []string{"[ADDR_2]"}, map[string]string{"Pay 5.": "USDC", "Send 5 to [ADDR_1].": "LINK"})
	check("an unbound person with a default", []string{"[PERSON_1]"}, map[string]string{"Pay 5.": "USDC"})
	check("two payees with a default", []string{"[ADDR_1]", "[ADDR_2]"}, map[string]string{"Pay 5.": ""})
	check("no payee named with a default", nil, map[string]string{"Pay 5.": ""})
}

// "Always pay 0x... in LINK" for an address that is no saved contact saves the asset by
// address after the dialog. Later in the same chat a bare "Pay 5" takes it, and after a
// restart a new chat that types only the address and the amount takes it from memory.
func TestMemorySaveForATypedAddressAcrossChats(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, true, "")
	h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{}}
	addr := (core.Address{0xab, 0x0e}).Checksum()

	var saveCode, inChat string
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			handle := recipientHandleRe.FindString(lastUserText(req))
			return memoryCall(memorySaveTool, `{"key":"contact_asset","value":"LINK","contact":"`+handle+`"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			saveCode = lastToolResult(t, req).Code
			return model.Outcome{Text: "Saved."}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			inChat = lastUserText(req)
			return model.Outcome{Text: "OK"}, nil
		},
	}}
	conv := newConversation(t, h)
	sendAndWait(t, h, conv, "Always pay "+addr+" in LINK.", "save")
	if saveCode != "" {
		t.Fatalf("memory_save code = %q", saveCode)
	}
	reqs := h.prompter.confirmReqs
	if len(reqs) == 0 || reqs[len(reqs)-1].Message != "Pay "+addr[:6]+"..."+addr[len(addr)-4:]+" in LINK" || !strings.Contains(reqs[len(reqs)-1].Detail, addr) {
		t.Fatalf("dialogs = %+v", reqs)
	}
	got, err := h.store.AddressAssets(ctx)
	if err != nil || got[strings.ToLower(addr)].Asset != "LINK" || got[strings.ToLower(addr)].Source != store.PrefSourceChat {
		t.Fatalf("address assets = %+v, %v", got, err)
	}
	if mem, err := h.api.GetMemory(ctx, GetMemoryRequest{}); err != nil || mem.AddressAssets[addr] != "LINK" {
		t.Fatalf("Memory screen address assets = %+v, %v", mem.AddressAssets, err)
	}

	// Same chat: the user's earlier message named the payee, and now says only the amount.
	sendAndWait(t, h, conv, "Pay 5.", "same-chat")
	if line := amountAssetsRe.FindString(inChat); !strings.HasSuffix(line, "=LINK") {
		t.Fatalf("same chat amount_assets line = %q in:\n%s", line, inChat)
	}

	// New chat after a restart: only the address and the amount.
	var seen string
	h = reopen(t, h, func(req model.Request) (model.Outcome, error) {
		seen = lastUserText(req)
		return model.Outcome{Text: "OK"}, nil
	})
	h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{}}
	if done := sendAndWait(t, h, newConversation(t, h), "Pay "+addr+" 5.", "new-chat"); done.State != "answered" {
		t.Fatalf("turn after the restart = %+v", done)
	}
	if !strings.Contains(seen, "\ncontact_assets: [ADDR_") || !strings.Contains(seen, "=LINK") {
		t.Errorf("new chat input lacks the address asset:\n%s", seen)
	}
	if line := amountAssetsRe.FindString(seen); !strings.HasSuffix(line, "=LINK") {
		t.Errorf("new chat amount_assets line = %q:\n%s", line, seen)
	}
}

// Who "Pay 5" pays must come from the user's own messages. A contact the user named earlier
// ("sister") settles it, and her saved asset binds. A contact that only a recall brought into
// the chat settles nothing, so the amount stays unbound.
func TestSettledPayeeComesFromTheUsersMessages(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name, first, want string
		recall            bool
	}{
		{"contact the user named", "I owe sister for dinner.", "=LINK", false},
		{"contact only a recall listed", "Who did I pay recently?", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			setupHarnessCleanupRuntime(t, h, core.Sepolia, true, "")
			h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{}}
			added, err := h.api.AddContact(ctx, AddContactRequest{Label: "Sister", Address: (core.Address{0x51, 0x57}).Checksum()})
			if err != nil {
				t.Fatal(err)
			}
			var sisterID string
			for _, c := range added.Contacts {
				if c.Label == "Sister" {
					sisterID = c.ID
				}
			}
			if _, err := h.api.SetPreferences(ctx, SetPreferencesRequest{ContactAssets: map[string]string{sisterID: "LINK"}}); err != nil {
				t.Fatal(err)
			}
			var recalled, seen string
			steps := []func(model.Request) (model.Outcome, error){}
			if tc.recall {
				steps = append(steps,
					func(model.Request) (model.Outcome, error) {
						return memoryCall(memoryRecallTool, `{"kind":"contacts"}`), nil
					},
					func(req model.Request) (model.Outcome, error) {
						recalled = string(lastToolResult(t, req).Data)
						return model.Outcome{Text: "You have one contact."}, nil
					})
			} else {
				steps = append(steps, func(model.Request) (model.Outcome, error) { return model.Outcome{Text: "Noted."}, nil })
			}
			steps = append(steps, func(req model.Request) (model.Outcome, error) {
				seen = lastUserText(req)
				return model.Outcome{Text: "OK"}, nil
			})
			h.api.modelAdapter = &scriptedModel{steps: steps}
			conv := newConversation(t, h)
			sendAndWait(t, h, conv, tc.first, "first")
			if tc.recall && !strings.Contains(recalled, "[CONTACT_") {
				t.Fatalf("the recall listed no contact: %s", recalled)
			}
			sendAndWait(t, h, conv, "Pay 5.", "pay")
			line := amountAssetsRe.FindString(seen)
			if (tc.want == "") != (line == "") || !strings.HasSuffix(line, tc.want) {
				t.Fatalf("amount_assets line = %q, want %q in:\n%s", line, tc.want, seen)
			}
		})
	}
}

// A preferences recall names a saved address by the [ADDR_N] the user typed in this chat, and
// leaves out an address the chat has not seen, so it mints no external handle.
func TestRecallPreferencesUsesTheChatsAddressHandle(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, true, "")
	h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{}}
	typed, unseen := (core.Address{0xab, 0x21}).Checksum(), (core.Address{0xab, 0x22}).Checksum()
	if _, err := h.api.SetPreferences(ctx, SetPreferencesRequest{AddressAssets: map[string]string{typed: "LINK", unseen: "USDC"}}); err != nil {
		t.Fatal(err)
	}
	var handle string
	var res recallResult
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			handle = recipientHandleRe.FindString(lastUserText(req))
			return memoryCall(memoryRecallTool, `{"kind":"preferences"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			if err := json.Unmarshal(lastToolResult(t, req).Data, &res); err != nil {
				t.Fatal(err)
			}
			return model.Outcome{Text: "OK"}, nil
		},
	}}
	sendAndWait(t, h, newConversation(t, h), "What do I pay "+typed+" in?", "recall")
	if handle == "" {
		t.Fatal("the typed address got no [ADDR_N]")
	}
	if len(res.Items) != 1 || res.Items[0].To != handle || res.Items[0].Value != "LINK" {
		t.Fatalf("recall items = %+v, want one item to %s in LINK", res.Items, handle)
	}
	if !strings.Contains(res.Note, "1 address(es) not named in this chat") {
		t.Fatalf("recall note = %q", res.Note)
	}
	if raw, _ := json.Marshal(res); strings.Contains(string(raw), "EXT_ADDR") || strings.Contains(strings.ToLower(string(raw)), strings.ToLower(unseen[2:])) {
		t.Fatalf("recall leaks the unseen address or an external handle: %s", raw)
	}
}
