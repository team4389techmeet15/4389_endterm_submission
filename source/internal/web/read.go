package web

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Read sizes. A chunk is whole blocks of about 1,500 tokens at about 4 bytes per token.
// These shape one read result; they do not limit how much of a page the model can read.
const (
	// ChunkBytes is the size one read fills with whole blocks.
	ChunkBytes = 6000
	// FindBytes is the size one find result fills with the best matching blocks; a later
	// find with skip reads on.
	FindBytes = 2500
	// PreviewBytes bounds the opening paragraphs a fetch result shows.
	PreviewBytes = 700
	// maxOutlineSections is the number of sections one outline lists. A read with an
	// offset reaches the rest.
	maxOutlineSections = 100
	// maxHeadingBytes bounds one heading in an outline.
	maxHeadingBytes = 120
	// maxFindTerms bounds the keywords of one find.
	maxFindTerms = 8
)

// Section is a run of blocks that starts at a heading, or the run before the first heading.
// Blocks Start to End-1 belong to it.
type Section struct {
	ID      string `json:"id"`
	Heading string `json:"heading,omitempty"`
	Level   int    `json:"level,omitempty"`
	Start   int    `json:"offset"`
	End     int    `json:"-"`
	Bytes   int    `json:"bytes"`
}

// Sections splits blocks at every heading. A run of blocks before the first heading is
// section s0; the section of the n-th heading is sN.
func Sections(blocks []Block) []Section {
	var out []Section
	n := 0
	for i, b := range blocks {
		switch {
		case b.Level > 0 && !continuesHeading(blocks, i):
			n++
			out = append(out, Section{ID: "s" + strconv.Itoa(n), Heading: b.Text, Level: b.Level, Start: i})
		case len(out) == 0:
			out = append(out, Section{ID: "s0", Start: 0})
		}
		out[len(out)-1].End = i + 1
	}
	for i := range out {
		out[i].Bytes = blocksBytes(blocks[out[i].Start:out[i].End])
	}
	return out
}

// continuesHeading reports whether heading block i is a size-split part of the heading
// before it: the parts of one heading follow each other with the same level.
func continuesHeading(blocks []Block, i int) bool {
	return i > 0 && blocks[i-1].Level == blocks[i].Level && len(blocks[i-1].Text) >= softBlockBytes
}

// SectionByID returns the section called id.
func SectionByID(sections []Section, id string) (Section, bool) {
	for _, s := range sections {
		if s.ID == id {
			return s, true
		}
	}
	return Section{}, false
}

// SectionAt returns the section that holds block i.
func SectionAt(sections []Section, i int) Section {
	for _, s := range sections {
		if i >= s.Start && i < s.End {
			return s
		}
	}
	return Section{}
}

// OutlineEntry is one section of an outline, its heading cut to maxHeadingBytes.
type OutlineEntry struct {
	ID      string `json:"id"`
	Heading string `json:"heading,omitempty"`
	Level   int    `json:"level,omitempty"`
	Offset  int    `json:"offset"`
	Bytes   int    `json:"bytes"`
}

// Outline lists the first maxOutlineSections sections and the number left out.
func Outline(sections []Section) (entries []OutlineEntry, more int) {
	for i, s := range sections {
		if i == maxOutlineSections {
			return entries, len(sections) - i
		}
		entries = append(entries, OutlineEntry{ID: s.ID, Heading: cutWords(s.Heading, maxHeadingBytes), Level: s.Level, Offset: s.Start, Bytes: s.Bytes})
	}
	return entries, 0
}

// Preview returns the first one or two paragraphs, at most PreviewBytes, cut at a word.
func Preview(blocks []Block) string {
	var parts []string
	size := 0
	for _, b := range blocks {
		if b.Level > 0 {
			if len(parts) > 0 {
				break
			}
			continue
		}
		if size > 0 && size+2+len(b.Text) > PreviewBytes {
			break
		}
		parts = append(parts, b.Text)
		size += len(b.Text) + 2
		if len(parts) == 2 || size >= PreviewBytes {
			break
		}
	}
	return cutWords(strings.Join(parts, "\n\n"), PreviewBytes)
}

// Chunk is one read of a page: whole blocks from Offset, rendered with headings marked.
// Next is the block where the following read starts, or 0 when the page ends.
type Chunk struct {
	Section string
	Offset  int
	Next    int
	Text    string
}

// ReadChunk renders whole blocks from start until the next block would pass maxBytes or
// until stop, whichever comes first. It always renders at least one block. A chunk that is
// at least half full also ends before a heading, so it ends at a natural boundary.
func ReadChunk(blocks []Block, sections []Section, start, stop, maxBytes int) (Chunk, error) {
	if start < 0 || start >= len(blocks) {
		return Chunk{}, fmt.Errorf("web: offset %d outside the page's %d blocks", start, len(blocks))
	}
	if stop <= start || stop > len(blocks) {
		stop = len(blocks)
	}
	var b strings.Builder
	end := start
	for end < stop {
		piece := renderBlock(blocks[end])
		if end > start {
			if b.Len()+2+len(piece) > maxBytes || (blocks[end].Level > 0 && b.Len() >= maxBytes/2) {
				break
			}
			b.WriteString("\n\n")
		}
		b.WriteString(piece)
		end++
	}
	c := Chunk{Section: SectionAt(sections, start).ID, Offset: start, Text: b.String()}
	if end < len(blocks) {
		c.Next = end
	}
	return c, nil
}

