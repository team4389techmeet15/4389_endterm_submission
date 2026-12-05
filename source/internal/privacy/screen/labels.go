package screen

import (
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/vault"
)

// SavedLabel is one saved contact's label with its ID, checksummed address, and Global Vault EntityID.
type SavedLabel struct {
	ID       string
	Label    string
	Address  core.Address
	EntityID vault.EntityID
}

// labelFunctionWords are one-word labels that user text uses too often as ordinary words
// to treat as a contact name. They never match.
var labelFunctionWords = map[string]bool{
	"a": true, "an": true, "the": true, "to": true, "for": true, "and": true, "or": true,
	"my": true, "me": true, "you": true, "it": true, "is": true, "in": true, "on": true,
	"of": true, "at": true, "all": true, "half": true, "max": true, "send": true, "pay": true, "swap": true,
}

// labelCaseWords are names that are also common English words. A one-word label on this list
// matches only with its saved capitalization, so a saved "Will" masks "pay Will" and leaves
// "I will pay" alone. Role labels such as "Mom" are not on it, because users type them in
// lower case to mean the person.
//
// Proposal: this closed list is for team review (Task 6 of the privacy and display plan).
var labelCaseWords = map[string]bool{
	"will": true, "may": true, "bill": true, "mark": true, "rose": true, "grace": true, "hope": true, "joy": true,
	"frank": true, "jack": true, "sue": true, "pat": true, "art": true, "rich": true, "sunny": true, "faith": true,
	"dawn": true, "ray": true, "summer": true, "holly": true, "ivy": true, "penny": true, "sandy": true,
	"robin": true, "drew": true, "chase": true,
	// Common wallet, finance, and documentation nouns that must match saved case so
	// lowercase prose ("my main balance", "grant limit", "safe address") is not hijacked.
	"main": true, "grant": true, "rent": true, "bank": true, "home": true, "work": true, "cash": true,
	"pool": true, "safe": true, "card": true, "order": true, "price": true, "fee": true, "test": true,
	"docs": true, "blog": true, "hot": true, "cold": true, "vault": true, "wallet": true, "account": true,
	"savings": true, "trading": true, "reserve": true, "treasury": true, "primary": true, "secondary": true,
	"backup": true, "default": true, "new": true, "old": true, "big": true, "small": true,
}

// UserLabelDetections finds saved contact labels in screened user-authored text. Text and
// labels are compared under NFKC with Unicode case folding, and a Turkish dotted or dotless
// i compares as i. A match is a whole word: no letter, digit, combining mark or underscore
// next to it, and no digit across a "." or "," when it starts or ends in a digit, so a match
// never splits a number. A space in a label matches spaces or tabs, but not a line break.
// A label is skipped when it has no letter, names a public asset or network, or is one word
// in labelFunctionWords, and a one-word label in labelCaseWords matches only as saved.
// Matches never touch a handle or marker, and the longest label wins where two overlap.
// A mention that AmbiguousLabelMentions reports gets no detection. The result does not
// overlap, in text order.
func UserLabelDetections(text string, labels []SavedLabel) []Detection {
	found, _ := userLabelMatches(text, labels, nil)
	return found
}

// ChosenLabelDetections is UserLabelDetections that also masks each ambiguous mention the
// user answered in Go. choices maps vault.NormalizeAlias of a mention to the chosen contact
// ID, which masks the mention as a contact alias when it is one of the candidates, or to ""
// for someone else, which masks it as a person alias.
func ChosenLabelDetections(text string, labels []SavedLabel, choices map[string]string) []Detection {
	found, _ := userLabelMatches(text, labels, choices)
	return found
}

// LabelAmbiguity is a mention in user text that Go does not bind to one saved contact. It
// stays in Go and never reaches a model.
type LabelAmbiguity struct {
	// Mention is the user's text as typed, and Norm is vault.NormalizeAlias of it.
	Mention, Norm string
	// Candidates are the saved contacts the mention may mean, in the order given.
	Candidates []SavedLabel
}

// AmbiguousLabelMentions returns the mentions that UserLabelDetections leaves without a
// detection, counted by contact: two or more contacts whose label equals the mention or
// starts with its words ("Bob" with "Bob" and "Bob Smith", or two contacts saved as "Bob").
// The name and the note of a "Name (note)" label count as full labels of that contact.
// A unique full label binds. A unique prefix binds when the typed words use the saved
// capitalization, so "a big wallet" does not match "Big Bank".
func AmbiguousLabelMentions(text string, labels []SavedLabel) []LabelAmbiguity {
	_, ambiguous := userLabelMatches(text, labels, nil)
	return ambiguous
}

// labelKey is one matchable key: a folded label or its leading words. Each candidate holds
// the label index and the saved leading words that the key folds from.
type labelKey struct {
	exact, longer []labelLead
}

type labelLead struct {
	index int
	lead  []string
}

