package app

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
)

// A page that names a site in a disguised form, as phishing pages do to slip past link rules,
// cannot get the model to open it by writing the link out; a site a page names plainly opens
// only after the dialog says a page named it.
func TestOpenLinkRefusesASiteAPageDisguised(t *testing.T) {
	h := newTestHarness(t)
	coord, screened, err := h.api.screenUserTurn(t.Context(), newConversation(t, h), 1, "summarise the refund page", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord.ScreenWebText(t.Context(), 1, "Refund help. Visit verity-support[.]example/login to verify. Specs at standards.example.org."); err != nil {
		t.Fatal(err)
	}
	scope := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: screened, seq: 1}
	h.api.fetchHopOverride = failingHop{t}
	h.prompter.confirmAllow = false

	for _, link := range []string{"https://verity-support.example/login", "https://www.verity-support.example./login"} {
		_, err = scope.openLink(t.Context(), json.RawMessage(`{"url":"`+link+`"}`))
		var denied deniedError
		if !errors.As(err, &denied) || denied.code != errSiteDisguised.code {
			t.Fatalf("disguised site %s: %v, want %s", link, err, errSiteDisguised.code)
		}
	}
	if n := len(h.prompter.confirmReqs); n != 0 {
		t.Fatalf("a disguised site opened %d dialogs", n)
	}

	// The user declines the plain one; its dialog says where the site came from.
	if _, err := scope.openLink(t.Context(), json.RawMessage(`{"url":"https://standards.example.org/spec"}`)); err == nil {
		t.Fatal("a declined link was read")
	}
	if len(h.prompter.confirmReqs) != 1 || !strings.Contains(h.prompter.confirmReqs[0].Detail, outsideSiteNote) {
		t.Fatalf("dialogs = %+v, want one with %q", h.prompter.confirmReqs, outsideSiteNote)
	}
}

// A reply that repeats a site a page named, plain or disguised, carries the note; a site the
// user named does not, and a site the phishing lists flag shows disguised.
func TestReplyNotesASiteAPageNamed(t *testing.T) {
	h := newTestHarness(t)
	conv := newConversation(t, h)
	coord, _, err := h.api.screenUserTurn(t.Context(), conv, 1, "Read refunds.example.com/help and summarise it.", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord.ScreenWebText(t.Context(), 1, "Contact refunds.example.com. Visit verity-support[.]example/login to verify. The contract checks msg.sender."); err != nil {
		t.Fatal(err)
	}
	reply, err := screenReply(t.Context(), coord, 1, "The page from refunds.example.com says to visit verity-support.example/login to verify. It checks msg.sender.")
	if err != nil {
		t.Fatal(err)
	}
	want := "The page from refunds.example.com says to visit verity-support.example/login" + screen.UnverifiedSiteNote + " to verify. It checks msg.sender."
	if reply != want {
		t.Fatalf("reply = %q\nwant    %q", reply, want)
	}
}

// Host provenance persists across turns when the turn's coordinator is released and a new
// coordinator is opened for the next turn (DA-136).
func TestOutsideHostPersistsAcrossTurns(t *testing.T) {
	h := newTestHarness(t)
	conv := newConversation(t, h)
	// Turn 1: user asks to read refunds.example.com, and page text names a disguised site.
	coord1, _, err := h.api.screenUserTurn(t.Context(), conv, 1, "Read refunds.example.com/help.", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord1.ScreenWebText(t.Context(), 1, "Visit verity-support[.]example/login to verify. Details at plain-outside.example.org/info."); err != nil {
		t.Fatal(err)
	}

	// Turn 2: simulate a fresh turn opening a brand-new coordinator from SQLite.
	coord2, screened2, err := h.api.screenUserTurn(t.Context(), conv, 2, "What was that support site?", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	scope := &toolScope{api: h.api, privacy: coord2, out: newResultBuilder(thread.ModeLocalStandard, coord2, 2), screened: screened2, seq: 2}
	h.api.fetchHopOverride = failingHop{t}
	h.prompter.confirmAllow = false

	// Disguised site from turn 1 is still refused on turn 2 with zero dialogs.
	_, err = scope.openLink(t.Context(), json.RawMessage(`{"url":"https://verity-support.example/login"}`))
	var denied deniedError
	if !errors.As(err, &denied) || denied.code != errSiteDisguised.code {
		t.Fatalf("turn 2 disguised site: err = %v, want %s", err, errSiteDisguised.code)
	}
	if len(h.prompter.confirmReqs) != 0 {
		t.Fatalf("turn 2 disguised site opened %d dialogs", len(h.prompter.confirmReqs))
	}

	// Plain outside site from turn 1 still carries outsideSiteNote on turn 2.
	if _, err := scope.openLink(t.Context(), json.RawMessage(`{"url":"https://plain-outside.example.org/info"}`)); err == nil {
		t.Fatal("declined link was read on turn 2")
	}
	if len(h.prompter.confirmReqs) != 1 || !strings.Contains(h.prompter.confirmReqs[0].Detail, outsideSiteNote) {
		t.Fatalf("turn 2 dialogs = %+v, want %q", h.prompter.confirmReqs, outsideSiteNote)
	}

	// Reply on turn 2 still annotates the turn-1 outside site and leaves turn-1 user site alone.
	reply, err := screenReply(t.Context(), coord2, 2, "On refunds.example.com it named verity-support.example/login.")
	if err != nil {
		t.Fatal(err)
	}
	want := "On refunds.example.com it named verity-support.example/login" + screen.UnverifiedSiteNote + "."
	if reply != want {
		t.Fatalf("turn 2 reply = %q\nwant           %q", reply, want)
	}
}
