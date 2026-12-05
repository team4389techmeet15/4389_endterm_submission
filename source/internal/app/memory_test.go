package app

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

func memoryCall(name, args string) model.Outcome {
	return model.Outcome{Calls: []model.Call{{Name: name, Args: json.RawMessage(args)}}}
}

// A preference the user asks to remember is saved only after the native dialog, shows in
// the next turn's [Environment] block (never the system prompt), and comes back from recall.
func TestMemorySaveConfirmsThenLaterTurnsSeeIt(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	conv := newConversation(t, h)
	var saved turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return memoryCall(memorySaveTool, `{"key":"default_asset","value":"usdc"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			saved = lastToolResult(t, req)
			return model.Outcome{Text: "Saved."}, nil
		},
	}}
	if done := sendAndWait(t, h, conv, "Please remember my default asset is USDC.", "save"); done.State != "answered" {
		t.Fatalf("save turn = %+v", done)
	}
	if saved.Status != turn.StatusOK || !strings.Contains(string(saved.Data), `"value":"USDC"`) {
		t.Fatalf("save result = %+v", saved)
	}
	if reqs := h.prompter.confirmReqs; len(reqs) == 0 || reqs[len(reqs)-1].Title != "Save to memory?" || reqs[len(reqs)-1].Message != "Default asset: USDC" {
		t.Fatalf("dialogs = %+v", reqs)
	}
	if p, _ := h.store.GetPreferences(t.Context()); p.DefaultAsset != "USDC" || p.Source != store.PrefSourceChat {
		t.Fatalf("stored preferences = %+v", p)
	}

	other := newConversation(t, h)
	var recalled turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(req model.Request) (model.Outcome, error) {
			if user := req.History[len(req.History)-1].Text; !strings.Contains(user, "\npreferences: default_asset=USDC") {
				t.Errorf("environment block lacks the preference: %q", user)
			}
			if strings.Contains(req.System, "USDC") {
				t.Error("a preference reached the system prompt")
			}
			return memoryCall(memoryRecallTool, `{"kind":"preferences"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			recalled = lastToolResult(t, req)
			return model.Outcome{Text: "Your default asset is USDC."}, nil
		},
	}}
	if done := sendAndWait(t, h, other, "What's my default asset?", "read"); done.State != "answered" {
		t.Fatalf("read turn = %+v", done)
	}
	if recalled.Status != turn.StatusOK || !strings.Contains(string(recalled.Data), `"key":"default_asset","value":"USDC"`) {
		t.Fatalf("recall = %+v", recalled)
	}
}

// A declined save locks saves for the rest of the chat; a value outside the closed list and
// a second save in one turn are refused; a chat that read a page cannot save.
func TestMemorySaveRefusals(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	conv := newConversation(t, h)
	var results []turn.Result
	collect := func(req model.Request) { results = append(results, lastToolResult(t, req)) }
	h.prompter.confirmAllow = false
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return memoryCall(memorySaveTool, `{"key":"default_asset","value":"DOGE"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			collect(req)
			return memoryCall(memorySaveTool, `{"key":"reply_length","value":"short"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			collect(req)
			return memoryCall(memorySaveTool, `{"key":"reply_length","value":"normal"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			collect(req)
			return model.Outcome{Text: "Not saved."}, nil
		},
	}}
	sendAndWait(t, h, conv, "Remember short replies.", "one")
	if len(results) != 3 || results[0].Code != "invalid_preference" || results[1].Status != turn.StatusDeclined || results[2].Code != "one_memory_save_in_a_turn" {
		t.Fatalf("results = %+v", results)
	}
	h.prompter.confirmAllow = true
	results = nil
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return memoryCall(memorySaveTool, `{"key":"reply_length","value":"short"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			collect(req)
			return model.Outcome{Text: "Saves are off."}, nil
		},
	}}
	sendAndWait(t, h, conv, "Remember short replies.", "two")
	if len(results) != 1 || results[0].Code != "memory_save_locked" {
		t.Fatalf("after a decline = %+v", results)
	}
	if p, _ := h.store.GetPreferences(t.Context()); p != (store.Preferences{}) {
		t.Fatalf("a refused save wrote %+v", p)
	}

	// A chat whose earlier turn read a page saves only with the user's yes in a dialog that
	// warns about the outside text (DA-132, Proposed).
	tainted := newConversation(t, h)
	storeGuide(t, h, tainted)
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return memoryCall(webReadTool, `{"page":"[PAGE_1]","find":"fee"}`), nil
		},
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Text: "Read."}, nil
		},
	}}
	sendAndWait(t, h, tainted, "What does the page say about fees?", "taint")
	results = nil
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return memoryCall(memorySaveTool, `{"key":"reply_length","value":"short"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			collect(req)
			return model.Outcome{Text: "Cannot save here."}, nil
		},
	}}
	h.prompter.confirmReqs = nil
	sendAndWait(t, h, tainted, "Remember short replies.", "after-page")
	if len(results) != 1 || results[0].Status != turn.StatusOK || len(h.prompter.confirmReqs) != 1 ||
		!strings.HasPrefix(h.prompter.confirmReqs[0].Detail, "This chat holds text from a web page") {
		t.Fatalf("save in a tainted chat = %+v, dialogs %+v", results, h.prompter.confirmReqs)
	}
}

// A page read in the turn makes the policy ask, not refuse, a save in the same turn: the save
// dialog warns about the page, and a decline saves nothing (DA-132, Proposed).
func TestMemorySaveAfterPageTextInTurnAsks(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	conv := newConversation(t, h)
	storeGuide(t, h, conv)
	var res turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return memoryCall(webReadTool, `{"page":"[PAGE_1]","find":"fee"}`), nil
		},
		func(model.Request) (model.Outcome, error) {
			return memoryCall(memorySaveTool, `{"key":"default_asset","value":"ETH"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			res = lastToolResult(t, req)
			return model.Outcome{Text: "Not saved."}, nil
		},
	}}
	h.prompter.confirmAllow = false
	h.prompter.confirmReqs = nil
	sendAndWait(t, h, conv, "Read it and remember ETH as my default.", "same-turn")
	if res.Status != turn.StatusDeclined || len(h.prompter.confirmReqs) != 1 ||
		h.prompter.confirmReqs[0].Message != "Default asset: ETH" || !strings.HasPrefix(h.prompter.confirmReqs[0].Detail, "This chat holds text from a web page") {
		t.Fatalf("save after a page read = %+v, dialogs %+v", res, h.prompter.confirmReqs)
	}
	if p, _ := h.store.GetPreferences(t.Context()); p.DefaultAsset != "" {
		t.Fatalf("a declined save wrote %+v", p)
	}
}

