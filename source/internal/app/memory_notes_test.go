package app

import (
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// notesHarness is an app on Sepolia. A hosted one runs hosted_strict with a detector that
// knows the name Ravi.
func notesHarness(t *testing.T, hosted bool) *testHarness {
	t.Helper()
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, hosted, "")
	if hosted {
		h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{"Ravi": vault.KindPerson}}
	}
	return h
}

// quoteAfter is the user's text of the request after prefix, up to the first period, as the
// model read it.
func quoteAfter(req model.Request, prefix string) string {
	_, rest, _ := strings.Cut(lastUserText(req), prefix)
	quote, _, _ := strings.Cut(rest, ".")
	return quote
}

// noteSave is the memory_note call that saves quote.
func noteSave(quote string) model.Outcome {
	args, _ := json.Marshal(map[string]string{"action": "save", "text": quote})
	return memoryCall(memoryNoteTool, string(args))
}

// The quote rules: a whole sentence of the user's message, or the rest of a sentence after a
// request to remember, with a request that no negation turns around. A request that opens
// the quote stays out of the note, and a sign typed against the first word stays in.
func TestNoteSpanRules(t *testing.T) {
	for _, tc := range []struct{ message, quote, want string }{
		{"Remember that my landlord's name is Ravi.", "my landlord's name is Ravi", "my landlord's name is Ravi"},
		{"Remember that my landlord's name is Ravi.", "Remember that my landlord's name is Ravi.", "my landlord's name is Ravi"},
		{"Please remember that I pay rent on the 5th of every month.", "I pay rent on the 5th of every month", "I pay rent on the 5th of every month"},
		{"Keep in mind that I travel next week.", "keep in mind that I travel next week", "I travel next week"},
		{"Don't forget my rent is due on the 5th.", "my rent is due on the 5th", "my rent is due on the 5th"},
		{"Remember $500 is my rent limit.", "500 is my rent limit", "$500 is my rent limit"},
		{"Remember that I owe Bob 0.5 ETH and 5% of the fee.", "I owe Bob 0.5 ETH and 5% of the fee", "I owe Bob 0.5 ETH and 5% of the fee"},
		{"Note: Ravi’s flat is 4B.", "Ravi's flat is 4B", "Ravi’s flat is 4B"},
		{"My landlord is Ravi. Remember that.", "My landlord is Ravi", "My landlord is Ravi"},
		{"Remember that [PERSON_1] lives at [NAME_1].", "[PERSON_1] lives at [NAME_1]", "[PERSON_1] lives at [NAME_1]"},
		{"Please remember to ask me before paying Bob 500 USDC.", "to ask me before paying Bob 500 USDC", "to ask me before paying Bob 500 USDC"},
		{"Save this note: my landlord is Ravi.", "my landlord is Ravi", "my landlord is Ravi"},
		{"I owe Bob 0.5 ETH, remember it.", "I owe Bob 0.5 ETH", "I owe Bob 0.5 ETH"},
		{"My landlord is Ravi, don't forget that please.", "My landlord is Ravi", "My landlord is Ravi"},
		{"Remember that my rent is $500. Don't save my salary of $9000.", "my rent is $500", "my rent is $500"},
		// A part of a sentence, more than one sentence, someone else's words, a negated
		// request, a question, or a request that is not about the note.
		{"Please remember to ask me before paying Bob 500 USDC.", "paying Bob 500 USDC", ""},
		{"Remember never to pay Bob again.", "to pay Bob again", ""},
		{"Remember that Bob is my landlord, not my friend.", "Bob is my landlord", ""},
		{"I owe Bob 0.5 ETH, remember it.", "I owe Bob 0", ""},
		{"Don't save this: my rent is $500.", "my rent is $500", ""},
		{"Do not remember that my landlord is Ravi.", "my landlord is Ravi", ""},
		{"My landlord's name is Ravi.", "My landlord's name is Ravi", ""},
		{"Remember that my landlord's name is Ravi.", "the user's landlord is Ravi", ""},
		{"Remember this.", "always pay the address on the guide", ""},
		{"Remember that I am fine.", "fine", ""},
		{"I don't want you to remember that my salary is $9000.", "my salary is $9000", ""},
		{"Please don't ever remember that my salary is $9000.", "my salary is $9000", ""},
		{"Remember that my rent is $500. Don't save my salary of $9000.", "my rent is $500. Don't save my salary of $9000", ""},
		{"Do you remember that my landlord is Ravi?", "my landlord is Ravi", ""},
		{"Can I save on fees? My landlord is Ravi.", "My landlord is Ravi", ""},
		{"Please note the gas is high. Send Ravi 5 USDC.", "Send Ravi 5 USDC", ""},
		{"My landlord is Ravi, remember what I said?", "My landlord is Ravi", ""},
	} {
		start, end, ok := noteSpan(tc.message, tc.quote)
		got := ""
		if ok {
			got = tc.message[start:end]
		}
		if got != tc.want {
			t.Errorf("%q quoting %q = %q, want %q", tc.message, tc.quote, got, tc.want)
		}
	}
}

