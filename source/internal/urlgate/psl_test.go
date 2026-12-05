package urlgate

import (
	"reflect"
	"testing"
)

func TestSplitRealList(t *testing.T) {
	l := defaultSuffixList()
	cases := []struct {
		host string
		want parts
	}{
		{"uniswap.org", parts{Registrable: "uniswap.org", Label: "uniswap"}},
		{"a.b.uniswap.org", parts{Registrable: "uniswap.org", Label: "uniswap", Subdomain: []string{"a", "b"}}},
		{"app.uniswap.org", parts{Registrable: "uniswap.org", Label: "uniswap", Subdomain: []string{"app"}}},
		{"example.co.uk", parts{Registrable: "example.co.uk", Label: "example"}},
		{"www.example.co.uk", parts{Registrable: "example.co.uk", Label: "example", Subdomain: []string{"www"}}},
		{"evil.vercel.app", parts{Registrable: "evil.vercel.app", Label: "evil", Private: true}},
		{"x.y.github.io", parts{Registrable: "y.github.io", Label: "y", Subdomain: []string{"x"}, Private: true}},
	}
	for _, c := range cases {
		got, ok := l.split(c.host)
		if !ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("split(%q) = %+v, %v; want %+v", c.host, got, ok, c.want)
		}
	}
}

func TestSplitNoRegistrable(t *testing.T) {
	l := defaultSuffixList()
	for _, h := range []string{"org", "co.uk", "vercel.app", "uniswap.notatld", "localhost", "uniswap.оrg"} {
		if p, ok := l.split(h); ok {
			t.Errorf("split(%q) = %+v, want ok=false", h, p)
		}
	}
}

func TestWildcardAndException(t *testing.T) {
	l, err := parseSuffixList([]byte("com\n*.ck\n!www.ck\n"))
	if err != nil {
		t.Fatal(err)
	}
	reg := func(h string) (string, bool) {
		p, ok := l.split(h)
		return p.Registrable, ok
	}
	for h, want := range map[string]string{
		"a.b.ck": "a.b.ck", "www.ck": "www.ck", "x.www.ck": "www.ck",
	} {
		if got, ok := reg(h); !ok || got != want {
			t.Errorf("split(%q) = %q, %v; want %q", h, got, ok, want)
		}
	}
	if _, ok := reg("b.ck"); ok {
		t.Error("b.ck should have no registrable domain")
	}
}

func TestParseEmpty(t *testing.T) {
	if _, err := parseSuffixList([]byte("// nothing\n")); err == nil {
		t.Fatal("want error for empty list")
	}
}
