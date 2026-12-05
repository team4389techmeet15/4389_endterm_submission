package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/urlgate"
	"accesslayer/internal/web"
)

// Results of the web tools that rules in their bodies refuse.
var (
	errQueryPrivate = deniedError{code: "query_holds_private_value",
		message: "The query was not sent. It was empty, or it held a handle, an address, a secret, or a private value. Write a short query with public words only."}
	errURLNotAllowed = deniedError{code: "url_not_allowed",
		message: "Only a link the user gave, a link from this turn's search results or protocol lookups, or a link found in a fetched page can be read."}
	errURLBlocked = deniedError{code: "url_blocked",
		message: "This link, or a redirect from it, leads to a host that cannot be read."}
	errURLFetched  = deniedError{code: "url_already_fetched", message: "That URL was already requested in this turn, so it is not requested again."}
	errLinkInvalid = toolFailure{code: "link_invalid", retry: turn.RetryFixArguments,
		message: "Write one full public https:// URL with a host and no query string, user name or port, such as https://eips.ethereum.org/EIPS/eip-1559."}
	errLinkPrivate = deniedError{code: "link_holds_private_value",
		message: "The link was not opened. It held a handle, an address, a secret, or a private value. Write a public link with public words only."}
	errSiteDisguised = deniedError{code: "site_not_verified",
		message: "The link was not opened. Outside text named this site in a disguised form, such as site[.]example, so nothing verified it. Tell the user it is unverified and not to visit it."}
)

// outsideSiteNote opens the confirmation of a model-written link whose site outside text
// named without a link.
const outsideSiteNote = "A page or document named this site without a link, so nothing verified it. "

// modelLinkNote opens the confirmation of a link that the model wrote itself.
const modelLinkNote = "The assistant wrote this link itself. It is not from you, a search or a pinned protocol's site. "

// openLink runs web_open_link: it reads a public page whose link the model wrote, such as a
// standard's page that no pinned list holds. Go checks the link's shape and screens it as
// outbound text before anything else, then reads it through fetchTarget with modelLinkNote:
// the user confirms the exact link in a native dialog, the URL gate checks every hop, and the
// page is screened and stored as [PAGE_N], which marks the turn and conversation untrusted.
// It never mints an [EXT_URL_N] handle in the conversation vault, so a declined or earlier
// model-authored URL cannot be re-fetched later via web_fetch_page without modelLinkNote or
// EgressFreeText policy checks (DA-132, Proposed).
var urlHandleRe = regexp.MustCompile(`^` + slotURL + `$`)

func (s *toolScope) openLink(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var args struct{ URL, Find string }
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	link := strings.TrimSpace(args.URL)
	if urlHandleRe.MatchString(link) {
		// A link the user typed reaches the model as its [URL_N] handle. The policy already
		// allowed this call under the stricter rules of a written link, so fetch the handle.
		return s.fetchPage(ctx, raw)
	}
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.Port() != "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Opaque != "" {
		return nil, errLinkInvalid
	}
	// The fragment never leaves the Mac, so it is dropped.
	u.Fragment, u.RawFragment = "", ""
	link = u.String()
	if web.ScreenFetchURL(link, s.screenSearch) != nil {
		return nil, errLinkPrivate
	}
	if s.privacy == nil {
		return nil, errURLNotAllowed
	}
	// A site that outside text wrote disguised, such as "site[.]example", is how a page names a
	// site no link rule would let the model open; the model may not open it by writing it out.
	// A site outside text named plainly opens only after the dialog says so.
	note := modelLinkNote
	switch named, disguised := s.privacy.NamedInOutsideText(u.Hostname()); {
	case disguised:
		return nil, errSiteDisguised
	case named:
		note += outsideSiteNote
	}
	approve := func(ctx context.Context, requestURL string, v urlgate.Verdict) (bool, error) {
		return s.confirmWebHop(ctx, requestURL, v, note)
	}
	return s.fetchTarget(ctx, "", link, link, vault.TrustExternal, strings.TrimSpace(args.Find), approve)
}

func (s *toolScope) screenSearch(text string) error {
	ctx := context.Background()
	if s.api != nil && s.api.lifetime != nil {
		ctx = s.api.lifetime
	}
	if err := s.resolver().CheckOutboundEgress(ctx, text); err != nil {
		return errOutboundBlocked
	}
	return nil
}