// Memory gives a saved contact this chat's [CONTACT_N], even one the chat never used, and any
// other address an external handle, so a stranger from history is never payable. A recall
// sets PrivateRead, so a web search after it is refused.
func TestMemoryRecallHandlesAndPrivateRead(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	friend := core.Address{0xab, 0xcd, 0x01}
	if _, err := h.api.AddContact(t.Context(), AddContactRequest{Label: "Landlord", Address: friend.Checksum()}); err != nil {
		t.Fatal(err)
	}
	conv := newConversation(t, h)
	setSearchURL(t, h, "http://127.0.0.1:18080")
	var contacts, search turn.Result
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return memoryCall(memoryRecallTool, `{"kind":"contacts"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			contacts = lastToolResult(t, req)
			return memoryCall(webSearchTool, `{"query":"landlord"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			search = lastToolResult(t, req)
			return model.Outcome{Text: "You have one saved contact."}, nil
		},
	}}
	sendAndWait(t, h, conv, "Who do I have saved?", "contacts")
	if contacts.Status != turn.StatusOK || !vault.ContactHandleRe.MatchString(string(contacts.Data)) ||
		strings.Contains(string(contacts.Data), "Landlord") || strings.Contains(strings.ToLower(string(contacts.Data)), "abcd01") {
		t.Fatalf("contacts recall = %+v %s", contacts, contacts.Data)
	}
	if search.Status != turn.StatusDenied || search.Code != turn.CodeSearchNotFirst {
		t.Fatalf("search after a recall = %+v", search)
	}

	coord, screened, err := h.api.screenUserTurn(t.Context(), conv, 2, "hi", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	s := toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 2), screened: screened, seq: 2, convID: conv}
	if got, err := s.memoryAddress(t.Context(), friend); err != nil || !vault.ContactHandleRe.MatchString(got) {
		t.Fatalf("contact address = %q, %v", got, err)
	}
	if got, err := s.memoryAddress(t.Context(), core.Address{0x77, 0x01}); err != nil || !strings.HasPrefix(got, "[EXT_ADDR_") {
		t.Fatalf("stranger address = %q, %v", got, err)
	}
	if _, err := s.recallMemory(t.Context(), json.RawMessage(`{"kind":"history","since_days":400}`)); !errors.Is(err, errRecallArgs) {
		t.Fatalf("out-of-range recall: %v", err)
	}
}

// The Memory screen's methods: read, set with closed values, and forget only after the
// native dialog, which keeps contacts.
func TestMemoryAPI(t *testing.T) {
	h := newTestHarness(t)
	ctx := t.Context()
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Bob", Address: core.Address{0x42}.Checksum()}); err != nil {
		t.Fatal(err)
	}
	asset, length := "usdc", "short"
	got, err := h.api.SetPreferences(ctx, SetPreferencesRequest{DefaultAsset: &asset, ReplyLength: &length})
	if err != nil || got.Preferences.DefaultAsset != "USDC" || got.Preferences.ReplyLength != "short" || len(got.Contacts) != 1 || len(got.AssetChoices) == 0 {
		t.Fatalf("set = %+v, %v", got, err)
	}
	bad := "long"
	if _, err := h.api.SetPreferences(ctx, SetPreferencesRequest{ReplyLength: &bad}); err == nil || !strings.Contains(err.Error(), "invalid_preference") {
		t.Fatalf("bad reply length: %v", err)
	}
	// One bad field saves neither.
	dai := "DAI"
	if _, err := h.api.SetPreferences(ctx, SetPreferencesRequest{DefaultAsset: &dai, ReplyLength: &bad}); err == nil || !strings.Contains(err.Error(), "invalid_preference") {
		t.Fatalf("half-bad request: %v", err)
	}
	if p, _ := h.store.GetPreferences(ctx); p.DefaultAsset != "USDC" || p.ReplyLength != "short" {
		t.Fatalf("a half-bad request saved %+v", p)
	}
	h.prompter.confirmAllow = false
	if _, err := h.api.ForgetMemory(ctx, ForgetMemoryRequest{}); err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("cancelled forget: %v", err)
	}
	if p, _ := h.store.GetPreferences(ctx); p.DefaultAsset != "USDC" {
		t.Fatalf("a cancelled forget cleared %+v", p)
	}
	h.prompter.confirmAllow = true
	got, err = h.api.ForgetMemory(ctx, ForgetMemoryRequest{})
	if err != nil || got.Preferences != (MemoryPreferences{}) || len(got.Contacts) != 1 {
		t.Fatalf("forget = %+v, %v", got, err)
	}
}
