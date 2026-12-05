package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"accesslayer/internal/egress"
)

// Search limits. They bound one search response; results are stored and the model reads
// short snippets first and the whole stored snippet through web_read_page.
const (
	maxSearchBody    = 1 << 20 // 1 MiB
	maxSearchResults = 10
	maxTitleBytes    = 200
	maxSnippetBytes  = 1000
)

var errSearchFailed = errors.New("web: search failed")

// Result is one search hit. URL is untrusted until gated by urlgate.
type Result struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

// Searcher runs a screened web search.
type Searcher interface {
	Search(ctx context.Context, query string) ([]Result, error)
}

// SearchJSONEndpoint executes one bounded SearXNG JSON search request.
// *egress.SearchEndpoint satisfies this interface.
type SearchJSONEndpoint interface {
	SearchJSON(ctx context.Context, query string) (*egress.Response, error)
}

var _ SearchJSONEndpoint = (*egress.SearchEndpoint)(nil)

// SearXNG is a Searcher backed by a capability-bound egress SearchEndpoint.
type SearXNG struct {
	endpoint SearchJSONEndpoint
	screener QueryScreener
	// Payer, when set, pays at most one x402 402 response per search (DA-51).
	Payer Payer
}

// NewSearXNG wraps an egress SearchJSONEndpoint (typically *egress.SearchEndpoint).
// screener is optional and runs in addition to ScreenSearchQuery.
func NewSearXNG(endpoint SearchJSONEndpoint, screener QueryScreener) (*SearXNG, error) {
	if endpoint == nil {
		return nil, errors.New("web: nil search endpoint")
	}
	return &SearXNG{endpoint: endpoint, screener: screener}, nil
}

type searxResponse struct {
	Results []struct {
		Title   string `json:"title"`
		URL     string `json:"url"`
		Content string `json:"content"`
	} `json:"results"`
}

// SearchWithConsent enforces explicit user approval and query screening before
// dispatching the search through the capability-bound egress SearchEndpoint.
func (s *SearXNG) SearchWithConsent(ctx context.Context, consent SearchQueryConsent) ([]Result, error) {
	if s == nil || s.endpoint == nil {
		return nil, errSearchFailed
	}
	if err := consent.ValidateForDispatch(s.screener); err != nil {
		return nil, err
	}
	return s.execSearch(ctx, consent.Query)
}

// Search implements Searcher. It screens query before dispatch and never
// includes the query in returned errors.
func (s *SearXNG) Search(ctx context.Context, query string) ([]Result, error) {
	if s == nil || s.endpoint == nil {
		return nil, errSearchFailed
	}
	clean, err := ScreenSearchQuery(query, s.screener)
	if err != nil {
		return nil, err
	}
	return s.execSearch(ctx, clean)
}

func (s *SearXNG) execSearch(ctx context.Context, cleanQuery string) ([]Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	resp, err := s.endpoint.SearchJSON(ctx, cleanQuery)
	if err != nil {
		if errors.Is(err, egress.ErrTorDown) {
			return nil, fmt.Errorf("%w: %w", errSearchFailed, egress.ErrTorDown)
		}
		return nil, errSearchFailed
	}
	if resp == nil {
		return nil, errSearchFailed
	}
	if resp.StatusCode == 402 && resp.Payment.Required != "" && resp.Payment.RequestURL != "" && s.Payer != nil {
		requestURL := resp.Payment.RequestURL
		sig, err := s.Payer.Pay(ctx, requestURL, resp.Payment.Required)
		if err != nil {
			// Keep the payer's reason, so the tool can say why nothing was paid.
			return nil, fmt.Errorf("%w: payment required: %w", errSearchFailed, err)
		}
		retry, _ := egress.WithPaymentRetry(ctx, requestURL, sig)
		resp, err = s.endpoint.SearchJSON(retry, cleanQuery)
		if err != nil || resp == nil {
			s.Payer.Settled(ctx, requestURL, "", false)
			return nil, errSearchFailed
		}
		s.Payer.Settled(ctx, requestURL, resp.Payment.Response, resp.StatusCode >= 200 && resp.StatusCode <= 299)
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%w: status %d", errSearchFailed, resp.StatusCode)
	}
	if len(resp.Body) > maxSearchBody {
		return nil, errSearchFailed
	}
	var parsed searxResponse
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		return nil, errSearchFailed
	}

	out := make([]Result, 0, min(len(parsed.Results), maxSearchResults))
	for _, r := range parsed.Results {
		if len(out) == maxSearchResults {
			break
		}
		cleanURL, ok := validateSearchResultURL(r.URL)
		if !ok {
			continue
		}
		title := truncateUTF8(cleanSearchField(r.Title), maxTitleBytes)
		snippet := truncateUTF8(cleanSearchField(r.Content), maxSnippetBytes)
		out = append(out, Result{
			Title:   title,
			URL:     cleanURL,
			Snippet: snippet,
		})
	}
	return out, nil
}

// validateSearchResultURL accepts strictly valid HTTPS URLs, and http URLs rewritten
// to https, with non-empty host and no userinfo, control chars, or backslash authority tricks.
func validateSearchResultURL(raw string) (string, bool) {
	if raw == "" || len(raw) > 2048 {
		return "", false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return "", false
		}
	}
	sep := strings.Index(raw, "://")
	if sep <= 0 {
		return "", false
	}
	after := raw[sep+3:]
	authEnd := strings.IndexAny(after, "/?#")
	auth := after
	if authEnd >= 0 {
		auth = after[:authEnd]
	}
	if strings.ContainsAny(auth, `\%`) {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Hostname() == "" || !upgradeHTTP(u) {
		return "", false
	}
	return u.String(), true
}

func cleanSearchField(s string) string {
	return strings.Join(strings.Fields(strings.ToValidUTF8(s, "")), " ")
}
