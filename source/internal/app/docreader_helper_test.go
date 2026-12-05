package app

import (
	"context"
	"slices"
	"testing"
	"time"
)

// The document reader is planned only once a document is read, with its own session key,
// and it never shows in the Status section, which lists AllServices.
func TestDocreaderIsPlannedOnFirstRead(t *testing.T) {
	h := newTestHarness(t)
	withFakeHelperHost(t, h)
	plans, err := h.api.servicePlans(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if plans[ServiceDocreader] != (ServiceApply{Service: ServiceDocreader}) {
		t.Fatalf("plan before any read = %+v", plans[ServiceDocreader])
	}

	// A read with no helper answering times out on the context, and turns the reader on.
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := (helperReader{a: h.api}).ReadTextLayer(ctx, []byte("%PDF-1.4")); err == nil {
		t.Fatal("a read with no helper succeeded")
	}
	plans, err = h.api.servicePlans(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p := plans[ServiceDocreader]
	if !p.On || p.DocreaderKey == nil || len(*p.DocreaderKey) != 64 || p.DocreaderKey == h.api.detectorKey || *p.DocreaderKey == *h.api.detectorKey {
		t.Fatalf("plan after a read = %+v", p)
	}
	if !h.api.anyServiceIncluded(t.Context()) {
		t.Fatal("the worker would not open the helper host for the reader")
	}
	if slices.Contains(AllServices, ServiceDocreader) || !slices.Contains(hostServices, ServiceDocreader) {
		t.Fatal("the reader must be planned on the host but not listed in the Status section")
	}
	res, err := h.api.GetStatus(t.Context(), GetStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range res.Services {
		if v.Service == ServiceDocreader {
			t.Fatal("the Status section shows the document reader")
		}
	}
}
