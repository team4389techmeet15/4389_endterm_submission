package urlgate

import (
	"errors"
	"testing"
)

func TestNormalizeHost(t *testing.T) {
	cases := []struct{ in, host string }{
		{"uniswap.org", "uniswap.org"},
		{"UNISWAP.ORG", "uniswap.org"},
		{"https://www.uniswap.org/swap", "uniswap.org"},
		{"HTTPS://WWW.Uniswap.ORG./x", "uniswap.org"},
		{"uniswap.org.", "uniswap.org"},
		{"https://uniswap.org:443/", "uniswap.org"},
		{"https://uniswap.org@evil.com", "evil.com"},
		{"https://a@uniswap.org@evil.com/", "evil.com"},
		{`https://evil.com\@uniswap.org`, "evil.com"},
		{"https://unis%77ap.org", "uniswap.org"},
		{"unis%77ap.org", "uniswap.org"},
		{"https://unis\nwap.org", "uniswap.org"},
		{"xn--uniswp-7nf.org", "uniswаp.org"}, // Cyrillic а
		{"ｕｎｉｓｗａｐ.org", "uniswap.org"},
		{"www.com", "www.com"},
	}
	for _, c := range cases {
		got, err := normalize(c.in)
		if err != nil {
			t.Errorf("normalize(%q) error: %v", c.in, err)
			continue
		}
		if got.Host != c.host {
			t.Errorf("normalize(%q).Host = %q, want %q", c.in, got.Host, c.host)
		}
	}
}

func TestNormalizeSchemeAndRest(t *testing.T) {
	got, err := normalize("http://uniswap.org/swap?x=1#y")
	if err != nil {
		t.Fatal(err)
	}
	if got.Scheme != "http" || got.Rest != "/swap?x=1#y" {
		t.Fatalf("got %+v", got)
	}
	got, _ = normalize("uniswap.org")
	if got.Scheme != "https" {
		t.Fatalf("default scheme = %q", got.Scheme)
	}
}

func TestNormalizeRejects(t *testing.T) {
	cases := []struct {
		in     string
		reason Reason
	}{
		{"", ReasonEmpty},
		{"javascript:alert(1)", ReasonBadScheme},
		{"data:text/html,hi", ReasonBadScheme},
		{"ftp://uniswap.org", ReasonBadScheme},
		{"192.168.0.1", ReasonIPLiteral},
		{"http://3232235521/", ReasonIPLiteral},
		{"http://0x7f.1/", ReasonIPLiteral},
		{"http://[::1]/", ReasonIPLiteral},
		{"https://uni swap.org", ReasonInvalidHost},
		{"https://a..b.org", ReasonInvalidHost},
		{"https:///path", ReasonInvalidHost},
	}
	for _, c := range cases {
		_, err := normalize(c.in)
		var iu *InvalidURL
		if !errors.As(err, &iu) {
			t.Errorf("normalize(%q) err = %v, want *InvalidURL", c.in, err)
			continue
		}
		if iu.Reason != c.reason {
			t.Errorf("normalize(%q) reason = %q, want %q", c.in, iu.Reason, c.reason)
		}
	}
}

func TestToASCII(t *testing.T) {
	got, err := toASCII("uniswаp.org")
	if err != nil || got != "xn--uniswp-7nf.org" {
		t.Fatalf("got %q, %v", got, err)
	}
}
