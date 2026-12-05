package urlgate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// Package urlgate implements the offline phishing URL filter. Every input is
// evaluated against embedded data (curated brands, Public Suffix List, UTS #39
// confusables) and optional local feed snapshots plus user decision history.
// The first check that returns a verdict wins:
//
//	1 normalize  2 user flag  3 safe list  4 feed flag
//	5 brand in subdomain  6 homoglyph  7 TLD swap  8 typo  9 combosquat
//	10 user safe  11 allow feed  12 unknown
//
// Lookalike checks run before USER_SAFE so even an existing database row can
// never whitelist a confirmed lookalike or phishing domain. Trust is decided
// by the registrable domain alone: if `uniswap.org` is safe, every subdomain
// of it is safe.

const (
	// Brand tokens shorter than this match too many unrelated domains.
	minTokenLen = 4
	// Tokens at least this long also match as substrings ("claimuniswap").
	minSubstringTokenLen = 6
)

// Verdict is the gate's decision about one URL.
type Verdict struct {
	Trusted     bool
	Fetchable   bool // false only for BAD_SCHEME, INVALID_HOST, EMPTY
	Reason      Reason
	Host        string   // normalized host
	Domain      string   // registrable domain ("" if none)
	URL         string   // normalized absolute URL (punycode host)
	Suggestions []string // canonical registrable domains, sorted
	MustType    bool     // the user must type the domain to proceed, not just click
}

// CanRemember reports whether v may be persistently whitelisted as USER_SAFE.
// It forbids persistent whitelisting on high-risk, flagged, lookalike,
// IP-literal, non-PSL, unfetchable, and already-trusted verdicts.
func CanRemember(v Verdict) bool {
	return v.Fetchable && !v.Trusted && v.Domain != "" && v.Reason.CanRemember()
}

// Decisions is the user's own verdict history.
type Decisions interface {
	IsSafe(ctx context.Context, domain string) (bool, error)
	IsFlagged(ctx context.Context, host string) (bool, error)
}

type brand struct {
	Owner   string
	Domains []string // registrable domains; the first is canonical
	Fuzzy   bool     // false: exact match only (generic words like "safe")
}

// feeds are optional third-party lists loaded from local files.
type feeds struct {
	Flag   map[string]bool // hosts; flagged if the host or any parent down to its registrable domain is listed
	Vetted map[string]bool // registrable domains trusted outright (MetaMask whitelist)
	Allow  map[string]bool // registrable domains (DeFiLlama) asked with a Yes/No click if they survive the lookalike checks
}

type token struct {
	owner    string
	skeleton string
	length   int
}

type typoLabel struct {
	owner    string
	skeleton string
	maxEdits int
}

type ownerLabel struct{ owner, label string }

type indexes struct {
	brandDomain map[string]string // domain -> owner
	canonical   map[string]string // owner -> domain
	bySkeleton  map[string][]ownerLabel
	labelOwners map[string]map[string]bool // fuzzy only
	typoLabels  []typoLabel
	tokens      []token
}

// Gate classifies URLs offline. It is safe for concurrent use.
type Gate struct {
	psl       *suffixList
	conf      *confusables
	feeds     feeds
	decisions Decisions
	ix        indexes
}

// Load builds a Gate from the embedded brand list, suffix list and
// confusables. feedsDir may be "" for embedded data only; otherwise it must
// exist, and may hold flag_feed.txt, allow_vetted.txt and allow_feed.txt
// (one entry per line, "#" comments; missing files are empty).
func Load(feedsDir string, decisions Decisions) (*Gate, error) {
	psl := defaultSuffixList()
	brands, err := parseBrands(embeddedBrands, psl)
	if err != nil {
		return nil, err
	}
	var f feeds
	if feedsDir == "" {
		f = feeds{Flag: map[string]bool{}, Vetted: map[string]bool{}, Allow: map[string]bool{}}
	} else {
		if st, err := os.Stat(feedsDir); err != nil {
			return nil, err
		} else if !st.IsDir() {
			return nil, fmt.Errorf("urlgate: feeds path %q is not a directory", feedsDir)
		}
		for name, dst := range map[string]*map[string]bool{
			"flag_feed.txt": &f.Flag, "allow_vetted.txt": &f.Vetted, "allow_feed.txt": &f.Allow,
		} {
			if *dst, err = readLines(filepath.Join(feedsDir, name)); err != nil {
				return nil, err
			}
		}
	}
	return newGate(brands, psl, defaultConfusables(), f, decisions), nil
}