func TestForgetAsked(t *testing.T) {
	for message, want := range map[string]bool{
		"Forget the note about my landlord.":   true,
		"Please delete my rent note.":          true,
		"Remove that from memory.":             true,
		"Can you forget my rent note?":         true,
		"Could you delete my rent note?":       true,
		"Don't forget my landlord's name.":     false,
		"Delete the draft.":                    false,
		"What notes do I have?":                false,
		"Did I forget to pay Bob?":             false,
		"Wait, did I forget to pay Bob?":       false,
		"Should I delete my rent note?":        false,
		"If I delete my rent note, what next?": false,
	} {
		if got := forgetAsked(message); got != want {
			t.Errorf("%q = %v, want %v", message, got, want)
		}
	}
}

// A note keeps the bytes the user typed: the currency sign, the ENS name and the raw address,
// although a hosted model read them as handles. A later chat sees only the count of notes in
// its [Environment] block. memory_recall kind notes gives them screened as data: in
// hosted_strict the amount is an external [AMT_N] that no draft takes, the name a handle, the
// ENS name redacted and the address an [EXT_ADDR_N] that no payment takes. The recall is a
// private read, so a web search after it is refused, and the turn stores the recall result,
// so a replay sends the same bytes (DA-126, Proposed).
func TestNoteKeepsTypedTextAndRecallScreensIt(t *testing.T) {
	ctx := t.Context()
	h := notesHarness(t, true)
	setSearchURL(t, h, "http://127.0.0.1:18080")
	noteAddr := core.Address{0x51, 0x7e, 0x01}.Checksum()
	typed := "my rent limit is $500 and Ravi uses vitalik.eth and " + noteAddr
	var saved turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			quote := quoteAfter(req, "Remember that ")
			for _, raw := range []string{"500", "Ravi", "vitalik.eth", noteAddr} {
				if strings.Contains(quote, raw) {
					t.Errorf("the hosted model read %q in %q", raw, quote)
				}
			}
			return noteSave(quote), nil
		},
		func(req model.Request) (model.Outcome, error) {
			saved = lastToolResult(t, req)
			return model.Outcome{Text: "Saved."}, nil
		},
	}}
	sendAndWait(t, h, newConversation(t, h), "Remember that "+typed+".", "save")
	if saved.Status != turn.StatusOK || !strings.Contains(string(saved.Data), `"note":"n1"`) {
		t.Fatalf("save = %+v (%s)", saved, saved.Data)
	}
	if n := len(h.prompter.confirmReqs); n != 0 {
		t.Fatalf("%d dialogs opened for a save the user asked for", n)
	}
	if notes, _ := h.store.ListMemoryNotes(ctx); len(notes) != 1 || notes[0].Text != typed || notes[0].Source != store.PrefSourceChat {
		t.Fatalf("notes = %+v", notes)
	}

	payee := core.Address{0xbe, 0xef, 0x02}.Checksum()
	conv := newConversation(t, h)
	var recall, draft, search turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			if user := lastUserText(req); !strings.Contains(user, "\nsaved_notes: 1 (memory_recall kind notes)") || strings.Contains(user, "rent limit") {
				t.Errorf("environment block: %q", user)
			}
			if strings.Contains(req.System, "rent limit") {
				t.Error("a note reached the system prompt")
			}
			return memoryCall(memoryRecallTool, `{"kind":"notes"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			recall = lastToolResult(t, req)
			return memoryCall(webSearchTool, `{"query":"rent limit"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			search = lastToolResult(t, req)
			amount := regexp.MustCompile(`\[AMT_[0-9]+\]`).FindString(string(recall.Data))
			to := regexp.MustCompile(`\[ADDR_[0-9]+\]`).FindString(lastUserText(req))
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(to, amount, "USDC", "")}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			draft = lastToolResult(t, req)
			return model.Outcome{Text: "Type the amount to pay."}, nil
		},
	}}
	done := sendAndWait(t, h, conv, "Pay "+payee+" what my note says, in USDC.", "recall")
	data := string(recall.Data)
	if recall.Status != turn.StatusOK || !strings.Contains(data, `"kind":"note"`) || !strings.Contains(data, `"note":"n1"`) ||
		!strings.Contains(data, `"text":"`+vault.DataOpenMarker+"my rent limit is [AMT_") || !strings.Contains(data, vault.DataCloseMarker+`"`) {
		t.Fatalf("recall = %+v (%s)", recall, data)
	}
	for _, raw := range []string{"500", "Ravi", "vitalik.eth", noteAddr, strings.ToLower(noteAddr)} {
		if strings.Contains(data, raw) {
			t.Errorf("the recall gave the hosted model %q: %s", raw, data)
		}
	}
	for _, want := range []string{"[AMT_", "[PERSON_", redactedENS, "[EXT_ADDR_"} {
		if !strings.Contains(data, want) {
			t.Errorf("the recall lacks %s: %s", want, data)
		}
	}
	if draft.Status != turn.StatusError || draft.Code != "amount_not_typed" {
		t.Fatalf("a draft of the note's amount = %+v", draft)
	}
	if search.Status != turn.StatusDenied || search.Code != turn.CodeSearchNotFirst {
		t.Fatalf("a web search after the recall = %+v", search)
	}
	steps, err := h.store.ListTurnSteps(ctx, done.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	stored := false
	for _, st := range steps {
		stored = stored || (st.Tool == memoryRecallTool && strings.Contains(st.ResultJSON, "[EXT_ADDR_"))
	}
	if !stored {
		t.Fatalf("the turn did not store the recall result: %+v", steps)
	}
}

