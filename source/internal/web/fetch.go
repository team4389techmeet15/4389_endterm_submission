package web

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"accesslayer/internal/egress"
	"accesslayer/internal/urlgate"
)

// Fetch limits. maxBody bounds what one fetch downloads. maxText bounds the text a fetch
// keeps of one page (DA-67): the app screens it in batches under the screen's input limit
// and stores it whole, and the model reads it in chunks (web_read_page) under the turn's
// page-text limit.
const (
	maxBody      = 2 << 20 // 2 MiB of raw body
	maxText      = 1 << 20 // 1 MiB of extracted UTF-8 text
	maxRedirects = 5       // maximum redirect hops per fetch
)

// Page statuses.
const (
	StatusOK            = "ok"
	StatusSkipped       = "skipped"
	StatusFailed        = "failed"
	StatusUnsupported   = "unsupported"
	StatusUnreachable   = "unreachable"
	StatusNeedsApproval = "needs_approval"
	// StatusPaymentRequired reports an x402 402 response that was not paid (DA-51).
	StatusPaymentRequired = "payment_required"
)

// HopFetcher executes one bounded HTTPS GET hop with zero automatic redirects.
// *egress.FetchEndpoint satisfies this interface.
type HopFetcher interface {
	Get(ctx context.Context, rawURL string) (*egress.FetchResponse, error)
}

var _ HopFetcher = (*egress.FetchEndpoint)(nil)

// Checker is the phishing gate as seen by the fetcher.
type Checker interface {
	Check(context.Context, string) (urlgate.Verdict, error)
}

var _ Checker = (*urlgate.Gate)(nil)

