package secret

import (
	"encoding/hex"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"golang.org/x/text/unicode/norm"
)

// SecretKind names what the secret check found.
type SecretKind string

const (
	SeedPhrase  SecretKind = "seed_phrase"
	SLIP39Share SecretKind = "slip39_share"
	// PrivateKey is 64 hex digits that derive to a known address, or that
	// stand next to words like "private key", or a PEM private key block.
	PrivateKey SecretKind = "private_key"
	// UnclearHex is 64 hex digits that may be a key or a transaction hash.
	UnclearHex      SecretKind = "unclear_hex"
	ExtendedPrivate SecretKind = "extended_private_key"
	// ExtendedPublic exposes every address the wallet will use, so it is
	// blocked too.
	ExtendedPublic SecretKind = "extended_public_key"
	Keystore       SecretKind = "keystore"
	WIF            SecretKind = "wif"
	// APIKey is a recognized API key prefix, bearer credential, or keyed URL.
	APIKey SecretKind = "api_key"
	// LabeledSecret is a credential-like value paired with a secret label
	// (such as "password:", "api_key=", or "my secret key is ...").
	LabeledSecret SecretKind = "labeled_secret"
	// AddressLiteral is a recognizable 20-byte (40-hex-digit) Ethereum address
	// literal. Returned only by FindAddresses, not by Find.
	AddressLiteral SecretKind = "ethereum_address"
	// PossiblePhrase is what may be part of a phrase: held in the user's
	// text, and cut out of content. Find never returns it.
	PossiblePhrase SecretKind = "possible_phrase"
)

// Finding is one match, at bytes [Start, End) of the folded text. Certain is
// set for a seed phrase with a valid checksum; a phrase without one is still
// a secret, since a mistyped phrase is still secret.
type Finding struct {
	Kind       SecretKind
	Start, End int
	Certain    bool
}

// Known reports whether an address is one of the user's accounts, a contact,
// or a known counterparty. The 64-hex rule derives the address of a candidate
// key and checks Known first. Passing a nil Known is safe and treated as false.
type Known func(common.Address) bool

const (
	// minRun is the run of list words that blocks.
	minRun = 12
	// The short-message hold: a message of at most holdMaxWords words, at
	// least holdMinWords of them list words, and at least holdSharePercent
	// percent of them.
	holdMaxWords     = 40
	holdMinWords     = 6
	holdSharePercent = 90
	// A fragment: a run of fragmentRun list words, half of the shortest
	// phrase, or fragmentListed list words among any fragmentWindow words.
	fragmentRun    = 6
	fragmentWindow = 12
	fragmentListed = 10
)

// Find returns every secret in text, in order of position. It works on the
// folded text (fold), so full-width and styled characters count as the plain
// ones, and on the detection view, so a look-alike letter or invisible format
// character hides no key; offsets are into the folded text. It never looks
// anything up on chain.
func Find(text string, known Known) []Finding {
	return kept(normalize(text).both(func(text string) []Finding {
		return find(text, tokenize(text), known)
	}))
}

func find(text string, toks []token, known Known) []Finding {
	var fs []Finding
	fs = append(fs, phrases(toks)...)
	fs = append(fs, sixtyFourHex(text, known)...)
	fs = append(fs, base58Secrets(text)...)
	fs = append(fs, keystores(text)...)
	fs = append(fs, pemKeys(text)...)
	fs = append(fs, apiKeySecrets(text)...)
	fs = append(fs, labeledSecrets(text)...)
	sort.SliceStable(fs, func(i, j int) bool { return fs[i].Start < fs[j].Start })
	return fs
}

var (
	pemBegin = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY[A-Z0-9 ]*-----`)
	pemEnd   = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY[A-Z0-9 ]*-----`)
)

// pemKeys finds PEM private keys, from the BEGIN line to the END line, or
// to the end of the text if it is cut off.
func pemKeys(text string) []Finding {
	var fs []Finding
	pos := 0
	for pos < len(text) {
		m := pemBegin.FindStringIndex(text[pos:])
		if m == nil {
			break
		}
		start := pos + m[0]
		afterBegin := pos + m[1]
		end := len(text)
		if e := pemEnd.FindStringIndex(text[afterBegin:]); e != nil {
			end = afterBegin + e[1]
		}
		fs = append(fs, Finding{Kind: PrivateKey, Start: start, End: end})
		pos = end
	}
	return fs
}

// Redact cuts every secret, and everything that may be part of a phrase,
// out of fetched content and puts [[redacted]] in its place, so the rest
// can go through. It reads the folded text and the detection view, and
// returns the folded text.
func Redact(text string, known Known) (string, []Finding) {
	v := normalize(text)
	fs := v.redactions(known, fragmentRun)
	out, _ := cut(v.folded, nil, fs)
	return out, fs
}

// RedactReply is Redact for model output (spec 10.4). It keeps full phrase detection and the
// rule of fragmentListed list words among fragmentWindow words, but a run of list words cuts
// only from the length of a full phrase, since a reply in plain words often holds a shorter run.
func RedactReply(text string, known Known) (string, []Finding) {
	v := normalize(text)
	fs := v.redactions(known, minRun)
	out, _ := cut(v.folded, nil, fs)
	return out, fs
}

// RedactSecrets replaces every secret matched by Find with [[redacted]] while
// preserving ordinary prose, possible-phrase fragments, and example Ethereum
// addresses. When no secrets are detected, text is returned unchanged.
func RedactSecrets(text string, known Known) (string, []Finding) {
	v := normalize(text)
	fs := kept(v.both(func(s string) []Finding {
		return find(s, tokenize(s), known)
	}))
	for _, span := range CardCredentialSpans(v.folded) {
		fs = append(fs, Finding{Kind: LabeledSecret, Start: span[0], End: span[1]})
	}
	if len(fs) == 0 {
		return text, nil
	}
	sort.SliceStable(fs, func(i, j int) bool { return fs[i].Start < fs[j].Start })
	out, _ := cutWith(v.folded, nil, fs, "[[redacted]]")
	return out, fs
}

