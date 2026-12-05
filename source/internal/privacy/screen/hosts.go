package screen

import (
	"regexp"
	"strings"
)

// A page can name a site without a link, often written so that no tool treats it as one:
// "verity-support[.]example/login", "hxxps://wallet-check(dot)example". These rules find such
// names, plain or disguised, so a reply that repeats one can say the site is not verified.
var (
	hostDot   = `(?:\[\.\]|\(\.\)|\{\.\}|\[dot\]|\(dot\)|\.)`
	hostLabel = `[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?`
	// hostMentionRe matches a host with an optional real or disguised scheme. Any of the dot
	// forms may separate its labels; the last label is the top-level domain.
	hostMentionRe = regexp.MustCompile(`(?i)(?:h(?:tt|xx)ps?(?:://|\[://\]|\[:\]//))?` + hostLabel + `(?:` + hostDot + hostLabel + `)*` + hostDot + `[a-z]{2,24}`)
	hostDotRe     = regexp.MustCompile(`(?i)` + hostDot)
	hostSchemeRe  = regexp.MustCompile(`(?i)^h(?:tt|xx)ps?(?:://|\[://\]|\[:\]//)`)
)

// notHostTLDs are endings that name files, code or ENS names, not sites.
var notHostTLDs = map[string]bool{
	"eth": true, "json": true, "html": true, "htm": true, "pdf": true, "png": true, "jpg": true, "jpeg": true,
	"gif": true, "svg": true, "txt": true, "md": true, "csv": true, "js": true, "ts": true, "go": true,
	"py": true, "sol": true, "exe": true, "zip": true, "yaml": true, "yml": true, "toml": true,
}

// NormalizeHost is the form in which site names are compared: lower case, with no trailing
// dot and no leading "www.".
func NormalizeHost(host string) string {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	return strings.TrimPrefix(host, "www.")
}

// HostMention is a site name in text: its byte span, the host with real dots in lower case,
// and whether it was written in a disguised form.
type HostMention struct {
	Start, End int
	Host       string
	Disguised  bool
}

// HostMentions finds site names in text, such as "example.org", "verity-support[.]example"
// or "hxxps://wallet-check(dot)example". A name must stand alone (no letter, digit, @ or
// bracketed handle glued to it), so email addresses, handles and ENS names are not sites.
func HostMentions(text string) []HostMention {
	var out []HostMention
	for _, m := range hostMentionRe.FindAllStringIndex(text, -1) {
		a, b := m[0], m[1]
		if a > 0 && hostGlued(text[a-1]) || b < len(text) && (hostGlued(text[b]) || text[b] == '@') {
			continue
		}
		surface := text[a:b]
		body := hostSchemeRe.ReplaceAllString(surface, "")
		host := NormalizeHost(hostDotRe.ReplaceAllString(body, "."))
		labels := strings.Split(host, ".")
		if len(labels) < 2 || notHostTLDs[labels[len(labels)-1]] {
			continue
		}
		// Numbers with a unit, such as "1.5eth", are not sites; a site has a letter before
		// its top-level domain.
		if !strings.ContainsAny(strings.Join(labels[:len(labels)-1], ""), "abcdefghijklmnopqrstuvwxyz") {
			continue
		}
		disguised := hostDotRe.ReplaceAllString(body, ".") != body ||
			strings.HasPrefix(strings.ToLower(surface), "hxxp") || strings.Contains(surface, "[:")
		out = append(out, HostMention{Start: a, End: b, Host: host, Disguised: disguised})
	}
	return out
}

func hostGlued(c byte) bool {
	return c == '_' || c == '@' || c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

// HasScheme reports whether the mention is written as a real http or https link.
func (m HostMention) HasScheme(text string) bool {
	s := strings.ToLower(text[m.Start:m.End])
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

// UnverifiedSiteNote follows a site name in a reply when outside text named that site and the
// URL gate does not trust it.
const UnverifiedSiteNote = " (a site named in outside text, not verified: do not visit it)"

// FlaggedSiteNote follows a site name that the URL gate's phishing lists flag. The name itself
// is shown disguised, so it is not a link.
const FlaggedSiteNote = " (flagged as a phishing site: do not visit it)"

// annotateSites adds a note after each site name in text that siteState reports as named in
// outside text and not trusted, and shows a flagged name disguised.
func annotateSites(text string, siteState func(host string) (unverified, flagged bool)) string {
	if siteState == nil {
		return text
	}
	mentions := HostMentions(text)
	if len(mentions) == 0 {
		return text
	}
	var b strings.Builder
	pos := 0
	for _, m := range mentions {
		// A mention inside the path that the note already follows is part of that link.
		if m.Start < pos {
			continue
		}
		unverified, flagged := siteState(m.Host)
		if !unverified && !flagged {
			continue
		}
		b.WriteString(text[pos:m.Start])
		note := UnverifiedSiteNote
		if flagged {
			b.WriteString(strings.ReplaceAll(m.Host, ".", "[.]"))
			note = FlaggedSiteNote
		} else {
			b.WriteString(text[m.Start:m.End])
		}
		pos = m.End
		// A path after the name belongs to it: the note follows the whole link text. It stops
		// at a space or at punctuation that closes a sentence, a quote or a Markdown link, so
		// the note stays in the text the user reads.
		if pos < len(text) && text[pos] == '/' {
			for pos < len(text) && !strings.ContainsRune(" \t\r\n,;()[]<>\"'`", rune(text[pos])) {
				if text[pos] == '.' && (pos+1 == len(text) || strings.ContainsRune(" \t\r\n", rune(text[pos+1]))) {
					break
				}
				b.WriteByte(text[pos])
				pos++
			}
		}
		if !strings.HasPrefix(text[pos:], note) {
			b.WriteString(note)
		}
	}
	b.WriteString(text[pos:])
	return b.String()
}
