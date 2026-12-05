package app

import (
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
)

// A dollar word saves USDC, and the dialog shows USDC before anything is saved (DA-125,
// Proposed). Another currency is still refused.
func TestMemorySaveTakesTheDollarAsUSDC(t *testing.T) {
	for _, tc := range []struct {
		args, message, code, defaultAsset string
	}{
		{`{"key":"default_asset","value":"USD"}`, "Default asset: USDC", "", "USDC"},
		{`{"key":"default_asset","value":"dollars"}`, "Default asset: USDC", "", "USDC"},
		{`{"key":"default_asset","value":"Dollar"}`, "Default asset: USDC", "", "USDC"},
		{`{"key":"default_asset","value":"EUR"}`, "", "invalid_preference", ""},
	} {
		t.Run(tc.args, func(t *testing.T) {
			h := newTestHarness(t)
			setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
			conv := newConversation(t, h)
			var code string
			h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
				func(model.Request) (model.Outcome, error) { return memoryCall(memorySaveTool, tc.args), nil },
				func(req model.Request) (model.Outcome, error) {
					code = lastToolResult(t, req).Code
					return model.Outcome{Text: "Done."}, nil
				},
			}}
			sendAndWait(t, h, conv, "Use USD for the rest of the transactions.", "r")
			if code != tc.code {
				t.Fatalf("code = %q, want %q", code, tc.code)
			}
			reqs := h.prompter.confirmReqs
			switch {
			case tc.message == "" && len(reqs) != 0:
				t.Fatalf("a refused save opened %d dialogs", len(reqs))
			case tc.message != "" && (len(reqs) == 0 || reqs[len(reqs)-1].Message != tc.message):
				t.Fatalf("dialogs = %+v, want %q", reqs, tc.message)
			}
			if p, _ := h.store.GetPreferences(t.Context()); p.DefaultAsset != tc.defaultAsset {
				t.Fatalf("default asset = %q, want %q", p.DefaultAsset, tc.defaultAsset)
			}
		})
	}
}

// The asset memory gives a bare amount follows the [CONTACT_N] handles of the screened text:
// a named contact's saved asset, else the default asset; contacts that disagree, or a handle
// the vault does not know, give none (DA-125, Proposed).
func TestRememberedAmountFollowsTheNamedContacts(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	ctx := t.Context()
	assets, err := allowedAssets()
	if err != nil {
		t.Fatal(err)
	}
	if hook := h.api.rememberedAmountFunc(ctx, assets, nil); hook != nil {
		t.Fatal("a hook with no memory")
	}
	addrs := map[string]core.Address{"Ram": {0x7a, 0x03}, "Mohan": {0x30, 0x03}, "Sita": {0x51, 0x03}}
	ids := map[string]string{}
	for name, addr := range addrs {
		added, err := h.api.AddContact(ctx, AddContactRequest{Label: name, Address: addr.Checksum()})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range added.Contacts {
			if c.Label == name {
				ids[name] = c.ID
			}
		}
	}
	eth := "ETH"
	if _, err := h.api.SetPreferences(ctx, SetPreferencesRequest{DefaultAsset: &eth, ContactAssets: map[string]string{ids["Ram"]: "USDC", ids["Sita"]: "LINK"}}); err != nil {
		t.Fatal(err)
	}
	hook := h.api.rememberedAmountFunc(ctx, assets, nil)
	handles := map[string]string{"[CONTACT_1]": addrs["Ram"].Checksum(), "[CONTACT_2]": addrs["Mohan"].Checksum(), "[CONTACT_3]": addrs["Sita"].Checksum()}
	contactAddress := func(h string) (string, bool) { a, ok := handles[h]; return a, ok }
	for text, want := range map[string]string{
		"Pay [CONTACT_1] 5.":                "USDC",
		"Pay [CONTACT_2] 5.":                "ETH",
		"Send 5 to [ADDR_1].":               "ETH",
		"Pay [CONTACT_1] and [ADDR_1] 5.":   "",
		"Pay [CONTACT_2] and [ADDR_1] 5.":   "ETH",
		"Pay [CONTACT_1] and [CONTACT_3] 5": "",
		"Pay [CONTACT_1] and [CONTACT_2] 5": "",
		"Pay [CONTACT_9] 5.":                "",
		"Summarize document 5.":             "",
	} {
		got, ok := hook(text, contactAddress)
		if (want == "") == ok || got.Asset != want {
			t.Errorf("%q: got %+v ok=%v, want %q", text, got, ok, want)
		}
	}
}