// searchWeb screens the query before anything else, so a query that holds a private value
// never reaches the dialog or the search service.
func (s *toolScope) searchWeb(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var args struct{ Query string }
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	if _, err := web.ScreenSearchQuery(args.Query, s.screenSearch); err != nil {
		return nil, errQueryPrivate
	}
	cfg, err := s.api.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		return nil, err
	}
	// One Tor address serves the consent and the request, so the user is never
	// told "via Tor" for a request that goes direct.
	dest, err := egress.ValidateSearchBaseURL(cfg.SearchURL)
	if err != nil {
		return nil, err
	}
	tor, err := s.api.torFor(ctx, s.api.snapshotAtUse(ctx), dest.Class)
	if err != nil {
		return nil, err
	}
	corr, err := core.NewCorrelationID()
	if err != nil {
		return nil, err
	}
	consent, err := web.NewSearchQueryConsent(string(corr), args.Query, cfg.SearchURL, tor != "", corr, s.screenSearch)
	if err != nil {
		return nil, err
	}
	approved, err := s.api.prompter.Confirm(ctx, ConfirmRequest{
		Title: "Allow web search?", Message: consent.Query, Detail: "Send this query to " + consent.Destination + ".",
		ConfirmLabel: "Search", CancelLabel: "Cancel",
	})
	if err != nil {
		return nil, err
	}
	if !approved {
		return nil, declinedError{message: "The user declined the web search."}
	}
	consent, err = consent.Decide(web.SearchQueryDecision{RequestID: consent.RequestID, Query: consent.Query, Approved: true})
	if err != nil {
		return nil, err
	}
	ep, err := egress.NewSearchEndpoint(egress.SearchEndpointConfig{BaseURL: cfg.SearchURL, Journal: s.api.journal, TorSOCKS: tor})
	if err != nil {
		return nil, err
	}
	defer ep.Close()
	searcher, err := web.NewSearXNG(ep, s.screenSearch)
	if err != nil {
		return nil, err
	}
	if !s.explainOnly {
		searcher.Payer = s.api.newX402Payer(store.X402KindSearch, cfg.SearchURL, false)
	}
	hits, err := searcher.SearchWithConsent(core.WithRef(ctx, corr), consent)
	if reason := x402Reason(err); reason != "" {
		logCause("x402", err)
		return nil, x402NotPaid("The search service", reason)
	}
	if err != nil {
		return nil, err
	}
	return s.screenSearchResults(ctx, hits)
}

// screenSearchResults keeps the hits whose URL the outbound rules allow, and records each
// kept URL handle as a link of this turn's search results.
func (s *toolScope) screenSearchResults(ctx context.Context, hits []web.Result) (json.RawMessage, error) {
	kept := make([]web.Result, 0, len(hits))
	for _, hit := range hits {
		if web.ScreenFetchURL(hit.URL, s.screenSearch) == nil {
			kept = append(kept, hit)
		}
	}
	results, urls, err := s.out.screenSearchHits(ctx, kept)
	if err != nil {
		return nil, err
	}
	for handle, target := range urls {
		if s.discoveredURLs == nil {
			s.discoveredURLs = make(map[string]string)
		}
		s.discoveredURLs[handle] = target
	}
	return s.storeSearch(ctx, results)
}

func (s *toolScope) fetchPage(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var args struct{ URL, Find string }
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	if s.pageTextLeft() == 0 {
		return nil, errPageBudget
	}
	handle := strings.TrimSpace(args.URL)
	var target string
	var trust vault.TrustClass
	if s.privacy != nil {
		var err error
		target, trust, err = s.resolver().ResolveFetchURL(ctx, handle)
		if err != nil {
			if discovered, ok := s.discoveredURLs[handle]; ok {
				target, trust = discovered, vault.TrustExternal
			} else {
				return nil, errURLNotAllowed
			}
		}
	} else if discovered, ok := s.discoveredURLs[handle]; ok {
		target, trust = discovered, vault.TrustExternal
	} else {
		return nil, errURLNotAllowed
	}
	gate, err := s.api.urlGate()
	if err != nil {
		return nil, err
	}
	// An external link this turn found (a search or a protocol lookup) or one on a pinned
	// protocol's official site (DA-66) is read after the usual confirmation. Any other link
	// found in a page is not refused: the confirmation says it is not a pinned site, and
	// the user decides (DA-122).
	approve := s.approveWebHop
	if trust == vault.TrustExternal {
		if _, discovered := s.discoveredURLs[handle]; !discovered && !officialSiteLink(ctx, gate, target) {
			approve = func(ctx context.Context, requestURL string, v urlgate.Verdict) (bool, error) {
				return s.confirmWebHop(ctx, requestURL, v, offSiteLinkNote)
			}
		}
	}
	return s.fetchTarget(ctx, handle, handle, target, trust, strings.TrimSpace(args.Find), approve)
}

