package app

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/cards"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/store"
)

func TestCardsLocalChatAndImport(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()
	call := func(req CardsRequest) CardsResponse {
		t.Helper()
		out, err := h.api.Cards(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	call(CardsRequest{Action: "add", Provider: "sample_a", Nickname: "Travel"})
	profiles := call(CardsRequest{Action: "list"})
	if len(profiles.Providers) != len(cards.Providers()) || len(profiles.Profiles) != 1 {
		t.Fatalf("profiles %+v", profiles)
	}
	id := profiles.Profiles[0].ID
	csv := cards.Header + "\nsample-1,2025-10-01,purchase,USD,25.50\nsample-2,2025-10-01,refund,USD,5.25\nsample-3,2025-10-02,hold,USD,8.00\nsample-4,2025-10-02,decline,USD,7.00\nsample-5,2025-10-02,purchase,EUR,12.30\nsample-6,2025-10-02,purchase,EUR,12.30"
	preview := call(CardsRequest{Action: "preview", ProfileID: id, CSV: csv}).Preview
	if preview.From != "2025-10-01" || preview.To != "2025-10-02" || len(preview.Rows) != 6 {
		t.Fatalf("preview %+v", preview)
	}
	if _, err := h.api.Cards(ctx, CardsRequest{Action: "save", ProfileID: id, CSV: csv + "\n", Digest: preview.Digest}); err == nil {
		t.Fatal("saved changed preview")
	}
	req := CardsRequest{Action: "save", ProfileID: id, CSV: csv, Digest: preview.Digest}
	call(req)
	if got := call(req).Message; !strings.Contains(got, "already imported") {
		t.Fatal(got)
	}
	overlap := cards.Header + "\nsample-7,2025-10-02,purchase,USD,3.00\nsample-1,2025-10-01,purchase,USD,25.50"
	preview2 := call(CardsRequest{Action: "preview", ProfileID: id, CSV: overlap}).Preview
	if _, err := h.api.Cards(ctx, CardsRequest{Action: "save", ProfileID: id, CSV: overlap, Digest: preview2.Digest}); err == nil {
		t.Fatal("accepted overlap")
	}
	report := call(CardsRequest{Action: "report", ProfileID: id}).Report
	if report.Count != 6 || len(report.Totals) != 2 || report.Totals[0].Purchases != 2460 || report.Totals[1].Holds != 800 {
		t.Fatalf("report %+v", report)
	}

	if got := runDefiTool(t, h, "cards_totals", `{"card":"Sample Card A"}`); !strings.Contains(got, `"purchases":"25.5 USD","refunds":"5.25 USD","holds":"8 USD"`) ||
		!strings.Contains(got, `"purchases":"24.6 EUR"`) || !strings.Contains(got, `"activity_rows":6`) {
		t.Fatal(got)
	}
	// The card tools name no real issuer and link to no issuer site.
	for _, p := range cards.Providers() {
		if !strings.HasPrefix(p.Name, "Sample Card ") {
			t.Fatalf("provider %q is not a sample", p.Name)
		}
	}
	conv, err := h.api.CreateConversation(ctx, CreateConversationRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: conv.Conversation.ID, Text: "my card security code is 123", RequestID: "cards-three"}); err == nil {
		t.Fatal("accepted a card credential")
	}
	if msgs, err := h.store.ListMessages(ctx, conv.Conversation.ID); err != nil || len(msgs) != 0 {
		t.Fatalf("a refused card credential was stored: %v %v", msgs, err)
	}
	if len(h.browser.openedLinks) != 0 {
		t.Fatal("a card tool automatically opened a link")
	}
	call(CardsRequest{Action: "add", Provider: "sample_a", Nickname: "Daily"})
	if got := runDefiTool(t, h, "cards_import", `{"card":"sample_a"}`); !strings.Contains(got, "Daily") || !strings.Contains(got, "Travel") {
		t.Fatalf("an ambiguous card = %s", got)
	}
	call(CardsRequest{Action: "delete_import", ProfileID: id, Digest: preview.Digest})
	if got := call(CardsRequest{Action: "report", ProfileID: id}).Report.Count; got != 0 {
		t.Fatalf("delete left %d rows", got)
	}
}

func TestCardSimulationReviewRecovery(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()
	if _, err := h.api.Cards(ctx, CardsRequest{Action: "add", Provider: "sample_a", Nickname: "Travel"}); err != nil {
		t.Fatal(err)
	}
	profiles, err := h.store.CardProfiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id := profiles[0].ID
	call := func(action, change, review string) CardsResponse {
		t.Helper()
		out, err := h.api.Cards(ctx, CardsRequest{Action: action, ProfileID: id, DemoAction: change, ReviewID: review, LimitMinor: 2500})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	call("demo_link", "", "")
	freeze := call("demo_prepare", "freeze", "").Review.ID
	limit := call("demo_prepare", "limit", "").Review.ID
	call("demo_apply", "", freeze)
	stateBefore, _ := h.store.CardDemo(ctx, id)
	if !call("demo_apply", "", freeze).Demo.Frozen {
		t.Fatal("did not recover the reviewed change")
	}
	if stateAfter, _ := h.store.CardDemo(ctx, id); stateAfter != stateBefore {
		t.Fatal("retry changed state")
	}
	if got := call("demo_apply", "", limit).Message; !strings.Contains(got, "Prepare a new review") {
		t.Fatal(got)
	}
	h.prompter.confirmAllow = false
	cancelled := call("demo_prepare", "unfreeze", "").Review.ID
	if got := call("demo_apply", "", cancelled).Message; !strings.Contains(got, "cancelled") {
		t.Fatal(got)
	}
	expiring := call("demo_prepare", "unfreeze", "").Review.ID
	h.advance(3 * time.Minute)
	if got := call("demo_apply", "", expiring).Message; !strings.Contains(got, "expired") {
		t.Fatal(got)
	}
	h.prompter.confirmAllow = true
	limitArgs := `{"action":"limit","card":"Sample Card A","limit_usd":"25.00"}`
	if got := runDefiTool(t, h, "cards_simulate", limitArgs); !strings.Contains(got, `"status":"applied"`) || !strings.Contains(got, `"daily_limit":"25 USD"`) {
		t.Fatal(got)
	}
	applied, _ := h.store.CardDemo(ctx, id)
	if got := runDefiTool(t, h, "cards_simulate", limitArgs); !strings.Contains(got, `"status":"applied"`) {
		t.Fatalf("the same call did not recover its simulated review: %q", got)
	}
	if again, _ := h.store.CardDemo(ctx, id); again != applied {
		t.Fatal("repeating the call changed the simulated card again")
	}
	if got := runDefiTool(t, h, "cards_list", `{}`); !strings.Contains(got, `"simulated_issuer":{"frozen":true,"daily_limit":"25 USD"}`) {
		t.Fatal(got)
	}

	beforeUnlink := call("demo_prepare", "limit", "").Review.ID
	call("demo_unlink", "", "")
	call("demo_link", "", "")
	if got := call("demo_apply", "", beforeUnlink).Message; !strings.Contains(got, "Prepare a new review") {
		t.Fatal(got)
	}
	if last, _ := h.store.CardDemo(ctx, id); last.LimitMinor != 2500 || !last.Frozen {
		t.Fatalf("unexpected result %+v", last)
	}
	if _, err := h.store.CardDemoReview(ctx, id, "unknown"); err != store.ErrNotFound {
		t.Fatalf("lookup error %v", err)
	}
}

// cards_import saves the bundled synthetic statement only after the native dialog, and a
// repeat changes nothing. cards_totals hides card amounts behind handles in a strict mode.
func TestCardsImportAndMaskedTotals(t *testing.T) {
	h := newTestHarness(t)
	ctx := t.Context()
	if _, err := h.api.Cards(ctx, CardsRequest{Action: "add", Provider: "sample_b", Nickname: "Travel"}); err != nil {
		t.Fatal(err)
	}
	h.prompter.confirmAllow = false
	{
		s := &toolScope{api: h.api, turnID: "turn_card_decline", out: newResultBuilder(thread.ModeLocalStandard, nil, 1)}
		if _, err := s.cardsImport(ctx, json.RawMessage(`{"card":"travel"}`)); !errors.As(err, &declinedError{}) || tableRows(t, h.store, "card_activity") != 0 {
			t.Fatalf("declined import err = %v (rows=%d), want declinedError", err, tableRows(t, h.store, "card_activity"))
		}
	}
	h.prompter.confirmAllow = true
	if got := runDefiTool(t, h, "cards_import", `{"card":"Travel"}`); !strings.Contains(got, `"status":"imported","activity_rows":5`) {
		t.Fatalf("import = %s", got)
	}
	if got := runDefiTool(t, h, "cards_import", `{"card":"Travel"}`); !strings.Contains(got, `"status":"already_imported"`) {
		t.Fatalf("repeat import = %s", got)
	}
	if got := runDefiTool(t, h, "cards_import", `{"card":"Daily"}`); got != "<nil>" && !strings.Contains(got, "card_not_found") {
		t.Fatalf("unknown card = %s", got)
	}
	if len(h.prompter.confirmReqs) != 3 {
		t.Fatalf("%d dialogs, want one per import", len(h.prompter.confirmReqs))
	}

	coord, text, err := h.api.screenUserTurn(ctx, newConversation(t, h), 1, "How much did I spend on my cards?", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	scope := toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeHostedStrict, coord, 1), screened: text, seq: 1}
	got, err := scope.cardsTotals(ctx, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "25.5") || strings.Contains(string(got), "12.3") || !regexp.MustCompile(`"purchases":"\[AMT_[1-9][0-9]*\] USD"`).Match(got) {
		t.Fatalf("masked totals = %s", got)
	}
}