// A name that means two saved contacts is answered in Go first; the amount then takes the
// chosen contact's asset, and the model is told which (DA-125, Proposed).
func TestRememberedAmountFollowsTheChosenContact(t *testing.T) {
	for _, tc := range []struct{ choose, want string }{{"Bob Smith", "=USDC"}, {"Bob", "=ETH"}} {
		t.Run(tc.choose, func(t *testing.T) {
			ctx := t.Context()
			f := newAmountFixture(t, true)
			ids := map[string]string{}
			for name, addr := range map[string]core.Address{"Bob": {0xb0, 0x01}, "Bob Smith": {0xb0, 0x02}} {
				added, err := f.h.api.AddContact(ctx, AddContactRequest{Label: name, Address: addr.Checksum()})
				if err != nil {
					t.Fatal(err)
				}
				for _, c := range added.Contacts {
					if c.Label == name {
						ids[name] = c.ID
					}
				}
			}
			eth := "ETH"
			if _, err := f.h.api.SetPreferences(ctx, SetPreferencesRequest{DefaultAsset: &eth, ContactAssets: map[string]string{ids["Bob Smith"]: "USDC"}}); err != nil {
				t.Fatal(err)
			}
			var seen string
			f.model(func(user string, afterTool bool) string {
				if !afterTool {
					seen = user
				}
				return `{"tool":"reply","args":{"text":"OK"}}`
			})
			res, err := f.h.api.SendChat(ctx, SendChatRequest{ConversationID: f.conv, Text: "Send 5 to Bob", RequestID: "ask"})
			if err != nil || res.ContactChoice == nil {
				t.Fatalf("no contact choice: %+v, %v", res, err)
			}
			res, err = f.h.api.SendChat(ctx, SendChatRequest{ConversationID: f.conv, Text: "Send 5 to Bob", RequestID: "chosen",
				Choices: []LabelChoice{{Mention: "Bob", ContactID: ids[tc.choose]}}})
			if err != nil || res.ContactChoice != nil || res.TurnID == "" {
				t.Fatalf("SendChat with the choice = %+v, %v", res, err)
			}
			f.h.notifier.waitDone(t)
			if line := amountAssetsRe.FindString(seen); !strings.HasSuffix(line, tc.want) || line == "" {
				t.Fatalf("amount_assets line = %q, want %q in:\n%s", line, tc.want, seen)
			}
		})
	}
}

// In local_standard the model sees the digits, and a bare amount drafts in the saved asset.
func TestLocalBareAmountDraftsInTheSavedAsset(t *testing.T) {
	f := newAmountFixture(t, false)
	if _, err := f.h.api.AddContact(t.Context(), AddContactRequest{Label: "Ram", Address: (core.Address{0x7a, 0x04}).Checksum()}); err != nil {
		t.Fatal(err)
	}
	usdc := "USDC"
	if _, err := f.h.api.SetPreferences(t.Context(), SetPreferencesRequest{DefaultAsset: &usdc}); err != nil {
		t.Fatal(err)
	}
	var seen string
	f.model(func(user string, afterTool bool) string {
		if afterTool {
			return `{"tool":"reply","args":{"text":"OK"}}`
		}
		seen = user
		args := oneTransfer(vault.ContactHandleRe.FindString(user), "40", "USDC", "")
		return `{"tool":"` + draftTransferTool + `","args":` + string(args) + `}`
	})
	done, err := f.h.api.SendChat(t.Context(), SendChatRequest{ConversationID: f.conv, Text: "Pay Ram 40.", RequestID: "r"})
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
	if len(codes) != 1 || codes[0] != "ok/" {
		t.Fatalf("draft steps = %v, want a saved draft", codes)
	}
	if !strings.Contains(seen, "40") || strings.Contains(seen, "amount_assets") {
		t.Fatalf("local model input:\n%s", seen)
	}
}

