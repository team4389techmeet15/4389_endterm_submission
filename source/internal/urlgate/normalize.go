package urlgate

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
	"golang.org/x/text/unicode/norm"
)

// Reason is a verdict code explaining why a URL got its verdict.
type Reason string

const (
	ReasonEmpty       Reason = "EMPTY"
	ReasonBadScheme   Reason = "BAD_SCHEME"
	ReasonInvalidHost Reason = "INVALID_HOST"
	ReasonIPLiteral   Reason = "IP_LITERAL"

	// Trusted verdicts.
	ReasonSafeBrand   Reason = "SAFE_BRAND"
	ReasonAllowVetted Reason = "ALLOW_VETTED"
	ReasonUserSafe    Reason = "USER_SAFE"
	ReasonAllowFeed   Reason = "ALLOW_FEED"

	// Confirm verdicts.
	ReasonFlagged          Reason = "FLAGGED"
	ReasonUserFlagged      Reason = "USER_FLAGGED"
	ReasonBrandInSubdomain Reason = "BRAND_IN_SUBDOMAIN"
	ReasonHomoglyph        Reason = "HOMOGLYPH"
	ReasonTLDSwap          Reason = "TLD_SWAP"
	ReasonTypo             Reason = "TYPO"
	ReasonAmbiguousTLDSwap Reason = "AMBIGUOUS_TLD_SWAP"
	ReasonAmbiguousTypo    Reason = "AMBIGUOUS_TYPO"
	ReasonBrandCombo       Reason = "BRAND_COMBO"
	ReasonBrandOnHosting   Reason = "BRAND_ON_HOSTING"
	ReasonNoPublicSuffix   Reason = "NO_PUBLIC_SUFFIX"
	ReasonUnknown          Reason = "UNKNOWN"
)

// CanRemember reports whether a verdict with reason r may be persistently
// whitelisted as USER_SAFE. Only non-lookalike, unflagged confirmation
// verdicts (UNKNOWN and ALLOW_FEED) may be persistently remembered.
func (r Reason) CanRemember() bool {
	switch r {
	case ReasonUnknown, ReasonAllowFeed:
		return true
	default:
		return false
	}
}

// MustType reports whether an untrusted verdict with reason r requires the
// user to type the target domain explicitly instead of clicking once.
func (r Reason) MustType() bool {
	switch r {
	case ReasonAmbiguousTypo, ReasonAmbiguousTLDSwap, ReasonHomoglyph,
		ReasonBrandInSubdomain, ReasonBrandCombo, ReasonBrandOnHosting,
		ReasonFlagged, ReasonNoPublicSuffix, ReasonIPLiteral:
		return true
	default:
		return false
	}
}

// InvalidURL means the input cannot be safely mapped to a host.
type InvalidURL struct {
	Reason Reason
	Detail string
}

func (e *InvalidURL) Error() string {
	if e.Detail != "" {
		return string(e.Reason) + ": " + e.Detail
	}
	return string(e.Reason)
}

// normalized is a URL reduced to one canonical host.
type normalized struct {
	Scheme string
	Host   string // Unicode, lowercase, NFKC, no trailing dot, no leading "www."
	Rest   string // path + query + fragment, as given
}

var (
	hasScheme    = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://`)
	opaqueScheme = regexp.MustCompile(`(?i)^(javascript|data|vbscript|file|blob|about):`)
	strippedChar = strings.NewReplacer("\t", "", "\r", "", "\n", "")
	numericLabel = regexp.MustCompile(`^(0x[0-9a-f]*|[0-9]+)$`)
)