func (s *toolScope) fetchTarget(ctx context.Context, handle, dedupKey, target string, trust vault.TrustClass, find string, approve func(context.Context, string, urlgate.Verdict) (bool, error)) (json.RawMessage, error) {
	if s.pageTextLeft() == 0 {
		return nil, errPageBudget
	}
	if n, ok := s.fetchedPages[dedupKey]; ok {
		return nil, deniedError{code: errURLFetched.code, message: "That URL was already read in this turn as " + pageHandle(n) + ". Read it with web_read_page."}
	}
	if s.fetchedURLs[dedupKey] {
		return nil, errURLFetched
	}
	gate, err := s.api.urlGate()
	if err != nil {
		return nil, err
	}
	if s.fetchedURLs == nil {
		s.fetchedURLs = make(map[string]bool)
	}
	s.fetchedURLs[dedupKey] = true

	hop := s.api.fetchHopOverride
	if hop == nil {
		// A fetched page is always a public destination.
		tor, err := s.api.torSOCKS(ctx, s.api.serviceSnapshot(ctx))
		if err != nil {
			return nil, err
		}
		ep, err := egress.NewFetchEndpoint(egress.FetchEndpointConfig{Journal: s.api.journal, TorSOCKS: tor})
		if err != nil {
			return nil, err
		}
		defer ep.Close()
		hop = ep
	}
	corr, err := core.NewCorrelationID()
	if err != nil {
		return nil, err
	}
	f := web.Fetcher{Endpoint: hop, Gate: gate}
	if !s.explainOnly {
		var unattendedURL string
		if trust == vault.TrustTrusted {
			unattendedURL = target
		}
		f.Payer = s.api.newX402Payer(store.X402KindFetch, unattendedURL, false)
	}
	page, err := f.FetchAuthorized(core.WithRef(ctx, corr), handle, target, approve)
	if err != nil && page.Status == web.StatusPaymentRequired {
		// An unpaid page is a result the model can report, not a tool failure.
		logCause("x402", err)
		if reason := x402Reason(err); reason != "" {
			return nil, x402NotPaid("The page", reason)
		}
		err = nil
	}
	switch {
	case errors.Is(err, egress.ErrBodyTooLarge):
		// A page over the read limit and a site whose secure connection fails are answers
		// about the site, not app faults: the model tells the user and does not retry.
		return nil, failPageTooLarge
	case errors.Is(err, egress.ErrTLSFailed):
		return nil, failTLSFailed
	case err != nil:
		return nil, err
	}
	if page.Status == web.StatusSkipped {
		return nil, declinedError{message: "The user declined to read the page."}
	}
	res, err := s.storeFetched(ctx, handle, page, find)
	if err == nil && dedupKey != handle {
		if n, ok := s.fetchedPages[handle]; ok {
			s.fetchedPages[dedupKey] = n
			if handle == "" {
				delete(s.fetchedPages, "")
			}
		}
	}
	return res, err
}

// offSiteLinkNote opens the confirmation of a link that a fetched page holds and that is
// not on a pinned protocol's site.
const offSiteLinkNote = "This link was found in a web page and is not on a pinned protocol's site. "

// lookalikeWarning opens the confirmation of a host one edit or one top-level domain away
// from a known site. The gate does not block these, because a real site can be that close
// to a brand, so the dialog names the known site and the user decides (DA-123).
func lookalikeWarning(v urlgate.Verdict) string {
	if (v.Reason != urlgate.ReasonTypo && v.Reason != urlgate.ReasonTLDSwap) || len(v.Suggestions) == 0 {
		return ""
	}
	return "Warning: " + v.Domain + " looks like " + strings.Join(v.Suggestions, ", ") +
		" but is a different site. It may be a phishing copy. "
}

func (s *toolScope) approveWebHop(ctx context.Context, requestURL string, v urlgate.Verdict) (bool, error) {
	return s.confirmWebHop(ctx, requestURL, v, "")
}

func (s *toolScope) confirmWebHop(ctx context.Context, requestURL string, v urlgate.Verdict, note string) (bool, error) {
	if v.MustType || v.Reason.MustType() || !v.Fetchable || v.Domain == "" ||
		v.Reason == urlgate.ReasonFlagged || v.Reason == urlgate.ReasonUserFlagged ||
		web.ScreenFetchURL(requestURL, s.screenSearch) != nil {
		return false, errURLBlocked
	}
	// Fail closed on any untrusted verdict that is neither persistently rememberable
	// (UNKNOWN, ALLOW_FEED) nor an explicit single-edit/TLD lookalike handled with
	// lookalikeWarning under DA-123.
	if !v.Trusted && !v.Reason.CanRemember() &&
		v.Reason != urlgate.ReasonTypo && v.Reason != urlgate.ReasonTLDSwap {
		return false, errURLBlocked
	}
	if s.api == nil || s.api.prompter == nil {
		return false, errURLBlocked
	}
	return s.api.prompter.Confirm(ctx, ConfirmRequest{
		Title: "Read website?", Message: v.Host, Detail: lookalikeWarning(v) + note + "Send a request to " + requestURL,
		ConfirmLabel: "Read page", CancelLabel: "Cancel",
	})
}