func newGate(brands []brand, psl *suffixList, conf *confusables, f feeds, d Decisions) *Gate {
	g := &Gate{psl: psl, conf: conf, feeds: f, decisions: d}
	g.ix = g.build(brands)
	return g
}

// parseBrands reads {owner: [domains]} or {owner: {"domains": [...], "fuzzy": bool}}.
func parseBrands(data []byte, psl *suffixList) ([]brand, error) {
	// Walk the object in file order: brandIn is first-match, so key order
	// decides which brand a two-brand label names.
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("brands: want a JSON object")
	}
	var owners []string
	raw := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		owner, _ := tok.(string)
		var spec json.RawMessage
		if err := dec.Decode(&spec); err != nil {
			return nil, err
		}
		if strings.HasPrefix(owner, "_") { // comment keys
			continue
		}
		owners = append(owners, owner)
		raw[owner] = spec
	}
	var brands []brand
	for _, owner := range owners {
		spec := struct {
			Domains []string `json:"domains"`
			Fuzzy   *bool    `json:"fuzzy"`
		}{}
		if err := json.Unmarshal(raw[owner], &spec.Domains); err != nil {
			if err := json.Unmarshal(raw[owner], &spec); err != nil {
				return nil, fmt.Errorf("%s: %w", owner, err)
			}
		}
		if len(spec.Domains) == 0 {
			return nil, fmt.Errorf("%s: no domains", owner)
		}
		for _, d := range spec.Domains {
			n, err := normalize(d)
			if err != nil {
				return nil, fmt.Errorf("%s: %q: %w", owner, d, err)
			}
			p, ok := psl.split(n.Host)
			if !ok || p.Registrable != d {
				return nil, fmt.Errorf("%s: %q is not a normalized registrable domain", owner, d)
			}
		}
		brands = append(brands, brand{owner, spec.Domains, spec.Fuzzy == nil || *spec.Fuzzy})
	}
	return brands, nil
}

func readLines(path string) (map[string]bool, error) {
	out := map[string]bool{}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		if entry := feedEntry(sc.Text()); entry != "" {
			out[entry] = true
		}
	}
	return out, sc.Err()
}

// feedEntry reads one feed line: blank lines and comments, indented ones included, give
// "". A comment after the entry ("evil.example # reported") is dropped, a hosts-file line
// gives its host, and the entry is lower-cased without a trailing dot, as hosts are when
// the gate checks them (VHA-048).
func feedEntry(line string) string {
	line, _, _ = strings.Cut(line, "#")
	line = strings.TrimSpace(line)
	if line == "" {
		return ""
	}
	fields := strings.Fields(line)
	line = fields[0]
	// A hosts-file line, "0.0.0.0 evil.example", names the host after the address.
	if _, err := netip.ParseAddr(fields[0]); err == nil && len(fields) > 1 {
		line = fields[1]
	}
	return strings.TrimSuffix(strings.ToLower(line), ".")
}

func maxTypoEdits(label string) int {
	switch n := len([]rune(label)); {
	case n <= 4:
		return 0
	case n <= 8:
		return 1
	}
	return 2
}

