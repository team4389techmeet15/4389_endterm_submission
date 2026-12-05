package urlgate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type fakeDecisions struct {
	safe, flagged map[string]bool
	err           error
}

func (f *fakeDecisions) IsSafe(_ context.Context, d string) (bool, error) {
	return f.safe[d], f.err
}

func (f *fakeDecisions) IsFlagged(_ context.Context, h string) (bool, error) {
	return f.flagged[h], f.err
}

var testBrands = []brand{
	{"uniswap", []string{"uniswap.org", "uniswapfoundation.org"}, true},
	{"metamask", []string{"metamask.io"}, true},
	{"opensea", []string{"opensea.io"}, true},
	{"etherscan", []string{"etherscan.io"}, true},
	{"aave", []string{"aave.com"}, true},
	{"lido", []string{"lido.fi"}, true},
	{"1inch", []string{"1inch.io"}, true},
	{"safe", []string{"safe.global"}, false},
	// Two labels one edit apart, to exercise the ambiguity rule.
	{"kraken", []string{"kraken.com"}, true},
	{"krakon", []string{"krakon.io"}, true},
}

func set(s ...string) map[string]bool {
	m := map[string]bool{}
	for _, v := range s {
		m[v] = true
	}
	return m
}

func testFeeds() feeds {
	return feeds{
		Flag:   set("evil-drainer.com", "phish.sites.example.com"),
		Vetted: set("opensea.pro"),
		Allow:  set("someprotocol.fi", "uniswap-v4.xyz", "unsiwap.fi"),
	}
}

func testGate(f feeds, d Decisions) *Gate {
	return newGate(testBrands, defaultSuffixList(), defaultConfusables(), f, d)
}

func check(t *testing.T, g *Gate, url string) Verdict {
	t.Helper()
	v, err := g.Check(context.Background(), url)
	if err != nil {
		t.Fatalf("Check(%q): %v", url, err)
	}
	return v
}

func TestTrusted(t *testing.T) {
	g := testGate(testFeeds(), nil)
	cases := []struct {
		url    string
		reason Reason
	}{
		{"uniswap.org", ReasonSafeBrand},
		{"https://app.uniswap.org/swap", ReasonSafeBrand},
		{"docs.uniswap.org", ReasonSafeBrand}, // trust is registrable-domain only
		{"uniswapfoundation.org", ReasonSafeBrand},
		{"safe.global", ReasonSafeBrand},
		{"opensea.pro", ReasonAllowVetted},
	}
	for _, c := range cases {
		v := check(t, g, c.url)
		if !v.Trusted || v.Reason != c.reason || !v.Fetchable || v.MustType || len(v.Suggestions) != 0 {
			t.Errorf("%s: got %+v", c.url, v)
		}
		if CanRemember(v) {
			t.Errorf("%s: trusted verdict must not be rememberable", c.url)
		}
	}
}

func TestTypoSuggestsBrand(t *testing.T) {
	v := check(t, testGate(testFeeds(), nil), "unsiwap.org")
	if v.Trusted || v.Reason != ReasonTypo || !reflect.DeepEqual(v.Suggestions, []string{"uniswap.org"}) || v.MustType {
		t.Fatalf("got %+v", v)
	}
	if CanRemember(v) {
		t.Fatalf("typo verdict must not be rememberable: %+v", v)
	}
}

func TestSuggestionsReplace(t *testing.T) {
	g := testGate(testFeeds(), nil)
	cases := []struct {
		url    string
		reason Reason
		dom    string
		to     string
	}{
		{"uniswap.in", ReasonTLDSwap, "uniswap.org", "https://uniswap.org/"},
		{"uniswap.io/swap?x=1", ReasonTLDSwap, "uniswap.org", "https://uniswap.org/swap?x=1"},
		{"unsiwap.org", ReasonTypo, "uniswap.org", "https://uniswap.org/"},
		{"uniwsap.org", ReasonTypo, "uniswap.org", "https://uniswap.org/"},
		{"app.unsiwap.org/pool", ReasonTypo, "uniswap.org", "https://app.uniswap.org/pool"},
		{"etherscam.io", ReasonTypo, "etherscan.io", "https://etherscan.io/"},
		{"ehterscna.io", ReasonTypo, "etherscan.io", "https://etherscan.io/"}, // 9+ chars: 2 edits
		{"metamsk.io", ReasonTypo, "metamask.io", "https://metamask.io/"},
	}
	for _, c := range cases {
		v := check(t, g, c.url)
		if v.Trusted || v.Reason != c.reason || !reflect.DeepEqual(v.Suggestions, []string{c.dom}) || v.MustType {
			t.Errorf("%s: got %+v", c.url, v)
			continue
		}
		got, err := g.SuggestedURL(v, c.dom)
		if err != nil || got != c.to {
			t.Errorf("%s: SuggestedURL = %q, %v; want %q", c.url, got, err, c.to)
		}
	}
}

