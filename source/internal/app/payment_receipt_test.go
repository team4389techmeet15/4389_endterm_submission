package app

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

type receiptSaveStub struct {
	name, text string
	saved      bool
	err        error
	calls      int
}

func (s *receiptSaveStub) SaveReceipt(_ context.Context, name, text string) (bool, error) {
	s.name, s.text = name, text
	s.calls++
	return s.saved, s.err
}

// receiptPreviewStub lays the receipt out itself, as the macOS shell does.
type receiptPreviewStub struct {
	receiptSaveStub
	doc ReceiptDocument
}

func (s *receiptPreviewStub) OpenReceipt(_ context.Context, name string, doc ReceiptDocument) (bool, error) {
	s.name, s.doc = name, doc
	s.calls++
	return s.saved, s.err
}

func receiptFixture() receiptView {
	return receiptView{ReviewID: "review-export", TxHash: "0x" + strings.Repeat("5e", 32), Status: "succeeded", ChainID: core.Sepolia,
		ActualFeeWei: "468000000000000", BlockNumber: 42, Confirmations: 3, EffectiveGasPriceWei: "22300000000", LogFindings: []string{}, PrivateNote: "private-note-canary",
		Details: &paymentDetailsView{Transfer: true, Allowance: true, From: core.Address{0x11}.Checksum(), Legs: []reviewLegView{{ID: "record", To: core.Address{0x22}.Checksum(), Name: "recipient.eth", Amount: "0.01", Asset: "ETH"}}}}
}

func TestPaymentReceiptExportCarriesPrivateNoteOnlyWhenLeftOnView(t *testing.T) {
	r := receiptFixture()
	if text := paymentReceiptText(r); !strings.Contains(text, "Private note: "+r.PrivateNote) {
		t.Fatalf("opted-in private note missing from exported receipt:\n%s", text)
	}
	r.PrivateNote = ""
	text := paymentReceiptText(r)
	for _, want := range []string{r.TxHash, "Total: 0.010468 ETH", "Network fee: 0.000468 ETH", "Block: 42", "Confirmations: 3", "Paid by: Delegate key"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in exported receipt", want)
		}
	}
	if strings.Contains(text, "Private note") {
		t.Fatal("private note line without a note")
	}
	r.Status = "reverted"
	if !strings.Contains(paymentReceiptText(r), "Status: reverted") || strings.Contains(paymentReceiptText(r), "Total:") || !strings.Contains(paymentReceiptText(r), "Requested: 0.01 ETH") {
		t.Fatal("failed transfer misrepresented")
	}
}

