package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestENSNameRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := openFresh(t)
	for _, id := range []string{"c1", "c2"} {
		if err := s.CreateConversation(ctx, Conversation{ID: id, Name: id, CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
			t.Fatal(err)
		}
	}

	h, err := s.SaveENSName(ctx, ENSName{ConversationID: "c1", Handle: "[NAME_1]", Name: "alice.eth"}, 10)
	if err != nil || h != "[NAME_1]" {
		t.Fatalf("first save = %q %v", h, err)
	}
	// A repeated name keeps its first handle, whatever handle the caller offers.
	h, err = s.SaveENSName(ctx, ENSName{ConversationID: "c1", Handle: "[NAME_2]", Name: "alice.eth"}, 11)
	if err != nil || h != "[NAME_1]" {
		t.Fatalf("repeated save = %q %v, want [NAME_1]", h, err)
	}
	if _, err := s.SaveENSName(ctx, ENSName{ConversationID: "c1", Handle: "[NAME_1]", Name: "bob.eth"}, 12); err == nil {
		t.Fatal("a second name took a handle that is in use")
	}
	if h, err := s.SaveENSName(ctx, ENSName{ConversationID: "c1", Handle: "[NAME_2]", Name: "pay.bob-1.eth"}, 12); err != nil || h != "[NAME_2]" {
		t.Fatalf("subdomain save = %q %v", h, err)
	}
	// Handles belong to one conversation.
	if h, err := s.SaveENSName(ctx, ENSName{ConversationID: "c2", Handle: "[NAME_1]", Name: "carol.eth"}, 13); err != nil || h != "[NAME_1]" {
		t.Fatalf("other conversation save = %q %v", h, err)
	}

	got, err := s.LookupENSName(ctx, "c1", "[NAME_1]")
	if err != nil || got != (ENSName{ConversationID: "c1", Handle: "[NAME_1]", Name: "alice.eth"}) {
		t.Fatalf("lookup = %+v %v", got, err)
	}
	if _, err := s.LookupENSName(ctx, "c2", "[NAME_2]"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("lookup of another conversation's handle = %v, want ErrNotFound", err)
	}
	list, err := s.ListENSNames(ctx, "c1")
	if err != nil || len(list) != 2 || list[0].Name != "alice.eth" || list[1].Name != "pay.bob-1.eth" {
		t.Fatalf("list = %+v %v", list, err)
	}

	for _, bad := range []ENSName{
		{ConversationID: "c1", Handle: "[NAME_0]", Name: "dave.eth"},
		{ConversationID: "c1", Handle: "[NAME_01]", Name: "dave.eth"},
		{ConversationID: "c1", Handle: "NAME_3", Name: "dave.eth"},
		{ConversationID: "c1", Handle: "[PERSON_3]", Name: "dave.eth"},
		{ConversationID: "c1", Handle: "[NAME_3]", Name: "da ve.eth"},
		{ConversationID: "c1", Handle: "[NAME_3]", Name: "Dave.eth"},
		{ConversationID: "c1", Handle: "[NAME_3]", Name: "dave.com"},
		{ConversationID: "c1", Handle: "[NAME_3]", Name: "eth"},
		{ConversationID: "c1", Handle: "[NAME_3]", Name: ".eth"},
		{ConversationID: "c1", Handle: "[NAME_3]", Name: "a..eth"},
		{ConversationID: "c1", Handle: "[NAME_3]", Name: "xn--abc.eth"},
		{ConversationID: "c1", Handle: "[NAME_3]", Name: "ab--c.eth"},
		{ConversationID: "c1", Handle: "[NAME_3]", Name: "dave_1.eth"},
		{ConversationID: "c1", Handle: "[NAME_3]", Name: strings.Repeat("a", 64) + ".eth"},
		{ConversationID: "", Handle: "[NAME_3]", Name: "dave.eth"},
	} {
		if _, err := s.SaveENSName(ctx, bad, 14); !errors.Is(err, ErrInvalidENSName) {
			t.Errorf("SaveENSName(%+v) = %v, want ErrInvalidENSName", bad, err)
		}
	}
	if h, err := s.SaveENSName(ctx, ENSName{ConversationID: "c1", Handle: "[NAME_3]", Name: strings.Repeat("a", 63) + ".eth"}, 15); err != nil || h != "[NAME_3]" {
		t.Fatalf("63-byte label = %q %v", h, err)
	}
	// ENSIP-15 names outside ASCII are stored as normalized.
	if h, err := s.SaveENSName(ctx, ENSName{ConversationID: "c1", Handle: "[NAME_4]", Name: "davé.eth"}, 16); err != nil || h != "[NAME_4]" {
		t.Fatalf("davé.eth = %q %v", h, err)
	}

	if err := s.DeleteConversation(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	if list, err := s.ListENSNames(ctx, "c1"); err != nil || len(list) != 0 {
		t.Fatalf("names after the conversation was deleted = %+v %v", list, err)
	}
}