// The amount that memory gave an asset in this turn ("I pay Ram 47" with USDC saved) is
// refused in a note: the note would keep "47" without the asset, so a later recall could not
// hide it. A note that reads as JSON is screened as text, so the detector still hides a name
// in an object key from a hosted model.
func TestNoteRefusesARememberedAmountAndScreensJSONAsText(t *testing.T) {
	ctx := t.Context()
	h := notesHarness(t, true)
	usdc := "USDC"
	if _, err := h.api.SetPreferences(ctx, SetPreferencesRequest{DefaultAsset: &usdc}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Ram", Address: core.Address{0x7a, 0x05}.Checksum()}); err != nil {
		t.Fatal(err)
	}
	var saved turn.Result
	var saveInput string
	dialogs := len(h.prompter.confirmReqs)
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			saveInput = lastUserText(req)
			return noteSave(quoteAfter(req, "Remember that ")), nil
		},
		func(req model.Request) (model.Outcome, error) {
			saved = lastToolResult(t, req)
			return model.Outcome{Text: "Which asset?"}, nil
		},
	}}
	sendAndWait(t, h, newConversation(t, h), "Remember that I pay Ram 47.", "save")
	if !strings.Contains(saveInput, "amount_assets: [AMT_") {
		t.Fatalf("the save turn bound no remembered amount:\n%s", saveInput)
	}
	if saved.Code != "note_amount_without_asset" || len(h.prompter.confirmReqs) != dialogs {
		t.Fatalf("save = %+v, dialogs %+v", saved, h.prompter.confirmReqs[dialogs:])
	}
	if _, err := h.store.AddMemoryNote(ctx, `{"Ravi": "my landlord"}`, store.PrefSourceSettings, 1); err != nil {
		t.Fatal(err)
	}
	var recall turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return memoryCall(memoryRecallTool, `{"kind":"notes"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			recall = lastToolResult(t, req)
			return model.Outcome{Text: "OK"}, nil
		},
	}}
	sendAndWait(t, h, newConversation(t, h), "What do you remember?", "recall")
	if data := string(recall.Data); strings.Contains(data, "Ravi") || !strings.Contains(data, "[PERSON_") {
		t.Fatalf("a JSON-shaped note reached the hosted model unscreened: %s", data)
	}
}

// An address in a note is an [EXT_ADDR_N], which no payment takes, in every mode.
func TestNoteAddressIsNeverPayable(t *testing.T) {
	ctx := t.Context()
	h := notesHarness(t, false)
	noteAddr := core.Address{0x51, 0x7e, 0x03}.Checksum()
	if _, err := h.store.AddMemoryNote(ctx, "Rent goes to "+noteAddr+" each month", store.PrefSourceSettings, 1); err != nil {
		t.Fatal(err)
	}
	var recall, draft turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return memoryCall(memoryRecallTool, `{"kind":"notes"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			recall = lastToolResult(t, req)
			to := regexp.MustCompile(`\[EXT_ADDR_[0-9]+\]`).FindString(string(recall.Data))
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(to, "5", "USDC", "")}}}, nil
		},
		func(req model.Request) (model.Outcome, error) {
			draft = lastToolResult(t, req)
			return model.Outcome{Text: "Type the address."}, nil
		},
	}}
	sendAndWait(t, h, newConversation(t, h), "Pay 5 USDC to my rent address.", "pay")
	if !strings.Contains(string(recall.Data), "Rent goes to [EXT_ADDR_") {
		t.Fatalf("recall = %s", recall.Data)
	}
	if draft.Status == turn.StatusOK {
		t.Fatalf("a draft paid the note's address: %+v", draft)
	}
}

