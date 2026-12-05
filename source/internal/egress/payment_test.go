package egress

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestValidPaymentHeader(t *testing.T) {
	for v, want := range map[string]bool{
		"eyJ4NDAyVmVyc2lvbiI6Mn0=": true,
		"":                         false,
		"has space":                false,
		"line\nbreak":              false,
		strings.Repeat("A", MaxPaymentHeaderBytes+1): false,
	} {
		if got := ValidPaymentHeader(v); got != want {
			t.Fatalf("ValidPaymentHeader(%.20q) = %v", v, got)
		}
	}
	ctx := WithPaymentSignature(context.Background(), "not base64!")
	if paymentSignature(ctx) != "" {
		t.Fatal("invalid signature kept")
	}
}

func TestSearchEndpointDoesNotReplaySignedGETOnDisconnect(t *testing.T) {
	_, journal := openTestStore(t)
	var signed atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderPaymentSignature) == "" {
			w.Header().Set(HeaderPaymentRequired, "cmVx")
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		signed.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	}))
	defer srv.Close()
	ep, err := NewSearchEndpoint(SearchEndpointConfig{BaseURL: srv.URL, Journal: journal})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()

	ctx := context.Background()
	if resp, err := ep.SearchJSON(ctx, "weather"); err != nil || resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("challenge = %+v, error = %v", resp, err)
	}
	if _, err := ep.SearchJSON(WithPaymentSignature(ctx, "c2ln"), "weather"); !errors.Is(err, ErrDialFailed) {
		t.Fatalf("signed disconnected request error = %v", err)
	}
	if got := signed.Load(); got != 1 {
		t.Fatalf("server saw %d signed requests, want 1", got)
	}
}

func TestFetchEndpointCarriesX402Headers(t *testing.T) {
	_, journal := openTestStore(t)
	var gotSig string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig = r.Header.Get(HeaderPaymentSignature)
		if gotSig == "" {
			w.Header().Set(HeaderPaymentRequired, "cmVxdWlyZWQ=")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte("{}"))
			return
		}
		w.Header().Set(HeaderPaymentResponse, "c2V0dGxlZA==")
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("paid content"))
	}))
	defer srv.Close()
	opts := defaultTransportOptions()
	opts.allowLoopbackForTLSTests = true
	opts.tlsConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	ep, err := newFetchEndpointWithOpts(FetchEndpointConfig{Journal: journal}, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()

	resp, err := ep.Get(context.Background(), srv.URL+"/premium")
	if err != nil || resp.StatusCode != http.StatusPaymentRequired || resp.Payment.Required != "cmVxdWlyZWQ=" {
		t.Fatalf("402: %+v, %v", resp, err)
	}
	resp, err = ep.Get(WithPaymentSignature(context.Background(), "c2lnbmF0dXJl"), srv.URL+"/premium")
	if err != nil || resp.StatusCode != http.StatusOK || gotSig != "c2lnbmF0dXJl" || resp.Payment.Response != "c2V0dGxlZA==" || resp.Payment.Required != "" {
		t.Fatalf("paid: %+v, sig %q, %v", resp, gotSig, err)
	}
}
