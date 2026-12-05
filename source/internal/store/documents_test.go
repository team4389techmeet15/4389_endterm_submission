package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestDocumentsCRUDAndCascadeDelete(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if err := s.CreateConversation(ctx, Conversation{ID: "c1", Name: "Docs 1", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateConversation(ctx, Conversation{ID: "c2", Name: "Docs 2", CreatedAtMs: 2, UpdatedAtMs: 2}); err != nil {
		t.Fatal(err)
	}

	d1 := DocumentRecord{
		ID: "doc_00000000000000000000000000000001", ConversationID: "c1", Name: "invoice.pdf",
		SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SizeBytes: 1234,
		Kind: "pdf", State: "read", Engine: "goliteparse", PagesJSON: `[{"number":1}]`, CreatedAtMs: 100,
	}
	d2 := DocumentRecord{
		ID: "doc_00000000000000000000000000000002", ConversationID: "c1", Name: "notes.md",
		SHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", SizeBytes: 42,
		Kind: "text", State: "read", Engine: "utf8-text", PagesJSON: `[{"number":1}]`, CreatedAtMs: 200,
	}
	dOther := DocumentRecord{
		ID: "doc_00000000000000000000000000000003", ConversationID: "c2", Name: "other.pdf",
		SHA256: d1.SHA256, SizeBytes: 1234, Kind: "pdf", State: "read", CreatedAtMs: 300,
	}
	for _, d := range []DocumentRecord{d1, d2, dOther} {
		if err := s.SaveDocument(ctx, d); err != nil {
			t.Fatalf("SaveDocument %s: %v", d.ID, err)
		}
	}

	got, err := s.GetDocument(ctx, d1.ID)
	if err != nil || got.Name != "invoice.pdf" || got.PagesJSON != `[{"number":1}]` {
		t.Fatalf("GetDocument = %+v, %v", got, err)
	}
	list, err := s.ListDocuments(ctx, "c1")
	if err != nil || len(list) != 2 || list[0].ID != d1.ID || list[1].ID != d2.ID {
		t.Fatalf("ListDocuments = %+v, %v", list, err)
	}
	found, ok, err := s.FindReadDocumentBySHA256(ctx, "c1", d1.SHA256)
	if err != nil || !ok || found.ID != d1.ID {
		t.Fatalf("FindReadDocumentBySHA256 = (%+v, %v, %v)", found, ok, err)
	}
	// Deleting c1 cascades only c1's documents; c2's document survives.
	if err := s.DeleteConversation(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetDocument(ctx, d1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after conversation delete, got %v", err)
	}
	if _, err := s.GetDocument(ctx, dOther.ID); err != nil {
		t.Fatalf("other conversation's document deleted: %v", err)
	}
}
