package main

import (
	"net/url"
	"testing"

	"accesslayer/internal/app"
	chaincore "accesslayer/internal/core"
)

func TestEarlyPaymentLinksReachCoreOnce(t *testing.T) {
	defer func() { earlyPaymentLinks.links = nil }()
	earlyPaymentLinks.links = nil
	to := (chaincore.Address{0xab, 0xcd}).Checksum()
	raw := "accesslayer://pay/demo?uri=" + url.QueryEscape("ethereum:"+to+"@11155111?value=1")
	openPaymentLink(raw)
	drainPaymentLinks(&core{})
	if len(earlyPaymentLinks.links) != 1 {
		t.Fatal("link lost before API startup")
	}
	a := app.New(app.Dependencies{})
	drainPaymentLinks(&core{api: a})
	item, _ := a.TakePaymentLink(t.Context(), app.TakePaymentLinkRequest{})
	if !item.Found || item.Link == nil || item.Link.To != to {
		t.Fatalf("missing request: %+v", item)
	}
	drainPaymentLinks(&core{api: a})
	if item, _ := a.TakePaymentLink(t.Context(), app.TakePaymentLinkRequest{}); item.Found {
		t.Fatal("link delivered twice")
	}
}