// Stored page results.
const (
	// pageHandleFormat is the model's handle of page n of a chat.
	pageHandleFormat = "[PAGE_%d]"
	// searchSnippetBytes bounds a snippet in a web_search result. web_read_page on the
	// search's page returns each stored snippet whole.
	searchSnippetBytes = 160
	// The page text one turn gives the model (the title, outline, preview and matches of each
	// fetch and the text of each read) is sized to the model's context window, by the same
	// rule for every model, local or hosted (pageBudget). Pages stay stored whole, so a later
	// message reads on. pageReserveTokens is room for the system prompt, the tools and the
	// replies: the full catalog's base prompt is the first step's prompt in
	// docs/results/pilot-web-cache-memory.md, about 5,400 tokens.
	pageBytesPerToken = 4
	pageReserveTokens = 6000
	// defaultPageBudget applies while the window is not known. A provider that refuses a
	// prompt as too long states its window, and the budget follows it from then on.
	defaultPageBudget = 256 << 10
	minPageBudget     = 4 << 10
	// webPageMaxAge is how long a stored page stays readable (DA-118). The store keeps the
	// newest store.KeepWebPages pages of a chat.
	webPageMaxAge = 24 * time.Hour
)

// Results of web_read_page that a rule refuses.
var (
	errPageNotFound = toolFailure{code: "page_not_found", retry: turn.RetryNever,
		message: "No page of this chat has that handle. Use a [PAGE_N] handle from a web_fetch_page or web_search result."}
	errSectionNotFound = toolFailure{code: "section_not_found", retry: turn.RetryFixArguments,
		message: "The page has no section with that id. Use a section id from the page's outline."}
	errOffsetOutside = toolFailure{code: "offset_outside_page", retry: turn.RetryFixArguments,
		message: "The offset is past the end of the page. Use an offset from the outline or a next_offset."}
	errOffsetOutsideSection = toolFailure{code: "offset_outside_section", retry: turn.RetryFixArguments,
		message: "The offset is outside that section. Read on with offset alone, or pick a section from the outline."}
	errPageBudget = toolFailure{code: "page_budget_used", retry: turn.RetryNever,
		message: "The page text of this turn is used up. Answer from what was read and say what is still unread; the user can ask to read on in a new message."}
	errPageExpired = toolFailure{code: "page_expired", retry: turn.RetryNever,
		message: "That page was read more than a day ago, so it is no longer kept. Fetch its link again to read it."}
)

// pageBudget is the page text this turn may give the model: half of the context window left
// after pageReserveTokens, at pageBytesPerToken, or defaultPageBudget while the window is
// not known. The turn's step and call budgets bound what it reads in any case.
func (s *toolScope) pageBudget() int {
	if s.contextWindow <= 0 {
		return defaultPageBudget
	}
	return max(minPageBudget, (s.contextWindow-pageReserveTokens)/2*pageBytesPerToken)
}

// pageTextLeft is the page text this turn may still give the model.
func (s *toolScope) pageTextLeft() int { return max(0, s.pageBudget()-s.pageBytes) }

// spendPageText cuts text to the page text left in this turn and counts what it keeps.
func (s *toolScope) spendPageText(text string) (string, bool) {
	left := s.pageTextLeft()
	cut := len(text) > left
	if cut {
		text = web.CutWords(text, left)
	}
	s.pageBytes += len(text)
	return text, cut
}

func pageHandle(n int) string { return fmt.Sprintf(pageHandleFormat, n) }

// parsePageHandle returns N of a [PAGE_N] handle.
func parsePageHandle(h string) (int, bool) {
	inner, ok := strings.CutPrefix(strings.TrimSpace(h), "[PAGE_")
	if !ok {
		return 0, false
	}
	inner, ok = strings.CutSuffix(inner, "]")
	n, err := strconv.Atoi(inner)
	return n, ok && err == nil && n >= 1 && strconv.Itoa(n) == inner
}

// searchResult is the model's view of a search: the stored page and short results.
type searchResult struct {
	Page    string       `json:"page,omitempty"`
	Results []web.Result `json:"results"`
}

// fetchResult is the model's view of a fetched page: its stored handle, size and outline,
// and the opening paragraphs. The model reads the rest with web_read_page. Every text field
// is web text inside the data marker.
type fetchResult struct {
	Page         string             `json:"page,omitempty"`
	URLRef       string             `json:"url_ref,omitempty"`
	Status       string             `json:"status"`
	Title        string             `json:"title,omitempty"`
	SizeBytes    int                `json:"size_bytes,omitempty"`
	Blocks       int                `json:"blocks,omitempty"`
	Truncated    bool               `json:"truncated,omitempty"`
	Paid         bool               `json:"paid,omitempty"`
	Outline      []web.OutlineEntry `json:"outline,omitempty"`
	MoreSections int                `json:"more_sections,omitempty"`
	Preview      string             `json:"preview,omitempty"`
	// Find, Matches, More and NextSkip are the page's best matches for the fetch's find, as
	// web_read_page gives them.
	Find     string      `json:"find,omitempty"`
	Matches  []web.Match `json:"matches,omitempty"`
	More     int         `json:"more_matches,omitempty"`
	NextSkip int         `json:"next_skip,omitempty"`
	// PageTextLeft is the page text, in bytes, this turn may still read.
	PageTextLeft int `json:"page_text_left"`
}

