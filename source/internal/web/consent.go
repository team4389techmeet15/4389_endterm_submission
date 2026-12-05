// Package web holds capability-bound web fetch, web search, HTML text
// extraction, and explicit user-consent validators.
package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"accesslayer/internal/core"
	"accesslayer/internal/urlgate"
)

// MaxSearchQueryBytes is the maximum permitted search query size in UTF-8 bytes.
const MaxSearchQueryBytes = 200

var (
	// ErrChoice reports an invalid set of site consent choices.
	ErrChoice = errors.New("web: invalid site choice")
	// ErrSearchQuery reports that a search query failed privacy or syntax screening.
	ErrSearchQuery = errors.New("web: search query rejected by screening")
	// ErrSearchConsent reports an invalid, mismatched, or unapproved search consent.
	ErrSearchConsent = errors.New("web: invalid search query consent")
)

// Site is one URL awaiting a user decision.
type Site struct {
	Ref         string         `json:"ref"`
	URL         string         `json:"url"`
	Host        string         `json:"host"`
	Domain      string         `json:"domain"`
	Reason      urlgate.Reason `json:"reason"`
	Suggestions []string       `json:"suggestions,omitempty"`
	MustType    bool           `json:"must_type"`
	CanRemember bool           `json:"can_remember"`
}

// SiteFromVerdict constructs a consent Site from a urlgate Verdict.
func SiteFromVerdict(ref string, v urlgate.Verdict) Site {
	return Site{
		Ref:         ref,
		URL:         v.URL,
		Host:        v.Host,
		Domain:      v.Domain,
		Reason:      v.Reason,
		Suggestions: slices.Clone(v.Suggestions),
		MustType:    v.MustType,
		CanRemember: urlgate.CanRemember(v),
	}
}

// Choice is the user's decision for one site. Action is "use", "keep" or
// "skip". Domain is the picked suggestion for "use", and the site's own
// Domain for "keep" and "skip".
type Choice struct {
	Ref      string `json:"ref"`
	Action   string `json:"action"`
	Domain   string `json:"domain,omitempty"`
	Typed    string `json:"typed,omitempty"`
	Remember bool   `json:"remember,omitempty"`
}

// Request is a paused turn waiting for per-site choices. A Request with zero
// Sites is a completion record.
type Request struct {
	ConversationID string             `json:"conversation_id,omitempty"`
	TurnID         string             `json:"turn_id,omitempty"`
	RequestID      string             `json:"request_id,omitempty"`
	CorrelationID  core.CorrelationID `json:"correlation_id,omitempty"`
	Sites          []Site             `json:"sites"`
	Choices        []Choice           `json:"choices,omitempty"`
	State          json.RawMessage    `json:"state,omitempty"`
}

// Decide validates choices (exactly one per site, any order) and returns a
// copy of r with Choices set in site order. r is never modified.
func (r Request) Decide(choices []Choice) (Request, error) {
	if len(choices) != len(r.Sites) {
		return Request{}, fmt.Errorf("%w: got %d choices for %d sites", ErrChoice, len(choices), len(r.Sites))
	}
	byRef := make(map[string]Choice, len(choices))
	for _, c := range choices {
		if _, dup := byRef[c.Ref]; dup {
			return Request{}, fmt.Errorf("%w: duplicate ref %q", ErrChoice, c.Ref)
		}
		byRef[c.Ref] = c
	}
	ordered := make([]Choice, 0, len(r.Sites))
	for _, s := range r.Sites {
		c, ok := byRef[s.Ref]
		if !ok {
			return Request{}, fmt.Errorf("%w: no choice for %q", ErrChoice, s.Ref)
		}
		delete(byRef, s.Ref)
		if err := validateSiteChoice(s, c); err != nil {
			return Request{}, err
		}
		ordered = append(ordered, c)
	}
	if len(byRef) > 0 {
		return Request{}, fmt.Errorf("%w: unknown ref", ErrChoice)
	}
	out := r
	out.Choices = ordered
	return out, nil
}