var blockTable = []struct {
	url     string
	reason  Reason
	suggest string
}{
	{"evil-drainer.com", ReasonFlagged, ""},
	{"app.evil-drainer.com", ReasonFlagged, ""}, // flag covers subdomains
	{"phish.sites.example.com", ReasonFlagged, ""},
	{"uniswаp.org", ReasonHomoglyph, "uniswap.org"}, // Cyrillic а
	{"uniswаp.in", ReasonHomoglyph, "uniswap.org"},
	{"rnetamask.io", ReasonHomoglyph, "metamask.io"},
	{"0pensea.io", ReasonHomoglyph, "opensea.io"},
	{"sаfe.global", ReasonHomoglyph, "safe.global"}, // non-fuzzy brands too
	{"unіwsap.org", ReasonHomoglyph, "uniswap.org"}, // Cyrillic і + typo
	{"uniswap.org.evil.com", ReasonBrandInSubdomain, "uniswap.org"},
	{"lido.fi.evil.com", ReasonBrandInSubdomain, "lido.fi"},
	{"uniswap-airdrop.com", ReasonBrandCombo, "uniswap.org"},
	{"claimuniswap.xyz", ReasonBrandCombo, "uniswap.org"},
	{"aave2.com", ReasonBrandCombo, "aave.com"},
	{"1inch-airdrop.io", ReasonBrandCombo, "1inch.io"},
	{"uniswap.vercel.app", ReasonBrandOnHosting, "uniswap.org"},
	{"unsiwap.github.io", ReasonBrandOnHosting, "uniswap.org"},
	{"192.168.1.1", ReasonIPLiteral, ""},
	{"javascript:alert(1)", ReasonBadScheme, ""},
	{"uniswap.оrg", ReasonNoPublicSuffix, ""}, // Cyrillic о in TLD
}

func TestNoPublicSuffixDomainIsHost(t *testing.T) {
	v := check(t, testGate(testFeeds(), nil), "uniswap.оrg")
	if v.Domain == "" || v.Domain != v.Host {
		t.Fatalf("got %+v", v)
	}
	if CanRemember(v) {
		t.Fatalf("NO_PUBLIC_SUFFIX must not be rememberable: %+v", v)
	}
}

func TestConfirmTable(t *testing.T) {
	g := testGate(testFeeds(), nil)
	for _, c := range blockTable {
		v := check(t, g, c.url)
		var want []string
		if c.suggest != "" {
			want = []string{c.suggest}
		}
		if v.Trusted || v.Reason != c.reason || !reflect.DeepEqual(v.Suggestions, want) {
			t.Errorf("%s: got %+v", c.url, v)
		}
		if v.Reason != ReasonBadScheme && v.MustType != mustTypeReason(c.reason) {
			t.Errorf("%s: MustType = %v", c.url, v.MustType)
		}
		if CanRemember(v) {
			t.Errorf("%s: high-risk verdict %s must have CanRemember == false", c.url, v.Reason)
		}
	}
}