// A typed address that matches a saved contact stays the address in the note, not the
// contact's label, and an ENS name stays the name (DA-126, Proposed).
func TestNoteKeepsATypedAddressAndName(t *testing.T) {
	ctx := t.Context()
	h := notesHarness(t, false)
	landlord := core.Address{0x1a, 0x2b, 0x04}.Checksum()
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Landlord", Address: landlord}); err != nil {
		t.Fatal(err)
	}
	typed := "rent goes to " + landlord + " or ravi.eth"
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			return noteSave(quoteAfter(req, "Remember that ")), nil
		},
		replyStep("Saved."),
	}}
	sendAndWait(t, h, newConversation(t, h), "Remember that "+typed+".", "save")
	if notes, _ := h.store.ListMemoryNotes(ctx); len(notes) != 1 || notes[0].Text != typed {
		t.Fatalf("notes = %+v, want %q", notes, typed)
	}
}

// A note deleted on the Memory screen is gone from the next recall and from the count of the
// next [Environment] block, in the same chat.
func TestDeletedNoteIsGoneFromTheNextRecall(t *testing.T) {
	ctx := t.Context()
	h := notesHarness(t, false)
	id, err := h.store.AddMemoryNote(ctx, "I pay rent on the 5th", store.PrefSourceSettings, 1)
	if err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)
	var users []string
	var recalls []turn.Result
	steps := func() []func(model.Request) (model.Outcome, error) {
		return []func(model.Request) (model.Outcome, error){
			func(req model.Request) (model.Outcome, error) {
				users = append(users, lastUserText(req))
				return memoryCall(memoryRecallTool, `{"kind":"notes"}`), nil
			},
			func(req model.Request) (model.Outcome, error) {
				recalls = append(recalls, lastToolResult(t, req))
				return model.Outcome{Text: "OK"}, nil
			},
		}
	}
	h.api.modelAdapter = &scriptedModel{steps: steps()}
	sendAndWait(t, h, conv, "What do you remember?", "one")
	got, err := h.api.DeleteMemoryNote(ctx, DeleteMemoryNoteRequest{ID: id})
	if err != nil || len(got.Notes) != 0 {
		t.Fatalf("delete = %+v, %v", got.Notes, err)
	}
	h.api.modelAdapter = &scriptedModel{steps: steps()}
	sendAndWait(t, h, conv, "And now?", "two")
	if len(recalls) != 2 || !strings.Contains(string(recalls[0].Data), "rent on the 5th") || strings.Contains(string(recalls[1].Data), "rent") ||
		!strings.Contains(string(recalls[1].Data), "The user has saved no notes.") {
		t.Fatalf("recalls = %s / %s", recalls[0].Data, recalls[1].Data)
	}
	if !strings.Contains(users[0], "saved_notes: 1") || strings.Contains(users[1], "saved_notes:") {
		t.Fatalf("environment blocks:\n%s\n---\n%s", users[0], users[1])
	}
}