func validateSiteChoice(s Site, c Choice) error {
	switch c.Action {
	case "use":
		if c.Domain == "" || !slices.Contains(s.Suggestions, c.Domain) {
			return fmt.Errorf("%w: %q is not a suggestion for %q", ErrChoice, c.Domain, s.Ref)
		}
		if c.Remember {
			return fmt.Errorf("%w: cannot remember a suggestion for %q", ErrChoice, s.Ref)
		}
	case "keep":
		if err := namesSite(s, c); err != nil {
			return err
		}
		// Enforce urlgate.CanRemember strictly from Reason regardless of any
		// serialized Site.CanRemember boolean: lookalike, flagged, IP-literal,
		// and non-PSL verdicts can never be persistently whitelisted.
		if c.Remember && !s.Reason.CanRemember() {
			return fmt.Errorf("%w: cannot persistently remember %q verdict for %q", ErrChoice, s.Reason, s.Ref)
		}
		if (s.MustType || s.Reason.MustType()) && !strings.EqualFold(strings.TrimSpace(c.Typed), s.Domain) {
			return fmt.Errorf("%w: typed domain does not match for %q", ErrChoice, s.Ref)
		}
	case "skip":
		if err := namesSite(s, c); err != nil {
			return err
		}
	default:
		return fmt.Errorf("%w: unknown action %q", ErrChoice, c.Action)
	}
	return nil
}

// namesSite requires a keep or skip to name the site's own domain, so a choice
// made for one site cannot be replayed onto a later site with the same ref
// (a redirect re-pause reuses the ref).
func namesSite(s Site, c Choice) error {
	if c.Domain == "" || c.Domain != s.Domain {
		return fmt.Errorf("%w: %s must name %q for %q", ErrChoice, c.Action, s.Domain, s.Ref)
	}
	return nil
}

// Decided reports whether every site has a choice.
func (r Request) Decided() bool {
	return r.Choices != nil && len(r.Choices) == len(r.Sites)
}

// QueryScreener is an optional caller-supplied privacy screener (such as
// internal/privacy/guard) applied on top of web's built-in screening rules.
type QueryScreener func(query string) error

// SearchQueryDecision captures the user's explicit approve/reject choice for a
// screened outbound search query.
type SearchQueryDecision struct {
	RequestID string `json:"request_id"`
	Query     string `json:"query"`
	Approved  bool   `json:"approved"`
}

// SearchQueryConsent represents one screened search query structured for
// explicit UI display and user approval before network dispatch.
type SearchQueryConsent struct {
	RequestID     string               `json:"request_id"`
	CorrelationID core.CorrelationID   `json:"correlation_id,omitempty"`
	Query         string               `json:"query"`
	Destination   string               `json:"destination,omitempty"`
	ViaTor        bool                 `json:"via_tor"`
	Decision      *SearchQueryDecision `json:"decision,omitempty"`
}

// NewSearchQueryConsent screens rawQuery and constructs a pending consent
// prompt bound to requestID and destination metadata.
func NewSearchQueryConsent(
	requestID string,
	rawQuery string,
	destination string,
	viaTor bool,
	corrID core.CorrelationID,
	extra QueryScreener,
) (SearchQueryConsent, error) {
	reqID := strings.TrimSpace(requestID)
	if reqID == "" || len(reqID) > 128 {
		return SearchQueryConsent{}, fmt.Errorf("%w: missing or oversized request_id", ErrSearchConsent)
	}
	cleanQuery, err := ScreenSearchQuery(rawQuery, extra)
	if err != nil {
		return SearchQueryConsent{}, err
	}
	return SearchQueryConsent{
		RequestID:     reqID,
		CorrelationID: corrID,
		Query:         cleanQuery,
		Destination:   strings.TrimSpace(destination),
		ViaTor:        viaTor,
	}, nil
}

// Decide validates dec against c and returns an updated copy of c without
// mutating the receiver. The decision must name the exact RequestID and Query
// shown to the user.
func (c SearchQueryConsent) Decide(dec SearchQueryDecision) (SearchQueryConsent, error) {
	if c.RequestID == "" || c.Query == "" {
		return SearchQueryConsent{}, fmt.Errorf("%w: incomplete consent request", ErrSearchConsent)
	}
	if dec.RequestID != c.RequestID {
		return SearchQueryConsent{}, fmt.Errorf("%w: request_id mismatch", ErrSearchConsent)
	}
	if dec.Query != c.Query {
		return SearchQueryConsent{}, fmt.Errorf("%w: query mismatch", ErrSearchConsent)
	}
	if _, err := ScreenSearchQuery(c.Query, nil); err != nil {
		return SearchQueryConsent{}, err
	}
	copyDec := dec
	out := c
	out.Decision = &copyDec
	return out, nil
}