func TestLookalikeBeatsUserSafe(t *testing.T) {
	// Even if a database row exists in userSafe for any lookalike domain,
	// lookalike checks MUST run before USER_SAFE so Gate.Check catches it
	// as untrusted and non-rememberable.
	userSafe := set(
		"uniswаp.org",         // Cyrillic homoglyph
		"rnetamask.io",        // Latin rn -> m homoglyph
		"uniswap-airdrop.com", // brand combo
		"claimuniswap.xyz",    // brand substring combo
		"evil.com",            // registrable domain of uniswap.org.evil.com
		"unsiwap.org",         // brand typo
		"uniswap.in",          // TLD swap
		"uniswap.vercel.app",  // brand on hosting
		"krakan.com",          // ambiguous typo
		"some-new-dapp.xyz",   // benign non-lookalike domain
	)
	g := testGate(feeds{}, &fakeDecisions{safe: userSafe})

	cases := []struct {
		url    string
		reason Reason
	}{
		{"https://uniswаp.org/swap", ReasonHomoglyph},
		{"https://rnetamask.io/", ReasonHomoglyph},
		{"https://uniswap-airdrop.com/claim", ReasonBrandCombo},
		{"https://claimuniswap.xyz/", ReasonBrandCombo},
		{"https://uniswap.org.evil.com/", ReasonBrandInSubdomain},
		{"https://unsiwap.org/swap", ReasonTypo},
		{"https://uniswap.in/", ReasonTLDSwap},
		{"https://uniswap.vercel.app/", ReasonBrandOnHosting},
		{"https://krakan.com/", ReasonAmbiguousTypo},
	}
	for _, tc := range cases {
		v := check(t, g, tc.url)
		if v.Trusted {
			t.Errorf("%s: Trusted = true despite lookalike; userSafe bypassed lookalike check: %+v", tc.url, v)
		}
		if v.Reason != tc.reason {
			t.Errorf("%s: Reason = %s, want %s (%+v)", tc.url, v.Reason, tc.reason, v)
		}
		if CanRemember(v) {
			t.Errorf("%s: CanRemember = true, want false for %s", tc.url, v.Reason)
		}
	}

	// Non-lookalike benign domain in userSafe still resolves to USER_SAFE.
	okV := check(t, g, "https://app.some-new-dapp.xyz/pool")
	if !okV.Trusted || okV.Reason != ReasonUserSafe {
		t.Fatalf("benign userSafe domain: got %+v, want Trusted USER_SAFE", okV)
	}
}

func TestCanRememberPolicy(t *testing.T) {
	disallowedReasons := []Reason{
		"",
		ReasonEmpty,
		ReasonBadScheme,
		ReasonInvalidHost,
		ReasonIPLiteral,
		ReasonSafeBrand,
		ReasonAllowVetted,
		ReasonUserSafe,
		ReasonFlagged,
		ReasonUserFlagged,
		ReasonBrandInSubdomain,
		ReasonHomoglyph,
		ReasonTLDSwap,
		ReasonTypo,
		ReasonAmbiguousTLDSwap,
		ReasonAmbiguousTypo,
		ReasonBrandCombo,
		ReasonBrandOnHosting,
		ReasonNoPublicSuffix,
		Reason("CUSTOM_UNLISTED"),
	}
	for _, r := range disallowedReasons {
		if r.CanRemember() {
			t.Errorf("Reason(%q).CanRemember() = true, want false", r)
		}
		v := Verdict{Fetchable: true, Trusted: false, Domain: "example.com", Reason: r}
		if CanRemember(v) {
			t.Errorf("CanRemember(Verdict{Reason:%q}) = true, want false", r)
		}
	}

	allowedReasons := []Reason{ReasonUnknown, ReasonAllowFeed}
	for _, r := range allowedReasons {
		if !r.CanRemember() {
			t.Errorf("Reason(%q).CanRemember() = false, want true", r)
		}
		v := Verdict{Fetchable: true, Trusted: false, Domain: "example.com", Reason: r}
		if !CanRemember(v) {
			t.Errorf("CanRemember(Verdict{Reason:%q}) = false, want true", r)
		}
		// Must fail closed if unfetchable, already trusted, or missing domain.
		if CanRemember(Verdict{Fetchable: false, Trusted: false, Domain: "example.com", Reason: r}) {
			t.Errorf("unfetchable verdict with %q should not be rememberable", r)
		}
		if CanRemember(Verdict{Fetchable: true, Trusted: true, Domain: "example.com", Reason: r}) {
			t.Errorf("trusted verdict with %q should not be rememberable", r)
		}
		if CanRemember(Verdict{Fetchable: true, Trusted: false, Domain: "", Reason: r}) {
			t.Errorf("empty-domain verdict with %q should not be rememberable", r)
		}
	}
}

