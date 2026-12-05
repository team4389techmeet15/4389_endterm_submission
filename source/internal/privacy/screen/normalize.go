package screen

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const (
	// MaxUserTextBytes caps single-turn user input size before screening.
	MaxUserTextBytes = 64 * 1024
	// MaxExternalTextBytes caps single external/model text size before screening.
	MaxExternalTextBytes = 256 * 1024
)

// confusables maps Cyrillic and Greek lookalike characters to their Latin ASCII equivalents
// so homoglyph evasions cannot bypass secret, address, handle, or injection detection.
var confusables = map[rune]rune{
	// Cyrillic lowercase
	'\u0430': 'a', // а
	'\u0432': 'b', // в
	'\u0435': 'e', // е
	'\u043a': 'k', // к
	'\u043c': 'm', // м
	'\u043d': 'h', // н
	'\u043e': 'o', // о
	'\u0440': 'p', // р
	'\u0441': 'c', // с
	'\u0442': 't', // т
	'\u0443': 'y', // у
	'\u0445': 'x', // х
	'\u0455': 's', // ѕ
	'\u0456': 'i', // і
	'\u0458': 'j', // ј
	'\u04bb': 'h', // һ
	'\u04cf': 'l', // ӏ
	'\u0501': 'd', // ԁ
	'\u051b': 'q', // ԛ
	'\u051d': 'w', // ԝ
	// Cyrillic uppercase
	'\u0410': 'A', // А
	'\u0412': 'B', // В
	'\u0415': 'E', // Е
	'\u041a': 'K', // К
	'\u041c': 'M', // М
	'\u041d': 'H', // Н
	'\u041e': 'O', // О
	'\u0420': 'P', // Р
	'\u0421': 'C', // С
	'\u0422': 'T', // Т
	'\u0425': 'X', // Х
	'\u0405': 'S', // Ѕ
	'\u0406': 'I', // І
	'\u0408': 'J', // Ј
	// Greek lowercase
	'\u03b1': 'a', // α
	'\u03b5': 'e', // ε
	'\u03b9': 'i', // ι
	'\u03ba': 'k', // κ
	'\u03bd': 'v', // ν
	'\u03bf': 'o', // ο
	'\u03c1': 'p', // ρ
	// Greek uppercase
	'\u0391': 'A', // Α
	'\u0392': 'B', // Β
	'\u0395': 'E', // Ε
	'\u0396': 'Z', // Ζ
	'\u0397': 'H', // Η
	'\u0399': 'I', // Ι
	'\u039a': 'K', // Κ
	'\u039c': 'M', // Μ
	'\u039d': 'N', // Ν
	'\u039f': 'O', // Ο
	'\u03a1': 'P', // Ρ
	'\u03a4': 'T', // Τ
	'\u03a5': 'Y', // Υ
	'\u03a7': 'X', // Χ
}

func isVariationSelector(r rune) bool {
	return (r >= 0xfe00 && r <= 0xfe0f) || (r >= 0xe0100 && r <= 0xe01ef)
}

func isDisallowedControl(r rune) bool {
	return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t'
}

// foldFullwidthAndMath maps fullwidth ASCII and mathematical alphanumeric letters/digits
// to plain ASCII while preserving fractions and superscripts ("1½", "10³") unaltered.
func foldFullwidthAndMath(r rune) rune {
	switch {
	case r >= 0xff01 && r <= 0xff5e:
		return r - 0xfee0
	case r == 0x3000:
		return ' '
	case r >= 0x1d400 && r <= 0x1d7ff:
		if f := []rune(norm.NFKC.String(string(r))); len(f) == 1 && f[0] < utf8.RuneSelf {
			return f[0]
		}
	}
	return r
}

// sanitizeText validates UTF-8 and size bounds, strips invisible format runes (Cf)
// and variation selectors, folds fullwidth/math ASCII, and enforces control-char policy.
func sanitizeText(text string, maxBytes int, strictControl bool) (string, error) {
	out, _, err := sanitizeTextMap(text, maxBytes, strictControl)
	return out, err
}

// sanitizeTextMap is sanitizeText that also returns, for every byte offset of the output and
// its end, the byte offset in text where the rune that produced it starts.
func sanitizeTextMap(text string, maxBytes int, strictControl bool) (string, []int, error) {
	if !utf8.ValidString(text) || len(text) > maxBytes {
		return "", nil, ErrInvalidText
	}
	var b strings.Builder
	b.Grow(len(text))
	m := make([]int, 0, len(text)+1)
	for i, r := range text {
		if unicode.Is(unicode.Cf, r) || isVariationSelector(r) {
			continue
		}
		if isDisallowedControl(r) {
			if strictControl {
				return "", nil, ErrInvalidText
			}
			b.WriteByte(' ')
			m = append(m, i)
			continue
		}
		n, _ := b.WriteRune(foldFullwidthAndMath(r))
		for range n {
			m = append(m, i)
		}
	}
	return b.String(), append(m, len(text)), nil
}