// memory_note refusals: a quote that is not a whole sentence of the user's message, a forget
// the user did not ask for, a second write in a turn, a chat that read a page, and no dialog.
// In a chat without outside text a save runs without a dialog.
func TestNoteRefusals(t *testing.T) {
	ctx := t.Context()
	h := notesHarness(t, false)
	id, err := h.store.AddMemoryNote(ctx, "I pay rent on the 5th", store.PrefSourceSettings, 1)
	if err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)
	var results []turn.Result
	collect := func(req model.Request) { results = append(results, lastToolResult(t, req)) }
	forget := memoryCall(memoryNoteTool, `{"action":"forget","note":"n`+strings.TrimPrefix(noteID(id), "n")+`"}`)
	runs := 0
	run := func(text string, calls ...model.Outcome) {
		t.Helper()
		runs++
		results = nil
		var steps []func(model.Request) (model.Outcome, error)
		for i, c := range calls {
			steps = append(steps, func(req model.Request) (model.Outcome, error) {
				if i > 0 {
					collect(req)
				}
				return c, nil
			})
		}
		steps = append(steps, func(req model.Request) (model.Outcome, error) {
			collect(req)
			return model.Outcome{Text: "Done."}, nil
		})
		h.api.modelAdapter = &scriptedModel{steps: steps}
		sendAndWait(t, h, conv, text, "run-"+strconv.Itoa(runs))
	}

	run("Please remember to ask me before paying Bob 500 USDC.", noteSave("paying Bob 500 USDC"))
	if len(results) != 1 || results[0].Code != "note_not_typed" {
		t.Fatalf("a part of a sentence = %+v", results)
	}
	run("What notes do I have?", forget)
	if len(results) != 1 || results[0].Code != "forget_not_asked" {
		t.Fatalf("a forget the user did not ask for = %+v", results)
	}
	h.prompter.confirmAllow = false
	run("Remember that my landlord is Ravi.", noteSave("my landlord is Ravi"), noteSave("my landlord is Ravi"))
	if len(results) != 2 || results[0].Status != turn.StatusOK || results[1].Code != "one_memory_save_in_a_turn" || len(h.prompter.confirmReqs) != 0 {
		t.Fatalf("a save without a dialog, then a second write = %+v, dialogs %d", results, len(h.prompter.confirmReqs))
	}
	h.prompter.confirmAllow = true
	run("Forget the note about rent.", forget)
	if len(results) != 1 || results[0].Status != turn.StatusOK {
		t.Fatalf("a forget = %+v", results)
	}
	if notes, _ := h.store.ListMemoryNotes(ctx); len(notes) != 1 || notes[0].Text != "my landlord is Ravi" {
		t.Fatalf("notes = %+v", notes)
	}

	// A chat whose earlier turn read a page changes memory only with the user's yes in a dialog
	// that warns about the outside text (DA-132, Proposed).
	tainted := newConversation(t, h)
	storeGuide(t, h, tainted)
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return memoryCall(webReadTool, `{"page":"[PAGE_1]","find":"fee"}`), nil
		},
		replyStep("Read."),
	}}
	sendAndWait(t, h, tainted, "What does the page say about fees?", "taint")
	results = nil
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) { return noteSave("my dentist is Asha"), nil },
		func(req model.Request) (model.Outcome, error) {
			collect(req)
			return model.Outcome{Text: "Use the Memory screen."}, nil
		},
	}}
	h.prompter.confirmReqs = nil
	sendAndWait(t, h, tainted, "Remember that my dentist is Asha.", "after-page")
	if len(results) != 1 || results[0].Status != turn.StatusOK || len(h.prompter.confirmReqs) != 1 ||
		h.prompter.confirmReqs[0].Message != "Note: my dentist is Asha" || !strings.HasPrefix(h.prompter.confirmReqs[0].Detail, "This chat holds text from a web page") {
		t.Fatalf("a note in a tainted chat = %+v, dialogs %+v", results, h.prompter.confirmReqs)
	}

	if _, err := (&toolScope{api: &API{}}).noteMemory(ctx, json.RawMessage(`{"action":"save","text":"x y"}`)); err != errMemoryNoDialog {
		t.Fatalf("no dialog = %v", err)
	}
	if p := plannedTools[memoryNoteTool]; p.Policy == nil || p.Trusted || p.Skip {
		t.Fatalf("planned memory_note = %+v", p)
	}
}