func TestNeverRefusesFetchableURL(t *testing.T) {
	g := testGate(testFeeds(), nil)
	for _, c := range blockTable {
		v := check(t, g, c.url)
		// Only input that cannot be mapped to a host is unfetchable.
		if want := c.reason != ReasonBadScheme; v.Fetchable != want {
			t.Errorf("%s: Fetchable = %v, want %v", c.url, v.Fetchable, want)
		}
	}
}

func TestUnfetchableInputs(t *testing.T) {
	g := testGate(testFeeds(), nil)
	cases := map[string]Reason{
		"":                        ReasonEmpty,
		"   ":                     ReasonEmpty,
		"ftp://uniswap.org":       ReasonBadScheme,
		"javascript:alert(1)":     ReasonBadScheme,
		"https://exa mple.\u0000": ReasonInvalidHost,
	}
	for url, reason := range cases {
		v := check(t, g, url)
		if v.Fetchable || v.Trusted || v.Reason != reason {
			t.Errorf("%q: got %+v", url, v)
		}
	}
}

func TestIPLiteralVerdict(t *testing.T) {
	v := check(t, testGate(testFeeds(), nil), "http://192.168.1.1:8080/admin?x=1")
	want := Verdict{Fetchable: true, Reason: ReasonIPLiteral, Host: "192.168.1.1", Domain: "192.168.1.1",
		URL: "http://192.168.1.1/admin?x=1", MustType: true}
	if !reflect.DeepEqual(v, want) {
		t.Fatalf("got %+v\nwant %+v", v, want)
	}
	if CanRemember(v) {
		t.Fatalf("IP literal must not be rememberable: %+v", v)
	}
	v = check(t, testGate(testFeeds(), nil), "http://[::1]/")
	if v.Reason != ReasonIPLiteral || v.Host != "[::1]" || v.URL != "http://[::1]/" || !v.Fetchable {
		t.Fatalf("got %+v", v)
	}
}

func TestParsingTricksResolveToRealHost(t *testing.T) {
	g := testGate(testFeeds(), nil)
	for _, url := range []string{"https://uniswap.org@evil.com", `https://evil.com\@uniswap.org`} {
		v := check(t, g, url)
		if v.Trusted || v.Reason != ReasonUnknown || v.Domain != "evil.com" {
			t.Errorf("%s: got %+v", url, v)
		}
	}
}

func TestLookalikeChecksRunBeforeDefiLlama(t *testing.T) {
	g := testGate(testFeeds(), nil)
	cases := []struct {
		url    string
		reason Reason
	}{
		{"uniswap-v4.xyz", ReasonBrandCombo},
		{"unsiwap.fi", ReasonTypo},
		{"app.unsiwap.fi", ReasonTypo},
	}
	for _, c := range cases {
		if v := check(t, g, c.url); v.Trusted || v.Reason != c.reason {
			t.Errorf("%s: got %+v", c.url, v)
		}
	}
}

func TestDefiLlamaCannotRescueHomoglyph(t *testing.T) {
	f := feeds{Allow: set("uniswаp.org")}
	v := check(t, testGate(f, nil), "uniswаp.org")
	if v.Trusted || v.Reason != ReasonHomoglyph {
		t.Fatalf("got %+v", v)
	}
}

func TestDefiLlamaAsksByClick(t *testing.T) {
	v := check(t, testGate(testFeeds(), nil), "https://someprotocol.fi/app")
	if v.Trusted || v.Reason != ReasonAllowFeed || v.MustType || !v.Fetchable ||
		v.Domain != "someprotocol.fi" || len(v.Suggestions) != 0 || !CanRemember(v) {
		t.Fatalf("got %+v", v)
	}
}

func TestUnknownConfirmsByClick(t *testing.T) {
	v := check(t, testGate(testFeeds(), nil), "https://some-new-dapp.xyz/")
	if v.Trusted || v.Reason != ReasonUnknown || v.Domain != "some-new-dapp.xyz" || v.MustType ||
		!v.Fetchable || v.URL != "https://some-new-dapp.xyz/" || len(v.Suggestions) != 0 || !CanRemember(v) {
		t.Fatalf("got %+v", v)
	}
}

