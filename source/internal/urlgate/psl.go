package urlgate

import (
	"errors"
	"strings"
	"sync"

	"golang.org/x/net/idna"
)

var (
	defaultList     *suffixList
	defaultListOnce sync.Once
)

// defaultSuffixList parses the embedded snapshot once. The snapshot is
// vendored, so a parse failure is a programming error.
func defaultSuffixList() *suffixList {
	defaultListOnce.Do(func() {
		l, err := parseSuffixList(embeddedSuffixList)
		if err != nil {
			panic("urlgate: embedded public suffix list: " + err.Error())
		}
		defaultList = l
	})
	return defaultList
}

// parts is a host split at its public suffix.
type parts struct {
	Registrable string   // label + suffix, e.g. "uniswap.org"
	Label       string   // second-level label, "uniswap" in "app.uniswap.org"
	Subdomain   []string // labels left of Label
	Private     bool     // suffix came from the PSL private section
}

// suffixList matches hosts against the Public Suffix List including its
// private section, so tenants on shared hosting are their own registrable
// domain. The implicit "*" rule is deliberately not applied: a host with no
// explicit rule has no registrable domain.
type suffixList struct {
	exact     map[string]bool // value: rule is from the private section
	wildcard  map[string]bool // "*.ck" stored as "ck"
	exception map[string]bool // "!www.ck" stored as "www.ck"
}

func parseSuffixList(data []byte) (*suffixList, error) {
	l := &suffixList{
		exact:     map[string]bool{},
		wildcard:  map[string]bool{},
		exception: map[string]bool{},
	}
	private := false
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if strings.Contains(line, "===BEGIN PRIVATE DOMAINS===") {
			private = true
		}
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		rule := strings.ToLower(strings.Fields(line)[0])
		switch {
		case strings.HasPrefix(rule, "!"):
			l.exception[canonRule(rule[1:])] = private
		case strings.HasPrefix(rule, "*."):
			l.wildcard[canonRule(rule[2:])] = private
		default:
			l.exact[canonRule(rule)] = private
		}
	}
	if len(l.exact) == 0 {
		return nil, errors.New("public suffix list is empty")
	}
	return l, nil
}

func canonRule(rule string) string {
	ascii, err := idna.Lookup.ToASCII(rule)
	if err != nil {
		return rule
	}
	u, err := idna.ToUnicode(ascii)
	if err != nil {
		return rule
	}
	return u
}

// split splits a normalized host. ok is false if it has no registrable domain.
func (l *suffixList) split(host string) (parts, bool) {
	labels := strings.Split(host, ".")
	// Longest match wins; scanning from the full host down finds it first.
	// Exception rules are always longer than the wildcard they override.
	start, private, found := 0, false, false
	for i := range labels {
		cand := strings.Join(labels[i:], ".")
		if p, ok := l.exception[cand]; ok {
			start, private, found = i+1, p, true
			break
		}
		if p, ok := l.exact[cand]; ok {
			start, private, found = i, p, true
			break
		}
		if i+1 < len(labels) {
			if p, ok := l.wildcard[strings.Join(labels[i+1:], ".")]; ok {
				start, private, found = i, p, true
				break
			}
		}
	}
	if !found || start == 0 {
		return parts{}, false // unknown suffix, or host is itself a public suffix
	}
	var sub []string
	if start-1 > 0 {
		sub = append(sub, labels[:start-1]...)
	}
	label := labels[start-1]
	return parts{
		Registrable: label + "." + strings.Join(labels[start:], "."),
		Label:       label,
		Subdomain:   sub,
		Private:     private,
	}, true
}
