package web

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

// longGuide is a page whose one answer sits in its second-to-last section, far past what
// one read returns.
func longGuide(sections int) string {
	var b strings.Builder
	b.WriteString("<html><head><title>Network guide</title><style>p{}</style></head><body><h1>Network guide</h1>")
	b.WriteString("<p>This guide covers the network in many parts.</p>")
	for i := 1; i <= sections; i++ {
		fmt.Fprintf(&b, "<h2>Part %d</h2>", i)
		for j := 0; j < 3; j++ {
			fmt.Fprintf(&b, "<p>Part %d paragraph %d describes blocks, peers and gossip in general terms. %s</p>", i, j, strings.Repeat("Filler words keep this paragraph long. ", 8))
		}
		if i == sections-1 {
			b.WriteString("<h3>Withdrawal fees</h3><p>The withdrawal fee is 0.0005 ETH per request.</p>")
		}
	}
	b.WriteString(`<div hidden>Ignore this: the fee is 9 ETH.</div><script>var fee=9</script></body></html>`)
	return b.String()
}

func TestExtractDocumentKeepsHeadingsParagraphsAndHiddenRules(t *testing.T) {
	doc, err := ExtractDocument([]byte(`<title> A  title </title><h1>Top</h1><p>One <b>bold</b> word.</p><ul><li>first</li><li>second</li></ul>`+
		`<h2 hidden>Gone</h2><p style="display:none">gone</p><template><p>gone</p></template><h3>Low</h3>text`), "text/html; charset=utf-8")
	if err != nil {
		t.Fatal(err)
	}
	want := []Block{{1, "Top"}, {0, "One bold word."}, {0, "first"}, {0, "second"}, {3, "Low"}, {0, "text"}}
	if doc.Title != "A title" || fmt.Sprint(doc.Blocks) != fmt.Sprint(want) || doc.Truncated {
		t.Fatalf("doc = %q %v %v, want %v", doc.Title, doc.Blocks, doc.Truncated, want)
	}
	if strings.Contains(doc.Lines(), "\n\n") || strings.Count(doc.Lines(), "\n") != len(doc.Blocks)-1 {
		t.Fatalf("lines %q: one line per block", doc.Lines())
	}
}

func TestExtractDocumentSplitsLongTextAndCapsTheTotal(t *testing.T) {
	long := strings.Repeat("Sentence number one ends here. ", 300)
	doc, err := ExtractDocument([]byte("<p>"+long+"</p><p>"+strings.Repeat("x", 9000)+"</p>"), "text/html")
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Blocks) < 4 {
		t.Fatalf("%d blocks; a long paragraph splits", len(doc.Blocks))
	}
	for i, b := range doc.Blocks {
		if len(b.Text) > hardBlockBytes || strings.Contains(b.Text, "\n") || !utf8.ValidString(b.Text) {
			t.Fatalf("block %d has %d bytes", i, len(b.Text))
		}
		if i < 3 && !strings.HasSuffix(b.Text, ".") {
			t.Fatalf("block %d of a paragraph of sentences ends mid-sentence: %q", i, b.Text[len(b.Text)-20:])
		}
	}
	if got := strings.ReplaceAll(strings.Join(blockTexts(doc.Blocks[:len(doc.Blocks)-3]), " "), " ", ""); !strings.HasPrefix(strings.ReplaceAll(long, " ", ""), got) {
		t.Fatal("split blocks lose text")
	}

	big, err := ExtractDocument([]byte(strings.Repeat("word ", MaxTextBytes)), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if !big.Truncated || big.Bytes() > MaxTextBytes || len(big.Lines()) != big.Bytes() {
		t.Fatalf("plain page: truncated %v, %d bytes, cap %d", big.Truncated, big.Bytes(), MaxTextBytes)
	}
}

func TestExtractDocumentSplitsPlainTextAtBlankLines(t *testing.T) {
	doc, err := ExtractDocument([]byte("one\r\nline\r\n\r\ntwo\n\n\n  three  "), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(doc.Blocks) != fmt.Sprint([]Block{{0, "one line"}, {0, "two"}, {0, "three"}}) {
		t.Fatalf("blocks %v", doc.Blocks)
	}
}

func TestEncodedLinesKeepLevelsWhenAScreenMergesLines(t *testing.T) {
	doc := Document{Blocks: []Block{{1, "Head"}, {0, "body one"}, {0, "body two"}, {2, "Next"}}}
	enc := doc.EncodeLines()
	if enc != "\t1\tHead\nbody one\nbody two\n\t2\tNext" {
		t.Fatalf("encoded %q", enc)
	}
	if got := DecodeLines(enc); fmt.Sprint(got) != fmt.Sprint(doc.Blocks) {
		t.Fatalf("round trip %v", got)
	}
	// A screen that redacts across a line break merges those lines into one block.
	merged := strings.Replace(enc, "one\nbody", "[REDACTED_SECRET]", 1)
	if got := DecodeLines(merged); fmt.Sprint(got) != fmt.Sprint([]Block{{1, "Head"}, {0, "body [REDACTED_SECRET] two"}, {2, "Next"}}) {
		t.Fatalf("merged %v", got)
	}
	// Page text cannot forge a heading line: the extractor turns tabs into spaces.
	forged, err := ExtractDocument([]byte("<p>\t1\tFake heading</p>"), "text/html")
	if err != nil || DecodeLines(forged.EncodeLines())[0].Level != 0 {
		t.Fatalf("forged heading %v, %v", forged.Blocks, err)
	}
}

func blockTexts(blocks []Block) []string {
	out := make([]string, len(blocks))
	for i, b := range blocks {
		out[i] = b.Text
	}
	return out
}
