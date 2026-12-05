package screen

import (
	"errors"
	"sort"

	"accesslayer/internal/privacy/vault"
)

// ScreenedSpan locates one handle or marker in the screened text and the raw input it
// replaced. All offsets are bytes.
type ScreenedSpan struct {
	Start     int
	End       int
	OrigStart int
	OrigEnd   int
	Handle    string
	// Kind is the vault kind behind the handle, or "marker" for a redaction marker.
	Kind  string
	Trust vault.TrustClass
}

var errOffsetMap = errors.New("screen: handle defusal changed more than brackets")

// bracketMap maps each offset of defused, and its end, to clean. Defusal only turns
// brackets into parentheses or drops brackets, so any other change is an error.
func bracketMap(clean, defused string) ([]int, error) {
	m := make([]int, len(defused)+1)
	i := 0
	for j := 0; j < len(defused); j++ {
		for i < len(clean) && clean[i] != defused[j] &&
			!(clean[i] == '[' && defused[j] == '(') && !(clean[i] == ']' && defused[j] == ')') {
			if clean[i] != '[' && clean[i] != ']' {
				return nil, errOffsetMap
			}
			i++
		}
		if i == len(clean) {
			return nil, errOffsetMap
		}
		m[j] = i
		i++
	}
	for ; i < len(clean); i++ {
		if clean[i] != '[' && clean[i] != ']' {
			return nil, errOffsetMap
		}
	}
	m[len(defused)] = len(clean)
	return m, nil
}

type replaced struct{ start, end, n int }

// replacementMap maps each offset of a text with replacements applied, and its end, to the
// text before them. Bytes of a replacement map to the start of what it replaced.
func replacementMap(inLen, outLen int, spans []replacementSpan) []int {
	r := make([]replaced, len(spans))
	for i, s := range spans {
		r[i] = replaced{s.start, s.end, len(s.replacement)}
	}
	return spliceMap(inLen, outLen, r)
}

func spliceMap(inLen, outLen int, r []replaced) []int {
	sort.Slice(r, func(i, j int) bool { return r[i].start < r[j].start })
	m := make([]int, 0, outLen+1)
	pos := 0
	for _, s := range r {
		for k := pos; k < s.start; k++ {
			m = append(m, k)
		}
		for range s.n {
			m = append(m, s.start)
		}
		pos = s.end
	}
	for k := pos; k < inLen; k++ {
		m = append(m, k)
	}
	return append(m, inLen)
}

// composeMaps chains offset maps given from the first step to the last.
func composeMaps(maps ...[]int) []int {
	last := maps[len(maps)-1]
	out := make([]int, len(last))
	for p := range last {
		q := p
		for k := len(maps) - 1; k >= 0; k-- {
			q = maps[k][q]
		}
		out[p] = q
	}
	return out
}

// Spans lists every handle and marker in text with its location in the raw input.
func Spans(v *vault.Vault, text string, toRaw []int) []ScreenedSpan {
	if len(toRaw) != len(text)+1 {
		return nil
	}
	var out []ScreenedSpan
	for _, m := range vault.MarkerRe.FindAllStringIndex(text, -1) {
		s := ScreenedSpan{Start: m[0], End: m[1], OrigStart: toRaw[m[0]], OrigEnd: toRaw[m[1]], Handle: text[m[0]:m[1]], Kind: "marker"}
		if e, ok := v.LookupAlias(s.Handle); ok {
			s.Kind, s.Trust = string(e.Kind), e.TrustClass
		} else if e, ok := v.Entry(s.Handle); ok {
			s.Kind, s.Trust = string(e.Kind), e.TrustClass
		}
		out = append(out, s)
	}
	return out
}

// SpansThrough lists the spans of a user result whose Text is already the output of a later
// masking step, given that step's offset map back to the text the screen produced.
func SpansThrough(v *vault.Vault, res UserResult, step []int) []ScreenedSpan {
	if len(res.toRaw) == 0 || len(step) != len(res.Text)+1 {
		return nil
	}
	return Spans(v, res.Text, composeMaps(res.toRaw, step))
}

// Through returns res with its offset map carried through the later masking step that
// SpansThrough takes, so RawSpan indexes res.Text. A step of the wrong length leaves res
// with no map, and RawSpan then finds nothing.
func Through(res UserResult, step []int) UserResult {
	if len(res.toRaw) == 0 || len(step) != len(res.Text)+1 {
		res.toRaw = nil
		return res
	}
	res.toRaw = composeMaps(res.toRaw, step)
	return res
}

// RawSpan returns the bytes of the raw input that Text[start:end] came from, or false when
// the result holds no offset map or the span is out of range. A memory note keeps these
// bytes, so it keeps a currency sign, a typed address and every word as the user typed them.
func (r UserResult) RawSpan(start, end int) (int, int, bool) {
	if len(r.toRaw) != len(r.Text)+1 || start < 0 || end < start || end > len(r.Text) {
		return 0, 0, false
	}
	rs, re := r.toRaw[start], r.toRaw[end]
	if re < rs {
		return 0, 0, false
	}
	return rs, re, true
}

// RawMap returns a copy of the map from each byte offset of Text, and its end, to an offset
// in the raw input, so a caller can keep the typed text of a turn with its mapping (DA-150).
func (r UserResult) RawMap() []int {
	return append([]int(nil), r.toRaw...)
}
