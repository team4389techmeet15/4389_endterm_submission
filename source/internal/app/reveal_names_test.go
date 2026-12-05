package app

import (
	"regexp"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
)

// A question card shows each saved contact by its name only, and adds a short address
// fragment only to choices that would otherwise read the same, such as two contacts named Ram.
func TestQuestionChoicesTellApartContactsOfTheSameName(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	ramA := core.Address{0: 0x7a, 1: 0x01, 19: 0x01}
	ramB := core.Address{0: 0x7a, 1: 0x02, 19: 0x02}
	mohan := core.Address{0: 0x30, 1: 0x4a, 19: 0x03}
	for _, c := range []struct {
		label string
		addr  core.Address
	}{{"Ram", ramA}, {"Ram", ramB}, {"Mohan", mohan}} {
		if _, err := h.api.AddContact(t.Context(), AddContactRequest{Label: c.label, Address: c.addr.Checksum()}); err != nil {
			t.Fatalf("add %s: %v", c.label, err)
		}
	}
	conv := newConversation(t, h)
	handleRe := regexp.MustCompile(`\[CONTACT_[1-9][0-9]*\]`)
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(model.Request) (model.Outcome, error) {
			return memoryCall(memoryRecallTool, `{"kind":"contacts"}`), nil
		},
		func(req model.Request) (model.Outcome, error) {
			handles := handleRe.FindAllString(string(lastToolResult(t, req).Data), -1)
			if len(handles) != 3 {
				t.Fatalf("recalled contact handles = %v", handles)
			}
			return askOutcome("Which contact?", "choice", handles...), nil
		},
	}}
	sendAndWait(t, h, conv, "Pay my friend 0.001 ETH.", "ask")
	questions, err := h.api.questionViews(t.Context(), conv)
	if err != nil || len(questions) != 1 {
		t.Fatalf("questions = %+v, %v", questions, err)
	}
	got := map[string]bool{}
	for _, o := range questions[0].Options {
		got[o.Label] = true
	}
	want := []string{"Ram (" + shortAddress(ramA) + ")", "Ram (" + shortAddress(ramB) + ")", "Mohan"}
	for _, w := range want {
		if !got[w] {
			t.Errorf("options %+v lack %q", questions[0].Options, w)
		}
	}
}

func TestShortAddress(t *testing.T) {
	addr := core.Address{0: 0x7a, 1: 0x01, 19: 0xab}
	full := addr.Checksum()
	if got, want := shortAddress(addr), full[:6]+"…"+full[38:]; got != want {
		t.Fatalf("shortAddress = %q, want %q", got, want)
	}
}