// FindAddresses returns every recognizable 20-byte (40-hex-digit) Ethereum
// address literal in text, in order of position. It runs across both folded
// text (full-width and styled characters) and the detection view (format
// characters removed and Cyrillic/Greek look-alikes mapped), returning offsets
// into the folded text.
func FindAddresses(text string) []Finding {
	return kept(normalize(text).both(findAddresses))
}

// redactions returns what Redact cuts from the text of v, at offsets in its
// folded text. A run of at least run list words counts as a fragment.
func (v view) redactions(known Known, run int) []Finding {
	return kept(v.both(func(text string) []Finding { return redactions(text, known, run) }))
}

// redactions returns every secret in text, and every fragment of a phrase
// that reaches past them, in order of position.
func redactions(text string, known Known, run int) []Finding {
	toks := tokenize(text)
	fs := find(text, toks, known)
	// A fragment inside a secret adds nothing; one that reaches past it,
	// such as the half of a phrase before a typo, widens the cut. Both
	// lists are in order of position, so one sweep finds what each
	// fragment lies in.
	found, reach, k := len(fs), 0, 0
	for _, f := range fragmentsWith(toks, run, fragmentListed) {
		for ; k < found && fs[k].Start <= f.Start; k++ {
			reach = max(reach, fs[k].End)
		}
		if f.End > reach {
			fs = append(fs, f)
		}
	}
	sort.SliceStable(fs, func(i, j int) bool { return fs[i].Start < fs[j].Start })
	return fs
}

// cut puts [[redacted]] in place of the bytes of each finding, which are in
// order of position; findings that overlap make one cut. gaps, if not nil,
// mark the text's bytes as view.gaps does, and the result's gaps come with it.
func cut(text string, gaps []bool, fs []Finding) (string, []bool) {
	return cutWith(text, gaps, fs, "[[redacted]]")
}

func cutWith(text string, gaps []bool, fs []Finding, marker string) (string, []bool) {
	if len(fs) == 0 {
		return text, gaps
	}
	var b strings.Builder
	var out []bool
	keep := func(from, to int) {
		b.WriteString(text[from:to])
		if gaps != nil {
			out = append(out, gaps[from:to]...)
		}
	}
	pos := 0
	for _, f := range fs {
		if f.End <= pos {
			continue
		}
		// A finding that overlaps the one before extends its cut.
		if f.Start >= pos {
			keep(pos, f.Start)
			b.WriteString(marker)
			if gaps != nil {
				out = append(out, make([]bool, len(marker))...)
			}
		}
		pos = f.End
	}
	keep(pos, len(text))
	if gaps != nil {
		out = append(out, gaps[len(text)])
	}
	return b.String(), out
}

// Hold reports whether a message may hold part of a phrase: a short message
// made mostly of list words, which may be half of a phrase split across two
// messages, or a fragment anywhere in a longer one. It needs no pass over the
// detection view: the tokenizer maps look-alikes with the same table, and
// dropping format characters only joins words.
func Hold(text string) bool {
	text = fold(text)
	return kept(holdWith(text, holdMinWords, holdSharePercent) || len(fragments(tokenize(text))) > 0)
}

// holdWith is the short-message rule with configurable thresholds. Words count
// per list, because half of a phrase comes from one list.
func holdWith(text string, minWords, sharePercent int) bool {
	toks := tokenize(fold(text))
	words := 0
	for _, t := range toks {
		if !t.number {
			words++
		}
	}
	if words == 0 || words > holdMaxWords {
		return false
	}
	for _, l := range allLists {
		listed := 0
		for _, t := range toks {
			if _, ok := l.lookup(t.norm, false); ok && !t.number {
				listed++
			}
		}
		if listed >= minWords && listed*100 >= words*sharePercent {
			return true
		}
	}
	return false
}

type token struct {
	start, end int
	norm       string
	number     bool
	// stop is set on a word that ends a sentence: ".", "!" or "?" and a
	// space or the end of the text follow it.
	stop bool
	// label is set on a word that numbers the word next to it, such as
	// "st" in "1st", "w" in "w1", or "No" in "No. 1".
	label bool
}

// markup matches an HTML or XML tag, which the tokenizer skips, so that
// "<li>word</li>" is the word alone.
var markup = regexp.MustCompile(`</?[A-Za-z][A-Za-z0-9]*(?:\s[^<>]{0,100})?\s*/?>`)

// labelWords number the word after them in the lists' languages.
var labelWords = map[string]bool{
	"no": true, "nr": true, "n": true, "num": true, "number": true, "word": true, "item": true,
	"mot": true, "palabra": true, "parola": true, "slovo": true, "palavra": true,
}

