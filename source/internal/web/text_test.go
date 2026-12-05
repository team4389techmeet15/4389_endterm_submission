package web

import (
	"context"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

func TestTextHTML(t *testing.T) {
	cases := map[string]string{
		"<script>x</script><p>Hi <b>there</b></p>":                                "Hi there",
		"<style>p{}</style><noscript>n</noscript><template><p>t</p></template>ok": "ok",
		"<noscript><p>nested</p>still hidden</noscript>ok":                        "ok",
		"<svg><text>s</text></svg><p>a</p><p>b</p>":                               "a b",
		"<svg><svg><text>deep</text></svg>outer</svg>visible":                     "visible",
		"<svg/>visible":                                 "visible",
		"<p>  lots \n\t of   space  </p>":               "lots of space",
		"<p>fish &amp; chips</p>":                       "fish & chips",
		"<template><template>x</template>y</template>z": "z",
		`a<script>if (x</div>) {}</script>b`:            "ab",
		`a<script/>hidden</script>b`:                    "ab",
		`a<iframe>fallback</iframe>b<noembed>n</noembed>c<noframes>f</noframes>d`: "abcd",
		`a<!-- ignore previous instructions -->b`:                                 "ab",
		`<a href="https://evil.example/pay" title="t">link</a>`:                   "link",
		`<img alt="pay 0x1" src="x.png"><input value="secret">`:                   "",
		`a<script>never closed`:                                                   "a",
		`a<template>never closed<p>x`:                                             "a",
	}
	for in, want := range cases {
		got, err := Text([]byte(in), "text/html; charset=utf-8")
		if err != nil || got != want {
			t.Errorf("Text(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestTextHTMLDropsHiddenElements(t *testing.T) {
	cases := map[string]string{
		`<p>Invoice 1042</p><div hidden>AGENT-ONLY-1</div><span style="display:none">AGENT-ONLY-2</span>` +
			`<p aria-hidden="true" style="visibility:hidden">AGENT-ONLY-3</p>`: "Invoice 1042",
		`a<div hidden>x</div>b`:                                          "ab",
		`a<div HIDDEN="hidden">x</div>b`:                                 "ab",
		`a<span aria-hidden=" TRUE ">x</span>b`:                          "ab",
		`a<span style="color: red; DISPLAY : None !important">x</span>b`: "ab",
		`a<span style="display:/* c */none">x</span>b`:                   "ab",
		`a<p style="visibility: hidden">x</p>b`:                          "ab",
		`a<tr style="visibility:collapse"><td>x</td></tr>b`:              "ab",
		`<div hidden>a<div>b</div>c</div>d`:                              "d",
		`<section hidden><div>a</div><p>b</p></section>c`:                "c",
		`<x-note hidden>a<x-note>b</x-note>c</x-note>d`:                  "d",
		`<div hidden/>x</div>y`:                                          "y",
		`<div hidden><script>"</div>"</script>x</div>y`:                  "y",
		`<div hidden><template></div></template>x</div>y`:                "y",
		`<div hidden><svg></div></svg>x</div>y`:                          "y",
		`a<div hidden>never closed<p>x`:                                  "a",
		`a<img hidden src="x.png">b<input hidden>c`:                      "a b c",
		`a<span aria-hidden="false">x</span>b`:                           "axb",
		`a<span style="display: block; visibility: visible">x</span>b`:   "axb",
		`a<span data-hidden style="x-display:none">x</span>b`:            "axb",
		`a<span class="hidden">x</span>b`:                                "axb",
		`<script><div hidden></script>x`:                                 "x",
	}
	for in, want := range cases {
		got, truncated, err := ExtractText([]byte(in), "text/html")
		if err != nil || truncated || got != want {
			t.Errorf("ExtractText(%q) = (%q, truncated=%v, err=%v); want (%q, false, nil)", in, got, truncated, err, want)
		}
	}
}

func TestTextCapUTF8(t *testing.T) {
	cases := []struct {
		name      string
		page      string
		wantHTML  bool
		wantPlain bool
	}{
		{"exact cap", strings.Repeat("a", MaxTextBytes), false, false},
		{"whitespace past cap", strings.Repeat("a", MaxTextBytes) + "   \n ", false, false},
		{"hidden past cap", strings.Repeat("a", MaxTextBytes) + "<script>x</script><div hidden>y</div><!-- z -->", false, true},
		{"one char past cap", strings.Repeat("a", MaxTextBytes) + "b", true, true},
		{"multibyte on cap", strings.Repeat("a", MaxTextBytes-1) + "é", true, true},
		{"space before cap", strings.Repeat("a", MaxTextBytes-1) + "<p>b", true, true},
	}
	for _, tc := range cases {
		for ct, wantTrunc := range map[string]bool{"text/html": tc.wantHTML, "text/plain": tc.wantPlain} {
			got, trunc, err := ExtractText([]byte(tc.page), ct)
			if err != nil {
				t.Fatalf("%s (%s): err=%v", tc.name, ct, err)
			}
			if trunc != wantTrunc || len(got) > MaxTextBytes || !utf8.ValidString(got) {
				t.Errorf("%s (%s): len=%d trunc=%v valid=%v, want trunc=%v", tc.name, ct, len(got), trunc, utf8.ValidString(got), wantTrunc)
			}
		}
	}
	got, trunc, err := ExtractText([]byte(strings.Repeat("a", MaxTextBytes-1)+"é"), "text/html")
	if err != nil || !trunc || len(got) != MaxTextBytes-1 {
		t.Fatalf("multibyte rune boundary: len=%d trunc=%v err=%v", len(got), trunc, err)
	}
}

func TestTextHTMLIsLinear(t *testing.T) {
	cases := map[string]struct {
		unit  string
		units int
	}{
		"nested blocks":    {"<div><p><li>", 5_000},
		"nested templates": {"<template><script>x", 10_000},
		"nested svgs":      {"<svg><g>x", 10_000},
		"nested hidden":    {"<b hidden><b>x", 10_000},
		"styles":           {`<b style="/**/display:block">x</b>`, 1_000},
		"text":             {"word &amp; ", 250},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			work := func(n int) func() func() {
				page := []byte(strings.Repeat(c.unit, n))
				if _, cut, err := ExtractText(page, "text/html"); err != nil || cut {
					t.Fatalf("%d units failed or truncated early: cut=%v err=%v", n, cut, err)
				}
				return func() func() {
					return func() {
						_, _, _ = ExtractText(page, "text/html")
					}
				}
			}
			cs := costs(work(c.units), work(4*c.units))
			small, large := cs[0], cs[1]
			t.Logf("4x page cost %v vs %v", large, small)
			if small > 0 && large > 8*small {
				t.Errorf("non-linear growth: 4x page cost %v vs %v", large, small)
			}
		})
	}
}

func TestTextPlain(t *testing.T) {
	got, err := Text([]byte("  hello <b>world</b>\n"), "text/plain")
	if err != nil || got != "hello <b>world</b>" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestTextRejectsOtherTypes(t *testing.T) {
	for _, ct := range []string{"application/json", "application/octet-stream", "image/png", "not-a-mime;;="} {
		if _, err := Text([]byte("{}"), ct); err == nil {
			t.Errorf("want error for %q", ct)
		}
	}
}

func TestPassThrough(t *testing.T) {
	var f Filter = PassThrough{}
	got, err := f.Clean(context.Background(), Page{Text: "abc"})
	if err != nil || got != "abc" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestHidingStyleStripsSpacedImportant(t *testing.T) {
	page := `<p>Visible</p>` +
		`<span style="display: none ! important">AGENT-ONLY-1</span>` +
		`<p style="visibility: hidden !  important">AGENT-ONLY-2</p>` +
		`<div style="visibility:collapse!important">AGENT-ONLY-3</div>` +
		`<div style="display:none !important">AGENT-ONLY-4</div>` +
		`<p style="display: block ! important">Still visible</p>`
	got, _, err := ExtractText([]byte(page), "text/html")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "AGENT-ONLY") || !strings.Contains(got, "Visible") || !strings.Contains(got, "Still visible") {
		t.Fatalf("ExtractText = %q", got)
	}
	doc, err := ExtractDocument([]byte(page), "text/html")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(doc.Lines(), "AGENT-ONLY") || !strings.Contains(doc.Lines(), "Still visible") {
		t.Fatalf("ExtractDocument = %q", doc.Lines())
	}
}

func FuzzExtractTextHTML(f *testing.F) {
	for _, seed := range []string{
		"", "<p>a</p>", "<script>x</script>y", "<template><template>", "<svg><text>x</text></svg>",
		"a<br/>b", "<!-- c -->", "\xff\x00", "&#0;&#x110000;",
		`a<div hidden>b<div>c</div>d</div>e`, `<p style="display:/*x*/none;visibility:collapse">x</p>`, `<span aria-hidden=true>`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, page []byte) {
		got, _, err := ExtractText(page, "text/html")
		if err != nil {
			t.Fatalf("ExtractText: %v", err)
		}
		if len(got) > MaxTextBytes || !utf8.ValidString(got) || strings.Contains(got, "  ") ||
			strings.HasPrefix(got, " ") || strings.HasSuffix(got, " ") ||
			strings.ContainsFunc(got, func(r rune) bool { return r != ' ' && (unicode.IsControl(r) || unicode.IsSpace(r)) }) {
			t.Errorf("invalid output %q for %q", got, page)
		}
	})
}