func TestNoFalsePositivesOnShortOrGeneric(t *testing.T) {
	g := testGate(testFeeds(), nil)
	for _, url := range []string{"safe.com", "safewallet.com", "aaveee.com", "uni.org"} {
		if v := check(t, g, url); v.Reason != ReasonUnknown {
			t.Errorf("%s: got %+v", url, v)
		}
	}
}

func TestAmbiguousTypoMustType(t *testing.T) {
	v := check(t, testGate(testFeeds(), nil), "krakan.com") // one edit from kraken and krakon
	if v.Trusted || v.Reason != ReasonAmbiguousTypo || !v.MustType || CanRemember(v) ||
		!reflect.DeepEqual(v.Suggestions, []string{"kraken.com", "krakon.io"}) {
		t.Fatalf("got %+v", v)
	}
}

func TestMustTypeTable(t *testing.T) {
	no := []Reason{ReasonTypo, ReasonTLDSwap, ReasonUnknown, ReasonUserFlagged, ReasonAllowFeed}
	yes := []Reason{ReasonAmbiguousTypo, ReasonAmbiguousTLDSwap, ReasonHomoglyph, ReasonBrandInSubdomain,
		ReasonBrandCombo, ReasonBrandOnHosting, ReasonFlagged, ReasonNoPublicSuffix, ReasonIPLiteral}
	for _, r := range no {
		if mustTypeReason(r) {
			t.Errorf("%s should not require typing", r)
		}
	}
	for _, r := range yes {
		if !mustTypeReason(r) {
			t.Errorf("%s should require typing", r)
		}
	}
}

