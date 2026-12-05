package screen

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/vault"
)

// ErrInvalidDetection is returned when the detector proposes a span the app cannot
// apply. The caller treats it as a detector failure and releases nothing.
var ErrInvalidDetection = errors.New("screen: invalid detector span")

// Detection is one private span that the local detector or saved-contact matcher proposes
// in screened text. Start and End are byte offsets into that text.
type Detection struct {
	Start      int
	End        int
	Kind       vault.Kind
	Confidence float64
	// Contact metadata populated when Kind == vault.KindContact (unique or chosen saved contact).
	ContactID    string
	EntityID     vault.EntityID
	Address      core.Address
	DisplayLabel string
}

// DetectionPolicy holds the app-side rules applied to detector output. The detector
// only proposes spans: the app decides what to mask and mints every handle.
type DetectionPolicy struct {
	// Threshold is the minimum confidence for a span to be masked.
	Threshold float64
	// PublicTerm reports whether a surface names a public fact or allowlisted generic
	// kinship/social role that the detector must leave visible.
	PublicTerm func(surface string) bool
	// Propagate masks later exact, case-sensitive repeats of a masked mention.
	Propagate bool
	// Possessive masks a later exact repeat of a masked name when it carries a
	// possessive ending, as in "Nadia's", and nothing else.
	Possessive bool
}

type maskSpan struct {
	start, end   int
	kind         vault.Kind
	contactID    string
	entityID     vault.EntityID
	address      core.Address
	displayLabel string
}

// ApplyDetections masks the accepted detector spans in screened text with vault handles
// and returns the new text and the handles it used, in order of first use.
func ApplyDetections(v *vault.Vault, text string, spans []Detection, p DetectionPolicy, turnSeq int, nowMs int64) (string, []string, error) {
	out, used, _, err := ApplyDetectionsMap(v, text, nil, spans, p, turnSeq, nowMs)
	return out, used, err
}

// ApplyDetectionsMap is ApplyDetections with deterministic saved-contact / refcode matches
// (first) that take precedence over detector spans (spans). It also returns, for each byte
// offset of the result and its end, the offset in text.
func ApplyDetectionsMap(v *vault.Vault, text string, first, spans []Detection, p DetectionPolicy, turnSeq int, nowMs int64) (string, []string, []int, error) {
	if v == nil {
		return "", nil, nil, ErrNilVault
	}
	var taken []maskSpan
	for _, m := range vault.MarkerRe.FindAllStringIndex(text, -1) {
		taken = append(taken, maskSpan{start: m[0], end: m[1]})
	}
	free := func(a, b int) bool {
		for _, t := range taken {
			if a < t.end && t.start < b {
				return false
			}
		}
		return true
	}
	var accepted []maskSpan
	candidates := append([]Detection(nil), spans...)
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].Start != candidates[j].Start {
			return candidates[i].Start < candidates[j].Start
		}
		return candidates[i].End-candidates[i].Start > candidates[j].End-candidates[j].Start
	})
	candidates = append(append([]Detection(nil), first...), candidates...)
	for _, d := range candidates {
		if d.Start < 0 || d.End > len(text) || d.Start >= d.End ||
			!utf8.RuneStart(text[d.Start]) || (d.End < len(text) && !utf8.RuneStart(text[d.End])) ||
			(!d.Kind.IsAlias() && d.Kind != vault.KindContact) || math.IsNaN(d.Confidence) || d.Confidence < 0 || d.Confidence > 1 {
			return "", nil, nil, fmt.Errorf("%w: [%d,%d) kind %q", ErrInvalidDetection, d.Start, d.End, d.Kind)
		}
		if d.Confidence < p.Threshold {
			continue
		}
		// A span that partly overlaps a handle or an earlier span keeps its free segments,
		// so no detected text stays visible next to the part already masked.
		for _, seg := range freeSegments(d.Start, d.End, taken) {
			a, b := trimSpace(text, seg[0], seg[1])
			if a >= b {
				continue
			}
			// Saved contact matches (KindContact) have already passed matchableKey / IsPublicTerm
			// and must NOT be filtered out by the kinship role allowlist (so saved "Mom" still
			// becomes [CONTACT_N] while unsaved "friend" stays plain).
			if d.Kind != vault.KindContact && p.PublicTerm != nil && p.PublicTerm(text[a:b]) {
				continue
			}
			s := maskSpan{
				start:        a,
				end:          b,
				kind:         d.Kind,
				contactID:    d.ContactID,
				entityID:     d.EntityID,
				address:      d.Address,
				displayLabel: d.DisplayLabel,
			}
			accepted = append(accepted, s)
			taken = append(taken, s)
		}
	}
	if p.Propagate {
		propagateSurface := func(surface string, base maskSpan) {
			if surface == "" {
				return
			}
			for from := 0; ; {
				i := strings.Index(text[from:], surface)
				if i < 0 {
					break
				}
				a := from + i
				b := a + len(surface)
				from = b
				if wordBoundary(text, a, b) && free(a, b) {
					r := base
					r.start, r.end = a, b
					accepted = append(accepted, r)
					taken = append(taken, r)
				}
			}
		}
		for _, s := range append([]maskSpan(nil), accepted...) {
			surface := text[s.start:s.end]
			propagateSurface(surface, s)
			// F1: For multi-word person names (e.g. "Oren Levy"), also propagate safe
			// individual name tokens ("Oren") in the same text so partial mentions do not leak.
			if s.kind == vault.KindPerson {
				for _, tok := range SafePersonTokens(surface, p.PublicTerm) {
					propagateSurface(tok, maskSpan{kind: vault.KindPerson})
				}
			}
		}
	}
	if p.Possessive {
		for _, s := range append([]maskSpan(nil), accepted...) {
			if !s.kind.Names() && s.kind != vault.KindContact {
				continue
			}
			surface := text[s.start:s.end]
			for from := 0; ; {
				i := strings.Index(text[from:], surface)
				if i < 0 {
					break
				}
				a := from + i
				b := a + len(surface)
				from = b
				rest := text[b:]
				if (strings.HasPrefix(rest, "'s") || strings.HasPrefix(rest, "\u2019s")) && wordBoundary(text, a, b) && free(a, b) {
					if after := b + strings.Index(rest, "s") + 1; after < len(text) {
						if r, _ := utf8.DecodeRuneInString(text[after:]); unicode.IsLetter(r) || unicode.IsDigit(r) {
							continue
						}
					}
					r := s
					r.start, r.end = a, b
					accepted = append(accepted, r)
					taken = append(taken, r)
				}
			}
		}
	}
	sort.Slice(accepted, func(i, j int) bool { return accepted[i].start < accepted[j].start })
	var out strings.Builder
	var used []string
	var edits []replaced
	seen := map[string]bool{}
	pos := 0
	for _, s := range accepted {
		var handle string
		var err error
		if s.kind == vault.KindContact && !s.address.IsZero() {
			label := s.displayLabel
			if label == "" {
				label = text[s.start:s.end]
			}
			var ref vault.TrustedRef
			ref, err = v.RegisterContactEntity(s.address, s.contactID, s.entityID, label, vault.OriginContactBook, turnSeq, nowMs)
			if err == nil {
				handle = ref.Handle()
			}
		} else {
			kind := s.kind
			if kind == vault.KindContact {
				// Fallback when a synthetic SavedLabel has no address: treat as unbound person alias.
				kind = vault.KindPerson
			}
			handle, err = v.RegisterAlias(kind, text[s.start:s.end], turnSeq, nowMs)
		}
		if err != nil {
			return "", nil, nil, err
		}
		out.WriteString(text[pos:s.start])
		out.WriteString(handle)
		edits = append(edits, replaced{s.start, s.end, len(handle)})
		pos = s.end
		if !seen[handle] {
			seen[handle] = true
			used = append(used, handle)
		}
	}
	out.WriteString(text[pos:])
	res := out.String()
	return res, used, spliceMap(len(text), len(res), edits), nil
}