// normalize follows WHATWG URL behaviour where it matters (userinfo, "\" as
// "/", percent-encoded hosts) and rejects anything it cannot reason about.
func normalize(raw string) (normalized, error) {
	s := strings.ReplaceAll(strippedChar.Replace(strings.TrimSpace(raw)), `\`, "/")
	if s == "" {
		return normalized{}, &InvalidURL{Reason: ReasonEmpty}
	}
	if !hasScheme.MatchString(s) {
		if opaqueScheme.MatchString(s) {
			return normalized{}, &InvalidURL{Reason: ReasonBadScheme, Detail: strings.ToLower(s[:strings.Index(s, ":")])}
		}
		s = "https://" + s
	}

	i := strings.Index(s, "://")
	scheme := strings.ToLower(s[:i])
	if scheme != "http" && scheme != "https" {
		return normalized{}, &InvalidURL{Reason: ReasonBadScheme, Detail: scheme}
	}
	rest := s[i+3:]
	end := strings.IndexAny(rest, "/?#")
	netloc := rest
	tail := ""
	if end >= 0 {
		netloc, tail = rest[:end], rest[end:]
	}

	host, err := hostOf(netloc)
	if err != nil {
		return normalized{}, err
	}
	if host == "" {
		return normalized{}, &InvalidURL{Reason: ReasonInvalidHost, Detail: "empty host"}
	}

	host = strings.TrimRight(unquote(host), ".")
	if err := rejectIP(host); err != nil {
		return normalized{}, err
	}

	ascii, err := toASCII(host)
	if err != nil {
		return normalized{}, &InvalidURL{Reason: ReasonInvalidHost, Detail: host}
	}
	host, err = idna.ToUnicode(ascii)
	if err != nil {
		return normalized{}, &InvalidURL{Reason: ReasonInvalidHost, Detail: host}
	}
	host = norm.NFKC.String(host)
	if err := rejectIP(host); err != nil {
		return normalized{}, err
	}

	labels := strings.Split(host, ".")
	if len(labels) > 2 && labels[0] == "www" {
		host = strings.Join(labels[1:], ".")
	}
	return normalized{Scheme: scheme, Host: host, Rest: tail}, nil
}

// hostOf returns the lowercase hostname of a netloc: after the last "@",
// before the port.
func hostOf(netloc string) (string, error) {
	if at := strings.LastIndex(netloc, "@"); at >= 0 {
		netloc = netloc[at+1:]
	}
	if strings.HasPrefix(netloc, "[") {
		end := strings.Index(netloc, "]")
		if end < 0 {
			return "", &InvalidURL{Reason: ReasonInvalidHost, Detail: "unbalanced bracket"}
		}
		return "", &InvalidURL{Reason: ReasonIPLiteral, Detail: netloc[:end+1]}
	}
	if strings.ContainsAny(netloc, "[]") {
		return "", &InvalidURL{Reason: ReasonInvalidHost, Detail: "unexpected bracket"}
	}
	if c := strings.Index(netloc, ":"); c >= 0 {
		netloc = netloc[:c]
	}
	return strings.ToLower(netloc), nil
}

// unquote percent-decodes leniently: malformed escapes are kept as-is.
func unquote(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if h, ok := unhex(s[i+1]); ok {
				if l, ok := unhex(s[i+2]); ok {
					b = append(b, h<<4|l)
					i += 2
					continue
				}
			}
		}
		b = append(b, s[i])
	}
	return strings.ToValidUTF8(string(b), string(utf8.RuneError))
}

func unhex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// rejectIP: IPv6 literals contain ":"; WHATWG parses any host whose last label
// is numeric (decimal or 0x-hex) as IPv4, e.g. `3232235521` or `0x7f.1`.
func rejectIP(host string) error {
	last := host[strings.LastIndex(host, ".")+1:]
	if strings.Contains(host, ":") || numericLabel.MatchString(strings.ToLower(last)) {
		return &InvalidURL{Reason: ReasonIPLiteral, Detail: host}
	}
	return nil
}

// toASCII returns the punycode form of a normalized host, for building URLs.
func toASCII(host string) (string, error) {
	for _, l := range strings.Split(host, ".") {
		if l == "" {
			return "", &InvalidURL{Reason: ReasonInvalidHost, Detail: "empty label"}
		}
	}
	return idna.Lookup.ToASCII(host)
}
