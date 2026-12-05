package store

import (
	"path/filepath"
	"testing"
)

func TestContactDetailsSurviveRestartAndUpdate(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	c := Contact{ID: "contact-a", Label: "Alice", LabelKey: "alice", Address: "0x373b00000000000000000000000000000000dd9a", ConfirmedAtMs: 10, CreatedAtMs: 10, Note: "Dinner split", Favourite: true, ENS: "alice.eth", Source: "settings"}
	if err = s.AddContact(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows, err := s.ListContacts(ctx)
	if err != nil || len(rows) != 1 || rows[0] != c {
		t.Fatalf("restored: %+v %v", rows, err)
	}
	c.Note = "Travel"
	c.Favourite = false
	if err = s.UpdateContact(ctx, c); err != nil {
		t.Fatal(err)
	}
	rows, err = s.ListContacts(ctx)
	if err != nil || rows[0] != c {
		t.Fatalf("updated: %+v %v", rows, err)
	}
}