func TestDownloadPaymentReceiptUsesStoredFactsAndNativeSave(t *testing.T) {
	h := newTestHarness(t)
	saver := &receiptSaveStub{saved: true}
	h.api.receiptSaver = saver
	r := receiptFixture()
	data, err := json.Marshal(eventPayload{ReviewID: r.ReviewID, Receipt: &r})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.store.InsertEvent(t.Context(), store.Event{ID: "receipt-event", ConversationID: newConversation(t, h), Kind: store.EventConfirmed, SubjectID: r.ReviewID, PayloadJSON: string(data)})
	if err != nil {
		t.Fatal(err)
	}
	noNote := r
	noNote.PrivateNote = ""
	out, err := h.api.DownloadPaymentReceipt(t.Context(), DownloadPaymentReceiptRequest{ID: r.ReviewID})
	if err != nil || !out.Saved || out.OpenedInPreview || saver.calls != 1 || saver.name != "verity-receipt-5e5e5e5e5e5e.pdf" || saver.text != paymentReceiptText(noNote) {
		t.Fatalf("save = %+v, %v, stub %+v", out, err, saver)
	}
	if strings.Contains(saver.text, r.PrivateNote) {
		t.Fatal("private note exported without the user opting in")
	}
	// The stored note goes on the receipt only when the user ticks the box for it.
	if _, err := h.api.DownloadPaymentReceipt(t.Context(), DownloadPaymentReceiptRequest{ID: r.ReviewID, IncludePrivateNote: true}); err != nil || !strings.Contains(saver.text, "Private note: "+r.PrivateNote) {
		t.Fatalf("opted-in note missing: %v\n%s", err, saver.text)
	}
	saver.calls = 1
	// A shell that opens the receipt in Preview (macOS) says so, and only when it opened it.
	preview := &receiptPreviewStub{receiptSaveStub: receiptSaveStub{saved: true}}
	h.api.receiptSaver = preview
	if out, err := h.api.DownloadPaymentReceipt(t.Context(), DownloadPaymentReceiptRequest{ID: r.ReviewID}); err != nil || !out.Saved || !out.OpenedInPreview ||
		preview.name != "verity-receipt-5e5e5e5e5e5e.pdf" || !reflect.DeepEqual(preview.doc, receiptDocument(noNote)) || preview.doc.Note != "" {
		t.Fatalf("preview = %+v, %v, doc %+v", out, err, preview.doc)
	}
	if _, err := h.api.DownloadPaymentReceipt(t.Context(), DownloadPaymentReceiptRequest{ID: r.ReviewID, IncludePrivateNote: true}); err != nil || preview.doc.Note != r.PrivateNote {
		t.Fatalf("opted-in preview note = %q, %v", preview.doc.Note, err)
	}
	preview.saved = false
	if out, _ := h.api.DownloadPaymentReceipt(t.Context(), DownloadPaymentReceiptRequest{ID: r.ReviewID}); out.OpenedInPreview {
		t.Fatal("an unopened receipt reported as opened in Preview")
	}
	h.api.receiptSaver = saver
	if _, err := h.api.DownloadPaymentReceipt(t.Context(), DownloadPaymentReceiptRequest{ID: "unknown"}); err == nil || saver.calls != 1 {
		t.Fatal("unknown payment opened save dialog")
	}
	saver.saved = false
	if out, err := h.api.DownloadPaymentReceipt(t.Context(), DownloadPaymentReceiptRequest{ID: r.ReviewID}); err != nil || out.Saved {
		t.Fatalf("cancel = %+v, %v", out, err)
	}
	saver.err = errors.New("synthetic write error")
	if _, err := h.api.DownloadPaymentReceipt(t.Context(), DownloadPaymentReceiptRequest{ID: r.ReviewID}); err == nil || strings.Contains(err.Error(), "synthetic") {
		t.Fatalf("unsafe or missing save error: %v", err)
	}
}

// The laid-out receipt carries the same public facts as the text one, and the note only when
// it was left on the view.
func TestReceiptDocumentFormatsPublicFacts(t *testing.T) {
	r := receiptFixture()
	if doc := receiptDocument(r); doc.Note != r.PrivateNote {
		t.Fatalf("opted-in note = %q", doc.Note)
	}
	r.PrivateNote = ""
	doc := receiptDocument(r)
	want := ReceiptDocument{
		Network: "Sepolia", Chain: "CHAIN 11155111", Status: "Succeeded", Successful: true,
		FromLabel: "Your wallet", FromAddress: r.Details.From, ToLabel: "recipient.eth", ToAddress: r.Details.Legs[0].To,
		Lines: []ReceiptLine{{"Transfer", "0.01 ETH"}, {"Network fee", "0.000468 ETH"}}, Total: "0.010468 ETH",
		Block: "#42", Gas: "22.3 gwei", Confirms: "3", PaidBy: "Delegate key", TxHash: r.TxHash,
		Footer: "VERIFY THIS HASH ON A SEPOLIA BLOCK EXPLORER",
	}
	if !reflect.DeepEqual(doc, want) {
		t.Fatalf("doc = %+v\nwant  %+v", doc, want)
	}
	if raw, _ := json.Marshal(doc); strings.Contains(string(raw), "private-note-canary") || strings.Contains(string(raw), `"note"`) {
		t.Fatal("private note entered the receipt document")
	}
	r.Status, r.BlockNumber = "reverted", 1_234_567
	doc = receiptDocument(r)
	if doc.Status != "Reverted" || doc.Successful || doc.Total != "" || doc.Lines[0].Amount != "Requested 0.01 ETH" || doc.Block != "#1,234,567" {
		t.Fatalf("reverted doc = %+v", doc)
	}
}