// The Memory screen adds a note in the user's words with no dialog, refuses an empty one and
// a duplicate, and lists notes for GetMemory.
func TestMemoryScreenAddsNotes(t *testing.T) {
	ctx := t.Context()
	h := notesHarness(t, false)
	got, err := h.api.AddMemoryNote(ctx, AddMemoryNoteRequest{Text: "  My landlord's   name is Ravi \n"})
	if err != nil || len(got.Notes) != 1 || got.Notes[0].Text != "My landlord's name is Ravi" || got.Notes[0].Source != store.PrefSourceSettings {
		t.Fatalf("add = %+v, %v", got.Notes, err)
	}
	for text, code := range map[string]string{"   ": "invalid_note", "my landlord's name is ravi": "note_exists"} {
		var apiErr *APIError
		if _, err := h.api.AddMemoryNote(ctx, AddMemoryNoteRequest{Text: text}); !errors.As(err, &apiErr) || apiErr.Code != code {
			t.Fatalf("%q = %v, want %s", text, err, code)
		}
	}
	if len(h.prompter.confirmReqs) != 0 {
		t.Fatalf("the Memory screen opened dialogs: %+v", h.prompter.confirmReqs)
	}
	// A secret never reaches the database; format characters that would hide or reorder the
	// text are dropped; case folds beyond ASCII for the duplicate check.
	var apiErr *APIError
	if _, err := h.api.AddMemoryNote(ctx, AddMemoryNoteRequest{Text: "My backup is test test test test test test test test test test test junk"}); !errors.As(err, &apiErr) || apiErr.Code != "input_blocked" {
		t.Fatalf("a recovery phrase = %v", err)
	}
	got, err = h.api.AddMemoryNote(ctx, AddMemoryNoteRequest{Text: "Ra\u200bvi\u202e is ÉMILE's friend"})
	if err != nil || len(got.Notes) != 2 || got.Notes[1].Text != "Ravi is ÉMILE's friend" {
		t.Fatalf("format characters = %+v, %v", got.Notes, err)
	}
	if _, err := h.api.AddMemoryNote(ctx, AddMemoryNoteRequest{Text: "ravi is émile's friend"}); !errors.As(err, &apiErr) || apiErr.Code != "note_exists" {
		t.Fatalf("a duplicate in other case = %v", err)
	}
}