// readResult is one read of a stored page. Text, headings and matches are web text inside
// the data marker.
type readResult struct {
	Page       string      `json:"page"`
	Section    string      `json:"section,omitempty"`
	Heading    string      `json:"heading,omitempty"`
	Offset     int         `json:"offset"`
	NextOffset int         `json:"next_offset,omitempty"`
	SectionEnd bool        `json:"section_end,omitempty"`
	Text       string      `json:"text,omitempty"`
	Find       string      `json:"find,omitempty"`
	Matches    []web.Match `json:"matches,omitempty"`
	More       int         `json:"more_matches,omitempty"`
	// NextSkip is the skip that reads on to the next matches of the same find.
	NextSkip int `json:"next_skip,omitempty"`
	// Cut says the turn's page text ran out inside this read; next_offset reads on.
	Cut          bool `json:"cut,omitempty"`
	PageTextLeft int  `json:"page_text_left"`
}

// storeSearch stores screened results as one page of this chat and returns the model's
// view: the page handle and short results.
func (s *toolScope) storeSearch(ctx context.Context, results []web.Result) (json.RawMessage, error) {
	if len(results) == 0 {
		return json.Marshal(searchResult{Results: []web.Result{}})
	}
	// The whole screened results are stored as one page: a heading per result with its
	// link handle and snippet.
	var doc web.Document
	for _, r := range results {
		doc.Blocks = append(doc.Blocks, web.Block{Level: 2, Text: oneLine(r.Title)}, web.Block{Text: "link: " + r.URL})
		if snippet := oneLine(r.Snippet); snippet != "" {
			doc.Blocks = append(doc.Blocks, web.Block{Text: snippet})
		}
	}
	n, err := s.savePage(ctx, store.WebPageSearch, "", doc)
	if err != nil {
		return nil, err
	}
	out := searchResult{Page: pageHandle(n), Results: make([]web.Result, 0, len(results))}
	for _, r := range results {
		s.recordExternalHandles(ctx, r.Title+"\n"+r.Snippet, store.ExternalSourceUntrustedWeb, "", "web search")
		out.Results = append(out.Results, web.Result{Title: s.out.webData(r.Title), URL: r.URL,
			Snippet: s.out.webData(web.CutWords(r.Snippet, searchSnippetBytes))})
	}
	turn.MarkWebEvidence(ctx)
	return json.Marshal(out)
}

// oneLine folds all whitespace to single spaces.
func oneLine(text string) string { return strings.Join(strings.Fields(text), " ") }

// storeFetched screens a fetched page, stores it whole as the next page of this chat and
// returns the model's view of it: handle, size, outline and opening paragraphs, and, when
// find is set, the page's best matches for it.
func (s *toolScope) storeFetched(ctx context.Context, handle string, page web.Page, find string) (json.RawMessage, error) {
	res := fetchResult{URLRef: handle, Status: page.Status, Paid: page.Paid, PageTextLeft: s.pageTextLeft()}
	if page.Status != web.StatusOK {
		return json.Marshal(res)
	}
	doc, err := s.screenDocument(ctx, page.Doc)
	if err != nil {
		return nil, err
	}
	// Tag every external address handle on the fetched page as user_web ONLY when handle is
	// a user-typed TrustTrusted [URL_N]; search results, off-site links, and web_open_link
	// pages are tagged untrusted_web and refused by offer_external_payment.
	webSourceKind := store.ExternalSourceUntrustedWeb
	webSourceLabel := "external website"
	if handle != "" && s.privacy != nil {
		if e, ok := s.privacy.Entry(handle); ok && e.Kind == vault.KindURL && e.TrustClass == vault.TrustTrusted {
			webSourceKind = store.ExternalSourceUserWeb
			webSourceLabel = e.CanonicalValue
		}
	}
	var pageHandlesBuf strings.Builder
	pageHandlesBuf.WriteString(doc.Title)
	for _, blk := range doc.Blocks {
		pageHandlesBuf.WriteByte('\n')
		pageHandlesBuf.WriteString(blk.Text)
	}
	s.recordExternalHandles(ctx, pageHandlesBuf.String(), webSourceKind, handle, webSourceLabel)
	n, err := s.savePage(ctx, store.WebPageFetched, handle, doc)
	if err != nil {
		return nil, err
	}
	if s.fetchedPages == nil {
		s.fetchedPages = make(map[string]int)
	}
	s.fetchedPages[handle] = n
	res.Page, res.SizeBytes, res.Blocks, res.Truncated = pageHandle(n), doc.Bytes(), len(doc.Blocks), doc.Truncated
	// The title, outline and preview count toward the turn's page text, in that order.
	title, _ := s.spendPageText(doc.Title)
	res.Title = s.out.webData(title)
	outline, more := web.Outline(web.Sections(doc.Blocks))
	for i, e := range outline {
		if len(e.Heading) > s.pageTextLeft() {
			outline, more = outline[:i], more+len(outline)-i
			break
		}
		s.pageBytes += len(e.Heading)
		outline[i].Heading = s.out.webData(e.Heading)
	}
	res.Outline, res.MoreSections = outline, more
	preview, _ := s.spendPageText(web.Preview(doc.Blocks))
	res.Preview = s.out.webData(preview)
	if find != "" {
		res.Find = find
		if res.Matches, res.More, _, err = s.findMatches(ctx, doc.Blocks, web.Sections(doc.Blocks), find, 0, len(doc.Blocks), 0); err != nil {
			return nil, err
		}
		if res.More > 0 {
			res.NextSkip = len(res.Matches)
		}
	}
	res.PageTextLeft = s.pageTextLeft()
	if res.Title != "" || len(res.Outline) > 0 || res.Preview != "" || len(res.Matches) > 0 {
		turn.MarkWebEvidence(ctx)
	}
	return json.Marshal(res)
}

