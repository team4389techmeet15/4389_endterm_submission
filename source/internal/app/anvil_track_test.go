package app

import (
	"encoding/hex"
	"slices"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/store"
)

// TestTrackPaymentReturnsTheReceiptOfASettledPayment lets the background tracker that the
// wallet answer starts settle a payment on a real Anvil node first. A later TrackPayment,
// as the payment card makes, still returns the stored receipt. The chat records the
// approval, the wallet's transaction and its confirmation as app events, in that order.
func TestTrackPaymentReturnsTheReceiptOfASettledPayment(t *testing.T) {
	p := approveOnAnvil(t)
	tx := p.sendFromWallet(t)
	p.answer(t, tx)
	waitLong(t, "the background tracker to settle the payment", p.url, 30*time.Second, func() bool {
		d, err := p.f.h.api.executionStore.GetExecution(t.Context(), p.review)
		return err == nil && d.Attempts[0].State == attempt.Final
	})
	out, err := p.f.h.api.TrackPayment(t.Context(), PaymentIDRequest{ID: p.review})
	if err != nil {
		t.Fatalf("TrackPayment: %v", err)
	}
	if out.State != attempt.Final || out.Receipt == nil || out.Receipt.Status != "succeeded" || out.Pending != nil {
		t.Fatalf("TrackPayment of a settled payment = state %s, receipt %+v, pending %+v", out.State, out.Receipt, out.Pending)
	}
	f := &followFixture{h: p.f.h, conv: p.f.conv}
	hash := "0x" + hex.EncodeToString(tx[:])
	f.waitEvent(t, store.EventConfirmed, p.review+"/"+hash)
	var kinds []store.EventKind
	for _, e := range f.events(t) {
		kinds = append(kinds, e.Kind)
	}
	if want := []store.EventKind{store.EventApproved, store.EventSubmitted, store.EventConfirmed}; !slices.Equal(kinds, want) {
		t.Fatalf("events = %v, want %v", kinds, want)
	}
	if e := f.event(t, store.EventSubmitted, p.review+"/"+hash); strings.Contains(e.ModelText, hash[2:]) || !strings.Contains(e.ModelText, "[EXT_TX_") {
		t.Fatalf("submitted event = %+v", e)
	}
}