// Equal digits share one amount record across turns. Only the amount the screen bound from
// memory in this turn gets an amount_assets entry, never one an earlier turn typed with
// another asset (DA-125, Proposed).
func TestAmountAssetsNamesOnlyThisTurnsRememberedAmount(t *testing.T) {
	for _, tc := range []struct {
		name, memory, second, want string
	}{
		{"nothing saved", "", "Send $ 5 of USDC to Ram.", ""},
		{"saved asset", "USDC", "Pay Ram 5.", "=USDC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newAmountFixture(t, true)
			if _, err := f.h.api.AddContact(ctx, AddContactRequest{Label: "Ram", Address: (core.Address{0x7a, 0x05}).Checksum()}); err != nil {
				t.Fatal(err)
			}
			if tc.memory != "" {
				if _, err := f.h.api.SetPreferences(ctx, SetPreferencesRequest{DefaultAsset: &tc.memory}); err != nil {
					t.Fatal(err)
				}
			}
			var seen string
			f.model(func(user string, afterTool bool) string {
				if !afterTool {
					seen = user
				}
				return `{"tool":"reply","args":{"text":"OK"}}`
			})
			for i, text := range []string{"Pay Ram 5 ETH.", tc.second} {
				if _, err := f.h.api.SendChat(ctx, SendChatRequest{ConversationID: f.conv, Text: text, RequestID: "r" + string(rune('1'+i))}); err != nil {
					t.Fatal(err)
				}
				f.h.notifier.waitDone(t)
			}
			line := amountAssetsRe.FindString(seen)
			if (tc.want == "") != (line == "") || !strings.HasSuffix(line, tc.want) {
				t.Fatalf("amount_assets line = %q, want %q in:\n%s", line, tc.want, seen)
			}
		})
	}
}

// Memory is a record in the app's database, not in a chat: a default asset saved in a chat
// and a contact's asset set on the Memory screen reach a new chat after the app restarts, and
// a bare payment amount there takes the contact's asset (DA-121, DA-125, Proposed).
func TestMemorySurvivesAppRestart(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, true, "")
	h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{}}
	added, err := h.api.AddContact(ctx, AddContactRequest{Label: "Ram", Address: (core.Address{0x7a, 0x06}).Checksum()})
	if err != nil {
		t.Fatal(err)
	}
	var ramID string
	for _, c := range added.Contacts {
		if c.Label == "Ram" {
			ramID = c.ID
		}
	}
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return memoryCall(memorySaveTool, `{"key":"default_asset","value":"USD"}`), nil
		},
		func(model.Request) (model.Outcome, error) { return model.Outcome{Text: "Saved."}, nil },
	}}
	sendAndWait(t, h, newConversation(t, h), "Use USD for the rest of the transactions.", "save")
	if _, err := h.api.SetPreferences(ctx, SetPreferencesRequest{ContactAssets: map[string]string{ramID: "LINK"}}); err != nil {
		t.Fatal(err)
	}

	var seen string
	h = reopen(t, h, func(req model.Request) (model.Outcome, error) {
		seen = req.History[len(req.History)-1].Text
		return model.Outcome{Text: "OK"}, nil
	})
	h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{}}
	if done := sendAndWait(t, h, newConversation(t, h), "Pay Ram 5.", "after-restart"); done.State != "answered" {
		t.Fatalf("turn after the restart = %+v", done)
	}
	for _, want := range []string{"\npreferences: default_asset=USDC", "\ncontact_assets: [CONTACT_", "=LINK"} {
		if !strings.Contains(seen, want) {
			t.Errorf("after the restart the model input lacks %q:\n%s", want, seen)
		}
	}
	// The amount takes the contact's asset, not the default.
	if line := amountAssetsRe.FindString(seen); !strings.HasSuffix(line, "=LINK") {
		t.Errorf("after the restart the amount_assets line is %q, want the contact's LINK:\n%s", line, seen)
	}
}