func (g *Gate) build(brands []brand) indexes {
	ix := indexes{
		brandDomain: map[string]string{},
		canonical:   map[string]string{},
		bySkeleton:  map[string][]ownerLabel{},
		labelOwners: map[string]map[string]bool{},
	}
	for _, b := range brands {
		ix.canonical[b.Owner] = b.Domains[0]
		for _, d := range b.Domains {
			ix.brandDomain[d] = b.Owner
			label, _, _ := strings.Cut(d, ".")
			skel := g.conf.skeleton(label)
			// Homoglyph check covers every brand: an exact skeleton match
			// with different characters is never an accident.
			if ol := (ownerLabel{b.Owner, label}); !slices.Contains(ix.bySkeleton[skel], ol) {
				ix.bySkeleton[skel] = append(ix.bySkeleton[skel], ol)
			}
			if !b.Fuzzy || len([]rune(label)) < minTokenLen {
				continue
			}
			if ix.labelOwners[label] == nil {
				ix.labelOwners[label] = map[string]bool{}
			}
			ix.labelOwners[label][b.Owner] = true
			ix.tokens = append(ix.tokens, token{b.Owner, skel, len([]rune(label))})
			if m := maxTypoEdits(label); m > 0 {
				ix.typoLabels = append(ix.typoLabels, typoLabel{b.Owner, skel, m})
			}
		}
	}
	return ix
}

// mustTypeReason reports whether the user must type the domain to proceed.
func mustTypeReason(r Reason) bool {
	return r.MustType()
}

// Check classifies raw. The error is only for Decisions lookup failures;
// unparseable input yields a Verdict with Fetchable false.
func (g *Gate) Check(ctx context.Context, raw string) (Verdict, error) {
	n, err := normalize(raw)
	if err != nil {
		var inv *InvalidURL
		if !errors.As(err, &inv) {
			return Verdict{}, err
		}
		if inv.Reason == ReasonIPLiteral {
			return ipLiteralVerdict(raw, inv.Detail), nil
		}
		return Verdict{Reason: inv.Reason}, nil
	}
	p, ok := g.psl.split(n.Host)
	if !ok {
		return g.verdict(false, ReasonNoPublicSuffix, n, n.Host, nil), nil
	}
	reg := p.Registrable
	v := func(trusted bool, r Reason, sugg ...string) (Verdict, error) {
		return g.verdict(trusted, r, n, reg, sugg), nil
	}

	// Precedence: the user's own rejection beats everything; curated and
	// vetted allow lists beat third-party flag feeds (which have false
	// positives, e.g. ScamSniffer listing metamask.com); feed flags and
	// lookalike checks both run BEFORE USER_SAFE so even an existing
	// database row can never whitelist a flagged or lookalike domain.
	if g.decisions != nil {
		flagged, err := isFlagged(n.Host, p, func(h string) (bool, error) { return g.decisions.IsFlagged(ctx, h) })
		if err != nil {
			return Verdict{}, err
		}
		if flagged {
			return v(false, ReasonUserFlagged)
		}
	}
	if _, ok := g.ix.brandDomain[reg]; ok {
		return v(true, ReasonSafeBrand)
	}
	if g.feeds.Vetted[reg] {
		return v(true, ReasonAllowVetted)
	}
	if flagged, _ := isFlagged(n.Host, p, func(h string) (bool, error) { return g.feeds.Flag[h], nil }); flagged {
		return v(false, ReasonFlagged)
	}
	if lv, ok := g.lookalike(n, p); ok {
		return lv, nil
	}
	if g.decisions != nil {
		safe, err := g.decisions.IsSafe(ctx, reg)
		if err != nil {
			return Verdict{}, err
		}
		if safe {
			return v(true, ReasonUserSafe)
		}
	}
	if g.feeds.Allow[reg] {
		// A DeFiLlama listing is not trust: anyone can list a protocol. The
		// user answers Yes or No with a click; a listed lookalike gets the
		// lookalike verdict above instead.
		return v(false, ReasonAllowFeed)
	}
	return v(false, ReasonUnknown)
}