// confusables maps Cyrillic and Greek letters that look like Latin ones to
// those, so a phrase, key, or address typed with lookalikes still matches.
var confusables = map[rune]rune{
	'\u0430': 'a', '\u0435': 'e', '\u043e': 'o', '\u0440': 'p', '\u0441': 'c', '\u0443': 'y', '\u0445': 'x',
	'\u0456': 'i', '\u0458': 'j', '\u0455': 's', '\u0501': 'd', '\u04bb': 'h', '\u051b': 'q', '\u051d': 'w',
	'\u04cf': 'l', '\u0410': 'A', '\u0412': 'B', '\u0415': 'E', '\u041a': 'K', '\u041c': 'M', '\u041d': 'H',
	'\u041e': 'O', '\u0420': 'P', '\u0421': 'C', '\u0422': 'T', '\u0425': 'X', '\u0406': 'I', '\u0408': 'J',
	'\u0405': 'S', '\u03bf': 'o', '\u03c1': 'p', '\u03bd': 'v', '\u03b9': 'i', '\u03ba': 'k', '\u0391': 'A',
	'\u0392': 'B', '\u0395': 'E', '\u0396': 'Z', '\u0397': 'H', '\u0399': 'I', '\u039a': 'K', '\u039c': 'M',
	'\u039d': 'N', '\u039f': 'O', '\u03a1': 'P', '\u03a4': 'T', '\u03a5': 'Y', '\u03a7': 'X',
}

// tokenize splits text into words and numbers, with their byte spans.
// Words are NFKD, then lower case. A lower-case letter followed by a capital
// starts a new word, so "testTest" is two. Format characters (Unicode Cf),
// such as zero-width spaces, are dropped inside a word, so they cannot split
// one; but where the parts they separate are list words and the whole is not,
// the parts are the words.
func tokenize(text string) []token {
	var out []token
	var cur []rune
	type cut struct{ runes, at, after int }
	var cuts []cut
	start, number, in := 0, false, false
	normal := func(rs []rune) string { return strings.ToLower(norm.NFKD.String(string(rs))) }
	flush := func(end int) {
		if !in {
			return
		}
		switch {
		case number:
			out = append(out, token{start: start, end: end, norm: string(cur), number: true})
		case len(cuts) == 0 || inAnyList(normal(cur)):
			out = append(out, token{start: start, end: end, norm: normal(cur)})
		default:
			var parts []token
			from, fromByte := 0, start
			for _, c := range append(cuts, cut{runes: len(cur), at: end, after: end}) {
				if c.runes > from {
					parts = append(parts, token{start: fromByte, end: c.at, norm: normal(cur[from:c.runes])})
				}
				from, fromByte = c.runes, c.after
			}
			if slices.ContainsFunc(parts, func(t token) bool { return !inAnyList(t.norm) }) {
				out = append(out, token{start: start, end: end, norm: normal(cur)})
			} else {
				out = append(out, parts...)
			}
		}
		cur, cuts, in = cur[:0], cuts[:0], false
	}
	tags := markup.FindAllStringIndex(text, -1)
	for i := 0; i < len(text); {
		if len(tags) > 0 && i >= tags[0][0] {
			if i < tags[0][1] {
				flush(i)
				i = tags[0][1]
			}
			tags = tags[1:]
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		if c, ok := confusables[r]; ok {
			r = c
		}
		switch {
		case unicode.Is(unicode.Cf, r):
			if in && !number {
				cuts = append(cuts, cut{runes: len(cur), at: i, after: i + size})
			}
		case unicode.IsLetter(r) || unicode.Is(unicode.Mn, r):
			if in && (number || unicode.IsUpper(r) && len(cur) > 0 && unicode.IsLower(cur[len(cur)-1])) {
				flush(i)
			}
			if !in {
				start, number, in = i, false, true
			}
			cur = append(cur, r)
		case unicode.IsDigit(r):
			if in && !number {
				flush(i)
			}
			if !in {
				start, number, in = i, true, true
			}
			cur = append(cur, r)
		default:
			flush(i)
		}
		i += size
	}
	flush(len(text))
	for i := range out {
		t := &out[i]
		if t.number {
			continue
		}
		if e := t.end; e < len(text) && strings.ContainsRune(".!?", rune(text[e])) &&
			(e+1 == len(text) || text[e+1] == ' ' || text[e+1] == '\n') {
			t.stop = true
		}
		next := i+1 < len(out) && out[i+1].number
		glued := i > 0 && out[i-1].number && out[i-1].end == t.start || next && t.end == out[i+1].start
		t.label = glued || next && labelWords[t.norm]
	}
	return out
}

// plain removes combining marks, so a word typed without its accents still matches.
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, s)
}

// minPrefix is the shortest prefix that stands for a word. Metal backups keep
// the first 4 letters, which identify each word of the English list and most others.
const minPrefix = 4

// index builds the lookups of a list: each word without its accents, and each
// prefix of minPrefix or more letters that only one word starts with.
func (l *wordlist) buildIndex() {
	l.plain, l.prefix = map[string]int{}, map[string]int{}
	put := func(m map[string]int, k string, i int) {
		if j, ok := m[k]; ok && j != i {
			i = -1
		}
		m[k] = i
	}
	for i, w := range l.words {
		p := []rune(plain(w))
		put(l.plain, string(p), i)
		for n := minPrefix; n < len(p); n++ {
			put(l.prefix, string(p[:n]), i)
		}
	}
}

// lookup returns the index of the word that w stands for: the word itself, the
// word without its accents, or, with prefixes, a unique prefix.
func (l *wordlist) lookup(w string, prefixes bool) (int, bool) {
	if i, ok := l.index[w]; ok {
		return i, true
	}
	p := plain(w)
	if i, ok := l.plain[p]; ok {
		return i, i >= 0
	}
	if i, ok := l.prefix[p]; ok && prefixes {
		return i, i >= 0
	}
	return 0, false
}

// inAnyList reports whether w is a word of a list, or a prefix of one.
func inAnyList(w string) bool {
	for _, l := range allLists {
		if _, ok := l.lookup(w, true); ok {
			return true
		}
	}
	return false
}

// connectors join the last words of a list in a sentence ("..., test and junk").
var connectors = map[string]bool{"and": true, "then": true, "y": true, "et": true, "e": true, "a": true}

type listed struct {
	token
	idx       int
	connector bool
}

