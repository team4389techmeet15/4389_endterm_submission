package store

import (
	"context"
	"errors"
	"testing"
)

// Pages are numbered per conversation, so [PAGE_1] of one chat never names a page of
// another, and a page is stored only for a turn of its own conversation.
func TestWebPagesAreNumberedPerConversation(t *testing.T) {
	ctx := context.Background()
	s, _ := openTurnStore(t)
	startTestTurn(t, s, "turn-1", true)
	if err := s.CreateConversation(ctx, Conversation{ID: "conv-2", Name: "Other", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.StartTurn(ctx, TurnStart{
		ConversationID: "conv-2",
		User:           Message{Role: RoleUser, TurnID: "turn-b", Text: "x", Status: StatusComplete},
		Assistant:      Message{Role: RoleAssistant, TurnID: "turn-b", Status: StatusStreaming},
		Turn:           &NewTurn{ConfigHash: "h", ScreenedUserText: "x"},
		Bind:           &ConversationBinding{ConnectionID: "m-local", Fingerprint: "fp", Label: "Local"},
	}); err != nil {
		t.Fatal(err)
	}

	page := WebPage{ConversationID: "conv-1", TurnID: "turn-1", Kind: WebPageFetched, SourceRef: "[URL_1]", Title: "Guide",
		BlocksJSON: `[{"h":1,"t":"Guide"},{"t":"Body"}]`, TextBytes: 10, Truncated: true, CreatedMs: 7}
	for want := 1; want <= 2; want++ {
		n, err := s.SaveWebPage(ctx, page)
		if err != nil || n != want {
			t.Fatalf("save %d = %d, %v", want, n, err)
		}
	}
	other := page
	other.ConversationID, other.TurnID, other.Kind, other.SourceRef = "conv-2", "turn-b", WebPageSearch, ""
	if n, err := s.SaveWebPage(ctx, other); err != nil || n != 1 {
		t.Fatalf("first page of another chat = %d, %v", n, err)
	}

	got, err := s.GetWebPage(ctx, "conv-1", 2)
	if err != nil || got.TurnID != "turn-1" || got.Kind != WebPageFetched || got.SourceRef != "[URL_1]" || got.Title != "Guide" ||
		got.BlocksJSON != page.BlocksJSON || got.TextBytes != 10 || !got.Truncated || got.CreatedMs != 7 {
		t.Fatalf("page = %+v, %v", got, err)
	}
	if _, err := s.GetWebPage(ctx, "conv-2", 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("page 2 of a chat with one page: %v", err)
	}
	if list, err := s.ListWebPages(ctx, "conv-1"); err != nil || len(list) != 2 || list[1].N != 2 || list[1].TurnID != "turn-1" {
		t.Fatalf("list = %+v, %v", list, err)
	}

	// A turn of another conversation cannot store a page here.
	cross := page
	cross.TurnID = "turn-b"
	if _, err := s.SaveWebPage(ctx, cross); !errors.Is(err, ErrNotFound) {
		t.Fatalf("page saved for another chat's turn: %v", err)
	}
	for _, bad := range []WebPage{{ConversationID: "conv-1", TurnID: "turn-1", Kind: "file", BlocksJSON: "[]"},
		{ConversationID: "conv-1", TurnID: "turn-1", Kind: WebPageFetched, BlocksJSON: "{"}} {
		if _, err := s.SaveWebPage(ctx, bad); err == nil {
			t.Fatalf("invalid page %+v saved", bad)
		}
	}

	// Deleting a conversation deletes its pages.
	if err := s.DeleteConversation(ctx, "conv-2"); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM web_pages WHERE conversation_id = 'conv-2'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d pages left after delete, %v", left, err)
	}
}

// A conversation keeps its KeepWebPages newest pages. Older pages are deleted when a new page
// is saved, except the pages of the saving turn, which stay readable while it runs; numbers
// go on from the newest, so a handle never names a different page.
func TestWebPagesKeepTheNewest(t *testing.T) {
	ctx := context.Background()
	s, _ := openTurnStore(t)
	startTestTurn(t, s, "turn-1", true)
	page := WebPage{ConversationID: "conv-1", TurnID: "turn-1", Kind: WebPageFetched, BlocksJSON: `[{"t":"Body"}]`, TextBytes: 4, CreatedMs: 1}
	last := 0
	save := func(turnID string, count int) {
		t.Helper()
		for i := 0; i < count; i++ {
			p := page
			p.TurnID = turnID
			n, err := s.SaveWebPage(ctx, p)
			if err != nil || n != last+1 {
				t.Fatalf("save in %s = %d, %v", turnID, n, err)
			}
			last = n
		}
	}
	save("turn-1", 3)
	if _, err := s.db.ExecContext(ctx, `UPDATE turns SET state = 'answered' WHERE id = 'turn-1'`); err != nil {
		t.Fatal(err)
	}
	startTestTurn(t, s, "turn-2", false)
	save("turn-2", KeepWebPages)
	list, err := s.ListWebPages(ctx, "conv-1")
	if err != nil || len(list) != KeepWebPages || list[0].N != last-KeepWebPages+1 || list[0].TurnID != "turn-2" || list[0].CreatedMs != 1 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if _, err := s.GetWebPage(ctx, "conv-1", 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dropped page of the earlier turn: %v", err)
	}
	// The running turn's own pages stay past the limit.
	save("turn-2", 2)
	if list, err := s.ListWebPages(ctx, "conv-1"); err != nil || len(list) != KeepWebPages+2 || list[len(list)-1].N != last {
		t.Fatalf("list after more pages of the same turn = %+v, %v", list, err)
	}
}
