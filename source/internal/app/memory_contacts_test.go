package app

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// userMessage is the text of the newest user message of a request: the screened text and its
// [Environment] block.
func userMessage(req model.Request) string { return req.History[len(req.History)-1].Text }

// A contact's payment asset is saved only after the native dialog, which names the contact
// as the user saved it, and a later turn that names the contact sees it in its
// [Environment] block. A handle that is not a saved contact of the chat and an asset outside
// the list are refused.
func TestContactAssetIsSavedAfterTheDialogAndShownWhenTheContactIsNamed(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	ram := core.Address{0x7a, 0x01}
	if _, err := h.api.AddContact(t.Context(), AddContactRequest{Label: "Ram", Address: ram.Checksum()}); err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)
	var handle string
	var refusedHandle, refusedAsset, saved turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			handle = vault.ContactHandleRe.FindString(userMessage(req))
			if handle == "" {
				t.Fatalf("the user text names no contact handle: %q", userMessage(req))
			}
			return memoryCall(memorySaveTool, `{"key":"contact_asset","contact":"[CONTACT_9]","value":"USDC"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			refusedHandle = lastToolResult(t, req)
			return memoryCall(memorySaveTool, `{"key":"contact_asset","contact":"`+handle+`","value":"DOGE"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			refusedAsset = lastToolResult(t, req)
			return memoryCall(memorySaveTool, `{"key":"contact_asset","contact":"`+handle+`","value":"usdc"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			saved = lastToolResult(t, req)
			return model.Outcome{Text: "Saved."}, nil
		},
	}}
	if done := sendAndWait(t, h, conv, "From now on, pay Ram in USDC.", "save"); done.State != "answered" {
		t.Fatalf("save turn = %+v", done)
	}
	if refusedHandle.Code != "contact_not_saved" || refusedAsset.Code != "invalid_preference" {
		t.Fatalf("refusals = %+v, %+v", refusedHandle, refusedAsset)
	}
	if saved.Status != turn.StatusOK || !strings.Contains(string(saved.Data), `"key":"contact_asset","contact":"`+handle+`","value":"USDC"`) {
		t.Fatalf("save = %+v %s", saved, saved.Data)
	}
	// The contact's own save dialog came first; the memory save asked once.
	var saves []ConfirmRequest
	for _, r := range h.prompter.confirmReqs {
		if r.Title == "Save to memory?" {
			saves = append(saves, r)
		}
	}
	if len(saves) != 1 || saves[0].Message != "Pay Ram in USDC" || !strings.Contains(saves[0].Detail, ram.Checksum()) {
		t.Fatalf("memory dialogs = %+v", saves)
	}
	assets, err := h.store.ContactAssets(t.Context())
	if err != nil || len(assets) != 1 {
		t.Fatalf("contact assets = %+v, %v", assets, err)
	}
	for _, a := range assets {
		if a.Asset != "USDC" || a.Source != store.PrefSourceChat {
			t.Fatalf("contact asset = %+v", a)
		}
	}

	// A later chat that names Ram sees the asset next to Ram's handle; one that does not
	// name Ram sees no contact_assets line.
	other := newConversation(t, h)
	var named, unnamed string
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			named = userMessage(req)
			return model.Outcome{Text: "Ready."}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			unnamed = userMessage(req)
			return model.Outcome{Text: "Hello."}, nil
		},
	}}
	sendAndWait(t, h, other, "Pay Ram 5.", "pay")
	sendAndWait(t, h, other, "Hello there.", "hello")
	h2 := vault.ContactHandleRe.FindString(named)
	if h2 == "" || !strings.Contains(named, "\ncontact_assets: "+h2+"=USDC") || strings.Contains(named, ram.Checksum()) || strings.Contains(named, "Ram (") {
		t.Fatalf("environment of a turn that names Ram: %q", named)
	}
	if strings.Contains(unnamed, "contact_assets") {
		t.Fatalf("environment of a turn that names no contact: %q", unnamed)
	}

	// The Memory screen shows and clears it.
	mem, err := h.api.GetMemory(t.Context(), GetMemoryRequest{})
	if err != nil || len(mem.Contacts) != 1 || mem.ContactAssets[mem.Contacts[0].ID] != "USDC" {
		t.Fatalf("memory = %+v, %v", mem, err)
	}
	if _, err := h.api.SetPreferences(t.Context(), SetPreferencesRequest{ContactAssets: map[string]string{"no-such-contact": "ETH"}}); err == nil {
		t.Fatal("an unknown contact was accepted")
	}
	mem, err = h.api.SetPreferences(t.Context(), SetPreferencesRequest{ContactAssets: map[string]string{mem.Contacts[0].ID: ""}})
	if err != nil || len(mem.ContactAssets) != 0 {
		t.Fatalf("after clearing = %+v, %v", mem.ContactAssets, err)
	}
}

// A history recall names, for each recipient it returns, the assets the recall read it was
// paid in, newest first, and tells the model to ask when there are several and the contact
// has no saved asset. A contacts recall gives each contact's saved asset and role.
func TestHistoryRecallNamesTheAssetsOfEachRecipient(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	wallet := core.Address{0x5e, 0x11}
	setBridgeWallet(t, h, wallet, core.Sepolia)
	electrician, landlord := core.Address{0xe1, 0x01}, core.Address{0x1a, 0x01}
	for label, addr := range map[string]core.Address{"Electrician": electrician, "Landlord": landlord} {
		if _, err := h.api.AddContact(t.Context(), AddContactRequest{Label: label, Address: addr.Checksum()}); err != nil {
			t.Fatal(err)
		}
	}
	now := h.api.clock()
	seedPaidPayment(t, h, "pay-e-eth", core.Sepolia, wallet, electrician, "ETH", 1e16, 18, now.Add(-5*24*time.Hour))
	seedPaidPayment(t, h, "pay-e-usdc", core.Sepolia, wallet, electrician, "USDC", 25_000_000, 6, now.Add(-2*24*time.Hour))
	seedPaidPayment(t, h, "pay-l-usdc", core.Sepolia, wallet, landlord, "USDC", 500_000_000, 6, now.Add(-3*24*time.Hour))

	recall := func(conv, text, args string) (turn.Result, string) {
		t.Helper()
		var got turn.Result
		var handle string
		h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
			func(req model.Request) (model.Outcome, error) {
				handle = vault.ContactHandleRe.FindString(userMessage(req))
				return memoryCall(memoryRecallTool, strings.ReplaceAll(args, "HANDLE", handle)), nil
			},
			func(req model.Request) (model.Outcome, error) {
				got = lastToolResult(t, req)
				return model.Outcome{Text: "Done."}, nil
			},
		}}
		if done := sendAndWait(t, h, conv, text, "recall-"+text); done.State != "answered" {
			t.Fatalf("recall turn = %+v", done)
		}
		return got, handle
	}
	var res recallResult
	got, handle := recall(newConversation(t, h), "Pay the Electrician as last time.", `{"kind":"history","about":"HANDLE"}`)
	if err := json.Unmarshal(got.Data, &res); err != nil || handle == "" {
		t.Fatalf("history recall = %+v, %v", got, err)
	}
	if len(res.Items) != 2 || len(res.Recipients) != 1 || res.Recipients[0].To != handle || res.Recipients[0].Payments != 2 ||
		strings.Join(res.Recipients[0].Assets, ",") != "USDC,ETH" || res.Recipients[0].PreferredAsset != "" ||
		!strings.Contains(res.Note, handle+" was paid in more than one asset") {
		t.Fatalf("history recall = %s", got.Data)
	}

	// With a saved asset the recall names it and does not tell the model to ask.
	mem, err := h.api.GetMemory(t.Context(), GetMemoryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range mem.Contacts {
		if c.Label == "Electrician" {
			if _, err := h.api.SetPreferences(t.Context(), SetPreferencesRequest{ContactAssets: map[string]string{c.ID: "usdc"}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	got, _ = recall(newConversation(t, h), "Pay the Electrician as last time.", `{"kind":"history","about":"HANDLE"}`)
	res = recallResult{}
	if err := json.Unmarshal(got.Data, &res); err != nil || len(res.Recipients) != 1 || res.Recipients[0].PreferredAsset != "USDC" || strings.Contains(res.Note, "more than one asset") {
		t.Fatalf("history recall with a saved asset = %s", got.Data)
	}

	// A contacts recall lists both contacts, most paid first, with the saved asset and the
	// role a label such as Landlord gives; it names no label or address.
	got, _ = recall(newConversation(t, h), "Who do I pay?", `{"kind":"contacts"}`)
	res = recallResult{}
	if err := json.Unmarshal(got.Data, &res); err != nil || len(res.Items) != 2 {
		t.Fatalf("contacts recall = %s, %v", got.Data, err)
	}
	if res.Items[0].Payments != 2 || res.Items[0].PreferredAsset != "USDC" || res.Items[1].Role != "landlord" || res.Items[1].PreferredAsset != "" {
		t.Fatalf("contacts recall = %s", got.Data)
	}
	if body := string(got.Data); strings.Contains(body, "Electrician") || strings.Contains(body, "Landlord") || strings.Contains(strings.ToLower(body), "e101") {
		t.Fatalf("contacts recall names a label or address: %s", body)
	}
}

// With a hosted model, Go decides the amount (spec 7.2 rule 3). A bare number takes the
// payment asset the user saved to memory when it stands alone (DA-125, Proposed), so it is
// masked to [AMT_N] and passes. Two numbers, or no saved asset, leave it untyped, and the
// model asks "40 USDC?". An amount typed with its asset passes as before.
func TestHostedBareAmountTakesTheSavedAsset(t *testing.T) {
	for _, tc := range []struct {
		name, text, amount, asset, contactAsset, defaultAsset string
		refused                                               bool
		// line is the amount_assets entry the model must see, as "=USDC", or "".
		line string
	}{
		{"contact asset", "Pay Ram 40.", "[AMT]", "USDC", "USDC", "", false, "=USDC"},
		{"default asset", "Pay Ram 40.", "[AMT]", "USDC", "", "USDC", false, "=USDC"},
		{"contact asset over default", "Send 40 to Ram.", "[AMT]", "LINK", "LINK", "USDC", false, "=LINK"},
		{"currency named elsewhere", "Pay Ram Rs. 40.", "40", "USDC", "", "USDC", true, ""},
		{"tickets count", "Pay Ram for the 3 tickets, 40 each.", "3", "USDC", "USDC", "", true, ""},
		{"tickets price", "Pay Ram for the 3 tickets, 40 each.", "40", "USDC", "USDC", "", true, ""},
		{"no memory", "Pay Ram 40.", "40", "USDC", "", "", true, ""},
		{"typed with asset", "Pay Ram 40 USDC.", "[AMT]", "USDC", "USDC", "", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAmountFixture(t, true)
			ram := core.Address{0x7a, 0x02}
			added, err := f.h.api.AddContact(t.Context(), AddContactRequest{Label: "Ram", Address: ram.Checksum()})
			if err != nil {
				t.Fatal(err)
			}
			req := SetPreferencesRequest{}
			if tc.contactAsset != "" {
				req.ContactAssets = map[string]string{added.Contacts[0].ID: tc.contactAsset}
			}
			if tc.defaultAsset != "" {
				req.DefaultAsset = &tc.defaultAsset
			}
			if _, err := f.h.api.SetPreferences(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			var seen string
			f.model(func(user string, afterTool bool) string {
				if afterTool {
					return `{"tool":"reply","args":{"text":"OK"}}`
				}
				seen = user
				amount := tc.amount
				if amount == "[AMT]" {
					amount = amountHandleRe.FindString(user)
				}
				args := oneTransfer(vault.ContactHandleRe.FindString(user), amount, tc.asset, "")
				return `{"tool":"` + draftTransferTool + `","args":` + string(args) + `}`
			})
			done, err := f.h.api.SendChat(t.Context(), SendChatRequest{ConversationID: f.conv, Text: tc.text, RequestID: "r"})
			if err != nil {
				t.Fatal(err)
			}
			f.h.notifier.waitDone(t)
			var codes []string
			for _, st := range f.steps(t, done.TurnID) {
				if st.Tool == draftTransferTool {
					codes = append(codes, st.Outcome+"/"+st.Code)
				}
			}
			refused := strings.Contains(strings.Join(codes, ","), "amount_not_typed")
			if len(codes) == 0 || refused != tc.refused {
				t.Fatalf("draft steps = %v, want refused %v", codes, tc.refused)
			}
			// An accepted amount reaches the draft: it is saved for review.
			if !tc.refused && codes[0] != "ok/" {
				t.Fatalf("draft steps = %v, want a saved draft", codes)
			}
			// The model is told the asset of an amount typed without one, and only then.
			line := amountAssetsRe.FindString(seen)
			if (tc.line == "") != (line == "") || (tc.line != "" && !strings.HasSuffix(line, tc.line)) {
				t.Fatalf("amount_assets line = %q, want %q in:\n%s", line, tc.line, seen)
			}
		})
	}
}

var amountHandleRe = regexp.MustCompile(`\[AMT_[1-9][0-9]*\]`)

var amountAssetsRe = regexp.MustCompile(`amount_assets: \[AMT_[1-9][0-9]*\]=[A-Z]+`)

// Screenshot 1 regression: when a raw address enters a chat before being saved as a contact
// (vaulted as [ADDR_N]), and is then saved as a contact in the same chat, memory_save(key="contact_asset")
// must accept [ADDR_N] for that saved contact, refuse unsaved [ADDR_N] without leaking placeholder
// "[CONTACT_N]" strings into error text, and surface contact_assets on later turns using [ADDR_N].
func TestContactAssetAcceptsPastedAddressOfSavedContact(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	bob := core.Address{0xfd, 0xa2, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10, 0x62, 0x06}
	unsaved := core.Address{0x99, 0x88, 0x77, 0x66, 0x55, 0x44, 0x33, 0x22, 0x11, 0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x12, 0x34, 0x56, 0x78}
	conv := newConversation(t, h)

	// Turn 1: address enters the conversation before being saved as a contact -> vaults as [ADDR_1].
	var addrHandle string
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			addrHandle = regexp.MustCompile(`\[ADDR_[1-9][0-9]*\]`).FindString(userMessage(req))
			return model.Outcome{Text: "Noted."}, nil
		},
	}}
	if done := sendAndWait(t, h, conv, "check "+bob.Checksum(), "seed-addr"); done.State != "answered" {
		t.Fatalf("seed turn = %+v", done)
	}
	if addrHandle == "" {
		t.Fatal("initial pasted address did not vault as [ADDR_N]")
	}

	// User saves Bob (sister) for that address while the conversation stays open.
	if _, err := h.api.AddContact(t.Context(), AddContactRequest{Label: "Bob (sister)", Address: bob.Checksum()}); err != nil {
		t.Fatal(err)
	}

	// Turn 2: model calls memory_save(contact_asset) using the [ADDR_N] handle from Turn 1
	// (which resolves to Bob's saved contact address); memory_save must accept it.
	var saved turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			return memoryCall(memorySaveTool, `{"key":"contact_asset","contact":"`+addrHandle+`","value":"USDC"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			saved = lastToolResult(t, req)
			return model.Outcome{Text: "Saved USDC for " + addrHandle + "."}, nil
		},
	}}
	if done := sendAndWait(t, h, conv, "always pay "+bob.Checksum()+" in USDC", "save-addr"); done.State != "answered" {
		t.Fatalf("save turn = %+v", done)
	}
	if saved.Status != turn.StatusOK || !strings.Contains(string(saved.Data), `"key":"contact_asset","contact":"`+addrHandle+`","value":"USDC"`) {
		t.Fatalf("save via [ADDR_N] = %+v %s", saved, saved.Data)
	}
	var saves []ConfirmRequest
	for _, r := range h.prompter.confirmReqs {
		if r.Title == "Save to memory?" {
			saves = append(saves, r)
		}
	}
	if len(saves) != 1 || saves[0].Message != "Pay Bob (sister) in USDC" || !strings.Contains(saves[0].Detail, bob.Checksum()) {
		t.Fatalf("memory dialog = %+v", saves)
	}

	// Turn 3 in the same chat: pasting Bob's address surfaces contact_assets in [Environment].
	var envSeen string
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			envSeen = userMessage(req)
			return model.Outcome{Text: "Ready."}, nil
		},
	}}
	sendAndWait(t, h, conv, "Pay "+bob.Checksum()+" 5.", "pay-addr")
	if !strings.Contains(envSeen, "\ncontact_assets: ") || !strings.Contains(envSeen, "=USDC") {
		t.Fatalf("environment for saved contact = %q", envSeen)
	}

	// Under DA-132, an unsaved pasted address saves its payment asset in memory_address_assets
	// after confirmation, while an unknown handle is refused with contact_not_saved (without
	// literal "[CONTACT_N]" in the error text).
	conv2 := newConversation(t, h)
	var hnd string
	var unsavedOK, unknownErr turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			hnd = regexp.MustCompile(`\[ADDR_[1-9][0-9]*\]`).FindString(userMessage(req))
			return memoryCall(memorySaveTool, `{"key":"contact_asset","contact":"[ADDR_9]","value":"USDC"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			unknownErr = lastToolResult(t, req)
			return memoryCall(memorySaveTool, `{"key":"contact_asset","contact":"`+hnd+`","value":"USDC"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			unsavedOK = lastToolResult(t, req)
			return model.Outcome{Text: "Saved USDC for that address."}, nil
		},
	}}
	if done := sendAndWait(t, h, conv2, "always pay "+unsaved.Checksum()+" in USDC", "save-unsaved"); done.State != "answered" {
		t.Fatalf("unsaved turn = %+v", done)
	}
	if unknownErr.Code != "contact_not_saved" || strings.Contains(string(unknownErr.Data), "[CONTACT_N]") {
		t.Fatalf("unknown contact error = %+v %s", unknownErr, unknownErr.Data)
	}
	if unsavedOK.Status != turn.StatusOK {
		t.Fatalf("unsaved pasted address save = %+v %s, want ok (address asset)", unsavedOK, unsavedOK.Data)
	}
	if byAddr, err := h.store.AddressAssets(t.Context()); err != nil || byAddr[strings.ToLower(unsaved.Checksum())].Asset != "USDC" {
		t.Fatalf("address assets = %+v, %v", byAddr, err)
	}
}
