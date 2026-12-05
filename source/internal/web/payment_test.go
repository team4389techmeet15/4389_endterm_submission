package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"accesslayer/internal/egress"
)

type payingEndpoint struct {
	sigs []string
}

func (e *payingEndpoint) Get(ctx context.Context, rawURL string) (*egress.FetchResponse, error) {
	sig := egress.PaymentSignatureFrom(ctx)
	e.sigs = append(e.sigs, sig)
	if sig == "" {
		return &egress.FetchResponse{StatusCode: 402, ContentType: "application/json", Body: []byte("{}"),
			Payment: egress.PaymentHeaders{Required: "cmVx"}}, nil
	}
	return &egress.FetchResponse{StatusCode: 200, ContentType: "text/plain", Body: []byte("premium text"),
		Payment: egress.PaymentHeaders{Response: "c2V0"}}, nil
}

type fakePayer struct {
	err       error
	required  string
	payURL    string
	settleURL string
	settled   string
	ok        bool
}

func (p *fakePayer) Pay(_ context.Context, requestURL string, required string) (string, error) {
	p.payURL, p.required = requestURL, required
	return "c2ln", p.err
}

func (p *fakePayer) Settled(_ context.Context, requestURL string, response string, ok bool) {
	p.settleURL, p.settled, p.ok = requestURL, response, ok
}

func TestFetchPaysX402Once(t *testing.T) {
	g := &fakeGate{trusted: map[string]bool{"api.example.com": true}}
	ep := &payingEndpoint{}
	payer := &fakePayer{}
	f := &Fetcher{Endpoint: ep, Gate: g, Payer: payer}
	p := f.Fetch(context.Background(), "u_aaaaaa", "https://api.example.com/premium", nil)
	if p.Status != StatusOK || !p.Paid || p.Text != "premium text" {
		t.Fatalf("page = %+v", p)
	}
	if len(ep.sigs) != 2 || ep.sigs[0] != "" || ep.sigs[1] != "c2ln" || payer.required != "cmVx" || payer.settled != "c2V0" || !payer.ok {
		t.Fatalf("sigs %v payer %+v", ep.sigs, payer)
	}
}

func TestFetchWithoutPayerOrDeclinedLeavesPageUnpaid(t *testing.T) {
	g := &fakeGate{trusted: map[string]bool{"api.example.com": true}}
	f := &Fetcher{Endpoint: &payingEndpoint{}, Gate: g}
	if p := f.Fetch(context.Background(), "u_aaaaaa", "https://api.example.com/premium", nil); p.Status != StatusPaymentRequired || p.Paid {
		t.Fatalf("no payer: %+v", p)
	}
	ep := &payingEndpoint{}
	f = &Fetcher{Endpoint: ep, Gate: g, Payer: &fakePayer{err: errors.New("declined")}}
	if p := f.Fetch(context.Background(), "u_aaaaaa", "https://api.example.com/premium", nil); p.Status != StatusPaymentRequired || p.Paid || len(ep.sigs) != 1 {
		t.Fatalf("declined: %+v, calls %d", p, len(ep.sigs))
	}
}

func TestSearchPaysX402WithoutTheQuery(t *testing.T) {
	const query = "weather today"
	requests := make(chan string, 3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/searx/search" || r.URL.Query().Get("q") != query {
			t.Errorf("request URL = %s", r.URL)
		}
		sig := r.Header.Get(egress.HeaderPaymentSignature)
		requests <- sig
		if sig == "" {
			w.Header().Set(egress.HeaderPaymentRequired, "cmVx")
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		w.Header().Set(egress.HeaderPaymentResponse, "c2V0")
		_, _ = w.Write([]byte(`{"results":[{"title":"t","url":"https://a.example/x","content":"c"}]}`))
	}))
	defer srv.Close()
	ep, err := egress.NewSearchEndpoint(egress.SearchEndpointConfig{BaseURL: srv.URL + "/searx", Journal: noopJournal{}})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	s, err := NewSearXNG(ep, nil)
	if err != nil {
		t.Fatal(err)
	}
	payer := &fakePayer{}
	s.Payer = payer
	res, err := s.Search(context.Background(), query)
	if err != nil || len(res) != 1 || len(requests) != 2 || !payer.ok || payer.settled != "c2V0" {
		t.Fatalf("res %v err %v requests %d payer %+v", res, err, len(requests), payer)
	}
	if first, second := <-requests, <-requests; first != "" || second != "c2ln" {
		t.Fatalf("signatures = %q, %q", first, second)
	}
	want := srv.URL + "/searx/search"
	if payer.payURL != want || payer.settleURL != want {
		t.Fatalf("payment URL = %q, settlement URL = %q, want %q", payer.payURL, payer.settleURL, want)
	}
}