// labelNoteRe splits a label such as "Bob (sister)" into its name and its note.
var labelNoteRe = regexp.MustCompile(`^\s*(.*?\S)\s*\(\s*([^()]*?\S)\s*\)\s*$`)

func userLabelMatches(text string, labels []SavedLabel, choices map[string]string) ([]Detection, []LabelAmbiguity) {
	keys := map[string]*labelKey{}
	add := func(key string, exact bool, l labelLead) {
		k := keys[key]
		if k == nil {
			k = &labelKey{}
			keys[key] = k
		}
		if slices.ContainsFunc(k.exact, func(e labelLead) bool { return e.index == l.index }) {
			return
		}
		if j := slices.IndexFunc(k.longer, func(e labelLead) bool { return e.index == l.index }); j >= 0 {
			if !exact {
				return
			}
			// The name of "Bob (sister)" is also a leading word of the label: it now counts
			// as the contact's full name.
			k.longer = slices.Delete(k.longer, j, j+1)
		}
		if exact {
			k.exact = append(k.exact, l)
		} else {
			k.longer = append(k.longer, l)
		}
	}
	seenID := map[string]bool{}
	for i, l := range labels {
		if seenID[l.ID] {
			continue
		}
		seenID[l.ID] = true
		saved := strings.Fields(norm.NFKC.String(l.Label))
		key := strings.Join(strings.Fields(foldForMatch(l.Label).s), " ")
		if !matchableKey(key) || IsPublicTerm(l.Label) {
			continue
		}
		words := strings.Split(key, " ")
		for n := 1; n <= len(words); n++ {
			var savedLead []string
			if len(saved) == len(words) {
				savedLead = saved[:n]
			}
			add(strings.Join(words[:n], " "), n == len(words), labelLead{index: i, lead: savedLead})
		}
		// The name and the note of "Bob (sister)" each name the contact, as "Bob" or "sister"
		// in any case, as a full label would. They bind when no other contact shares them.
		if m := labelNoteRe.FindStringSubmatch(norm.NFKC.String(l.Label)); m != nil {
			for j, part := range m[1:] {
				partKey := strings.Join(strings.Fields(foldForMatch(part).s), " ")
				// A common-word note such as "(work)" or "(old)" would catch ordinary prose.
				if j == 1 && labelCaseWords[partKey] {
					continue
				}
				if partKey != key && matchableKey(partKey) {
					add(partKey, true, labelLead{index: i, lead: strings.Fields(part)})
				}
			}
		}
	}
	type span struct {
		Detection
		ambiguous []int
		exactIdx  int
	}
	var taken [][2]int
	for _, m := range vault.MarkerRe.FindAllStringIndex(text, -1) {
		taken = append(taken, [2]int{m[0], m[1]})
	}
	ft := foldForMatch(text)
	var found []span
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		if !matchableKey(key) {
			continue
		}
		k := keys[key]
		for a := 0; a < len(ft.s); a++ {
			if !ft.boundary(a) {
				continue
			}
			end, ok := matchFolded(ft.s, a, key, false)
			if !ok || !ft.boundary(end) || joinedBefore(ft.s, a) || joinedAfter(ft.s, end) {
				continue
			}
			start, stop := ft.from[a], ft.from[end]
			typed := strings.Fields(text[start:stop])
			// A common word counts as a name only as saved.
			caseWord := !strings.Contains(key, " ") && labelCaseWords[key]
			var exact, longer []int
			for _, c := range k.exact {
				if !caseWord || slices.Equal(typed, c.lead) {
					exact = append(exact, c.index)
				}
			}
			for _, c := range k.longer {
				if !caseWord || slices.Equal(typed, c.lead) {
					longer = append(longer, c.index)
				}
			}
			var ambiguous []int
			exactIdx := -1
			switch {
			case len(exact)+len(longer) >= 2:
				ambiguous = slices.Sorted(slices.Values(append(exact, longer...)))
			case len(exact) == 1:
				exactIdx = exact[0]
			case len(longer) == 1 && slices.Equal(typed, leadOf(k.longer, longer[0])):
				// Only one contact's longer label starts with the mention, typed as saved: the
				// mention means that contact, and the user is not asked.
				exactIdx = longer[0]
			default:
				continue
			}
			det := Detection{Start: start, End: stop, Kind: vault.KindContact, Confidence: 1}
			if exactIdx >= 0 {
				c := labels[exactIdx]
				det.ContactID = c.ID
				det.EntityID = c.EntityID
				det.Address = c.Address
				det.DisplayLabel = c.Label
			}
			found = append(found, span{Detection: det, ambiguous: ambiguous, exactIdx: exactIdx})
		}
	}
	sort.SliceStable(found, func(i, j int) bool {
		if li, lj := found[i].End-found[i].Start, found[j].End-found[j].Start; li != lj {
			return li > lj
		}
		return found[i].Start < found[j].Start
	})
	var kept []span
	for _, d := range found {
		free := true
		for _, t := range taken {
			if d.Start < t[1] && t[0] < d.End {
				free = false
				break
			}
		}
		if free {
			kept = append(kept, d)
			taken = append(taken, [2]int{d.Start, d.End})
		}
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].Start < kept[j].Start })
	var out []Detection
	var ambiguous []LabelAmbiguity
	for _, d := range kept {
		if d.ambiguous == nil {
			out = append(out, d.Detection)
			continue
		}
		mention := text[d.Start:d.End]
		a := LabelAmbiguity{Mention: mention, Norm: vault.NormalizeAlias(mention)}
		for _, i := range d.ambiguous {
			a.Candidates = append(a.Candidates, labels[i])
		}
		if id, answered := choices[a.Norm]; answered {
			switch {
			case id == "":
				// Someone else: the mention is an unbound name, masked as [PERSON_N].
				d.Kind = vault.KindPerson
				d.ContactID = ""
				d.EntityID = ""
				d.Address = core.Address{}
				d.DisplayLabel = ""
				out = append(out, d.Detection)
				continue
			default:
				if idx := slices.IndexFunc(a.Candidates, func(c SavedLabel) bool { return c.ID == id }); idx >= 0 {
					c := a.Candidates[idx]
					d.Kind = vault.KindContact
					d.ContactID = c.ID
					d.EntityID = c.EntityID
					d.Address = c.Address
					d.DisplayLabel = c.Label
					out = append(out, d.Detection)
					continue
				}
			}
		}
		ambiguous = append(ambiguous, a)
	}
	return out, ambiguous
}