func words(toks []token, l *wordlist, prefixes bool) []listed {
	var out []listed
	for _, t := range toks {
		if t.number {
			continue
		}
		i, ok := l.lookup(t.norm, prefixes)
		if !ok {
			i = -1
		}
		out = append(out, listed{token: t, idx: i, connector: !ok && (connectors[t.norm] || t.label)})
	}
	return out
}

func runs(ws []listed, strict bool) [][]listed {
	var out [][]listed
	var cur []listed
	end := func() {
		if len(cur) > 0 {
			out = append(out, cur)
			cur = nil
		}
	}
	for _, w := range ws {
		switch {
		case w.connector && !strict:
		case w.idx < 0:
			end()
		default:
			cur = append(cur, w)
			if strict && w.stop {
				end()
			}
		}
	}
	end()
	return out
}

func listKind(l *wordlist) SecretKind {
	if l == slip39 {
		return SLIP39Share
	}
	return SeedPhrase
}

// phrases finds runs of at least minRun words of one list.
func phrases(toks []token) []Finding {
	var fs []Finding
	for _, l := range allLists {
		for _, run := range runs(words(toks, l, true), false) {
			if len(run) < minRun {
				continue
			}
			f := Finding{Kind: listKind(l), Start: run[0].start, End: run[len(run)-1].end}
			if f.Kind == SeedPhrase {
				f.Certain = checksumWindow(run)
			}
			fs = append(fs, f)
		}
	}
	return mergeSame(fs)
}

// fragments finds what may be part of a phrase: a run of at least fragmentRun
// words of one list, or fragmentListed list words among any fragmentWindow words.
func fragments(toks []token) []Finding { return fragmentsWith(toks, fragmentRun, fragmentListed) }

func fragmentsWith(toks []token, fragmentRun, fragmentListed int) []Finding {
	var fs []Finding
	for _, l := range allLists {
		ws := words(toks, l, false)
		for _, run := range runs(ws, true) {
			if len(run) >= fragmentRun {
				fs = append(fs, Finding{Kind: PossiblePhrase, Start: run[0].start, End: run[len(run)-1].end})
			}
		}
		ws = slices.DeleteFunc(ws, func(w listed) bool { return w.idx < 0 && w.label })
		count := 0
		for i := range ws {
			if ws[i].idx >= 0 {
				count++
			}
			if i >= fragmentWindow && ws[i-fragmentWindow].idx >= 0 {
				count--
			}
			if i+1 < fragmentWindow || count < fragmentListed {
				continue
			}
			win := ws[i+1-fragmentWindow : i+1]
			first := slices.IndexFunc(win, func(w listed) bool { return w.idx >= 0 })
			last := len(win) - 1
			for win[last].idx < 0 {
				last--
			}
			fs = append(fs, Finding{Kind: PossiblePhrase, Start: win[first].start, End: win[last].end})
		}
	}
	return mergeSame(fs)
}

// checksumWindow reports whether some 12 to 24 consecutive words of a run carry
// a valid BIP-39 checksum.
func checksumWindow(run []listed) bool {
	for _, n := range []int{24, 21, 18, 15, 12} {
		for i := 0; i+n <= len(run); i++ {
			idx := make([]int, n)
			for j, w := range run[i : i+n] {
				idx[j] = w.idx
			}
			if bip39Checksum(idx) {
				return true
			}
		}
	}
	return false
}

// mergeSame joins overlapping findings of one kind.
func mergeSame(fs []Finding) []Finding {
	sort.SliceStable(fs, func(i, j int) bool { return fs[i].Start < fs[j].Start })
	var out []Finding
	for _, f := range fs {
		if n := len(out); n > 0 && out[n-1].Kind == f.Kind && f.Start < out[n-1].End {
			out[n-1].End = max(out[n-1].End, f.End)
			out[n-1].Certain = out[n-1].Certain || f.Certain
			continue
		}
		out = append(out, f)
	}
	return out
}

// Key words count in a wider window around a 64-hex value than transaction
// words, and win over them.
const (
	keyBefore, keyAfter = 160, 80
	txBefore, txAfter   = 48, 24
)

var txWords = map[string]bool{"tx": true, "txn": true, "txid": true, "txhash": true, "transaction": true, "hash": true}

var keyWords = map[string]bool{
	"pk": true, "sk": true, "priv": true, "privkey": true, "privatekey": true, "secretkey": true,
	"apikey": true, "key": true, "secret": true, "private": true,
}

func keyWord(toks []token, i int) bool {
	return keyWords[toks[i].norm] && (toks[i].norm != "key" || i == 0 || toks[i-1].norm != "public")
}

func near(text string, start, end, before, after int, match func(toks []token, i int) bool) bool {
	toks := tokenize(text[max(0, start-before):start] + " " + text[end:min(len(text), end+after)])
	for i, t := range toks {
		if !t.number && match(toks, i) {
			return true
		}
	}
	return false
}

func hexRunEndedCleanly(text string, end int) bool {
	if end >= len(text) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(text[end:])
	return !unicode.IsLetter(r) && !unicode.IsDigit(r)
}