// savePage stores doc as the next page of this chat, linked to this turn, and returns its
// number. doc must already be screened.
func (s *toolScope) savePage(ctx context.Context, kind, sourceRef string, doc web.Document) (int, error) {
	blocks := doc.Blocks
	if blocks == nil {
		blocks = []web.Block{}
	}
	data, err := json.Marshal(blocks)
	if err != nil {
		return 0, err
	}
	return s.api.store.SaveWebPage(ctx, store.WebPage{
		ConversationID: s.convID, TurnID: s.turnID, Kind: kind, SourceRef: sourceRef, Title: doc.Title,
		BlocksJSON: string(data), TextBytes: doc.Bytes(), Truncated: doc.Truncated, CreatedMs: s.api.clock().UnixMilli(),
	})
}

// webSeamBytes is how much screened text on each side of a batch boundary screenDocument
// re-checks in a combined pass so secrets or wrapped addresses split across batches cannot
// escape detection. webScreenBatchBytes bounds each batch so two adjacent seam windows
// always stay well below screen.MaxExternalTextBytes.
const (
	webSeamBytes        = 8 << 10
	webScreenBatchBytes = screen.MaxExternalTextBytes / 4
)

// screenDocument screens the blocks of a fetched page with the web screen, in batches of
// whole blocks under the screen's input limit (a page keeps up to 1 MiB of text, DA-67), with
// overlapping boundary re-screens over the already-screened tail and head of adjacent batches
// so split secrets and wrapped handles are caught without un-redacting earlier matches.
func (s *toolScope) screenDocument(ctx context.Context, doc web.Document) (web.Document, error) {
	if s.privacy == nil {
		return web.Document{}, screenError{errors.New("app: privacy coordinator unavailable")}
	}
	out := web.Document{Truncated: doc.Truncated}
	blocks := splitLongBlocks(doc.Blocks, webScreenBatchBytes)
	batches := web.Batches(blocks, webScreenBatchBytes)
	var outBlocks []web.Block
	for _, batch := range batches {
		body := web.Document{Blocks: batch}.EncodeLines()
		if body == "" {
			continue
		}
		safe, err := s.privacy.ScreenWebText(ctx, s.seq, body)
		if err != nil {
			return web.Document{}, screenError{err}
		}
		curBlocks := web.DecodeLines(safe.Text)
		if len(outBlocks) == 0 {
			outBlocks = curBlocks
			continue
		}
		if len(curBlocks) == 0 {
			continue
		}
		tail := tailBlocks(outBlocks, webSeamBytes)
		head := headBlocks(curBlocks, webSeamBytes)
		combined := make([]web.Block, 0, len(tail)+len(head))
		combined = append(combined, tail...)
		combined = append(combined, head...)
		seamIn := web.Document{Blocks: combined}.EncodeLines()
		if seamIn != "" && len(seamIn) <= screen.MaxExternalTextBytes {
			seamSafe, err := s.privacy.RescreenWebText(ctx, s.seq, seamIn)
			if err != nil {
				return web.Document{}, screenError{err}
			}
			if seamSafe.Text != seamIn {
				outBlocks = append(outBlocks[:len(outBlocks)-len(tail)], web.DecodeLines(seamSafe.Text)...)
				outBlocks = append(outBlocks, curBlocks[len(head):]...)
				continue
			}
		}
		outBlocks = append(outBlocks, curBlocks...)
	}
	out.Blocks = outBlocks
	if title := strings.TrimSpace(doc.Title); title != "" {
		safe, err := s.privacy.ScreenWebText(ctx, s.seq, title)
		if err != nil {
			return web.Document{}, screenError{err}
		}
		out.Title = oneLine(safe.Text)
	}
	return out, nil
}