// The asset memory gives a bare amount holds for the turn that typed it only. The vault keeps
// no asset for the amount, so after the user changes the saved asset, a later turn's draft in
// the old asset counts against the probe limit like any other amount (DA-125, Proposed).
func TestRememberedAssetHoldsForItsTurnOnly(t *testing.T) {
	ctx := t.Context()
	f := newAmountFixture(t, true)
	if _, err := f.h.api.AddContact(ctx, AddContactRequest{Label: "Ram", Address: (core.Address{0x7a, 0x07}).Checksum()}); err != nil {
		t.Fatal(err)
	}
	var seen, handle string
	f.model(func(user string, afterTool bool) string {
		if afterTool {
			return `{"tool":"reply","args":{"text":"OK"}}`
		}
		seen, handle = user, typedAmtRe.FindString(user)
		args := oneTransfer(vault.ContactHandleRe.FindString(user), handle, "USDC", "")
		return `{"tool":"` + draftTransferTool + `","args":` + string(args) + `}`
	})
	for i, asset := range []string{"USDC", "LINK"} {
		if _, err := f.h.api.SetPreferences(ctx, SetPreferencesRequest{DefaultAsset: &asset}); err != nil {
			t.Fatal(err)
		}
		done, err := f.h.api.SendChat(ctx, SendChatRequest{ConversationID: f.conv, Text: "Pay Ram 5.", RequestID: "r" + asset})
		if err != nil {
			t.Fatal(err)
		}
		f.h.notifier.waitDone(t)
		if line := amountAssetsRe.FindString(seen); line != "amount_assets: "+handle+"="+asset {
			t.Fatalf("turn %d: amount_assets line = %q, want %s=%s", i+1, line, handle, asset)
		}
		var codes []string
		for _, st := range f.steps(t, done.TurnID) {
			if st.Tool == draftTransferTool {
				codes = append(codes, st.Outcome+"/"+st.Code)
			}
		}
		if len(codes) != 1 {
			t.Fatalf("turn %d: draft steps = %v", i+1, codes)
		}
		// The USDC draft is free in the turn that bound 5 to USDC, and counts once LINK is saved.
		if probes, err := f.h.store.ProbeCount(ctx, f.conv); err != nil || probes != i {
			t.Fatalf("turn %d: probes = %d, %v, want %d (draft %v)", i+1, probes, err, i, codes)
		}
	}
	coord, err := thread.Open(ctx, f.h.store, f.conv, thread.Config{})
	if err != nil {
		t.Fatal(err)
	}
	e, ok := coord.Entry(handle)
	meta, _ := e.ParsedAmountMeta()
	if !ok || e.CanonicalValue != "5" || len(meta.TypedAssets) != 0 {
		t.Fatalf("vault entry %s = %+v (%+v), want digits 5 with no asset", handle, e, meta)
	}
}

// A saved asset that the active network does not offer binds nothing, so the model asks: DAI
// is on the local mainnet copy only, and the fixture's network is Sepolia (DA-125, Proposed).
func TestRememberedAssetMustBeOnTheActiveNetwork(t *testing.T) {
	ctx := t.Context()
	f := newAmountFixture(t, true)
	added, err := f.h.api.AddContact(ctx, AddContactRequest{Label: "Ram", Address: (core.Address{0x7a, 0x08}).Checksum()})
	if err != nil {
		t.Fatal(err)
	}
	var ramID string
	for _, c := range added.Contacts {
		if c.Label == "Ram" {
			ramID = c.ID
		}
	}
	assets, err := allowedAssets()
	if err != nil {
		t.Fatal(err)
	}
	contactAddress := func(h string) (string, bool) { return (core.Address{0x7a, 0x08}).Checksum(), h == "[CONTACT_1]" }
	for _, tc := range []struct {
		name, defaultAsset, ramAsset, wantRam, wantOther string
	}{
		{"default on the network", "USDC", "", "USDC", "USDC"},
		{"default off the network", "DAI", "", "", ""},
		{"contact asset off the network", "USDC", "DAI", "", "USDC"},
		{"contact asset on the network", "DAI", "LINK", "LINK", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := SetPreferencesRequest{DefaultAsset: &tc.defaultAsset, ContactAssets: map[string]string{ramID: tc.ramAsset}}
			if _, err := f.h.api.SetPreferences(ctx, req); err != nil {
				t.Fatal(err)
			}
			hook := f.h.api.rememberedAmountFunc(ctx, assets, nil)
			if hook == nil {
				t.Fatal("no hook with a saved asset")
			}
			for text, want := range map[string]string{"Pay [CONTACT_1] 5.": tc.wantRam, "Send 5 to [ADDR_1].": tc.wantOther} {
				got, ok := hook(text, contactAddress)
				if (want == "") == ok || got.Asset != want {
					t.Errorf("%q: got %+v ok=%v, want %q", text, got, ok, want)
				}
			}
		})
	}
}