// sixtyFourHex applies the 64-hex rule: derive the address and compare it with
// known addresses first (when known != nil), then key words, then explorer links
// and transaction words (strictly for clean, unbridged 64-hex runs; 63-hex keys
// and suffixed runs like /tx/0x<64-hex>z are never suppressed).
func sixtyFourHex(text string, known Known) []Finding {
	var fs []Finding
	// Uneven splits join too (such as 20/24/20 digits), as for addresses, so a key typed in
	// uneven pieces is still a key (TOB-32).
	for _, c := range joinHex(text, true, 63, 64) {
		if c.uneven && strings.Contains(text[c.start:c.end], "-") {
			continue // dashed pieces of no regular layout are IDs such as two UUIDs, not a key
		}
		d := c.digits
		if n := len(d); n != 63 && n != 64 || !plausible(d, c.prefixed) {
			continue
		}
		if len(d) == 63 {
			d = "0" + d
		}
		b, _ := hex.DecodeString(d)
		k, err := crypto.ToECDSA(b)
		if err != nil {
			continue // zero or above the curve order: no key, so a hash
		}
		isTxHashShape := len(c.digits) == 64 && c.runs == 1 && !c.bridged && hexRunEndedCleanly(text, c.end)
		switch {
		case known != nil && known(crypto.PubkeyToAddress(k.PublicKey)):
			fs = append(fs, Finding{Kind: PrivateKey, Start: c.start, End: c.end})
		case near(text, c.start, c.end, keyBefore, keyAfter, keyWord):
			fs = append(fs, Finding{Kind: PrivateKey, Start: c.start, End: c.end})
		case isTxHashShape && strings.HasSuffix(strings.ToLower(text[max(0, c.start-48):c.start]), "/tx/"):
		case isTxHashShape && near(text, c.start, c.end, txBefore, txAfter, func(toks []token, i int) bool { return txWords[toks[i].norm] }):
		default:
			fs = append(fs, Finding{Kind: UnclearHex, Start: c.start, End: c.end})
		}
	}
	return fs
}

var (
	base58Run   = regexp.MustCompile(`[1-9A-HJ-NP-Za-km-z]+`)
	privPrefix  = []string{"xprv", "tprv", "yprv", "zprv", "Yprv", "Zprv", "uprv", "vprv", "Uprv", "Vprv"}
	pubPrefix   = []string{"xpub", "tpub", "ypub", "zpub", "Ypub", "Zpub", "upub", "vpub", "Upub", "Vpub"}
	wifVersions = map[byte]bool{0x80: true, 0xef: true}
)

func hasPrefix(s string, ps []string) bool {
	for _, p := range ps {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func base58Kind(s string) (SecretKind, bool) {
	if len(s) < 50 || len(s) > 120 {
		return "", false
	}
	payload, ok := base58Check(s)
	switch {
	case !ok:
		return "", false
	case len(payload) == 78 && hasPrefix(s, privPrefix):
		return ExtendedPrivate, true
	case len(payload) == 78 && hasPrefix(s, pubPrefix):
		return ExtendedPublic, true
	case (len(payload) == 33 || len(payload) == 34 && payload[33] == 1) && wifVersions[payload[0]]:
		return WIF, true
	}
	return "", false
}

func lineBreak(sep string) bool {
	return len(sep) <= 8 && strings.TrimFunc(sep, func(r rune) bool { return unicode.IsSpace(r) || invisible(r) }) == "" &&
		(strings.Contains(sep, "\n") || strings.TrimFunc(sep, invisible) == "")
}

// base58Secrets finds extended keys and WIF keys, each confirmed by its
// base58check checksum, also when wrapped across lines.
func base58Secrets(text string) []Finding {
	var fs []Finding
	runs := base58Run.FindAllStringIndex(text, -1)
	for i := 0; i < len(runs); i++ {
		joined := text[runs[i][0]:runs[i][1]]
		for j := i; ; j++ {
			if kind, ok := base58Kind(joined); ok {
				fs = append(fs, Finding{Kind: kind, Start: runs[i][0], End: runs[j][1]})
				i = j
				break
			}
			if j+1 >= len(runs) || len(joined) >= 120 || !lineBreak(text[runs[j][1]:runs[j+1][0]]) {
				break
			}
			joined += text[runs[j+1][0]:runs[j+1][1]]
		}
	}
	return fs
}

// keystores finds JSON objects with "ciphertext" and "kdf", the shape of a
// keystore file. An object cut off at the end of the text runs to the end.
func keystores(text string) []Finding {
	var fs []Finding
	depth, start, inString, escaped := 0, 0, false, false
	check := func(end int) {
		obj := strings.ToLower(text[start:end])
		if strings.Contains(obj, `"ciphertext"`) && strings.Contains(obj, `"kdf"`) {
			fs = append(fs, Finding{Kind: Keystore, Start: start, End: end})
		}
	}
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case inString && escaped:
			escaped = false
		case inString && c == '\\':
			escaped = true
		case c == '"' && depth > 0:
			inString = !inString
		case inString:
		case c == '{':
			if depth == 0 {
				start = i
			}
			depth++
		case c == '}' && depth > 0:
			depth--
			if depth == 0 {
				check(i + 1)
			}
		}
	}
	if depth > 0 {
		check(len(text))
	}
	return fs
}