func splitLongBlocks(blocks []web.Block, maxBytes int) []web.Block {
	var out []web.Block
	for _, b := range blocks {
		if blockEncodedBytes(b) <= maxBytes {
			out = append(out, b)
			continue
		}
		limit := max(maxBytes-4, 64)
		parts := splitUTF8Chunks(b.Text, limit)
		for i, p := range parts {
			lvl := 0
			if i == 0 {
				lvl = b.Level
			}
			out = append(out, web.Block{Level: lvl, Text: p})
		}
	}
	return out
}

// splitUTF8Chunks splits s into valid-UTF-8 slices of at most maxBytes bytes (preferring a
// space or tab break near the end of each slice) without duplicating leading whitespace or
// slicing inside a multi-byte rune.
func splitUTF8Chunks(s string, maxBytes int) []string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return []string{s}
	}
	var out []string
	for len(s) > maxBytes {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		if cut == 0 {
			_, cut = utf8.DecodeRuneInString(s)
		}
		minBreak := cut - cut/4
		if sp := strings.LastIndexAny(s[:cut], " \t"); sp > 0 && sp >= minBreak {
			out = append(out, s[:sp])
			s = s[sp+1:]
			continue
		}
		out = append(out, s[:cut])
		s = s[cut:]
	}
	if s != "" {
		out = append(out, s)
	}
	return out
}

func blockEncodedBytes(b web.Block) int {
	n := len(b.Text)
	if b.Level > 0 {
		n += 3
	}
	return n
}

func tailBlocks(blocks []web.Block, maxBytes int) []web.Block {
	if len(blocks) == 0 {
		return nil
	}
	size, start := 0, len(blocks)
	for i := len(blocks) - 1; i >= 0; i-- {
		n := blockEncodedBytes(blocks[i])
		if start < len(blocks) {
			n++
		}
		if start < len(blocks) && size+n > maxBytes {
			break
		}
		size += n
		start = i
	}
	return blocks[start:]
}

func headBlocks(blocks []web.Block, maxBytes int) []web.Block {
	if len(blocks) == 0 {
		return nil
	}
	size, end := 0, 0
	for i, b := range blocks {
		n := blockEncodedBytes(b)
		if i > 0 {
			n++
		}
		if i > 0 && size+n > maxBytes {
			break
		}
		size += n
		end = i + 1
	}
	return blocks[:end]
}