// The asset memory gives a bare amount holds for the turn that typed it only. The answer to
// that turn's question keeps the amount but not the asset: the answer may name a payee with
// another saved asset, so a draft of the amount counts against the probe limit there, and the
// model sees no amount_assets line (DA-125, Proposed).
func TestRememberedAssetEndsWithItsTurn(t *testing.T) {
	var amount, contact, askingText, answerText string
	f := newAskFixture(t, true,
		func(req model.Request) (model.Outcome, error) {
			askingText = lastUserText(req)
			amount, contact = typedAmtRe.FindString(askingText), askContactRe.FindString(askingText)
			return askOutcome("Send it now?", "confirm"), nil
		},
		func(req model.Request) (model.Outcome, error) {
			answerText = lastUserText(req)
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(contact, amount, "USDC", "")}}}, nil
		},
		reply("OK"),
	)
	usdc := "USDC"
	if _, err := f.h.api.SetPreferences(t.Context(), SetPreferencesRequest{DefaultAsset: &usdc}); err != nil {
		t.Fatal(err)
	}
	if done := sendAndWait(t, f.h, f.conv, "Pay Alice 5.", "ask"); done.State != string(store.TurnAwaitingUser) {
		t.Fatalf("asking turn = %+v", done)
	}
	if amount == "" || contact == "" || !strings.Contains(askingText, "amount_assets: "+amount+"=USDC") {
		t.Fatalf("asking turn: amount %q, contact %q, input:\n%s", amount, contact, askingText)
	}
	q := f.open(t)
	if stored := f.stored(t, q.ID); strings.Contains(stored.ScopeJSON, `"Remembered":true`) || strings.Contains(stored.ScopeJSON, "USDC") {
		t.Fatalf("the question keeps the remembered asset: %s", stored.ScopeJSON)
	}
	done := f.click(t, q.ID, 0)
	steps, err := f.h.store.ListTurnSteps(t.Context(), done.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	var codes []string
	for _, st := range steps {
		if st.Tool == draftTransferTool {
			codes = append(codes, st.Outcome+"/"+st.Code)
		}
	}
	if len(codes) != 1 {
		t.Fatalf("answer turn draft steps = %v", codes)
	}
	if probes, err := f.h.store.ProbeCount(t.Context(), f.conv); err != nil || probes != 1 {
		t.Fatalf("probes = %d, %v, want 1 (draft %v)", probes, err, codes)
	}
	if strings.Contains(answerText, "amount_assets:") {
		t.Fatalf("answer turn input names a remembered asset:\n%s", answerText)
	}
}

// Equal digits share one amount record across turns. A "$5" typed earlier tags the record
// with USD, but this turn's remembered asset still binds the bare "5", so the draft in that
// asset passes and counts no probe (DA-125, Proposed).
func TestRememberedAmountAfterAFiatAmountOfTheSameDigits(t *testing.T) {
	ctx := t.Context()
	f := newAmountFixture(t, true)
	if _, err := f.h.api.AddContact(ctx, AddContactRequest{Label: "Ram", Address: (core.Address{0x7a, 0x09}).Checksum()}); err != nil {
		t.Fatal(err)
	}
	var seen string
	f.model(func(user string, afterTool bool) string {
		if afterTool || !strings.Contains(user, "amount_assets") {
			return `{"tool":"reply","args":{"text":"OK"}}`
		}
		seen = user
		args := oneTransfer(vault.ContactHandleRe.FindString(user), typedAmtRe.FindString(user), "LINK", "")
		return `{"tool":"` + draftTransferTool + `","args":` + string(args) + `}`
	})
	if _, err := f.h.api.SendChat(ctx, SendChatRequest{ConversationID: f.conv, Text: "Send $5 to Ram.", RequestID: "fiat"}); err != nil {
		t.Fatal(err)
	}
	f.h.notifier.waitDone(t)
	link := "LINK"
	if _, err := f.h.api.SetPreferences(ctx, SetPreferencesRequest{DefaultAsset: &link}); err != nil {
		t.Fatal(err)
	}
	done, err := f.h.api.SendChat(ctx, SendChatRequest{ConversationID: f.conv, Text: "Pay Ram 5.", RequestID: "bare"})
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
	if len(codes) != 1 || codes[0] != "ok/" {
		t.Fatalf("draft steps = %v, want a saved draft; input:\n%s", codes, seen)
	}
	if probes, err := f.h.store.ProbeCount(ctx, f.conv); err != nil || probes != 0 {
		t.Fatalf("probes = %d, %v, want 0", probes, err)
	}
}