// Approved reports whether the user explicitly approved this exact request and query.
func (c SearchQueryConsent) Approved() bool {
	return c.RequestID != "" &&
		c.Query != "" &&
		c.Decision != nil &&
		c.Decision.Approved &&
		c.Decision.RequestID == c.RequestID &&
		c.Decision.Query == c.Query
}

// ValidateForDispatch verifies that the search query was explicitly approved
// and still passes all privacy/syntax screening rules before dispatch.
func (c SearchQueryConsent) ValidateForDispatch(extra QueryScreener) error {
	if !c.Approved() {
		return fmt.Errorf("%w: search query not approved", ErrSearchConsent)
	}
	if _, err := ScreenSearchQuery(c.Query, extra); err != nil {
		return err
	}
	return nil
}

var (
	// Internal opaque and sequential vault handles (e.g., u_abcdef, draft_abcdef, [ADDR_1], [MY_WALLET]).
	opaqueHandleRe       = regexp.MustCompile(`\b(?:u|p|q|so|ev|op|doc|rpc|sec|mdl|ord|oco|ent|ent_c|ent_w|conv|turn|card|card_chat|card_review|fill|draft|mdraft|rdraft|x402|x402_consent)_[0-9a-fA-F]{6,}\b`)
	vaultHandleBracketRe = regexp.MustCompile(`(?i)\[(?:MY_WALLET|(?:EXT_)?(?:ZK_ADDR|ADDR|AMT|NAME|CONTACT(?:_ALIAS)?|TX|URL|PERSON|WALLET(?:_ALIAS)?|EMAIL|PHONE|STREET|ACCOUNT|ORDER|LABEL|REDACTED)_[0-9]+)\]`)
	vaultHandleBareRe    = regexp.MustCompile(`(?i)\b(?:MY_WALLET|(?:EXT_)?(?:ZK_ADDR|ADDR|AMT|NAME|CONTACT(?:_ALIAS)?|TX|URL|PERSON|WALLET(?:_ALIAS)?|EMAIL|PHONE|STREET|ACCOUNT|ORDER|LABEL|REDACTED)_[0-9]+)\b`)
	// Ethereum 20-byte addresses, DT-37 shortened addresses, and 32-byte private keys.
	prefixed40HexRe   = regexp.MustCompile(`(?i)\b0x[0-9a-f]{40}\b`)
	prefixed64HexRe   = regexp.MustCompile(`(?i)\b0x[0-9a-f]{64}\b`)
	shortenedAddrRe   = regexp.MustCompile(`(?i)\b0x[0-9a-f]{4,8}(?:\.{2,3}|\x{2026})[0-9a-f]{4,8}\b`)
	groupedPrefixedRe = regexp.MustCompile(`(?i)\b0x(?:[0-9a-f]{2,16}[\s:-]){2,}[0-9a-f]{2,16}\b`)
	bare40HexRe       = regexp.MustCompile(`(?i)\b[0-9a-f]{40}\b`)
	bare64HexRe       = regexp.MustCompile(`(?i)\b[0-9a-f]{64}\b`)
	// Git commit SHA-1 path segments on known code hosting domains.
	gitCommitPathRe = regexp.MustCompile(`(?i)(/(?:commit|commits|blob|tree|raw)/)([0-9a-f]{40})(?:/|$)`)
	rawGitHubPathRe = regexp.MustCompile(`(?i)(^/[^/\s]+/[^/\s]+/)([0-9a-f]{40})(?:/|$)`)
	// Wallet extended keys, WIF keys, PEM headers, API keys, Bearer, and labeled secrets.
	extendedKeyRe   = regexp.MustCompile(`\b[xtyz](?:prv|pub)[1-9A-HJ-NP-Za-km-z]{50,}\b`)
	wifKeyRe        = regexp.MustCompile(`\b[5KL][1-9A-HJ-NP-Za-km-z]{50,51}\b`)
	pemPrivateKeyRe = regexp.MustCompile(`(?i)-----\s*BEGIN\s+[A-Z0-9 ]*PRIVATE\s+KEY\s*-----`)
	apiKeyRe        = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{12,}|sk_(?:live|test)_[A-Za-z0-9]{12,}|AIza[0-9A-Za-z_-]{20,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|AKIA[0-9A-Z]{16}|xox[baprs]-[A-Za-z0-9-]{10,})\b`)
	bearerRe        = regexp.MustCompile(`(?i)\bbearer\s+([A-Za-z0-9._~+/=-]{8,})`)
	labeledSecretRe = regexp.MustCompile(`(?i)\b(?:private[_ -]?key|seed[_ -]?phrase|recovery[_ -]?phrase|mnemonic|secret[_ -]?key|api[_ -]?key|apikey|password|passwd|access[_ -]?token)\s*[:=]\s*\S+`)
	urlCredsRe      = regexp.MustCompile(`://[^/\s@]+:[^/\s@]+@`)
)