// NormalizeForDetection builds the canonical detection-only representation used for
// injection scanning and evasion-resistant matching: full NFKC normalization, stripping
// invisible format/combining characters, collapsing control characters, mapping Cyrillic
// and Greek confusables to Latin ASCII, and lowercasing.
func NormalizeForDetection(text string) string {
	nfkc := norm.NFKC.String(text)
	var b strings.Builder
	b.Grow(len(nfkc))
	for _, r := range nfkc {
		if unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Mn, r) {
			continue
		}
		if isDisallowedControl(r) {
			b.WriteByte(' ')
			continue
		}
		if c, ok := confusables[r]; ok {
			r = c
		}
		b.WriteRune(r)
	}
	return strings.ToLower(b.String())
}

// detView pairs a clean display string with its homoglyph-folded, combining-mark-stripped
// detection view and exact byte offset maps back into clean.
type detView struct {
	clean    string
	det      string
	detStart []int
	detEnd   []int
}

func newDetView(clean string) detView {
	det := make([]byte, 0, len(clean))
	starts := make([]int, 0, len(clean))
	ends := make([]int, 0, len(clean))
	for i := 0; i < len(clean); {
		r, size := utf8.DecodeRuneInString(clean[i:])
		if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Cf, r) {
			i += size
			continue
		}
		if c, ok := confusables[r]; ok {
			n := len(det)
			det = utf8.AppendRune(det, c)
			for range len(det) - n {
				starts = append(starts, i)
				ends = append(ends, i+size)
			}
		} else {
			for k := 0; k < size; k++ {
				det = append(det, clean[i+k])
				starts = append(starts, i+k)
				ends = append(ends, i+k+1)
			}
		}
		i += size
	}
	return detView{
		clean:    clean,
		det:      string(det),
		detStart: starts,
		detEnd:   ends,
	}
}

// newBracketView is the detection view for bracketed tokens: forged handles and reserved
// markers. It is newDetView that also reads every Unicode space (category Z) as an ASCII
// space, gives every other non-ASCII rune its compatibility (NFKC) form, reads the dotted
// and dotless i of Turkic case folding as i, and reads the fraction slash (U+2044) and the
// division slash (U+2215) as /. So "[ Environment]", "[ⒹⒶⓉⒶ]", "[Envıronment]" and
// "[⁄DATA]" read as markers, as format characters (category Cf) already do.
// Out of reach: letters that only look alike and that neither normalization, case folding
// nor confusables maps (such as a small capital D), slash shapes other than / and those two
// (such as the big solidus U+29F8), and bracket shapes other than [ and ].
// Fullwidth ASCII brackets (［ and ］) and letters are folded here too so defusal catches
// them even when called outside sanitizeText; other runes whose NFKC form holds a square
// bracket stay as they are so non-bracket CJK punctuation is not rewritten.
func newBracketView(clean string) detView {
	det := make([]byte, 0, len(clean))
	starts := make([]int, 0, len(clean))
	ends := make([]int, 0, len(clean))
	for i := 0; i < len(clean); {
		r, size := utf8.DecodeRuneInString(clean[i:])
		if r >= utf8.RuneSelf {
			r = foldFullwidthAndMath(r)
		}
		var form string
		switch {
		case r < utf8.RuneSelf:
			form = string(byte(r))
		case unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Cf, r):
		case unicode.Is(unicode.Z, r):
			form = " "
		case r == 'ı' || r == 'İ':
			form = "i"
		case r == '\u2044' || r == '\u2215':
			form = "/"
		default:
			if c, ok := confusables[r]; ok {
				form = string(c)
			} else if form = norm.NFKC.String(string(r)); strings.ContainsAny(form, "[]") {
				form = string(r)
			}
		}
		for k := 0; k < len(form); k++ {
			det = append(det, form[k])
			starts = append(starts, i)
			ends = append(ends, i+size)
		}
		i += size
	}
	return detView{clean: clean, det: string(det), detStart: starts, detEnd: ends}
}

// cleanSpan maps a non-empty byte span [s, e) in v.det back to byte offsets in v.clean,
// extending across any trailing combining marks attached to the final matched rune.
func (v detView) cleanSpan(s, e int) (int, int) {
	if s >= e || s < 0 || e > len(v.det) {
		return 0, 0
	}
	cs := v.detStart[s]
	ce := v.detEnd[e-1]
	for ce < len(v.clean) {
		r, size := utf8.DecodeRuneInString(v.clean[ce:])
		if !unicode.Is(unicode.Mn, r) && !unicode.Is(unicode.Cf, r) {
			break
		}
		ce += size
	}
	return cs, ce
}

// spanAltered reports whether clean[cleanStart:cleanEnd] differed from det[s:e]
// (meaning confusable letters or combining marks were present inside the matched span).
func (v detView) spanAltered(s, e int) bool {
	cs, ce := v.cleanSpan(s, e)
	return v.clean[cs:ce] != v.det[s:e]
}