func renderBlock(b Block) string {
	if b.Level > 0 {
		return strings.Repeat("#", b.Level) + " " + b.Text
	}
	return b.Text
}

// Match is one block that a find returned.
type Match struct {
	Section string `json:"section"`
	Offset  int    `json:"offset"`
	Text    string `json:"text"`
}

// Find returns the blocks that best match query's keywords (Ranked), best first, until the
// next match would pass maxBytes. It always returns the best match when there is one. more
// counts the matching blocks it left out.
func Find(blocks []Block, sections []Section, query string, maxBytes int) (matches []Match, more int) {
	return FindRange(blocks, sections, query, 0, len(blocks), maxBytes)
}

// FindRange is Find over blocks from to end-1 only, such as one section.
func FindRange(blocks []Block, sections []Section, query string, from, end, maxBytes int) (matches []Match, more int) {
	return FindRangeFrom(blocks, sections, query, from, end, 0, maxBytes)
}

// FindRangeFrom is FindRange after the first skip ranked matches, so a later find reads on
// where an earlier one stopped.
func FindRangeFrom(blocks []Block, sections []Section, query string, from, end, skip, maxBytes int) (matches []Match, more int) {
	ranked := Ranked(blocks, query, from, end)
	if skip > 0 {
		ranked = ranked[min(skip, len(ranked)):]
	}
	size := 0
	for i, b := range ranked {
		text := renderBlock(blocks[b])
		if len(matches) > 0 && size+len(text) > maxBytes {
			return matches, len(ranked) - i
		}
		size += len(text)
		matches = append(matches, Match{Section: SectionAt(sections, b).ID, Offset: b, Text: text})
	}
	return matches, 0
}

// Ranked returns the blocks from to end-1 that hold at least one of query's keywords, best
// first, then in page order. A keyword counts more when fewer blocks hold it (its weight is
// ln(1 + blocks / blocks holding it)), fully as a whole word and less inside a longer word, so
// "pool" ranks a "Pool" line above a "PoolAddressesProvider" line. A block that holds every
// keyword as a whole word gets a bonus. Matching is case-insensitive.
func Ranked(blocks []Block, query string, from, end int) []int {
	terms := findTerms(query)
	from, end = max(from, 0), min(end, len(blocks))
	if len(terms) == 0 || from >= end {
		return nil
	}
	lower := make([]string, end-from)
	df := make([]int, len(terms))
	for i := range lower {
		lower[i] = strings.ToLower(blocks[from+i].Text)
		for j, t := range terms {
			if strings.Contains(lower[i], t) {
				df[j]++
			}
		}
	}
	weight := make([]float64, len(terms))
	total := 0.0
	for j := range terms {
		if df[j] > 0 {
			weight[j] = math.Log(1 + float64(len(lower))/float64(df[j]))
			total += weight[j]
		}
	}
	type hit struct {
		block int
		score float64
	}
	var hits []hit
	for i, text := range lower {
		score, whole := 0.0, true
		var words map[string]bool
		for j, t := range terms {
			if !strings.Contains(text, t) {
				whole = false
				continue
			}
			if words == nil {
				words = wordSet(text)
			}
			if words[t] {
				score += weight[j]
			} else {
				score += 0.4 * weight[j]
				whole = false
			}
		}
		if score == 0 {
			continue
		}
		if whole {
			score += 0.5 * total
		}
		hits = append(hits, hit{from + i, score})
	}
	slices.SortStableFunc(hits, func(a, b hit) int {
		switch {
		case a.score > b.score:
			return -1
		case a.score < b.score:
			return 1
		}
		return 0
	})
	if len(hits) == 0 {
		return nil
	}
	out := make([]int, len(hits))
	for i, h := range hits {
		out[i] = h.block
	}
	return out
}

// wordSet is the set of the words of lower-case text: runs of letters and digits.
func wordSet(text string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		out[w] = true
	}
	return out
}

// findTerms splits query into lower-case keywords of at least two letters or digits, at
// most maxFindTerms of them, each once.
func findTerms(query string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if len([]rune(f)) < 2 || slices.Contains(out, f) {
			continue
		}
		out = append(out, f)
		if len(out) == maxFindTerms {
			break
		}
	}
	return out
}

// CutWords cuts s to at most max bytes at a word, as previews and outlines do.
// It backs off before any unclosed bracketed handle or marker token (such as [EXT_ADDR_12]
// or [REDACTED_SECRET]) so truncation never bisects a handle.
func CutWords(s string, max int) string { return cutWords(s, max) }

// cutWords cuts s to at most max bytes at the last space before the cut, or at a rune
// boundary when it has no space there, never splitting an intact [...] token.
func cutWords(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := truncateUTF8(s, max)
	if i := strings.LastIndexByte(cut, ' '); i > max/2 {
		cut = cut[:i]
	}
	if open := strings.LastIndexByte(cut, '['); open >= 0 && open > strings.LastIndexByte(cut, ']') {
		if end := strings.IndexByte(s[open:], ']'); end > 0 && end <= 64 {
			inner := s[open+1 : open+end]
			if !strings.ContainsAny(inner, " \t\r\n[") {
				cut = cut[:open]
			}
		}
	}
	return strings.TrimSpace(cut)
}