var (
	// Common provider and service token prefixes with distinct shapes.
	apiKeyPatterns = []*regexp.Regexp{
		regexp.MustCompile(`\bsk-or-(?:v1-)?[A-Za-z0-9_-]{16,}\b`),
		regexp.MustCompile(`\bsk-(?:proj-|ant-api\d*-|svcacct-|admin-|live-|test-)?[A-Za-z0-9_-]{20,}\b`),
		regexp.MustCompile(`\bgsk_[A-Za-z0-9_-]{20,}\b`),
		regexp.MustCompile(`\bhf_[A-Za-z0-9]{20,}\b`),
		regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b`),
		regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
		regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
		regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`),
		regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{16,}\b`),
		regexp.MustCompile(`\brk_(?:live|test)_[0-9A-Za-z]{16,}\b`),
	}
	bearerPattern       = regexp.MustCompile(`(?i)\bBearer\s+([A-Za-z0-9._~+/=-]{20,})`)
	urlBasicAuthPattern = regexp.MustCompile(`(?i)https?://[^\s/:@"'<>]+:[^\s/@"'<>]{6,}@`)
	keyedQueryPattern   = regexp.MustCompile(`(?i)[?&](api[_-]?key|apikey|access[_-]?token|auth[_-]?token|token|secret|key)=([^\s&#"'<>]{12,})`)
	keyedRPCPattern     = regexp.MustCompile(`(?i)https?://[^\s/"'<>]*(?:alchemy\.com/v2|infura\.io/v3|quiknode\.pro|ankr\.com/eth_[a-z]+|blastapi\.io)/([A-Za-z0-9_-]{16,})`)
	ethAddrQueryPattern = regexp.MustCompile(`^0[xX][0-9a-fA-F]{40}$`)
	queryPoolTokens     = map[string]bool{
		"ETH": true, "WETH": true, "USDC": true, "USDT": true, "DAI": true, "WBTC": true,
		"STETH": true, "WSTETH": true, "RETH": true, "LINK": true, "UNI": true, "AAVE": true,
		"ARB": true, "OP": true, "MATIC": true, "POL": true, "SOL": true, "BTC": true,
	}
	queryPoolTiers = map[string]bool{
		"100": true, "500": true, "3000": true, "10000": true, "V2": true, "V3": true, "V4": true,
	}
)

// isKnownPoolSlug reports whether s is a public DEX token pair or pool identifier such as
// "USDC-WETH-3000" or "weth-usdc-v3" (all uppercase or all lowercase known tickers, never
// mixed-case random credentials).
func isKnownPoolSlug(s string) bool {
	parts := strings.Split(s, "-")
	if len(parts) < 2 || len(parts) > 3 {
		return false
	}
	isUniformCase := func(p string) bool {
		return p == strings.ToUpper(p) || p == strings.ToLower(p)
	}
	if !isUniformCase(parts[0]) || !isUniformCase(parts[1]) {
		return false
	}
	a, b := strings.ToUpper(parts[0]), strings.ToUpper(parts[1])
	if a == b || !queryPoolTokens[a] || !queryPoolTokens[b] {
		return false
	}
	if len(parts) == 3 {
		return isUniformCase(parts[2]) && queryPoolTiers[strings.ToUpper(parts[2])]
	}
	return true
}

func apiKeySecrets(text string) []Finding {
	var fs []Finding
	for _, pat := range apiKeyPatterns {
		for _, m := range pat.FindAllStringIndex(text, -1) {
			if isPlaceholderToken(text[m[0]:m[1]]) {
				continue
			}
			fs = append(fs, Finding{Kind: APIKey, Start: m[0], End: m[1]})
		}
	}
	for _, m := range bearerPattern.FindAllStringSubmatchIndex(text, -1) {
		val := text[m[2]:m[3]]
		if !isPlaceholderToken(val) && (looksLikeSecretToken(val) || len(val) >= 24) {
			fs = append(fs, Finding{Kind: APIKey, Start: m[0], End: m[1]})
		}
	}
	for _, m := range urlBasicAuthPattern.FindAllStringIndex(text, -1) {
		fs = append(fs, Finding{Kind: APIKey, Start: m[0], End: m[1]})
	}
	for _, m := range keyedQueryPattern.FindAllStringSubmatchIndex(text, -1) {
		param := strings.ToLower(text[m[2]:m[3]])
		val := text[m[4]:m[5]]
		if isPlaceholderToken(val) || isCommonNonSecretValue(val) {
			continue
		}
		if param == "token" || param == "key" {
			if ethAddrQueryPattern.MatchString(val) || isShortHyphenSlug(val) || isKnownPoolSlug(val) {
				continue
			}
		}
		fs = append(fs, Finding{Kind: APIKey, Start: m[0], End: m[1]})
	}
	for _, m := range keyedRPCPattern.FindAllStringSubmatchIndex(text, -1) {
		val := text[m[2]:m[3]]
		if !isPlaceholderToken(val) && !isCommonNonSecretValue(val) {
			fs = append(fs, Finding{Kind: APIKey, Start: m[0], End: m[1]})
		}
	}
	return mergeSame(fs)
}

var (
	labeledSepPattern     = regexp.MustCompile(`(?im)\b(password|passwd|passphrase|private[ _-]?key|secret[ _-]?key|api[ _-]?key|apikey|access[ _-]?token|auth[ _-]?token|bearer[ _-]?token|refresh[ _-]?token|client[ _-]?secret|signing[ _-]?key)\s*([:=])\s*([^\r\n]+)`)
	labeledIsPattern      = regexp.MustCompile("(?i)\\b(?:my\\s+)?(?:password|passwd|passphrase|private[ _-]?key|secret[ _-]?key|api[ _-]?key|apikey|access[ _-]?token|auth[ _-]?token|bearer[ _-]?token|client[ _-]?secret)\\s+is\\s+[\"'`]?([^\\s\"'`,.;!?]{8,})[\"'`]?")
	unitWordPattern       = regexp.MustCompile(`(?i)^\d+-(?:bit|bits|byte|bytes|word|words|char|chars|digit|digits)$`)
	twoWordPascalPattern  = regexp.MustCompile(`^[A-Z][a-z]{2,}[A-Z][a-z]{2,}$`)
	knownTechIdentPattern = regexp.MustCompile(`(?i)^(?:secp256k1|ed25519|sr25519|x25519|bls12-381|bn254|p-?256|sha-?(?:1|256|384|512|3)|keccak-?256|aes-?(?:128|192|256)(?:-gcm|-cbc)?|chacha20(?:-poly1305)?|pbkdf2|scrypt|argon2(?:i|d|id)?|hmac-?sha256|ecdsa|eddsa|oauth2?(?:/pkce)?|pkce|openid|utf-?(?:8|16|32)|tls-?1\.[23]|http/?[123]|web3|0x-prefixed|(?:(?:bip|eip|erc|caip|slip|rip|rfc|iso)-?\d+(?:/(?:bip|eip|erc|caip|slip|rip)-?\d+)?))$`)
)