// readPage returns one chunk of a stored page of this chat: a section, the passages that
// match a keyword search, or the whole blocks from an offset. The text was screened when
// the page was stored and passes RescreenWebText again here, so a secret configured since
// then is removed too. Every read that returns text marks page text in the turn.
func (s *toolScope) readPage(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var args struct {
		Page    string `json:"page"`
		Section string `json:"section"`
		Find    string `json:"find"`
		Skip    int    `json:"skip"`
		Offset  *int   `json:"offset"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	n, ok := parsePageHandle(args.Page)
	if !ok {
		return nil, errPageNotFound
	}
	stored, err := s.api.store.GetWebPage(ctx, s.convID, n)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errPageNotFound
	}
	if err != nil {
		return nil, err
	}
	if pageExpired(s.api.clock(), stored.CreatedMs) {
		return nil, errPageExpired
	}
	if s.pageTextLeft() == 0 {
		return nil, errPageBudget
	}
	var blocks []web.Block
	if err := json.Unmarshal([]byte(stored.BlocksJSON), &blocks); err != nil {
		return nil, err
	}
	sections := web.Sections(blocks)
	res := readResult{Page: pageHandle(n)}
	var sec web.Section
	if args.Section != "" {
		if sec, ok = web.SectionByID(sections, args.Section); !ok {
			return nil, errSectionNotFound
		}
	}

	if find := strings.TrimSpace(args.Find); find != "" {
		res.Find = find
		from, to := 0, len(blocks)
		if args.Section != "" {
			from, to = sec.Start, sec.End
		}
		skip := max(args.Skip, 0)
		if res.Matches, res.More, res.Cut, err = s.findMatches(ctx, blocks, sections, find, from, to, skip); err != nil {
			return nil, err
		}
		if res.More > 0 {
			res.NextSkip = skip + len(res.Matches)
		}
		res.PageTextLeft = s.pageTextLeft()
		if len(res.Matches) > 0 {
			turn.MarkWebEvidence(ctx)
		}
		return json.Marshal(res)
	}

	start, stop := 0, 0
	if args.Offset != nil {
		if start = *args.Offset; start < 0 {
			return nil, errOffsetOutside
		}
	}
	if args.Section != "" {
		switch {
		case args.Offset == nil:
			start = sec.Start
		case start < sec.Start || start >= sec.End:
			return nil, errOffsetOutsideSection
		}
		stop = sec.End
	}
	if len(blocks) == 0 {
		return json.Marshal(res)
	}
	chunk, err := web.ReadChunk(blocks, sections, start, stop, min(web.ChunkBytes, s.pageTextLeft()))
	if err != nil {
		return nil, errOffsetOutside
	}
	at, _ := web.SectionByID(sections, chunk.Section)
	res.Section, res.Offset, res.NextOffset = chunk.Section, chunk.Offset, chunk.Next
	if args.Section != "" && (chunk.Next == 0 || chunk.Next >= sec.End) {
		// A section read ends with its section; the outline names the next one.
		res.NextOffset, res.SectionEnd = 0, true
	}
	heading, err := s.screenStored(ctx, web.CutWords(at.Heading, 120))
	if err != nil {
		return nil, err
	}
	text, err := s.screenStored(ctx, chunk.Text)
	if err != nil {
		return nil, err
	}
	heading, _ = s.spendPageText(heading)
	if text, res.Cut = s.spendPageText(text); res.Cut {
		// The turn's page text ran out inside this chunk: a later read starts it again.
		res.NextOffset, res.SectionEnd = chunk.Offset, false
	}
	res.Heading, res.Text = s.out.webData(heading), s.out.webData(text)
	res.PageTextLeft = s.pageTextLeft()
	if res.Text != "" || res.Heading != "" {
		turn.MarkWebEvidence(ctx)
	}
	return json.Marshal(res)
}

// findMatches returns the best matches of find in blocks from to end-1 after the first skip
// ranked matches (web.FindRangeFrom), within web.FindBytes and the page text left in this
// turn. Each passes screenStored and comes inside the data marker. cut says the turn's
// page text ran out inside them.
func (s *toolScope) findMatches(ctx context.Context, blocks []web.Block, sections []web.Section, find string, from, to, skip int) (matches []web.Match, more int, cut bool, err error) {
	ranked, more := web.FindRangeFrom(blocks, sections, find, from, to, skip, min(web.FindBytes, s.pageTextLeft()))
	for i, m := range ranked {
		if s.pageTextLeft() == 0 {
			more += len(ranked) - i
			cut = true
			break
		}
		if m.Text, err = s.screenStored(ctx, m.Text); err != nil {
			return nil, 0, false, err
		}
		var c bool
		m.Text, c = s.spendPageText(m.Text)
		cut = cut || c
		if m.Text != "" {
			m.Text = s.out.webData(m.Text)
			matches = append(matches, m)
		}
	}
	return matches, more, cut, nil
}

// screenStored re-screens stored page text with full web-screening rules (including 6-word
// BIP-39 fragment redaction and newly configured credentials) while keeping verified
// external vault handles and existing redaction markers intact. Any forged or non-external
// handle in stored text is defused by RescreenWebText.
func (s *toolScope) screenStored(ctx context.Context, text string) (string, error) {
	if text == "" {
		return "", nil
	}
	if s.privacy == nil {
		return "", screenError{errors.New("app: privacy coordinator unavailable")}
	}
	safe, err := s.privacy.RescreenWebText(ctx, s.seq, text)
	if err != nil {
		return "", screenError{err}
	}
	return safe.Text, nil
}

// pageHandles lists the handles of the conversation's stored pages that are still readable,
// for the [Environment] block. They are handles only, with no page text, so the block never
// holds page text.
func (s *toolScope) pageHandles(ctx context.Context, conversationID string) []string {
	list, err := s.api.store.ListWebPages(ctx, conversationID)
	if err != nil {
		logCause("web pages", err)
		return nil
	}
	now := s.api.clock()
	out := make([]string, 0, len(list))
	for _, p := range list {
		if !pageExpired(now, p.CreatedMs) {
			out = append(out, pageHandle(p.N))
		}
	}
	return out
}

// pageExpired reports whether a page stored at createdMs is past webPageMaxAge at now.
func pageExpired(now time.Time, createdMs int64) bool {
	return now.Sub(time.UnixMilli(createdMs)) > webPageMaxAge
}

// discoverURL screens raw as page text and records its [EXT_URL_N] handle as a link of this
// turn that web_fetch_page may read, as a search result is. It returns "" for a URL that the
// outbound rules refuse or that the screen does not turn into a URL handle.
func (s *toolScope) discoverURL(ctx context.Context, raw string) (string, error) {
	if web.ScreenFetchURL(raw, s.screenSearch) != nil {
		return "", nil
	}
	link, err := s.privacy.ScreenWebText(ctx, s.seq, raw)
	if err != nil {
		return "", screenError{err}
	}
	ref, ok := s.privacy.LookupExternalHandle(link.Text)
	if !ok {
		return "", nil
	}
	entry, err := s.privacy.ResolveExternal(ref)
	if err != nil {
		return "", err
	}
	if entry.Kind != vault.KindURL {
		return "", nil
	}
	if s.discoveredURLs == nil {
		s.discoveredURLs = make(map[string]string)
	}
	s.discoveredURLs[entry.Handle] = entry.CanonicalValue
	return entry.Handle, nil
}