// SavedLabelDetections finds saved contact labels in private external text at word boundaries.
// External mentions never mint trusted [CONTACT_N] handles; they mask as [PERSON_N] aliases.
//
// Matching folds case and Unicode the way the user-side matcher does (foldForMatch), on a
// copy whose byte offsets map back to text, so a letter whose lower case changes length, such
// as İ or the Kelvin sign, cannot switch matching off. A common word saved as a name, such as
// Will or May, counts only as saved.
func SavedLabelDetections(text string, labels []string) []Detection {
	ft := foldForMatch(text)
	var out []Detection
	seen := map[string]bool{}
	for _, label := range labels {
		label = strings.TrimSpace(label)
		key := strings.Join(strings.Fields(foldForMatch(label).s), " ")
		if !matchableKey(key) || IsPublicTerm(label) {
			continue
		}
		asSaved := !strings.Contains(key, " ") && labelCaseWords[key]
		seenKey := key
		if asSaved {
			seenKey = "exact:" + label
		}
		if seen[seenKey] {
			continue
		}
		seen[seenKey] = true
		head, _, _ := strings.Cut(key, " ")
		for from := 0; from < len(ft.s); {
			i := strings.Index(ft.s[from:], head)
			if i < 0 {
				break
			}
			a := from + i
			from = a + 1
			if !ft.boundary(a) || joinedBefore(ft.s, a) {
				continue
			}
			end, ok := matchFolded(ft.s, a, key, true)
			if !ok || !ft.boundary(end) || joinedAfter(ft.s, end) {
				continue
			}
			start, stop := ft.from[a], ft.from[end]
			if !wordBoundary(text, start, stop) || asSaved && text[start:stop] != label {
				continue
			}
			out = append(out, Detection{Start: start, End: stop, Kind: vault.KindPerson, Confidence: 1})
			from = end
		}
	}
	return out
}

