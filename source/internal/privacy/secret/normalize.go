package secret

import (
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// view is a text in the forms the screen step reads (D-18, item 3).
type view struct {
	// folded is the text after fold, with every other character as typed.
	folded string
	// out is what the model reads: folded without format characters, and
	// with every "[[" and "]]" broken apart, so that no placeholder can be
	// forged (§5).
	out string
	// outAt holds, for each byte of out and for its end, the offset in
	// folded it came from. The space that breaks a pair of brackets has the
	// offset of the bracket after it. It is nil when out is folded, which
	// most text is, so that plain text costs no map.
	outAt []int
	// gaps marks, for each byte of out and for its end, a format character
	// removed just before it; nil when none was.
	gaps []bool
	lookalikes
}

// lookalikes is a text with Cyrillic and Greek look-alikes of Latin letters
// mapped to those letters: the detection view. It is searched for values
// and secrets, never shown, because a look-alike inside a value is how a
// value hides from a pattern.
type lookalikes struct {
	det string
	// detAt holds, for each byte of det and for its end, the offset in the
	// text it was made from; nil when det is that text.
	detAt []int
}

// normalize puts text into the forms of view.
func normalize(text string) view {
	// fold returns valid UTF-8: strings.Map writes U+FFFD for a bad byte.
	v := view{folded: fold(text)}
	v.out = v.folded
	if strings.ContainsFunc(v.folded, isFormat) || strings.Contains(v.folded, "[[") || strings.Contains(v.folded, "]]") {
		v.out, v.outAt, v.gaps = clean(v.folded)
	}
	v.lookalikes = mapLookalikes(v.out)
	return v
}

func isFormat(r rune) bool { return unicode.Is(unicode.Cf, r) }

// clean removes the format characters of folded and breaks its pairs of
// brackets, and returns the offset map and the gaps of view.
func clean(folded string) (string, []int, []bool) {
	out := make([]byte, 0, len(folded))
	at := make([]int, 0, len(folded)+1)
	gaps := make([]bool, 0, len(folded)+1)
	removed := false
	for i := 0; i < len(folded); {
		r, size := utf8.DecodeRuneInString(folded[i:])
		if isFormat(r) {
			removed = true
			i += size
			continue
		}
		if (r == '[' || r == ']') && len(out) > 0 && out[len(out)-1] == byte(r) {
			out = append(out, ' ')
			at = append(at, i)
			gaps = append(gaps, removed)
			removed = false
		}
		for k := range size {
			out = append(out, folded[i+k])
			at = append(at, i+k)
			gaps = append(gaps, removed && k == 0)
		}
		removed = false
		i += size
	}
	return string(out), append(at, len(folded)), append(gaps, removed)
}

func isLookalikeOrMark(r rune) bool {
	if unicode.Is(unicode.Mn, r) {
		return true
	}
	_, ok := confusables[r]
	return ok
}

// mapLookalikes builds the detection-only view by mapping Cyrillic/Greek
// look-alikes to Latin letters and stripping combining marks / variation
// selectors (unicode.Mn) so invisible selectors cannot break secret patterns.
func mapLookalikes(text string) lookalikes {
	if !kept(strings.ContainsFunc(text, isLookalikeOrMark)) {
		return lookalikes{det: text}
	}
	det := make([]byte, 0, len(text))
	at := make([]int, 0, len(text)+1)
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if unicode.Is(unicode.Mn, r) {
			i += size
			continue
		}
		if c, ok := confusables[r]; ok {
			n := len(det)
			det = utf8.AppendRune(det, c)
			for range len(det) - n {
				at = append(at, i)
			}
		} else {
			for k := range size {
				det = append(det, text[i+k])
				at = append(at, i+k)
			}
		}
		i += size
	}
	return lookalikes{det: string(det), detAt: append(at, len(text))}
}

// LookalikeKey is the form of s that neither look-alike letters, format
// characters nor case change: two names with one key look the same to a
// reader (D-18, item 6).
func LookalikeKey(s string) string { return strings.ToLower(normalize(s).det) }

// textAt returns the offset, in the text det was made from, of byte i of
// det or of its end.
func (l lookalikes) textAt(i int) int {
	if l.detAt == nil {
		return i
	}
	return l.detAt[i]
}

// foldedAt returns the offset in folded of byte i of out or of its end.
func (v view) foldedAt(i int) int {
	if v.outAt == nil {
		return i
	}
	return v.outAt[i]
}

// inFolded maps bytes [start, end) of det to folded.
func (v view) inFolded(start, end int) (int, int) {
	return v.foldedAt(v.textAt(start)), v.foldedAt(v.textAt(end))
}

// inOut maps bytes [start, end) of folded to the bytes of out that came
// from them.
func (v view) inOut(start, end int) (int, int) {
	if v.outAt == nil {
		return start, end
	}
	return sort.SearchInts(v.outAt, start), sort.SearchInts(v.outAt, end)
}

// both runs a secret check on the folded text and on the detection view
// (D-18, item 4), and returns what either finds, at offsets in folded, in
// order of position. A finding of the detection view that one of the folded
// text covers adds nothing; one that reaches past it, such as a whole key
// where the folded text saw 63 of its digits, stays.
func (v view) both(check func(string) []Finding) []Finding {
	fs := check(v.folded)
	if v.det == v.folded {
		// No format character, look-alike or pair of brackets: the second
		// pass would read the same text.
		return fs
	}
	sort.SliceStable(fs, func(i, j int) bool { return fs[i].Start < fs[j].Start })
	// reach[i] is the furthest end among fs[:i+1], so that one search tells
	// whether any of them covers a span.
	reach := make([]int, len(fs))
	for i, f := range fs {
		reach[i] = f.End
		if i > 0 {
			reach[i] = max(reach[i], reach[i-1])
		}
	}
	n := len(fs)
	for _, f := range check(v.det) {
		f.Start, f.End = v.inFolded(f.Start, f.End)
		if k := sort.Search(n, func(i int) bool { return fs[i].Start > f.Start }); k > 0 && reach[k-1] >= f.End {
			continue
		}
		fs = append(fs, f)
	}
	sort.SliceStable(fs, func(i, j int) bool { return fs[i].Start < fs[j].Start })
	return fs
}