func isPasswordLabel(label string) bool {
	switch strings.ToLower(label) {
	case "password", "passwd", "passphrase":
		return true
	}
	return false
}

// looksLikeProseTail reports whether tail starts a natural-language clause (at least two
// plain alphabetic words) rather than a parenthetical annotation like "(do not share)".
func looksLikeProseTail(tail string) bool {
	fields := strings.Fields(tail)
	if len(fields) < 2 {
		return false
	}
	words := 0
	for _, f := range fields {
		clean := strings.Trim(f, ",.;:!?")
		if len(clean) == 0 {
			continue
		}
		allLetters := true
		for _, r := range clean {
			if !unicode.IsLetter(r) && r != '\'' && r != '-' {
				allLetters = false
				break
			}
		}
		if !allLetters {
			return false
		}
		words++
	}
	return words >= 2
}

func labeledSecrets(text string) []Finding {
	var fs []Finding
	for _, m := range labeledSepPattern.FindAllStringSubmatchIndex(text, -1) {
		label := text[m[2]:m[3]]
		op := text[m[4]:m[5]]
		valStart, valEnd := m[6], m[7]
		rawRest := text[valStart:valEnd]
		trimmedLeft := strings.TrimLeft(rawRest, " \t")
		leadOff := len(rawRest) - len(trimmedLeft)
		valStart += leadOff
		if len(trimmedLeft) == 0 {
			continue
		}

		// Quoted or backticked value on the same line.
		if q := trimmedLeft[0]; q == '"' || q == '\'' || q == '`' {
			if closeIdx := strings.IndexByte(trimmedLeft[1:], q); closeIdx > 0 {
				inner := strings.TrimSpace(trimmedLeft[1 : 1+closeIdx])
				if len(inner) >= 6 && !isPlaceholderToken(inner) && !isCommonNonSecretValue(inner) && !looksLikeProseSentence(inner) {
					fs = append(fs, Finding{Kind: LabeledSecret, Start: m[0], End: valStart + 1 + closeIdx + 1})
				}
				continue
			}
		}

		// Unquoted value: inspect the first whitespace-separated token.
		tokEndRel := strings.IndexAny(trimmedLeft, " \t\r\n")
		singleToken := false
		var after string
		if tokEndRel < 0 {
			tokEndRel = len(trimmedLeft)
			singleToken = true
		} else {
			after = strings.TrimSpace(trimmedLeft[tokEndRel:])
			singleToken = after == ""
		}
		tok := strings.TrimRight(trimmedLeft[:tokEndRel], ",;)]}.")
		if len(tok) < 6 || isPlaceholderToken(tok) {
			continue
		}
		tokEnd := valStart + len(tok)

		// In prose after a colon (not password/passphrase), allow a two-word PascalCase
		// proper noun starting a sentence ("API key: OpenRouter requires one.") and short
		// 2-3 segment lowercase hyphenated modifiers ("Private key: non-custodial-only.").
		proseColon := op == ":" && !isPasswordLabel(label)
		if proseColon && !singleToken && twoWordPascalPattern.MatchString(tok) && looksLikeProseTail(after) {
			continue
		}
		if proseColon && isShortHyphenSlug(tok) {
			continue
		}

		switch {
		case looksLikeSecretToken(tok):
			fs = append(fs, Finding{Kind: LabeledSecret, Start: m[0], End: tokEnd})
		case op == "=" && len(tok) >= 8 && !isCommonNonSecretValue(tok):
			fs = append(fs, Finding{Kind: LabeledSecret, Start: m[0], End: tokEnd})
		case singleToken && len(tok) >= 14 && !isCommonNonSecretValue(tok) && !knownTechIdentPattern.MatchString(tok):
			fs = append(fs, Finding{Kind: LabeledSecret, Start: m[0], End: tokEnd})
		}
	}

	for _, m := range labeledIsPattern.FindAllStringSubmatchIndex(text, -1) {
		tok := text[m[2]:m[3]]
		if !isPlaceholderToken(tok) && looksLikeSecretToken(tok) {
			fs = append(fs, Finding{Kind: LabeledSecret, Start: m[0], End: m[1]})
		}
	}
	return mergeSame(fs)
}

func isPlaceholderToken(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return true
	}
	low := strings.ToLower(trimmed)
	if strings.HasPrefix(low, "<") && strings.HasSuffix(low, ">") {
		return true
	}
	if strings.HasPrefix(low, "[") && strings.HasSuffix(low, "]") {
		return true
	}
	if strings.Contains(low, "redacted") || strings.Contains(low, "placeholder") ||
		strings.Contains(low, "your_key") || strings.Contains(low, "your-key") || strings.Contains(low, "your key") ||
		strings.Contains(low, "your_api_key") || strings.Contains(low, "your-api-key") || strings.Contains(low, "your api key") ||
		strings.Contains(low, "your_secret") || strings.Contains(low, "your-secret") || strings.Contains(low, "your secret") ||
		strings.Contains(low, "your_token") || strings.Contains(low, "your-token") || strings.Contains(low, "your token") ||
		strings.Contains(low, "your_password") || strings.Contains(low, "your-password") || strings.Contains(low, "your password") {
		return true
	}
	switch low {
	case "example", "example_key", "example-key", "example_token", "example-token",
		"example_secret", "example-secret", "example_password", "example-password",
		"changeme", "change-me", "change_me":
		return true
	}
	// Repeated single character such as "xxxxxxxx" or "........".
	first := low[0]
	allSame := true
	for i := 1; i < len(low); i++ {
		if low[i] != first {
			allSame = false
			break
		}
	}
	return allSame
}