// Page is the result of fetching one URL handle.
type Page struct {
	Ref       string `json:"url_ref"`
	Status    string `json:"status"` // ok skipped failed unsupported unreachable needs_approval
	Domain    string `json:"domain,omitempty"`
	Text      string `json:"text,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	// Paid reports that the page was bought with an x402 payment (DA-51).
	Paid     bool             `json:"paid,omitempty"`
	Redirect *urlgate.Verdict `json:"-"` // set when Status == StatusNeedsApproval
	// Doc is the page's text as blocks, for storage and chunked reading. Text is the same
	// visible text as one line.
	Doc Document `json:"-"`
}

// Payer pays an x402 402 response (DA-51). Pay returns the PAYMENT-SIGNATURE value for
// one retry of requestURL, or an error to leave the page unpaid. Settled reports the
// retry's PAYMENT-RESPONSE header and whether the retry returned 2xx.
type Payer interface {
	Pay(ctx context.Context, requestURL, required string) (string, error)
	Settled(ctx context.Context, requestURL, response string, ok bool)
}

// Fetcher downloads HTTPS pages via a capability-bound egress HopFetcher.
// It runs urlgate.Check on every hop (including the initial target and every
// redirect hop), pauses with StatusNeedsApproval when any hop lands on an
// untrusted/unapproved host, upgrades an http target to https, refuses a redirect
// to http, strips userinfo and fragments, sends zero Referer headers, and caps
// response body and extracted text sizes.
type Fetcher struct {
	Endpoint HopFetcher
	Gate     Checker
	// Payer, when set, pays at most one x402 402 response per fetch.
	Payer Payer
}

// Fetch retrieves rawURL over a manual hop-by-hop redirect loop (at most
// maxRedirects redirects). approved lists the registrable domains the user
// explicitly chose to keep for this fetch; any hop whose Verdict is Trusted
// or whose registrable Domain is in approved may proceed without pausing.
func (f *Fetcher) Fetch(ctx context.Context, ref, rawURL string, approved []string) Page {
	page, _ := f.fetch(ctx, ref, rawURL, func(_ context.Context, _ string, v urlgate.Verdict) (string, error) {
		if !v.Trusted && (v.Domain == "" || !slices.Contains(approved, v.Domain)) {
			return StatusNeedsApproval, nil
		}
		return "", nil
	})
	return page
}

// FetchAuthorized applies authorize to the exact request URL of every hop,
// including redirects on the same host, before egress. A declined hop is skipped.
func (f *Fetcher) FetchAuthorized(ctx context.Context, ref, rawURL string, authorize func(context.Context, string, urlgate.Verdict) (bool, error)) (Page, error) {
	if authorize == nil {
		return Page{Ref: ref, Status: StatusFailed}, ErrChoice
	}
	return f.fetch(ctx, ref, rawURL, func(ctx context.Context, requestURL string, v urlgate.Verdict) (string, error) {
		ok, err := authorize(ctx, requestURL, v)
		if !ok {
			return StatusSkipped, err
		}
		return "", err
	})
}

func (f *Fetcher) fetch(ctx context.Context, ref, rawURL string, authorize func(context.Context, string, urlgate.Verdict) (string, error)) (Page, error) {
	p := Page{Ref: ref}
	if f == nil || f.Endpoint == nil || f.Gate == nil {
		p.Status = StatusFailed
		return p, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	currentURL, ok := sanitizeHTTPSURL(rawURL, true)
	if !ok {
		p.Status = StatusUnsupported
		return p, nil
	}

	var lastVerdict urlgate.Verdict
	for hop := 0; ; hop++ {
		v, err := f.Gate.Check(ctx, currentURL)
		if err != nil {
			p.Status = StatusFailed
			return p, err
		}
		if !v.Fetchable {
			if hop == 0 {
				p.Status = StatusUnsupported
			} else {
				p.Status = StatusFailed
			}
			return p, nil
		}
		status, err := authorize(ctx, currentURL, v)
		if err != nil {
			p.Status = StatusFailed
			return p, err
		}
		if status != "" {
			p.Status = status
			if status == StatusNeedsApproval {
				p.Redirect = &v
			}
			return p, nil
		}
		lastVerdict = v

		resp, err := f.Endpoint.Get(ctx, currentURL)
		if err != nil {
			switch {
			case errors.Is(err, egress.ErrNonPublic), errors.Is(err, egress.ErrTorDown):
				p.Status = StatusUnreachable
			default:
				p.Status = StatusFailed
			}
			return p, err
		}
		if resp == nil {
			p.Status = StatusFailed
			return p, nil
		}

		if resp.Redirect != nil {
			if hop >= maxRedirects {
				p.Status = StatusFailed
				return p, nil
			}
			nextURL, ok := sanitizeHTTPSURL(resp.Redirect.Location, false)
			if !ok {
				p.Status = StatusFailed
				return p, nil
			}
			currentURL = nextURL
			continue
		}

		if resp.StatusCode == http.StatusPaymentRequired && resp.Payment.Required != "" {
			if f.Payer == nil || p.Paid {
				p.Status = StatusPaymentRequired
				return p, nil
			}
			sig, err := f.Payer.Pay(ctx, currentURL, resp.Payment.Required)
			if err != nil {
				p.Status = StatusPaymentRequired
				return p, err
			}
			p.Paid = true
			retry, _ := egress.WithPaymentRetry(ctx, currentURL, sig)
			resp, err = f.Endpoint.Get(retry, currentURL)
			if err != nil || resp == nil {
				f.Payer.Settled(ctx, currentURL, "", false)
				p.Status = StatusFailed
				return p, err
			}
			f.Payer.Settled(ctx, currentURL, resp.Payment.Response, resp.Redirect == nil && resp.StatusCode >= 200 && resp.StatusCode <= 299)
			if resp.Redirect != nil {
				p.Status = StatusFailed
				return p, nil
			}
		}
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			p.Status = StatusFailed
			return p, nil
		}
		mt, _, err := mime.ParseMediaType(resp.ContentType)
		if err != nil || !ReadableTypes[mt] {
			p.Status = StatusFailed
			return p, nil
		}
		if len(resp.Body) > maxBody {
			p.Status = StatusFailed
			return p, nil
		}
		text, truncated, err := ExtractText(resp.Body, resp.ContentType)
		if err != nil {
			p.Status = StatusFailed
			return p, nil
		}
		base, _ := url.Parse(currentURL)
		doc, err := ExtractDocumentAt(resp.Body, resp.ContentType, base)
		if err != nil {
			p.Status = StatusFailed
			return p, nil
		}
		p.Text, p.Truncated, p.Doc = text, truncated, doc
		p.Domain = lastVerdict.Domain
		p.Status = StatusOK
		return p, nil
	}
}

// sanitizeHTTPSURL returns raw as an https URL, rejects control chars and backslash
// authority tricks, and strips userinfo and fragments before gating/egress. It accepts
// an http URL, rewritten to https, only when allowHTTP is set: the fetch target may be
// an http link, but a redirect from an https page to http is a downgrade and is refused.
func sanitizeHTTPSURL(raw string, allowHTTP bool) (string, bool) {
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
	if strings.Contains(auth, `\`) {
		return "", false
	}
	hostPart := auth
	if at := strings.LastIndexByte(hostPart, '@'); at >= 0 {
		hostPart = hostPart[at+1:]
	}
	if strings.Contains(hostPart, "%") {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", false
	}
	if !allowHTTP && strings.ToLower(u.Scheme) != "https" {
		return "", false
	}
	if !upgradeHTTP(u) {
		return "", false
	}
	clean := *u
	clean.User = nil
	clean.Fragment = ""
	return clean.String(), true
}

// upgradeHTTP sets the scheme of an http or https URL to https, so an http link is read
// over TLS and never sent in clear text. It drops an explicit :80, the http default port.
// It reports false for any other scheme.
func upgradeHTTP(u *url.URL) bool {
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if u.Port() == "80" {
			u.Host = strings.TrimSuffix(u.Host, ":80")
		}
	default:
		return false
	}
	u.Scheme = "https"
	return true
}

// capText cuts valid UTF-8 s to at most maxText bytes on a rune boundary.
func capText(s string) (string, bool) {
	if len(s) <= maxText {
		return s, false
	}
	return truncateUTF8(s, maxText), true
}

// truncateUTF8 cuts valid UTF-8 s to at most limit bytes on a rune boundary.
func truncateUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	n := limit
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
