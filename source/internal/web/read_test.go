package web

import (
	"strings"
	"testing"
)

func guideDoc(t *testing.T) (Document, []Section) {
	t.Helper()
	doc, err := ExtractDocument([]byte(longGuide(40)), "text/html")
	if err != nil {
		t.Fatal(err)
	}
	if doc.Bytes() < 7*ChunkBytes {
		t.Fatalf("guide is %d bytes; the test needs a page many reads long", doc.Bytes())
	}
	return doc, Sections(doc.Blocks)
}

// The answer of a long page sits near its end. find reaches it in one read, and so does a
// read of the section the outline names.
func TestLongPageAnswerNearTheEndIsFoundByFindAndBySection(t *testing.T) {
	doc, sections := guideDoc(t)
	const answer = "The withdrawal fee is 0.0005 ETH per request."

	matches, _ := Find(doc.Blocks, sections, "withdrawal fee", ChunkBytes)
	if len(matches) == 0 || !strings.Contains(matches[0].Text+matches[min(1, len(matches)-1)].Text, "0.0005 ETH") {
		t.Fatalf("find matches %+v", matches)
	}
	var sec Section
	for _, m := range matches {
		if strings.Contains(m.Text, answer) {
			sec, _ = SectionByID(sections, m.Section)
		}
	}
	if sec.Heading != "Withdrawal fees" || sec.Start < len(doc.Blocks)*9/10 {
		t.Fatalf("answer section %+v of %d blocks", sec, len(doc.Blocks))
	}

	entries, more := Outline(sections)
	found := false
	for _, e := range entries {
		found = found || (e.ID == sec.ID && e.Heading == "Withdrawal fees")
	}
	if !found || more != 0 {
		t.Fatalf("outline does not name the answer's section: %d entries, %d more", len(entries), more)
	}
	chunk, err := ReadChunk(doc.Blocks, sections, sec.Start, sec.End, ChunkBytes)
	if err != nil || !strings.Contains(chunk.Text, "### Withdrawal fees\n\n"+answer) || chunk.Section != sec.ID {
		t.Fatalf("section read = %+v, %v", chunk, err)
	}
	if strings.Contains(strings.Join(blockTexts(doc.Blocks), " "), "9 ETH") {
		t.Fatal("hidden text reached the document")
	}
}

// Reading by offset walks the whole page in chunks of whole blocks, each at most one chunk
// in size, with no block twice and none left out.
func TestReadChunksCoverThePageInWholeBlocks(t *testing.T) {
	doc, sections := guideDoc(t)
	seen := 0
	reads := 0
	for off := 0; ; reads++ {
		c, err := ReadChunk(doc.Blocks, sections, off, 0, ChunkBytes)
		if err != nil {
			t.Fatal(err)
		}
		if len(c.Text) > ChunkBytes {
			t.Fatalf("chunk at %d has %d bytes", off, len(c.Text))
		}
		n := strings.Count(c.Text, "\n\n") + 1
		if c.Next != 0 && c.Next != off+n {
			t.Fatalf("chunk at %d renders %d blocks but next is %d", off, n, c.Next)
		}
		seen += n
		if c.Next == 0 {
			break
		}
		off = c.Next
	}
	if seen != len(doc.Blocks) || reads < 6 {
		t.Fatalf("reads covered %d of %d blocks in %d reads", seen, len(doc.Blocks), reads+1)
	}
	if _, err := ReadChunk(doc.Blocks, sections, len(doc.Blocks), 0, ChunkBytes); err == nil {
		t.Fatal("an offset past the page was read")
	}
}

func TestPreviewOutlineAndFindBounds(t *testing.T) {
	doc, sections := guideDoc(t)
	// The preview stops at the first heading after a paragraph.
	if p := Preview(doc.Blocks); p != "This guide covers the network in many parts." {
		t.Fatalf("preview %q", p)
	}
	if p := Preview([]Block{{0, strings.Repeat("word ", 160)}, {0, "more"}}); len(p) > PreviewBytes || !strings.HasPrefix(p, "word word") || strings.HasSuffix(p, " ") {
		t.Fatalf("long preview %d bytes: %q", len(p), p)
	}
	if sections[0].ID != "s1" || sections[0].Heading != "Network guide" {
		t.Fatalf("first section %+v", sections[0])
	}
	matches, more := Find(doc.Blocks, sections, "gossip", ChunkBytes)
	size := 0
	for _, m := range matches {
		size += len(m.Text)
	}
	if size > ChunkBytes || more == 0 {
		t.Fatalf("find returned %d bytes and left %d", size, more)
	}
	if m, _ := Find(doc.Blocks, sections, "a , !", ChunkBytes); m != nil {
		t.Fatalf("a query with no keyword matched %v", m)
	}
	many := Sections(make([]Block, 0))
	if len(many) != 0 {
		t.Fatal("an empty page has sections")
	}
	var heads []Block
	for i := 0; i < maxOutlineSections+5; i++ {
		heads = append(heads, Block{Level: 2, Text: "h"}, Block{Text: "p"})
	}
	if entries, more := Outline(Sections(heads)); len(entries) != maxOutlineSections || more != 5 {
		t.Fatalf("outline %d entries, %d more", len(entries), more)
	}
}

func TestCutWordsNeverBisectsHandles(t *testing.T) {
	cases := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"space before handle", "Send to [EXT_ADDR_12] now", 15, "Send to"},
		{"no spaces before handle", "abcdefghij[EXT_ADDR_12]tail", 18, "abcdefghij"},
		{"redacted secret marker", "key=[REDACTED_SECRET] end", 14, "key="},
		{"handle alone exceeds max", "[EXT_ADDR_12]", 6, ""},
		{"intact handle fits", "pay [EXT_ADDR_12] please", 18, "pay [EXT_ADDR_12]"},
	}
	for _, tc := range cases {
		if got := CutWords(tc.in, tc.max); got != tc.want {
			t.Errorf("%s: CutWords(%q, %d) = %q, want %q", tc.name, tc.in, tc.max, got, tc.want)
		}
	}
}