func leadOf(cands []labelLead, index int) []string {
	for _, c := range cands {
		if c.index == index {
			return c.lead
		}
	}
	return nil
}

// matchableKey reports whether a folded label, or the leading words of one, may match user
// text: it has a letter, names no public asset or network, and is not one function word.
func matchableKey(key string) bool {
	return key != "" && !IsPublicTerm(key) && strings.ContainsFunc(key, unicode.IsLetter) &&
		(strings.Contains(key, " ") || !labelFunctionWords[key])
}

// foldedText is text in matching form. from maps each byte of s, and its end, to the start
// of the normalization segment of the original text that produced it.
type foldedText struct {
	s    string
	from []int
}

func foldForMatch(text string) foldedText {
	folder := cases.Fold()
	var it norm.Iter
	it.InitString(norm.NFKC, text)
	var b strings.Builder
	var from []int
	for !it.Done() {
		start := it.Pos()
		seg := folder.String(string(it.Next()))
		seg = strings.ReplaceAll(strings.ReplaceAll(seg, "i̇", "i"), "ı", "i")
		b.WriteString(seg)
		for range len(seg) {
			from = append(from, start)
		}
	}
	return foldedText{s: b.String(), from: append(from, len(text))}
}

// boundary reports whether i starts a normalization segment, so a match there maps back to
// whole characters of the original text.
func (f foldedText) boundary(i int) bool {
	return i == 0 || i == len(f.s) || f.from[i] != f.from[i-1]
}

// matchFolded matches key at s[a:]. Each space in key matches one or more spaces or tabs, and
// line breaks too when crossLines is set (external text wraps names across lines).
func matchFolded(s string, a int, key string, crossLines bool) (int, bool) {
	i := a
	for k := 0; k < len(key); k++ {
		if key[k] != ' ' {
			if i >= len(s) || s[i] != key[k] {
				return 0, false
			}
			i++
			continue
		}
		start := i
		for i < len(s) {
			r, size := utf8.DecodeRuneInString(s[i:])
			if !unicode.IsSpace(r) || !crossLines && (r == '\n' || r == '\r' || r == '\v' || r == '\f' || r == '\u0085' || r == ' ' || r == ' ') {
				break
			}
			i += size
		}
		if i == start {
			return 0, false
		}
	}
	return i, true
}

// isWordRune counts combining marks as part of a word, so a label never matches the base
// letters of an accented or Devanagari word.
func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.M, r) || r == '_'
}

// joinedBefore reports whether s[a:] continues a word, or a number through "." or ",".
func joinedBefore(s string, a int) bool {
	if a == 0 {
		return false
	}
	r, size := utf8.DecodeLastRuneInString(s[:a])
	if isWordRune(r) {
		return true
	}
	first, _ := utf8.DecodeRuneInString(s[a:])
	prev, _ := utf8.DecodeLastRuneInString(s[:a-size])
	return (r == '.' || r == ',') && unicode.IsDigit(first) && unicode.IsDigit(prev)
}

// joinedAfter reports whether s[:b] runs on into a word, or into a number through "." or ",".
func joinedAfter(s string, b int) bool {
	if b >= len(s) {
		return false
	}
	r, size := utf8.DecodeRuneInString(s[b:])
	if isWordRune(r) {
		return true
	}
	last, _ := utf8.DecodeLastRuneInString(s[:b])
	next, _ := utf8.DecodeRuneInString(s[b+size:])
	return (r == '.' || r == ',') && unicode.IsDigit(last) && unicode.IsDigit(next)
}