// ScreenSearchQuery validates and screens a candidate outbound search query.
// It rejects empty, oversized (> 200 bytes), control-bearing, handle-bearing,
// address-bearing, and secret-bearing queries. Returned errors never echo the query.
func ScreenSearchQuery(raw string, extra QueryScreener) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("%w: invalid utf-8", ErrSearchQuery)
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return "", fmt.Errorf("%w: control characters not allowed", ErrSearchQuery)
		}
	}
	q := strings.TrimSpace(raw)
	if q == "" {
		return "", fmt.Errorf("%w: empty query", ErrSearchQuery)
	}
	if len(q) > MaxSearchQueryBytes {
		return "", fmt.Errorf("%w: query exceeds %d bytes", ErrSearchQuery, MaxSearchQueryBytes)
	}

	folded := foldForScreening(q)
	if strings.Contains(folded, "[[") || strings.Contains(folded, "]]") ||
		opaqueHandleRe.MatchString(folded) ||
		vaultHandleBracketRe.MatchString(folded) ||
		vaultHandleBareRe.MatchString(folded) {
		return "", fmt.Errorf("%w: internal handles are not allowed in search queries", ErrSearchQuery)
	}
	if containsAddressOrHexSecret(folded) {
		return "", fmt.Errorf("%w: addresses and raw keys are not allowed in search queries", ErrSearchQuery)
	}
	if containsCredentialSecret(folded) {
		return "", fmt.Errorf("%w: credentials or secrets are not allowed in search queries", ErrSearchQuery)
	}
	if extra != nil {
		if err := extra(q); err != nil {
			return "", fmt.Errorf("%w: blocked by privacy screener", ErrSearchQuery)
		}
	}
	return q, nil
}

// foldForScreening strips invisible format/combining runes and folds fullwidth,
// ellipsis, and mathematical alphanumeric forms to ASCII so obfuscated handles,
// addresses, and secrets cannot bypass query screening.
func foldForScreening(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Mn, r) {
			continue
		}
		switch {
		case r == '\u2026':
			b.WriteString("...")
		case r == '\u2025':
			b.WriteString("..")
		case r >= 0xff01 && r <= 0xff5e:
			b.WriteRune(r - 0xfee0)
		case r == 0x3000:
			b.WriteByte(' ')
		case r >= 0x1d400 && r <= 0x1d7ff:
			if f := []rune(norm.NFKC.String(string(r))); len(f) == 1 && f[0] < utf8.RuneSelf {
				b.WriteRune(f[0])
			} else {
				b.WriteRune(r)
			}
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func containsAddressOrHexSecret(s string) bool {
	if prefixed40HexRe.MatchString(s) || prefixed64HexRe.MatchString(s) || shortenedAddrRe.MatchString(s) {
		return true
	}
	for _, m := range groupedPrefixedRe.FindAllString(s, -1) {
		hexCount := 0
		for i := 2; i < len(m); i++ {
			c := m[i]
			if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
				hexCount++
			}
		}
		if hexCount == 40 || hexCount == 64 {
			return true
		}
	}
	for _, m := range bare40HexRe.FindAllString(s, -1) {
		if strings.ContainsAny(m, "abcdefABCDEF") {
			return true
		}
	}
	for _, m := range bare64HexRe.FindAllString(s, -1) {
		if strings.ContainsAny(m, "abcdefABCDEF") {
			return true
		}
	}
	return false
}