func (g *Gate) verdict(trusted bool, r Reason, n normalized, domain string, sugg []string) Verdict {
	host, _ := toASCII(n.Host)
	rest := n.Rest
	if rest == "" {
		rest = "/"
	}
	slices.Sort(sugg)
	sugg = slices.Compact(sugg)
	if len(sugg) == 0 {
		sugg = nil
	}
	return Verdict{
		Trusted: trusted, Fetchable: true, Reason: r,
		Host: n.Host, Domain: domain,
		URL:         n.Scheme + "://" + host + rest,
		Suggestions: sugg,
		MustType:    !trusted && mustTypeReason(r),
	}
}

// isFlagged checks the host and each parent down to the registrable domain,
// so flagging `phish.sites.example.com` never flags `example.com`, but
// flagging `evil.com` covers `a.evil.com`.
func isFlagged(host string, p parts, listed func(string) (bool, error)) (bool, error) {
	labels := strings.Split(host, ".")
	for i := 0; i <= len(p.Subdomain); i++ {
		if ok, err := listed(strings.Join(labels[i:], ".")); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

func (g *Gate) lookalike(n normalized, p parts) (Verdict, bool) {
	ix := g.ix
	reg := p.Registrable
	confirm := func(r Reason, sugg ...string) (Verdict, bool) {
		return g.verdict(false, r, n, reg, sugg), true
	}

	// Brand in subdomain: uniswap.org.evil.com
	for _, sub := range p.Subdomain {
		if owner, ok := g.brandIn(sub); ok {
			return confirm(ReasonBrandInSubdomain, ix.canonical[owner])
		}
	}

	// Homoglyph: same skeleton as a brand label, different characters.
	skel := g.conf.skeleton(p.Label)
	var forged []string
	for _, ol := range ix.bySkeleton[skel] {
		if ol.label != p.Label {
			forged = append(forged, ol.owner)
		}
	}
	if len(forged) > 0 {
		slices.Sort(forged)
		return confirm(ReasonHomoglyph, ix.canonical[forged[0]])
	}

	// TLD swap: exact brand label under another suffix: uniswap.in
	if owners, ok := ix.labelOwners[p.Label]; ok {
		return g.redirect(ReasonTLDSwap, n, p, sortedKeys(owners))
	}

	// Typo: Damerau-Levenshtein on skeletons, unique owner within threshold.
	if owners, ok := g.typoOwners(skel); ok {
		return g.redirect(ReasonTypo, n, p, owners)
	}

	// Combosquat: brand token inside the label: uniswap-airdrop.com
	if owner, ok := g.brandIn(p.Label); ok {
		return confirm(ReasonBrandCombo, ix.canonical[owner])
	}
	return Verdict{}, false
}

func (g *Gate) redirect(reason Reason, n normalized, p parts, owners []string) (Verdict, bool) {
	canon := make([]string, len(owners))
	for i, o := range owners {
		canon[i] = g.ix.canonical[o]
	}
	confirm := func(r Reason, sugg ...string) (Verdict, bool) {
		return g.verdict(false, r, n, p.Registrable, sugg), true
	}
	switch {
	case p.Private:
		// A brand name on shared hosting is someone else's site, not a typo.
		return confirm(ReasonBrandOnHosting, canon[0])
	case len(owners) > 1:
		return confirm("AMBIGUOUS_"+reason, canon...)
	case !isASCII(p.Label):
		// Mixed lookalike characters plus a typo: forged, not mistyped.
		return confirm(ReasonHomoglyph, canon[0])
	}
	return confirm(reason, canon[0])
}

func (g *Gate) typoOwners(skel string) ([]string, bool) {
	best := map[string]int{}   // owner -> smallest distance to any label
	within := map[string]int{} // owners inside their label's threshold
	for _, t := range g.ix.typoLabels {
		d := osaDistance(skel, t.skeleton, 2)
		if cur, ok := best[t.owner]; !ok || d < cur {
			best[t.owner] = d
		}
		if d <= t.maxEdits {
			if cur, ok := within[t.owner]; !ok || d < cur {
				within[t.owner] = d
			}
		}
	}
	if len(within) == 0 {
		return nil, false
	}
	d1 := 1 << 30
	for _, d := range within {
		d1 = min(d1, d)
	}
	// One owner in range AND every other owner at least one edit further is
	// a confident suggestion; otherwise return all contenders.
	out := map[string]bool{}
	for o := range within {
		out[o] = true
	}
	for o, d := range best {
		if d <= d1 {
			out[o] = true
		}
	}
	return sortedKeys(out), true
}

func (g *Gate) brandIn(label string) (string, bool) {
	var pieces []string
	for _, part := range strings.Split(label, "-") {
		if part == "" {
			continue
		}
		pieces = append(pieces, part)
		pieces = append(pieces, splitDigitBoundary(part)...)
	}
	tokenSkels := map[string]bool{}
	for _, p := range pieces {
		tokenSkels[g.conf.skeleton(p)] = true
	}
	whole := g.conf.skeleton(strings.ReplaceAll(label, "-", ""))
	for _, t := range g.ix.tokens {
		if tokenSkels[t.skeleton] {
			return t.owner, true
		}
		if t.length >= minSubstringTokenLen && strings.Contains(whole, t.skeleton) {
			return t.owner, true
		}
	}
	return "", false
}

// splitDigitBoundary splits s between digit and non-digit runs ("aave2" ->
// "aave", "2").
func splitDigitBoundary(s string) []string {
	var out []string
	start, prev := 0, rune(-1)
	for i, r := range s {
		if i > 0 && unicode.IsDigit(r) != unicode.IsDigit(prev) {
			out = append(out, s[start:i])
			start = i
		}
		prev = r
	}
	return append(out, s[start:])
}

// SuggestedURL rebuilds the verdict's URL on one of its suggested domains,
// keeping subdomains, path, query and fragment for typo and TLD-swap
// verdicts. Any other reason gets the bare site root.
func (g *Gate) SuggestedURL(v Verdict, domain string) (string, error) {
	if !slices.Contains(v.Suggestions, domain) {
		return "", fmt.Errorf("urlgate: %q is not a suggestion for %q", domain, v.Host)
	}
	switch v.Reason {
	case ReasonTypo, ReasonTLDSwap, ReasonAmbiguousTypo, ReasonAmbiguousTLDSwap:
	default:
		// The input is a lookalike or a brand-named subdomain: its own
		// subdomains and path mean nothing on the real site.
		host, err := toASCII(domain)
		if err != nil {
			return "", err
		}
		return "https://" + host + "/", nil
	}
	p, ok := g.psl.split(v.Host)
	if !ok {
		return "", fmt.Errorf("urlgate: %q has no registrable domain", v.Host)
	}
	i := strings.Index(v.URL, "://")
	if i < 0 {
		return "", errors.New("urlgate: verdict has no URL")
	}
	rest := "/"
	if j := strings.IndexAny(v.URL[i+3:], "/?#"); j >= 0 {
		rest = v.URL[i+3+j:]
	}
	host, err := toASCII(strings.Join(append(slices.Clone(p.Subdomain), domain), "."))
	if err != nil {
		return "", err
	}
	return "https://" + host + rest, nil
}

// ipLiteralVerdict builds the verdict for an IP host, which normalize rejects.
// detail is the host normalize found.
func ipLiteralVerdict(raw, detail string) Verdict {
	s := strings.ReplaceAll(strippedChar.Replace(strings.TrimSpace(raw)), `\`, "/")
	if !hasScheme.MatchString(s) {
		s = "https://" + s
	}
	i := strings.Index(s, "://")
	scheme := strings.ToLower(s[:i])
	rest := "/"
	if j := strings.IndexAny(s[i+3:], "/?#"); j >= 0 {
		rest = s[i+3+j:]
	}
	host := strings.ToLower(detail)
	return Verdict{
		Fetchable: true, Reason: ReasonIPLiteral, Host: host, Domain: host,
		URL: scheme + "://" + host + rest, MustType: true,
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
