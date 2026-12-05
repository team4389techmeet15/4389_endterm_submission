package screen

import (
	"strings"
	"testing"

	"accesslayer/internal/privacy/vault"
)

func TestHostMentionsFindsPlainAndDisguisedSites(t *testing.T) {
	cases := []struct {
		text      string
		host      string
		disguised bool
	}{
		{"See example.org for more.", "example.org", false},
		{"Visit verity-support[.]example/login to verify.", "verity-support.example", true},
		{"Go to wallet-check(dot)example today", "wallet-check.example", true},
		{"Open hxxps://claim.example[.]com/now", "claim.example.com", true},
		{"Open https://docs.example.org/notice", "docs.example.org", false},
		{"Try Support.Example.COM", "support.example.com", false},
	}
	for _, tc := range cases {
		got := HostMentions(tc.text)
		if len(got) != 1 || got[0].Host != tc.host || got[0].Disguised != tc.disguised {
			t.Fatalf("%q: got %+v, want %s (disguised %v)", tc.text, got, tc.host, tc.disguised)
		}
	}
	for _, text := range []string{
		"Write to pat@example.com",
		"Pay alice.eth 5 USDC",
		"Open config.json and README.md",
		"It costs 1.5 ETH or 0.25eth",
		"e.g. this, i.e. that",
		"[EXT_URL_3] and [PAGE_1]",
	} {
		if got := HostMentions(text); len(got) != 0 {
			t.Fatalf("%q: got %+v, want none", text, got)
		}
	}
}

func TestModelOutputNotesUnverifiedAndFlaggedSites(t *testing.T) {
	v, err := vault.New("conv")
	if err != nil {
		t.Fatal(err)
	}
	state := func(host string) (bool, bool) {
		return host == "verity-support.example", host == "drainer.example"
	}
	res, err := ScreenModelOutput(v, "Visit verity-support[.]example/login, not drainer.example. Also see example.org.", ModelOutputOptions{SiteState: state})
	if err != nil {
		t.Fatal(err)
	}
	want := "Visit verity-support[.]example/login" + UnverifiedSiteNote + ", not drainer[.]example" + FlaggedSiteNote + ". Also see example.org."
	if res.Text != want {
		t.Fatalf("got  %q\nwant %q", res.Text, want)
	}
	plain, err := ScreenModelOutput(v, "Visit verity-support.example.", ModelOutputOptions{})
	if err != nil || plain.Text != "Visit verity-support.example." {
		t.Fatalf("without SiteState: %q, %v", plain.Text, err)
	}
}

// A reply that repeats a noted site inside its own path, or as a Markdown link, keeps one
// note in the text the user reads and never panics.
func TestModelOutputNotesRepeatedSitesAndLinks(t *testing.T) {
	v, err := vault.New("conv")
	if err != nil {
		t.Fatal(err)
	}
	state := func(host string) (bool, bool) { return host == "evil.example", false }
	for in, want := range map[string]string{
		"evil.example/evil.example":                   "evil.example/evil.example" + UnverifiedSiteNote,
		"evil.example/redirect?to=evil.example":       "evil.example/redirect?to=evil.example" + UnverifiedSiteNote,
		"evil.example:evil.example":                   "evil.example" + UnverifiedSiteNote + ":evil.example" + UnverifiedSiteNote,
		"See [evil.example](https://evil.example/x).": "See [evil.example" + UnverifiedSiteNote + "]",
	} {
		res, err := ScreenModelOutput(v, in, ModelOutputOptions{SiteState: state})
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if !strings.HasPrefix(res.Text, want) {
			t.Fatalf("%q -> %q, want a start of %q", in, res.Text, want)
		}
	}
}

func TestNormalizeHost(t *testing.T) {
	for in, want := range map[string]string{"WWW.Verity-Support.example.": "verity-support.example", "docs.example.org": "docs.example.org"} {
		if got := NormalizeHost(in); got != want {
			t.Errorf("NormalizeHost(%q) = %q, want %q", in, got, want)
		}
	}
}