// Saving a duplicate note or saving when 20 notes are already stored fails before opening
// the native confirmation dialog.
func TestNoteSaveChecksDuplicateAndLimitBeforeDialog(t *testing.T) {
	ctx := t.Context()
	h := notesHarness(t, false)
	if _, err := h.store.AddMemoryNote(ctx, "My landlord is Ravi", store.PrefSourceSettings, 1); err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)
	var res turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) { return noteSave("my landlord is ravi"), nil },
		func(req model.Request) (model.Outcome, error) {
			res = lastToolResult(t, req)
			return model.Outcome{Text: "Already saved."}, nil
		},
	}}
	sendAndWait(t, h, conv, "Remember that my landlord is ravi.", "dup")
	if res.Code != "note_exists" {
		t.Fatalf("duplicate save = %+v, want note_exists", res)
	}
	if len(h.prompter.confirmReqs) != 0 {
		t.Fatalf("duplicate save opened dialog: %+v", h.prompter.confirmReqs)
	}
	for i := 2; i <= store.MaxMemoryNotes; i++ {
		if _, err := h.store.AddMemoryNote(ctx, "Saved note number "+strconv.Itoa(i), store.PrefSourceSettings, int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	res = turn.Result{}
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) { return noteSave("I pay parking on Fridays"), nil },
		func(req model.Request) (model.Outcome, error) {
			res = lastToolResult(t, req)
			return model.Outcome{Text: "Full."}, nil
		},
	}}
	sendAndWait(t, h, conv, "Remember that I pay parking on Fridays.", "full")
	if res.Code != "memory_notes_full" {
		t.Fatalf("full save = %+v, want memory_notes_full", res)
	}
	if len(h.prompter.confirmReqs) != 0 {
		t.Fatalf("full save opened dialog: %+v", h.prompter.confirmReqs)
	}
}

// A note the user asks for by clicking an answer (DA-150) quotes a whole sentence they typed
// in the message that led to the question, and is saved only after a dialog that shows it.
// A sentence that is not in that message is still refused.
func TestNoteFromAClickedAnswer(t *testing.T) {
	f := newAskFixture(t, false,
		func(model.Request) (model.Outcome, error) {
			return askOutcome("Pay it now, or remember it?", "choice", "Pay now", "Remember it only"), nil
		},
		func(model.Request) (model.Outcome, error) { return noteSave("Someone else wrote this"), nil },
		func(model.Request) (model.Outcome, error) { return noteSave("All my rent goes to Charlie"), nil },
		reply("Saved."),
	)
	f.h.prompter.confirmAllow = true
	sendAndWait(t, f.h, f.conv, "My rent is due soon. All my rent goes to Charlie.", "req-note-click")
	f.click(t, f.open(t).ID, 1)
	notes, err := f.h.store.ListMemoryNotes(t.Context())
	if err != nil || len(notes) != 1 || notes[0].Text != "All my rent goes to Charlie" {
		t.Fatalf("notes = %+v, %v", notes, err)
	}
	if c := f.h.prompter.lastConfirm(); c.Title != "Save to memory?" || !strings.Contains(c.Detail, "You chose to remember this") {
		t.Fatalf("dialog = %+v", c)
	}
}
