package secret

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

func foldRune(r rune) (rune, bool) {
	switch {
	case r >= 0xff01 && r <= 0xff5e:
		return r - 0xfee0, true
	case r == 0x3000:
		return ' ', true
	case r >= 0x1d400 && r <= 0x1d7ff:
		if f := []rune(norm.NFKC.String(string(r))); len(f) == 1 && f[0] < utf8.RuneSelf {
			return f[0], true
		}
	}
	return r, false
}

// fold turns full-width ASCII and mathematical letters and digits into
// plain ASCII, and leaves every other character as it is. A value written
// in them is then found like a plain one, and typed numbers keep their
// form: NFKC would turn "1½" into "11⁄2" and "10³" into "103",
// which the model would read as other amounts (review 4, finding 5).
func fold(s string) string {
	return strings.Map(func(r rune) rune {
		mapped, _ := foldRune(r)
		return mapped
	}, s)
}

// FoldedSpanRaw maps a byte range [start, end) in folded text (as returned by Find)
// back to the corresponding substring in raw text. unaltered is true only when every
// rune inside [start, end) was untouched by folding (no full-width or styled chars).
func FoldedSpanRaw(text string, start, end int) (rawSpan string, unaltered bool) {
	if start < 0 || end <= start {
		return "", false
	}
	rawStart, rawEnd := -1, -1
	foldedPos := 0
	unaltered = true
	for rawPos, r := range text {
		rawLen := utf8.RuneLen(r)
		if r == utf8.RuneError {
			_, rawLen = utf8.DecodeRuneInString(text[rawPos:])
		}
		mapped, changed := foldRune(r)
		mappedLen := utf8.RuneLen(mapped)
		if foldedPos == start {
			rawStart = rawPos
		}
		if rawStart >= 0 && rawEnd < 0 && changed {
			unaltered = false
		}
		foldedPos += mappedLen
		if foldedPos == end {
			rawEnd = rawPos + rawLen
			break
		}
		if foldedPos > end {
			return "", false
		}
	}
	if rawStart < 0 || rawEnd <= rawStart {
		return "", false
	}
	return text[rawStart:rawEnd], unaltered
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// invisible reports whether r can sit inside a value unseen: a format
// character (Unicode Cf), such as a zero-width space, or a combining mark,
// such as a variation selector (review 4, findings 4 and 9).
func invisible(r rune) bool { return unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Mn, r) }

// hexRun is a maximal run of hex digits, with the "0x" before it if there
// is one. Invisible characters between two digits do not end it; digits
// holds the digits alone.
type hexRun struct {
	start, end int
	digits     string
	prefixed   bool
}

// hexRuns finds every hex run, whatever touches it, so that no letter,
// digit or underscore next to a run hides it.
func hexRuns(text string) []hexRun {
	var out []hexRun
	for i := 0; i < len(text); {
		if !isHex(text[i]) {
			i++
			continue
		}
		var d strings.Builder
		j := i
		for j < len(text) {
			if isHex(text[j]) {
				d.WriteByte(text[j])
				j++
				continue
			}
			k := j
			for k < len(text) {
				r, size := utf8.DecodeRuneInString(text[k:])
				if !invisible(r) {
					break
				}
				k += size
			}
			if k == j || k == len(text) || !isHex(text[k]) {
				break
			}
			j = k
		}
		r := hexRun{start: i, end: j, digits: d.String()}
		if i >= 2 && (text[i-1] == 'x' || text[i-1] == 'X') && text[i-2] == '0' {
			r.start, r.prefixed = i-2, true
			// The 0 belongs to this run's prefix, not to the run before.
			if n := len(out); n > 0 && out[n-1].end == i-1 {
				prev := &out[n-1]
				prev.end--
				prev.digits = prev.digits[:len(prev.digits)-1]
				if prev.digits == "" {
					out = out[:n-1]
				}
			}
		}
		out = append(out, r)
		i = j
	}
	return out
}

// plausible reports whether digits can be a hex value rather than a
// number: they carry a 0x or a hex letter. A key or address has no letter
// with negligible probability, and lists of plain numbers stay apart
// (review 4, finding 7).
func plausible(digits string, prefixed bool) bool {
	return prefixed || strings.ContainsAny(digits, "abcdefABCDEF")
}

// gapOK reports whether the text between two runs may split one value:
// at most 8 bytes of spaces, line breaks, colons, commas, dashes,
// invisible characters, or the "\x" of C escapes.
func gapOK(gap string) bool {
	if gap == "" || len(gap) > 8 {
		return false
	}
	for _, r := range strings.ReplaceAll(gap, `\x`, "") {
		if !strings.ContainsRune(" \t\r\n:,-", r) && !invisible(r) {
			return false
		}
	}
	return true
}