// AliasHandles returns the distinct alias handles in text, in order of first use.
func AliasHandles(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, h := range vault.AliasHandleRe.FindAllString(text, -1) {
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	return out
}

func freeSegments(a, b int, taken []maskSpan) [][2]int {
	segs := [][2]int{{a, b}}
	for _, t := range taken {
		var next [][2]int
		for _, s := range segs {
			if t.end <= s[0] || t.start >= s[1] {
				next = append(next, s)
				continue
			}
			if s[0] < t.start {
				next = append(next, [2]int{s[0], t.start})
			}
			if t.end < s[1] {
				next = append(next, [2]int{t.end, s[1]})
			}
		}
		segs = next
	}
	return segs
}

func trimSpace(text string, a, b int) (int, int) {
	for a < b {
		r, n := utf8.DecodeRuneInString(text[a:])
		if !unicode.IsSpace(r) && !unicode.IsPunct(r) {
			break
		}
		a += n
	}
	for a < b {
		r, n := utf8.DecodeLastRuneInString(text[a:b])
		if !unicode.IsSpace(r) && r != ',' && r != '.' && r != ';' && r != ':' {
			break
		}
		b -= n
	}
	return a, b
}

func wordBoundary(text string, a, b int) bool {
	if a > 0 {
		r, _ := utf8.DecodeLastRuneInString(text[:a])
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			return false
		}
	}
	if b < len(text) {
		r, _ := utf8.DecodeRuneInString(text[b:])
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			return false
		}
	}
	return true
}

// personTokenStopwords are common English words or honorifics that can appear inside a
// person name ("Dr.", "May", "Bill", "Will", "Mark", "Grant", "Cash", "Pay", "Send") and
// must not be propagated as standalone person-name tokens.
var personTokenStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "from": true, "with": true, "this": true, "that": true,
	"may": true, "bill": true, "will": true, "mark": true, "grant": true, "chase": true, "cash": true,
	"pay": true, "send": true, "due": true, "net": true, "tax": true, "fee": true, "new": true,
	"day": true, "page": true, "bank": true, "inc": true, "llc": true, "ltd": true, "corp": true,
	"mrs": true, "miss": true, "prof": true, "rev": true, "hon": true, "esq": true,
}

// SafePersonTokens extracts standalone word tokens from a multi-word person mention (e.g.
// "Oren Levy" -> ["Oren", "Levy"]) that are safe to propagate within a document or across
// turns of a conversation without over-masking common words or public terms (F1).
func SafePersonTokens(surface string, publicTerm func(string) bool) []string {
	fields := strings.Fields(surface)
	if len(fields) < 2 {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, raw := range fields {
		tok := strings.Trim(raw, ".,;:'\"()[]{}")
		if utf8.RuneCountInString(tok) < 3 {
			continue
		}
		allLetters := true
		for _, r := range tok {
			if !unicode.IsLetter(r) && r != '-' && r != '\'' && r != '\u2019' {
				allLetters = false
				break
			}
		}
		if !allLetters {
			continue
		}
		low := strings.ToLower(tok)
		if personTokenStopwords[low] || seen[low] {
			continue
		}
		if publicTerm != nil && (publicTerm(tok) || publicTerm(low)) {
			continue
		}
		seen[low] = true
		out = append(out, tok)
	}
	return out
}

// KnownPersonDetections finds whole-word case-insensitive matches in text for person names
// (and their safe single-word tokens) already recorded in the conversation vault (F1).
func KnownPersonDetections(text string, names []string, publicTerm func(string) bool) []Detection {
	if text == "" || len(names) == 0 {
		return nil
	}
	var candidates []string
	seen := map[string]bool{}
	addCand := func(s string) {
		s = strings.TrimSpace(s)
		low := strings.ToLower(s)
		if utf8.RuneCountInString(s) < 3 || seen[low] || personTokenStopwords[low] {
			return
		}
		if publicTerm != nil && (publicTerm(s) || publicTerm(low)) {
			return
		}
		seen[low] = true
		candidates = append(candidates, s)
	}
	for _, n := range names {
		addCand(n)
		for _, tok := range SafePersonTokens(n, publicTerm) {
			addCand(tok)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	// Longest names first so "Oren Levy" wins over "Oren".
	sort.Slice(candidates, func(i, j int) bool { return len(candidates[i]) > len(candidates[j]) })
	lowerText := strings.ToLower(text)
	if len(lowerText) != len(text) {
		// Fall back to exact-case matching when Unicode case-folding changes byte lengths.
		lowerText = text
	}
	var out []Detection
	for _, cand := range candidates {
		needle := strings.ToLower(cand)
		if len(lowerText) == len(text) && lowerText == text && cand != needle {
			needle = cand
		}
		if len(needle) != len(cand) {
			needle = cand
		}
		hay := lowerText
		if needle == cand && lowerText != text {
			hay = text
		}
		for from := 0; ; {
			idx := strings.Index(hay[from:], needle)
			if idx < 0 {
				break
			}
			a := from + idx
			b := a + len(needle)
			from = b
			if b <= len(text) && wordBoundary(text, a, b) {
				out = append(out, Detection{Start: a, End: b, Kind: vault.KindPerson, Confidence: 1})
			}
		}
	}
	return out
}
