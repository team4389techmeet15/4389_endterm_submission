package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
)

type fakeSearchEndpoint struct {
	queries []string
	resp    *egress.Response
	err     error
}

func (f *fakeSearchEndpoint) SearchJSON(_ context.Context, query string) (*egress.Response, error) {
	f.queries = append(f.queries, query)
	if f.err != nil {
		return nil, f.err
	}
	return f.resp, nil
}

func TestSearXNGParsesBoundedResultsAndValidatesURLs(t *testing.T) {
	longTitle := strings.Repeat("é", 150)   // 300 UTF-8 bytes -> capped <= 200
	longSnippet := strings.Repeat("€", 250) // 750 UTF-8 bytes -> capped <= 500
	payload := fmt.Sprintf(`{"results":[
		{"title":"  t0  \n  ok  ","url":"https://example.com/0","content":"c0"},
		{"title":"js","url":"javascript:alert(1)","content":"bad"},
		{"title":"http-userinfo","url":"http://u:p@example.com/http","content":"bad"},
		{"title":"userinfo","url":"https://u:p@example.com/1","content":"bad"},
		{"title":"ftp","url":"ftp://example.com/1","content":"bad"},
		{"title":"%s","url":"https://example.com/2","content":"%s"},
		{"title":"t3","url":"https://example.com/3","content":"c3"},
		{"title":"t4","url":"https://example.com/4","content":"c4"},
		{"title":"t5","url":"https://example.com/5","content":"c5"},
		{"title":"t6","url":"https://example.com/6","content":"c6"}
	]}`, longTitle, longSnippet)

	ep := &fakeSearchEndpoint{
		resp: &egress.Response{StatusCode: 200, ContentType: "application/json", Body: []byte(payload)},
	}
	s, err := NewSearXNG(ep, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Search(context.Background(), "hello world")
	if err != nil {
		t.Fatal(err)
	}
	// Six results pass the URL rules, all under maxSearchResults.
	if len(res) != 6 {
		t.Fatalf("got %d results, want 6: %+v", len(res), res)
	}
	if res[0].Title != "t0 ok" || res[0].URL != "https://example.com/0" || res[0].Snippet != "c0" {
		t.Fatalf("res[0] = %+v", res[0])
	}
	if res[1].URL != "https://example.com/2" || len(res[1].Title) > maxTitleBytes || len(res[1].Snippet) > maxSnippetBytes ||
		!utf8.ValidString(res[1].Title) || !utf8.ValidString(res[1].Snippet) {
		t.Fatalf("res[1] cap failed: titleLen=%d snippetLen=%d", len(res[1].Title), len(res[1].Snippet))
	}
	for i, wantSuffix := range []string{"3", "4", "5"} {
		if res[i+2].URL != "https://example.com/"+wantSuffix {
			t.Errorf("res[%d].URL = %q", i+2, res[i+2].URL)
		}
	}
}

// A search result may link to an http page. The result keeps that link as the https URL that a
// fetch then sends, and a link that is unsafe for another reason is still dropped.
func TestSearXNGKeepsHTTPResultLinkAsHTTPS(t *testing.T) {
	payload := `{"results":[
		{"title":"plain","url":"http://example.com/guide?x=1","content":"c"},
		{"title":"port","url":"HTTP://example.com:80/port","content":"c"},
		{"title":"userinfo","url":"http://u:p@example.com/1","content":"bad"},
		{"title":"backslash","url":"http://evil.example\\@example.com/","content":"bad"},
		{"title":"encoded host","url":"http://ex%61mple.com/","content":"bad"},
		{"title":"no host","url":"http:///guide","content":"bad"},
		{"title":"websocket","url":"ws://example.com/","content":"bad"}
	]}`
	s, err := NewSearXNG(&fakeSearchEndpoint{resp: &egress.Response{StatusCode: 200, Body: []byte(payload)}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Search(t.Context(), "guide")
	if err != nil {
		t.Fatal(err)
	}
	var urls []string
	for _, r := range res {
		urls = append(urls, r.URL)
	}
	if want := []string{"https://example.com/guide?x=1", "https://example.com/port"}; !slices.Equal(urls, want) {
		t.Fatalf("result URLs = %q, want %q", urls, want)
	}

	ep := newTLSHopEndpoint(t, serveText("guide"))
	f := &Fetcher{Endpoint: ep, Gate: &fakeGate{trusted: map[string]bool{"example.com": true}}}
	if p := f.Fetch(t.Context(), "[EXT_URL_1]", res[0].URL, nil); p.Status != StatusOK || p.Text != "guide" {
		t.Fatalf("fetch of the result link: %+v", p)
	}
	if got, want := ep.takeReceived(), []string{"tls=true host=example.com uri=/guide?x=1"}; !slices.Equal(got, want) {
		t.Fatalf("server received %q, want %q", got, want)
	}
}

func TestSearXNGSearchWithConsentRequiresExplicitApproval(t *testing.T) {
	ep := &fakeSearchEndpoint{
		resp: &egress.Response{
			StatusCode: 200,
			Body:       []byte(`{"results":[{"title":"Docs","url":"https://uniswap.org/docs","content":"v4"}]}`),
		},
	}
	s, err := NewSearXNG(ep, nil)
	if err != nil {
		t.Fatal(err)
	}

	corrID, err := core.NewCorrelationID()
	if err != nil {
		t.Fatal(err)
	}
	pending, err := NewSearchQueryConsent("req-s1", "uniswap v4 docs", "http://127.0.0.1:8888", false, corrID, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Unapproved consent must NOT dispatch.
	if _, err := s.SearchWithConsent(context.Background(), pending); !errors.Is(err, ErrSearchConsent) {
		t.Fatalf("unapproved err = %v, want ErrSearchConsent", err)
	}
	if len(ep.queries) != 0 {
		t.Fatalf("unapproved query dispatched: %v", ep.queries)
	}

	// Explicitly denied consent must NOT dispatch.
	denied, err := pending.Decide(SearchQueryDecision{RequestID: "req-s1", Query: pending.Query, Approved: false})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SearchWithConsent(context.Background(), denied); !errors.Is(err, ErrSearchConsent) {
		t.Fatalf("denied err = %v, want ErrSearchConsent", err)
	}
	if len(ep.queries) != 0 {
		t.Fatalf("denied query dispatched: %v", ep.queries)
	}

	// Explicitly approved consent dispatches cleanly.
	approved, err := pending.Decide(SearchQueryDecision{RequestID: "req-s1", Query: pending.Query, Approved: true})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.SearchWithConsent(context.Background(), approved)
	if err != nil || len(res) != 1 || res[0].URL != "https://uniswap.org/docs" {
		t.Fatalf("approved search got res=%+v err=%v", res, err)
	}
	if len(ep.queries) != 1 || ep.queries[0] != "uniswap v4 docs" {
		t.Fatalf("queries = %v", ep.queries)
	}
}

func TestSearXNGRejectsNilEndpointSensitiveQueryAndErrorsOmitQuery(t *testing.T) {
	if _, err := NewSearXNG(nil, nil); err == nil {
		t.Fatal("expected error for nil endpoint")
	}

	ep := &fakeSearchEndpoint{err: egress.ErrTorDown}
	s, err := NewSearXNG(ep, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Sensitive queries blocked before reaching endpoint.
	for _, q := range []string{
		"",
		strings.Repeat("a", 201),
		"0x71C7656EC7ab88b098defB751B7401B5f6d8976F",
		"[[addr_1]]",
		"sk-or-v1-0123456789abcdef0123456789abcdef",
	} {
		if _, err := s.Search(context.Background(), q); !errors.Is(err, ErrSearchQuery) {
			t.Errorf("Search(%q) err = %v, want ErrSearchQuery", q, err)
		}
	}
	if len(ep.queries) != 0 {
		t.Fatalf("screened queries reached endpoint: %v", ep.queries)
	}

	// Tor-down error preserves ErrTorDown and omits query.
	_, err = s.Search(context.Background(), "topsecretphrase")
	if !errors.Is(err, egress.ErrTorDown) {
		t.Fatalf("err = %v, want ErrTorDown", err)
	}
	if strings.Contains(err.Error(), "topsecretphrase") {
		t.Fatalf("query leaked in error: %v", err)
	}

	// Non-200, oversize body, bad JSON all fail cleanly without echoing query.
	badCases := []*egress.Response{
		{StatusCode: 500, Body: []byte("err")},
		{StatusCode: 200, Body: []byte(strings.Repeat("a", maxSearchBody+1))},
		{StatusCode: 200, Body: []byte("not json")},
	}
	for i, resp := range badCases {
		epBad := &fakeSearchEndpoint{resp: resp}
		sBad, _ := NewSearXNG(epBad, nil)
		_, err := sBad.Search(context.Background(), "neverechoquery")
		if err == nil {
			t.Errorf("case %d: expected error", i)
			continue
		}
		if strings.Contains(err.Error(), "neverechoquery") {
			t.Errorf("case %d: query leaked in error: %v", i, err)
		}
	}
}

func TestSearXNGWithRealEgressSearchEndpoint(t *testing.T) {
	var gotPath, gotQ, gotFormat string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQ = r.URL.Query().Get("q")
		gotFormat = r.URL.Query().Get("format")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"results":[{"title":"Ethereum","url":"https://ethereum.org/en/","content":"Docs"}]}`)
	}))
	defer srv.Close()

	ep, err := egress.NewSearchEndpoint(egress.SearchEndpointConfig{
		BaseURL: srv.URL + "/searx/",
		Journal: noopJournal{},
	})
	if err != nil {
		t.Fatalf("NewSearchEndpoint: %v", err)
	}
	defer ep.Close()

	s, err := NewSearXNG(ep, nil)
	if err != nil {
		t.Fatal(err)
	}

	consent, err := NewSearchQueryConsent("req-real", "ethereum sepolia", ep.SafeOrigin(), ep.TorEnabled(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	approved, err := consent.Decide(SearchQueryDecision{RequestID: "req-real", Query: consent.Query, Approved: true})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.SearchWithConsent(context.Background(), approved)
	if err != nil {
		t.Fatalf("SearchWithConsent: %v", err)
	}
	if gotPath != "/searx/search" || gotQ != "ethereum sepolia" || gotFormat != "json" {
		t.Fatalf("unexpected request: path=%q q=%q format=%q", gotPath, gotQ, gotFormat)
	}
	if len(res) != 1 || res[0].Title != "Ethereum" || res[0].URL != "https://ethereum.org/en/" {
		t.Fatalf("unexpected results: %+v", res)
	}
}