// looksLikeBearerToken distinguishes real credentials ("eyJhbGci...", "tok_1234",
// "AbCdEfGh12") from ordinary English words following "bearer" ("bearer authentication",
// "bearer instrument").
func looksLikeBearerToken(tok string) bool {
	if len(tok) >= 24 {
		return true
	}
	var hasLower, hasInnerUpper bool
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		switch {
		case c >= '0' && c <= '9':
			return true
		case c == '.' || c == '_' || c == '~' || c == '+' || c == '/' || c == '=' || c == '-':
			return true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= 'A' && c <= 'Z':
			if i > 0 {
				hasInnerUpper = true
			}
		}
	}
	return hasLower && hasInnerUpper
}

func containsCredentialSecret(s string) bool {
	if extendedKeyRe.MatchString(s) ||
		wifKeyRe.MatchString(s) ||
		pemPrivateKeyRe.MatchString(s) ||
		apiKeyRe.MatchString(s) ||
		labeledSecretRe.MatchString(s) ||
		urlCredsRe.MatchString(s) {
		return true
	}
	for _, m := range bearerRe.FindAllStringSubmatch(s, -1) {
		if len(m) > 1 && looksLikeBearerToken(m[1]) {
			return true
		}
	}
	lower := strings.ToLower(s)
	if strings.Contains(lower, `"crypto"`) &&
		(strings.Contains(lower, `"ciphertext"`) || strings.Contains(lower, `"kdf"`)) {
		return true
	}
	return false
}

// stripGitCommitSHAs masks at most one bare 40-hex Git commit SHA-1 path segment on known
// code hosts before bare-address screening. It slices the raw URL string directly without
// re-encoding spaces or other unescaped bytes, requires http/https with no userinfo, and
// never touches 0x-prefixed addresses, query parameters, fragments, or CheckOutboundEgress.
func stripGitCommitSHAs(folded string) string {
	low := strings.ToLower(folded)
	var authStart int
	switch {
	case strings.HasPrefix(low, "https://"):
		authStart = len("https://")
	case strings.HasPrefix(low, "http://"):
		authStart = len("http://")
	default:
		return folded
	}
	headEnd := strings.IndexAny(folded[authStart:], "?#")
	if headEnd < 0 {
		headEnd = len(folded)
	} else {
		headEnd += authStart
	}
	slashRel := strings.IndexByte(folded[authStart:headEnd], '/')
	if slashRel < 0 {
		return folded
	}
	authority := folded[authStart : authStart+slashRel]
	if strings.Contains(authority, "@") {
		return folded
	}
	host := strings.ToLower(authority)
	if colon := strings.IndexByte(host, ':'); colon >= 0 {
		host = host[:colon]
	}
	switch host {
	case "github.com", "raw.githubusercontent.com", "gist.github.com", "gitlab.com":
	default:
		return folded
	}
	pathStart := authStart + slashRel
	rawPath := folded[pathStart:headEnd]
	m := gitCommitPathRe.FindStringSubmatchIndex(rawPath)
	if m == nil && host == "raw.githubusercontent.com" {
		m = rawGitHubPathRe.FindStringSubmatchIndex(rawPath)
	}
	if m == nil {
		return folded
	}
	// Replace only the single 40-hex SHA capture group in place; preserve all other bytes verbatim.
	shaStart, shaEnd := pathStart+m[4], pathStart+m[5]
	return folded[:shaStart] + "git-commit-sha" + folded[shaEnd:]
}

// ScreenFetchURL rejects protected data in the sanitized URL that will be sent.
// Each form is checked so a percent-escaped path or query gets the same policy.
func ScreenFetchURL(requestURL string, extra QueryScreener) error {
	for range 4 {
		folded := foldForScreening(requestURL)
		if vaultHandleBracketRe.MatchString(folded) || vaultHandleBareRe.MatchString(folded) ||
			containsAddressOrHexSecret(stripGitCommitSHAs(folded)) || containsCredentialSecret(folded) {
			return ErrChoice
		}
		if extra != nil && extra(requestURL) != nil {
			return ErrChoice
		}
		decoded, err := url.QueryUnescape(requestURL)
		if err != nil {
			return ErrChoice
		}
		if decoded == requestURL {
			return nil
		}
		requestURL = decoded
	}
	return ErrChoice
}