// regular reports whether runs of widths ws, split by gaps, are one value
// in a layout people use:
//   - bytes: every run 2 digits, as OpenSSL, byte lists and C escapes print
//     them;
//   - lines wrapped at one width, where the first line may be shorter (the
//     value starts mid-line, or after its 0x) and so may the last;
//   - groups of one width, split by spaces or dashes.
//
// Outside bytes, no run after the first may have its own 0x, and no gap
// may hold punctuation other than a dash.
func regular(ws []int, gaps []string, prefixed []bool) bool {
	if len(ws) < 2 || slices.ContainsFunc(gaps, func(g string) bool { return !gapOK(g) }) {
		return false
	}
	if !slices.ContainsFunc(ws, func(w int) bool { return w != 2 }) {
		return true
	}
	if slices.Contains(prefixed[1:], true) || slices.ContainsFunc(gaps, func(g string) bool { return strings.ContainsAny(g, `:,\`) }) {
		return false
	}
	if !slices.ContainsFunc(gaps, func(g string) bool { return !strings.Contains(g, "\n") }) {
		if len(ws) == 2 {
			return true
		}
		w, mid := ws[1], ws[1:len(ws)-1]
		return !slices.ContainsFunc(mid, func(x int) bool { return x != w }) && ws[0] <= w && ws[len(ws)-1] <= w
	}
	return ws[0] >= 2 && !slices.ContainsFunc(ws, func(x int) bool { return x != ws[0] })
}

// hexValue is a hex value: one run, or runs one value was split into.
type hexValue struct {
	start, end int
	digits     string
	prefixed   bool
	runs       int
	// uneven is set on runs joined in no regular layout, and bridged on a
	// value with an invisible character inside one of its runs: both are
	// altered mentions (D-18, item 6).
	uneven, bridged bool
}

// hexValues finds hex values. From each run, it takes the longest chain of
// runs in a regular layout whose digits total one of sizes; a run that
// starts no such chain is a value of its own. Callers check plausible.
func hexValues(text string, sizes ...int) []hexValue { return joinHex(text, false, sizes...) }

// joinHex is hexValues. With uneven, a run that starts no regular chain
// joins the first chain of runs that splits one value unevenly (unevenSplit)
// and totals one of sizes.
func joinHex(text string, uneven bool, sizes ...int) []hexValue {
	rs := hexRuns(text)
	var out []hexValue
	for i := 0; i < len(rs); i++ {
		best, odd := i, false
		ws, gaps, pre := []int{len(rs[i].digits)}, []string(nil), []bool{rs[i].prefixed}
		total := ws[0]
		for j := i + 1; j < len(rs) && total < slices.Max(sizes); j++ {
			ws, gaps, pre = append(ws, len(rs[j].digits)), append(gaps, text[rs[j-1].end:rs[j].start]), append(pre, rs[j].prefixed)
			total += len(rs[j].digits)
			switch {
			case !slices.Contains(sizes, total):
			case regular(ws, gaps, pre):
				best, odd = j, false
			case uneven && best == i && unevenSplit(ws, gaps, pre):
				best, odd = j, true
			}
		}
		v := hexValue{start: rs[i].start, end: rs[best].end, prefixed: rs[i].prefixed, runs: best - i + 1, uneven: odd}
		var d strings.Builder
		for k := i; k <= best; k++ {
			d.WriteString(rs[k].digits)
			prefix := 0
			if rs[k].prefixed {
				prefix = 2
			}
			v.bridged = v.bridged || rs[k].end-rs[k].start != len(rs[k].digits)+prefix
		}
		v.digits = d.String()
		out = append(out, v)
		i = best
	}
	return out
}

// unevenSplit reports whether runs of widths ws, split by gaps, can be one
// value split in no regular layout: every run shorter than an address, no
// run after the first with its own 0x, and gaps of spaces, line breaks,
// dashes and invisible characters only.
func unevenSplit(ws []int, gaps []string, prefixed []bool) bool {
	return !slices.ContainsFunc(ws, func(w int) bool { return w >= 40 }) && !slices.Contains(prefixed[1:], true) &&
		!slices.ContainsFunc(gaps, func(g string) bool { return !gapOK(g) || strings.ContainsAny(g, `:,\`) })
}

// wrappedChains finds runs of one width in lines or groups that total more
// than 64 digits, such as calldata pasted in lines, so that the screen step
// can cut them whole: one line alone holds only part of an address. Runs
// of 40 or 64 digits are whole values of their own.
func wrappedChains(text string) [][2]int {
	rs := hexRuns(text)
	var out [][2]int
	for i := 0; i < len(rs); i++ {
		w := len(rs[i].digits)
		if w < 8 || w == 40 || w == 64 {
			continue
		}
		j, total, letter := i, w, plausible(rs[i].digits, rs[i].prefixed)
		for j+1 < len(rs) && !rs[j+1].prefixed && len(rs[j+1].digits) <= w && gapOK(text[rs[j].end:rs[j+1].start]) &&
			!strings.ContainsAny(text[rs[j].end:rs[j+1].start], `:,\`) {
			j++
			total += len(rs[j].digits)
			letter = letter || plausible(rs[j].digits, false)
			if len(rs[j].digits) < w {
				break
			}
		}
		if j-i >= 2 && total > 64 && letter {
			out = append(out, [2]int{rs[i].start, rs[j].end})
			i = j
		}
	}
	return out
}
