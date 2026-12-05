package app

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

func demoPaymentURL(value string) string {
	to := (core.Address{0xab, 0xcd}).Checksum()
	return "accesslayer://pay/demo?uri=" + url.QueryEscape("ethereum:"+to+"@11155111?value="+value)
}

func TestIncomingPaymentValidation(t *testing.T) {
	got, err := parseIncomingPayment(demoPaymentURL("50000000000000"))
	if err != nil || got.ChainID != 11155111 || got.ValueWei != "50000000000000" || got.To != (core.Address{0xab, 0xcd}).Checksum() {
		t.Fatalf("payment = %+v, %v", got, err)
	}
	to := (core.Address{0xab, 0xcd}).Checksum()
	for _, inner := range []string{
		"https://example.com/payment", "ethereum:" + to,
		"ethereum:" + to + "@1?value=1", "ethereum:" + to + "@31337?value=1",
		"ethereum:" + to + "@11155111?value=0", "ethereum:" + to + "@11155111?value=-1",
		"ethereum:" + to + "@11155111?value=1&value=2", "ethereum:" + to + "@11155111?value=1&gas=21000",
		"ethereum:" + to + "@11155111/approve?address=" + to + "&uint256=1",
		"ethereum:" + to + "@11155111/transfer?address=" + to + "&uint256=1",
		"ethereum:alice.eth@11155111?value=1", "ethereum:" + strings.Repeat("0", 42) + "@11155111?value=1",
		"ethereum:" + to + "@11155111?value=" + strings.Repeat("9", 79),
	} {
		if _, err := parseIncomingPayment("accesslayer://pay/demo?uri=" + url.QueryEscape(inner)); err == nil || strings.Contains(err.Error(), inner) {
			t.Errorf("unsafe request was accepted or echoed: %q, %v", inner, err)
		}
	}
	valid := demoPaymentURL("1")
	for _, raw := range []string{
		valid + "&send=true", valid + "&uri=x", valid + "#fragment", valid + "#",
		strings.Replace(valid, "//pay/", "//other/", 1), strings.Replace(valid, "/demo?", "/wrong?", 1),
		strings.Replace(valid, "//pay/", "//user:pass@pay/", 1), "accesslayer://pay/demo?uri=%zz",
		strings.Repeat("a", MaxPaymentLinkBytes+1), valid + "\n", string([]byte{0xff}),
	} {
		if _, err := parseIncomingPayment(raw); err == nil {
			t.Errorf("accepted malformed outer link: %q", raw)
		}
	}
}

func TestIncomingPaymentQueueDedupExpiryAndLimit(t *testing.T) {
	now := time.Unix(1000, 0)
	a := New(Dependencies{Clock: func() time.Time { return now }})
	for range 2 {
		if err := OpenPaymentLink(a, demoPaymentURL("1")); err != nil {
			t.Fatal(err)
		}
	}
	first, _ := a.TakePaymentLink(t.Context(), TakePaymentLinkRequest{})
	if !first.Found || first.Link == nil || first.Link.ID == "" {
		t.Fatalf("missing request: %+v", first)
	}
	if got, _ := a.TakePaymentLink(t.Context(), TakePaymentLinkRequest{}); got.Found {
		t.Fatal("duplicate request")
	}
	if err := OpenPaymentLink(a, demoPaymentURL("1")); err != nil {
		t.Fatal(err)
	}
	if got, _ := a.TakePaymentLink(t.Context(), TakePaymentLinkRequest{}); got.Found {
		t.Fatal("replayed request within dedup window")
	}
	now = now.Add(incomingPaymentDedup)
	for i := range incomingPaymentLimit {
		if err := OpenPaymentLink(a, demoPaymentURL(fmt.Sprint(i+1))); err != nil {
			t.Fatal(err)
		}
	}
	if err := OpenPaymentLink(a, demoPaymentURL("99")); err == nil {
		t.Fatal("queue overflow accepted")
	}
	for i := range incomingPaymentLimit {
		item, _ := a.TakePaymentLink(t.Context(), TakePaymentLinkRequest{})
		if item.Link == nil || item.Link.ValueWei != fmt.Sprint(i+1) {
			t.Fatalf("request order: %+v", item)
		}
	}
	if err := OpenPaymentLink(a, demoPaymentURL("50")); err != nil {
		t.Fatal(err)
	}
	now = now.Add(incomingPaymentLifetime)
	item, _ := a.TakePaymentLink(t.Context(), TakePaymentLinkRequest{})
	if !item.Found || item.Link != nil || item.Error == nil || item.Error.Code != "payment_link_expired" {
		t.Fatalf("expired request: %+v", item)
	}
}

func TestIncomingPaymentRefusalAndCancelledRead(t *testing.T) {
	a := New(Dependencies{})
	if err := OpenPaymentLink(a, "bad request"); err == nil {
		t.Fatal("invalid request accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := a.TakePaymentLink(ctx, TakePaymentLinkRequest{}); err == nil {
		t.Fatal("cancelled read succeeded")
	}
	item, _ := a.TakePaymentLink(t.Context(), TakePaymentLinkRequest{})
	if !item.Found || item.Error == nil || item.Link != nil {
		t.Fatalf("missing safe refusal: %+v", item)
	}
}

func TestIncomingPaymentConcurrentDuplicate(t *testing.T) {
	a := New(Dependencies{})
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if err := OpenPaymentLink(a, demoPaymentURL("1")); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	item, _ := a.TakePaymentLink(t.Context(), TakePaymentLinkRequest{})
	if !item.Found {
		t.Fatal("request lost")
	}
	if item, _ := a.TakePaymentLink(t.Context(), TakePaymentLinkRequest{}); item.Found {
		t.Fatal("duplicate request")
	}
}

func TestIncomingPaymentUsesExistingChatNetworkCheck(t *testing.T) {
	h, llama := newGroundingFixture(t, paylinkProposalModel(t))
	if err := OpenPaymentLink(h.api, demoPaymentURL("50000000000000")); err != nil {
		t.Fatal(err)
	}
	item, err := h.api.TakePaymentLink(t.Context(), TakePaymentLinkRequest{})
	if err != nil || item.Link == nil {
		t.Fatalf("request = %+v, %v", item, err)
	}
	conv := newConversation(t, h)
	_, err = h.api.SendChat(t.Context(), SendChatRequest{ConversationID: conv, Text: item.Link.Request, RequestID: "card-wrong-network"})
	if apiCode(err) != "invalid_payment_link" || !strings.Contains(err.Error(), "active network is Anvil") || len(llama.requests()) != 0 {
		t.Fatalf("network refusal = %v, model calls = %d", err, len(llama.requests()))
	}
	if err := h.store.UpsertRPCProfile(t.Context(), store.RPCProfile{
		ID: "grounding", Label: "Sepolia", ChainID: core.Sepolia, SafeOrigin: "http://127.0.0.1:8545",
		SecretRef: "00000000000000000000000000000001", CreatedAtMs: 100, UpdatedAtMs: 100,
	}, true); err != nil {
		t.Fatal(err)
	}
	conv = newConversation(t, h)
	done := sendAndWait(t, h, conv, item.Link.Request, "card-sepolia")
	if done.State != "proposed" {
		t.Fatalf("payment was not drafted: %+v", done)
	}
	_, draft, err := h.api.reloadPayment(t.Context(), turnDraft(t, h, done.TurnID))
	if err != nil || draft.Payment == nil || draft.Payment.ChainID != core.Sepolia || draft.Proposal.Amount != "0.00005" {
		t.Fatalf("payment draft = %+v, %v", draft, err)
	}
}
