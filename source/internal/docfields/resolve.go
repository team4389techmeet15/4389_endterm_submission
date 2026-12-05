package docfields

import (
	"slices"
	"strings"
)

// Reading is the values one reading of a page gave: the text layer, the first OCR pass,
// or an OCR re-read such as "OCR at 300 dpi".
type Reading struct {
	Source string
	// TextLayer marks the embedded text of a PDF, as opposed to OCR of the page image.
	TextLayer bool
	Fields    []Field
}

// Seen is what one reading gave for one value.
type Seen struct {
	Source  string `json:"source"`
	Value   string `json:"value,omitempty"`
	Raw     string `json:"raw"`
	Problem string `json:"problem,omitempty"`
}

// Resolution is one value of a page after every reading.
type Resolution struct {
	Kind  Kind
	Token string
	// Value is set only when Status is "resolved".
	Value string
	// Status is "resolved", "unconfirmed" (valid, but no second reading or checksum
	// confirms it) or "unresolved" (no reading of it is valid).
	Status string
	// Evidence says what settled the value, or what is missing.
	Evidence string
	Seen     []Seen
}

// Resolvable reports a field of a kind that Resolve settles, and so one that OCR must
// confirm when a text layer gives it.
func Resolvable(f Field) bool { return f.Kind != "" }

// maxMisread is the edit distance within which an invalid reading counts as a misread of a
// value that another reading gave validly.
const maxMisread = 2

// Resolve settles each distinct value of a page across its readings. A value is resolved
// only when two independent readings give exactly that value: the text layer and OCR of a
// PDF page, or two OCR readings. A reading that fails a value's
// format is kept as a misread of the nearest valid value, or else as its own unresolved
// value. It never corrects or guesses a value.
func Resolve(readings []Reading) []Resolution {
	type group struct {
		r    Resolution
		text bool
		ocr  int
		// lookAlike counts OCR readings that show the text layer's value with look-alike
		// characters only, such as "l" for "1" in a monospace hash.
		lookAlike int
	}
	var groups []*group
	find := func(k Kind, token, value string) *group {
		for _, g := range groups {
			if g.r.Kind == k && g.r.Token == token && g.r.Value == value {
				return g
			}
		}
		return nil
	}
	// Valid values first, so that misreads can join them.
	for _, rd := range readings {
		for _, f := range rd.Fields {
			if !f.Valid() {
				continue
			}
			g := find(f.Kind, f.Token, f.Value)
			if g == nil {
				g = &group{r: Resolution{Kind: f.Kind, Token: f.Token, Value: f.Value}}
				groups = append(groups, g)
			}
			g.r.Seen = append(g.r.Seen, Seen{Source: rd.Source, Value: f.Value, Raw: f.Raw})
			if rd.TextLayer {
				g.text = true
			} else {
				g.ocr++
			}
		}
	}
	var lost []*group
	for _, rd := range readings {
		for _, f := range rd.Fields {
			if f.Valid() {
				continue
			}
			seen := Seen{Source: rd.Source, Raw: f.Raw, Problem: f.Problem}
			var near *group
			best := maxMisread + 1
			for _, g := range append(slices.Clone(groups), lost...) {
				ref := g.r.Value
				if ref == "" {
					ref = g.r.Seen[0].Raw
				}
				if d := distance(strings.ToLower(f.Raw), strings.ToLower(ref)); g.r.Kind == f.Kind && d < best {
					near, best = g, d
				}
			}
			if near == nil {
				near = &group{r: Resolution{Kind: f.Kind, Token: f.Token}}
				lost = append(lost, near)
			}
			if near.text && !rd.TextLayer && slices.ContainsFunc(near.r.Seen, func(s Seen) bool {
				return s.Source == textLayerSource(readings) && looksAlike(f.Raw, s.Raw)
			}) {
				near.lookAlike++
			}
			near.r.Seen = append(near.r.Seen, seen)
		}
	}
	var out []Resolution
	for _, g := range groups {
		r := g.r
		switch {
		case g.text && g.ocr > 0:
			r.Status, r.Evidence = "resolved", "the text layer and OCR of the page agree"
		case g.text && g.lookAlike > 0:
			// The text layer holds the exact characters; OCR shows the same text on the page,
			// reading only characters that look alike and that the value cannot hold.
			r.Status, r.Evidence = "resolved", "the text layer and OCR of the page agree, OCR reading look-alike characters"
		case g.ocr >= 2:
			r.Status, r.Evidence = "resolved", "two OCR readings agree"
		case g.text:
			r.Status, r.Evidence = "unconfirmed", "only the text layer has it: OCR of the page does not show it"
		default:
			r.Status, r.Evidence = "unconfirmed", "one OCR reading has it: nothing confirms it yet"
		}
		if r.Status != "resolved" {
			r.Value = ""
		}
		out = append(out, r)
	}
	for _, g := range lost {
		r := g.r
		r.Status, r.Evidence = "unresolved", "no reading of it is valid"
		out = append(out, r)
	}
	return out
}

// distance is the Levenshtein distance between two strings, by runes.
func distance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}

func textLayerSource(readings []Reading) string {
	for _, rd := range readings {
		if rd.TextLayer {
			return rd.Source
		}
	}
	return ""
}

// lookAlikes are characters OCR confuses, one class per string. An OCR "O" stands for the
// digit "0", so its class must not also hold the hex digit "D": an OCR "O" would then
// confirm a text-layer "0" and "D" alike, two different hex values.
var lookAlikes = []string{"0oO", "1lIi|!", "5sS§", "8B", "2zZ", "f£", "e€"}

// looksAlike reports an OCR reading that differs from the text layer's raw value only in
// characters of the same look-alike class, where the OCR character is one that a hex
// value or a number cannot hold. A valid but different reading never qualifies.
func looksAlike(ocr, text string) bool {
	a, b := []rune(ocr), []rune(text)
	if len(a) != len(b) {
		return false
	}
	diff := 0
	for i := range a {
		if strings.EqualFold(string(a[i]), string(b[i])) {
			continue
		}
		if strings.ContainsRune("0123456789abcdefABCDEF", a[i]) {
			return false
		}
		if !slices.ContainsFunc(lookAlikes, func(c string) bool { return strings.ContainsRune(c, a[i]) && strings.ContainsRune(c, b[i]) }) {
			return false
		}
		diff++
	}
	return diff > 0
}
