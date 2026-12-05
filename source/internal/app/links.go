package app

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

const maxExternalLinkBytes = 2048

var strictIDNA = idna.New(
	idna.MapForLookup(),
	idna.Transitional(false),
	idna.StrictDomainName(true),
	idna.VerifyDNSLength(true),
)

// OpenExternalLink validates an untrusted HTTPS URL (typically clicked from Markdown output),
// displays its unelided canonical URL with punycode and Unicode IDN host in a native confirmation
// dialog (Cancel default), and launches the exact displayed string only on approval (DA-04).
func (a *API) OpenExternalLink(ctx context.Context, req OpenExternalLinkRequest) (OpenExternalLinkResponse, error) {
	if err := a.requirePrompter(); err != nil {
		return OpenExternalLinkResponse{}, err
	}
	if a.browser == nil {
		return OpenExternalLinkResponse{}, NewError("browser_unavailable", "system browser launcher is unavailable")
	}

	canonicalURL, asciiHost, unicodeHost, err := validateExternalHTTPSLink(req.URL)
	if err != nil {
		return OpenExternalLinkResponse{}, err
	}

	// The exact URL that will open, and the host in ASCII so a look-alike Unicode name cannot hide.
	detail := fmt.Sprintf("Link:\n%s\n\nHost: %s", canonicalURL, asciiHost)
	if unicodeHost != "" && unicodeHost != asciiHost {
		detail += fmt.Sprintf("\nDisplayed as: %s", unicodeHost)
	}

	confirmed, cErr := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:        "Open this link?",
		Message:      "It opens in your default browser.",
		Detail:       detail,
		ConfirmLabel: "Open Link",
		CancelLabel:  "Cancel",
	})
	if cErr != nil {
		return OpenExternalLinkResponse{}, NewError("prompt_failed", "confirmation dialog failed")
	}
	if !confirmed {
		return OpenExternalLinkResponse{Opened: false, CanonicalURL: canonicalURL}, nil
	}

	if err := a.browser.OpenExternalURL(ctx, canonicalURL); err != nil {
		return OpenExternalLinkResponse{}, NewError("browser_launch_failed", "failed to open link in default browser")
	}
	return OpenExternalLinkResponse{
		Opened:       true,
		CanonicalURL: canonicalURL,
	}, nil
}

func validateExternalHTTPSLink(raw string) (canonicalURL, asciiHost, unicodeHost string, err error) {
	if raw == "" || len(raw) > maxExternalLinkBytes || !utf8.ValidString(raw) {
		return "", "", "", NewError("invalid_url", "external link must be valid UTF-8 up to 2048 bytes")
	}
	if hasDisallowedLinkRune(raw) {
		return "", "", "", NewError("invalid_url", "external link contains forbidden whitespace, control, or bidirectional characters")
	}

	u, parseErr := url.Parse(raw)
	if parseErr != nil {
		return "", "", "", NewError("invalid_url", "malformed external URL")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", "", "", NewError("invalid_url", "only HTTPS external links are permitted")
	}
	if u.User != nil {
		return "", "", "", NewError("invalid_url", "external links with embedded credentials/userinfo are refused")
	}
	rawHost := u.Hostname()
	if rawHost == "" {
		return "", "", "", NewError("invalid_url", "external link is missing a host")
	}

	portStr := u.Port()
	if portStr != "" {
		p, pErr := strconv.ParseUint(portStr, 10, 16)
		if pErr != nil || p == 0 {
			return "", "", "", NewError("invalid_url", "external link has an invalid port")
		}
		portStr = strconv.FormatUint(p, 10)
	}

	if ip := net.ParseIP(rawHost); ip != nil {
		asciiHost = ip.String()
		unicodeHost = asciiHost
	} else {
		if strings.HasPrefix(rawHost, ".") || strings.HasSuffix(rawHost, ".") || strings.Contains(rawHost, "..") {
			return "", "", "", NewError("invalid_url", "external link has an invalid hostname")
		}
		var idnaErr error
		asciiHost, idnaErr = strictIDNA.ToASCII(rawHost)
		if idnaErr != nil || asciiHost == "" || strings.HasPrefix(asciiHost, ".") || strings.HasSuffix(asciiHost, ".") || strings.Contains(asciiHost, "..") {
			return "", "", "", NewError("invalid_url", "external link has an invalid hostname")
		}
		asciiHost = strings.ToLower(asciiHost)
		unicodeHost, _ = idna.Display.ToUnicode(asciiHost)
		if hasDisallowedLinkRune(unicodeHost) {
			return "", "", "", NewError("invalid_url", "external link hostname contains forbidden characters")
		}
	}

	hostPort := asciiHost
	if strings.Contains(asciiHost, ":") {
		hostPort = "[" + asciiHost + "]"
	}
	if portStr != "" && portStr != "443" {
		hostPort = net.JoinHostPort(asciiHost, portStr)
	}

	canon := *u
	canon.Scheme = "https"
	canon.Host = hostPort
	canonicalURL = canon.String()
	if len(canonicalURL) > maxExternalLinkBytes {
		return "", "", "", NewError("invalid_url", "canonical external link exceeds 2048 bytes")
	}
	return canonicalURL, asciiHost, unicodeHost, nil
}

func hasDisallowedLinkRune(s string) bool {
	for _, r := range s {
		if isDisallowedLinkRune(r) {
			return true
		}
	}
	return false
}

func isDisallowedLinkRune(r rune) bool {
	if unicode.IsSpace(r) ||
		unicode.IsControl(r) ||
		unicode.Is(unicode.Cf, r) ||
		unicode.Is(unicode.Zl, r) ||
		unicode.Is(unicode.Zp, r) {
		return true
	}
	switch r {
	case 0x061C, // Arabic Letter Mark
		0x200B, 0x200C, 0x200D, // zero-width space/joiners
		0x200E, 0x200F, // LRM / RLM
		0x202A, 0x202B, 0x202C, 0x202D, 0x202E, // bidi embedding/override
		0x2066, 0x2067, 0x2068, 0x2069, // bidi isolates
		0xFEFF: // BOM / ZWNBSP
		return true
	}
	return false
}
