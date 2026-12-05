package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestExternalHandleSourcesAndPaymentOffers(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	conv := Conversation{ID: "conv_offers_1", Name: "Offers", CreatedAtMs: 100, UpdatedAtMs: 100}
	if err := s.CreateConversation(ctx, conv); err != nil {
		t.Fatal(err)
	}

	// First provenance wins (untrusted_web cannot later be upgraded to document).
	if err := s.SaveExternalHandleSources(ctx, []ExternalHandleSource{
		{ConversationID: conv.ID, Handle: "[EXT_ADDR_1]", SourceKind: ExternalSourceUntrustedWeb, SourceLabel: "external website", CreatedAtMs: 110},
		{ConversationID: conv.ID, Handle: "[AMT_1]", SourceKind: ExternalSourceDocument, SourceRef: "doc_1", SourceLabel: "invoice.pdf", CreatedAtMs: 110},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveExternalHandleSources(ctx, []ExternalHandleSource{
		{ConversationID: conv.ID, Handle: "[EXT_ADDR_1]", SourceKind: ExternalSourceDocument, SourceLabel: "invoice.pdf", CreatedAtMs: 120},
	}); err != nil {
		t.Fatal(err)
	}
	src, ok, err := s.GetExternalHandleSource(ctx, conv.ID, "[EXT_ADDR_1]")
	if err != nil || !ok || src.SourceKind != ExternalSourceUntrustedWeb {
		t.Fatalf("handle source = %+v, %v, %v; want untrusted_web", src, ok, err)
	}

	offer := PaymentOffer{
		ID:                "offer_00000000000000000000000000000001",
		ConversationID:    conv.ID,
		TurnID:            "turn_1",
		ChainID:           11155111,
		RecipientAddress:  "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",
		RecipientHandle:   "[EXT_ADDR_2]",
		RecipientSource:   "From invoice.pdf",
		RecipientExternal: true,
		AmountDecimal:     "350",
		AmountHandle:      "[AMT_1]",
		AmountSource:      "From invoice.pdf",
		Asset:             "USDC",
		Warnings:          []string{"external_recipient"},
		CreatedAtMs:       200,
		UpdatedAtMs:       200,
	}
	if err := s.CreatePaymentOffer(ctx, offer); err != nil {
		t.Fatal(err)
	}
	if err := s.BindPaymentOffersToMessage(ctx, "turn_1", "msg_1"); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetPaymentOffer(ctx, offer.ID)
	if err != nil || got.MessageID != "msg_1" || !got.RecipientExternal || len(got.Warnings) != 1 {
		t.Fatalf("get offer = %+v, %v", got, err)
	}

	// Single-use confirmation succeeds once and rejects replays.
	if err := s.MarkPaymentOfferConfirmed(ctx, offer.ID, "draft_abc", 300); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkPaymentOfferConfirmed(ctx, offer.ID, "draft_def", 301); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second confirm err = %v, want ErrNotFound", err)
	}
	if err := s.MarkPaymentOfferDismissed(ctx, offer.ID, 302); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dismiss after confirm err = %v, want ErrNotFound", err)
	}

	// DeleteConversation cascades both tables.
	if err := s.DeleteConversation(ctx, conv.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetPaymentOffer(ctx, offer.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("offer survived conversation delete: %v", err)
	}
	if _, ok, err := s.GetExternalHandleSource(ctx, conv.ID, "[AMT_1]"); err != nil || ok {
		t.Fatalf("source survived conversation delete: ok=%v err=%v", ok, err)
	}
}