func isCommonNonSecretValue(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "none", "null", "nil", "empty", "missing", "required", "optional", "unknown",
		"enabled", "disabled", "configured", "unconfigured", "unavailable", "available",
		"present", "absent", "true", "false", "valid", "invalid", "hidden", "masked", "stored":
		return true
	}
	return false
}

func looksLikeProseSentence(s string) bool {
	fields := strings.Fields(s)
	if len(fields) < 4 {
		return false
	}
	proseWords := 0
	for _, f := range fields {
		clean := strings.Trim(f, ",.;:!?()[]{}")
		if len(clean) == 0 {
			continue
		}
		allLetters := true
		for _, r := range clean {
			if !unicode.IsLetter(r) && r != '\'' && r != '-' {
				allLetters = false
				break
			}
		}
		if allLetters {
			proseWords++
		}
	}
	return proseWords*100 >= len(fields)*80
}

// isShortHyphenSlug reports whether s is a short (<= 22 chars, 2-3 segments) lowercase
// ASCII hyphenated modifier or URL slug (such as "wrapped-ether", "getting-started", or
// "non-custodial-only"). Longer or 4+ word hyphenated passphrases ("correct-horse-battery-staple")
// return false so Diceware passphrases remain blocked.
func isShortHyphenSlug(s string) bool {
	if len(s) > 22 || !strings.Contains(s, "-") {
		return false
	}
	parts := strings.Split(s, "-")
	if len(parts) < 2 || len(parts) > 3 {
		return false
	}
	for _, p := range parts {
		if len(p) < 2 {
			return false
		}
		for i := 0; i < len(p); i++ {
			if p[i] < 'a' || p[i] > 'z' {
				return false
			}
		}
	}
	return true
}

// looksLikeSecretToken reports whether s has token-like structure (digits +
// letters/symbols, mixed inner uppercase, or secret-style punctuation) rather
// than an ordinary English word, known technical identifier, or unit phrase like "256-bit".
func looksLikeSecretToken(s string) bool {
	if len(s) < 6 || isPlaceholderToken(s) || isCommonNonSecretValue(s) ||
		unitWordPattern.MatchString(s) || knownTechIdentPattern.MatchString(s) {
		return false
	}
	var hasLower, hasUpper, hasInnerUpper, hasDigit, hasStrongSym, hasHyphen bool
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
			hasLower = true
		case r >= 'A' && r <= 'Z':
			hasUpper = true
			if i > 0 {
				hasInnerUpper = true
			}
		case r >= '0' && r <= '9':
			hasDigit = true
		case r == '-':
			hasHyphen = true
		case strings.ContainsRune("_+/=!@#$%^&*~.:", r):
			hasStrongSym = true
		}
	}
	if hasDigit && (hasLower || hasUpper || hasStrongSym || hasHyphen) {
		return true
	}
	if hasLower && hasInnerUpper {
		return true
	}
	if hasStrongSym && (hasLower || hasUpper) && len(s) >= 8 {
		return true
	}
	if hasHyphen && (hasLower || hasUpper) && len(s) >= 16 {
		return true
	}
	return false
}

// findAddresses detects recognizable 20-byte (40-hex-digit) Ethereum address
// literals in text, including 0x-prefixed, wrapped/grouped, invisibly-bridged,
// and standalone unprefixed 40-hex addresses with clean boundaries.
func findAddresses(text string) []Finding {
	var fs []Finding
	for _, c := range joinHex(text, true, 40) {
		if len(c.digits) != 40 {
			continue
		}
		start, prefixed := c.start, c.prefixed
		if !prefixed {
			if pStart, ok := precedingInvisible0x(text, start); ok {
				start = pStart
				prefixed = true
			}
		}
		if !plausible(c.digits, prefixed) {
			continue
		}
		hasDigit := strings.ContainsAny(c.digits, "0123456789")
		hasHexLetter := strings.ContainsAny(c.digits, "abcdefABCDEF")

		if prefixed {
			if c.runs > 1 && !hasDigit {
				continue
			}
		} else {
			if c.uneven {
				continue
			}
			if !hasDigit || !hasHexLetter {
				continue
			}
			if hasAdjacentWordRune(text, start, c.end) {
				continue
			}
		}
		fs = append(fs, Finding{Kind: AddressLiteral, Start: start, End: c.end})
	}
	return mergeSame(fs)
}

// precedingInvisible0x reports whether text immediately before pos ends with
// "0x" or "0X" separated only by invisible combining/format runes.
func precedingInvisible0x(text string, pos int) (int, bool) {
	i := skipInvisibleBack(text, pos)
	if i == 0 {
		return 0, false
	}
	r, size := utf8.DecodeLastRuneInString(text[:i])
	if r != 'x' && r != 'X' {
		return 0, false
	}
	i = skipInvisibleBack(text, i-size)
	if i == 0 {
		return 0, false
	}
	r, size = utf8.DecodeLastRuneInString(text[:i])
	if r != '0' {
		return 0, false
	}
	return i - size, true
}

func skipInvisibleBack(text string, pos int) int {
	for pos > 0 {
		r, size := utf8.DecodeLastRuneInString(text[:pos])
		if !invisible(r) {
			break
		}
		pos -= size
	}
	return pos
}

func hasAdjacentWordRune(text string, start, end int) bool {
	if start > 0 {
		r, _ := utf8.DecodeLastRuneInString(text[:start])
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	if end < len(text) {
		r, _ := utf8.DecodeRuneInString(text[end:])
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}