func TestSuggestedURLKeepsSubdomainAndPath(t *testing.T) {
	g := testGate(testFeeds(), nil)
	v := check(t, g, "https://app.unsiwap.org/swap?x=1")
	got, err := g.SuggestedURL(v, "uniswap.org")
	if err != nil || got != "https://app.uniswap.org/swap?x=1" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestSuggestedURLIsRootForNonTypoReasons(t *testing.T) {
	g := testGate(testFeeds(), nil)
	for url, reason := range map[string]Reason{
		"https://uniswap.org.evil.com/x":      ReasonBrandInSubdomain,
		"https://login.uniswap-airdrop.com/x": ReasonBrandCombo,
	} {
		v := check(t, g, url)
		got, err := g.SuggestedURL(v, "uniswap.org")
		if v.Reason != reason || err != nil || got != "https://uniswap.org/" {
			t.Errorf("%s: %v %q %v", url, v.Reason, got, err)
		}
	}
}

func TestBrandOrderFollowsSafeJSON(t *testing.T) {
	g, err := Load("", nil)
	if err != nil {
		t.Fatal(err)
	}
	for url, want := range map[string]Reason{
		"uniswap-aave.com":      ReasonBrandCombo,
		"uniswap-aave.evil.com": ReasonBrandInSubdomain,
	} {
		v := check(t, g, url)
		if v.Reason != want || !reflect.DeepEqual(v.Suggestions, []string{"uniswap.org"}) {
			t.Errorf("%s: got %+v", url, v)
		}
	}
}

func TestSuggestedURLRejectsUnlistedDomain(t *testing.T) {
	g := testGate(testFeeds(), nil)
	v := check(t, g, "https://app.unsiwap.org/swap?x=1")
	if _, err := g.SuggestedURL(v, "evil.com"); err == nil {
		t.Fatal("want error")
	}
}

func TestUserFlagStillConfirms(t *testing.T) {
	d := &fakeDecisions{flagged: set("uniswap.org")}
	v := check(t, testGate(testFeeds(), d), "app.uniswap.org")
	if v.Trusted || v.Reason != ReasonUserFlagged || !v.Fetchable || v.MustType || CanRemember(v) {
		t.Fatalf("got %+v", v)
	}
}

func TestUserFlagIsPerHost(t *testing.T) {
	d := &fakeDecisions{flagged: set("app.some-new-dapp.xyz")}
	g := testGate(testFeeds(), d)
	if v := check(t, g, "app.some-new-dapp.xyz"); v.Reason != ReasonUserFlagged {
		t.Fatalf("got %+v", v)
	}
	if v := check(t, g, "some-new-dapp.xyz"); v.Reason != ReasonUnknown {
		t.Fatalf("got %+v", v)
	}
}

func TestUserSafeTrusts(t *testing.T) {
	d := &fakeDecisions{safe: set("some-new-dapp.xyz")}
	v := check(t, testGate(testFeeds(), d), "https://other.some-new-dapp.xyz/x")
	if !v.Trusted || v.Reason != ReasonUserSafe {
		t.Fatalf("got %+v", v)
	}
}

func TestDecisionsErrorPropagates(t *testing.T) {
	d := &fakeDecisions{err: errors.New("db down")}
	if _, err := testGate(testFeeds(), d).Check(context.Background(), "uniswap.org"); err == nil {
		t.Fatal("want error")
	}
}

func TestFeedFlagCannotBlockCuratedOrVetted(t *testing.T) {
	// e.g. ScamSniffer listing metamask.com, which MetaMask itself whitelists
	f := feeds{Flag: set("uniswap.org", "app.uniswap.org", "vetted.xyz"), Vetted: set("vetted.xyz")}
	g := testGate(f, &fakeDecisions{})
	for url, reason := range map[string]Reason{
		"uniswap.org": ReasonSafeBrand, "app.uniswap.org": ReasonSafeBrand, "vetted.xyz": ReasonAllowVetted,
	} {
		if v := check(t, g, url); !v.Trusted || v.Reason != reason {
			t.Errorf("%s: got %+v", url, v)
		}
	}
}

func TestFeedFlagBeatsUnvettedFeedAndUserApproval(t *testing.T) {
	f := feeds{Flag: set("listed.fi", "approved.xyz"), Allow: set("listed.fi")}
	g := testGate(f, &fakeDecisions{safe: set("approved.xyz")})
	for _, url := range []string{"listed.fi", "approved.xyz"} {
		if v := check(t, g, url); v.Trusted || v.Reason != ReasonFlagged {
			t.Errorf("%s: got %+v", url, v)
		}
	}
}

func TestUserFlagBeatsCurated(t *testing.T) {
	g := testGate(feeds{}, &fakeDecisions{flagged: set("uniswap.org")})
	if v := check(t, g, "app.uniswap.org"); v.Trusted || v.Reason != ReasonUserFlagged {
		t.Fatalf("got %+v", v)
	}
}

func TestSuggestionsSortedAndDeduplicated(t *testing.T) {
	brands := []brand{
		{"zeta", []string{"zetaswap.io"}, true},
		{"alpha", []string{"zetaswap.org"}, true}, // same label, other owner
		{"beta", []string{"zetaswap.fi"}, true},
	}
	g := newGate(brands, defaultSuffixList(), defaultConfusables(), feeds{}, nil)
	v := check(t, g, "zetaswap.com")
	want := []string{"zetaswap.fi", "zetaswap.io", "zetaswap.org"}
	if v.Reason != ReasonAmbiguousTLDSwap || !reflect.DeepEqual(v.Suggestions, want) {
		t.Fatalf("got %+v", v)
	}
}

// ------------------------------------------------------------ data files

func TestLoadShippedData(t *testing.T) {
	g, err := Load("", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.ix.brandDomain) < 20 {
		t.Fatalf("only %d brand domains", len(g.ix.brandDomain))
	}
}

func TestEveryShippedBrandTrusted(t *testing.T) {
	g, err := Load("", nil)
	if err != nil {
		t.Fatal(err)
	}
	for d := range g.ix.brandDomain {
		if v := check(t, g, d); !v.Trusted || v.Reason != ReasonSafeBrand {
			t.Errorf("%s: got %+v", d, v)
		}
	}
	// Legitimate Ethereum community doc sites are trusted, while phishing lookalikes stay blocked.
	for _, u := range []string{
		"https://ethereum.stackexchange.com/questions/1",
		"https://ethereum-magicians.org/t/eip/1",
		"https://hyperledger.org/projects",
		"https://ethereum.github.io/yellowpaper/paper.pdf",
	} {
		if v := check(t, g, u); !v.Trusted || v.Reason != ReasonSafeBrand || v.MustType {
			t.Errorf("%s: got %+v, want Trusted SAFE_BRAND", u, v)
		}
	}
	for u, want := range map[string]Reason{
		"https://ethereum-airdrop.com/":  ReasonBrandCombo,
		"https://ledger-support.com/":    ReasonBrandCombo,
		"https://ethereum.org.evil.com/": ReasonBrandInSubdomain,
		"https://eth\u0435reum.org/":     ReasonHomoglyph,
		"https://unsiwap.github.io/":     ReasonBrandOnHosting,
	} {
		if v := check(t, g, u); v.Trusted || v.Reason != want || !v.MustType {
			t.Errorf("%s: got %+v, want MustType %s", u, v, want)
		}
	}
}

func TestParseBrandsRejectsSubdomain(t *testing.T) {
	_, err := parseBrands([]byte(`{"uniswap": ["app.uniswap.org"]}`), defaultSuffixList())
	if err == nil || !strings.Contains(err.Error(), "registrable") {
		t.Fatalf("got %v", err)
	}
}

func TestParseBrandsFormats(t *testing.T) {
	bs, err := parseBrands([]byte(`{"_c": "x", "a": ["a.com"], "b": {"domains": ["b.com"], "fuzzy": false}}`), defaultSuffixList())
	if err != nil || len(bs) != 2 {
		t.Fatalf("got %v, %v", bs, err)
	}
	for _, b := range bs {
		if b.Owner == "a" && !b.Fuzzy || b.Owner == "b" && b.Fuzzy {
			t.Errorf("bad fuzzy flag: %+v", b)
		}
	}
}

func TestLoadFeedsDir(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("flag_feed.txt", "# comment\nevil-drainer.com\n\n  spaced.xyz  \n")
	write("allow_feed.txt", "someprotocol.fi\n")
	// allow_vetted.txt missing: empty set
	g, err := Load(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v := check(t, g, "app.evil-drainer.com"); v.Reason != ReasonFlagged {
		t.Errorf("got %+v", v)
	}
	if v := check(t, g, "spaced.xyz"); v.Reason != ReasonFlagged {
		t.Errorf("got %+v", v)
	}
	if v := check(t, g, "someprotocol.fi"); v.Trusted || v.Reason != ReasonAllowFeed {
		t.Errorf("got %+v", v)
	}
}

func TestLoadMissingFeedsDirIsError(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope"), nil); err == nil {
		t.Fatal("want error")
	}
}

// Feed comments are skipped wherever they start, indented or after an entry, so a comment
// never becomes a domain (VHA-048). Entries are matched as the gate normalizes hosts.
func TestReadLinesSkipsIndentedAndTrailingComments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flag_feed.txt")
	body := "# header\n   # indented comment\n\t# tab comment\nEvil-Drainer.COM.\r\n  phish.example   # reported 2026-11\n\nbad.example\tsecond-field\n#\n0.0.0.0 hosts.example\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readLines(path)
	if err != nil {
		t.Fatal(err)
	}
	want := set("evil-drainer.com", "phish.example", "bad.example", "hosts.example")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("readLines = %v, want %v", got, want)
	}
	if missing, err := readLines(filepath.Join(t.TempDir(), "absent.txt")); err != nil || len(missing) != 0 {
		t.Fatalf("missing feed = %v, %v", missing, err)
	}
}

func TestLoadedFeedWithIndentedCommentsFlagsOnlyItsDomains(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "flag_feed.txt"), []byte("  # metamask.io is not flagged\nairdrop-claim-portal.org # scam\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g, err := Load(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v := check(t, g, "https://app.airdrop-claim-portal.org/"); v.Reason != ReasonFlagged {
		t.Fatalf("flagged domain = %+v", v)
	}
	for _, line := range []string{"# metamask.io is not flagged", "#metamask.io", "metamask.io # scam"} {
		if g.feeds.Flag[line] {
			t.Fatalf("comment %q became a feed entry", line)
		}
	}
}
