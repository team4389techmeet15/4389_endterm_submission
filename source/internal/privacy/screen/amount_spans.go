package screen

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// TypedAmount locates the digits of one amount the user typed. Start and End are byte
// offsets of the digits only. Asset is the registry symbol typed directly after the digits,
// as in "5 ETH" or "5 $ETH", and Fiat is the fiat tag of a sign that directly touches the
// digits as a prefix, as in "$5" (signTag). Either may be "": "$5 of ETH" has no Asset,
// because only the syntax of the digits and their neighbours sets a binding (spec 7.2 rule 2).
type TypedAmount struct {
	Start, End int
	Asset      string
	Fiat       string
	// Pasted marks digits that came only from pasted text (DA-135).
	Pasted bool
}

// fiatCodes maps each currency sign the scanner knows to its ISO 4217 code. The yen sign also
// writes the yuan; it maps to JPY.
var fiatCodes = map[rune]string{'$': "USD", '\u20ac': "EUR", '\u00a3': "GBP", '\u20b9': "INR", '\u00a5': "JPY"}

// signTag is the fiat tag of the currency sign that ends just before start, or "". Letters
// directly before the sign name another currency that writes it: "US$" is USD, and any other
// prefix, as in "C$" or "HK$", is kept as typed, a tag that converts to no currency code, so
// it never passes as a pegged asset and never matches a unit.
func signTag(text string, start int) string {
	sign, size := utf8.DecodeLastRuneInString(text[:start])
	code, ok := fiatCodes[sign]
	if !ok {
		return ""
	}
	end := start - size
	from := end
	for from > 0 {
		r, n := utf8.DecodeLastRuneInString(text[:from])
		if !unicode.IsLetter(r) {
			break
		}
		from -= n
	}
	switch prefix := strings.ToUpper(text[from:end]); {
	case prefix == "":
		return code
	case prefix == "US" && sign == '$':
		return "USD"
	default:
		return prefix + string(sign)
	}
}

type amtTokKind uint8

const (
	amtWord amtTokKind = iota + 1
	amtNumber
	amtHandle
	amtFiat
	amtBreak
	amtPunct
)

type amtTok struct {
	kind   amtTokKind
	text   string
	low    string
	start  int
	end    int
	numEnd int  // for glued "<digits><word>" tokens, byte offset where digits end
	ticker bool // true when preceded by a currency sign touching letters ("$ETH")
	glued  bool
}

// amtAmbiguousAssets are asset symbols that are also ordinary English nouns. They match
// only when typed in their canonical uppercase form ("5 LINK") or with an explicit ticker
// sign ("5 $link"), so phrases like "1 link" are not masked as token amounts.
var amtAmbiguousAssets = map[string]bool{
	"link": true,
}

func matchAssetSymbol(assetMap map[string]string, raw string, ticker bool) (string, bool) {
	low := strings.ToLower(raw)
	sym, ok := assetMap[low]
	if !ok {
		return "", false
	}
	if amtAmbiguousAssets[low] && !ticker && raw != sym {
		return "", false
	}
	return sym, true
}

var (
	amtIdentifierWords = map[string]bool{
		"invoice": true, "order": true, "id": true, "ref": true, "reference": true,
		"ticket": true, "receipt": true, "case": true, "account": true, "acct": true,
		"number": true, "num": true, "no": true, "tx": true, "block": true, "nonce": true,
		"port": true, "chain": true, "code": true, "pin": true, "zip": true, "ext": true,
		"apt": true, "suite": true, "unit": true, "room": true, "floor": true, "page": true,
		"line": true, "step": true, "item": true, "part": true, "version": true, "v": true,
	}
	amtScaleWords = map[string]bool{
		"hundred": true, "thousand": true, "million": true, "billion": true, "dozen": true,
	}
	amtFiatWordCodes = map[string]string{
		"usd": "USD", "dollar": "USD", "dollars": "USD", "buck": "USD", "bucks": "USD",
		"eur": "EUR", "euro": "EUR", "euros": "EUR",
		"gbp": "GBP", "pound": "GBP", "pounds": "GBP",
		"inr": "INR", "rs": "INR", "rupee": "INR", "rupees": "INR",
		"jpy": "JPY", "yen": "JPY",
		"cad": "CAD", "aud": "AUD",
	}
	amtLinkWords = map[string]bool{
		"of": true, "worth": true, "in": true,
	}
)

// TypedAmounts returns, in text order, every typed digit run that binds to an asset symbol
// in assets (either directly as "<digits> <asset>" or via fiat as "$<digits> of <asset>"),
// and every digit run that a currency sign touches ("$50"). A sign that touches letters is a
// ticker, so "50 $ETH" binds to ETH. It skips handles, identifiers ("invoice 125"),
// percentages ("50%"), scaled numbers ("5 thousand USDC"), number words ("five USDC"), and
// numbers glued to letters ("5k"). The word lists only find the digits to hide; the bindings
// of each result come from its syntax alone.
func TypedAmounts(text string, assets []string) []TypedAmount {
	if len(assets) == 0 || text == "" {
		return nil
	}
	assetMap := make(map[string]string, len(assets)+1)
	for _, sym := range assets {
		s := strings.TrimSpace(sym)
		if s == "" {
			continue
		}
		low := strings.ToLower(s)
		if _, exists := assetMap[low]; !exists {
			assetMap[low] = s
		}
		if low == "eth" {
			if _, exists := assetMap["ether"]; !exists {
				assetMap["ether"] = s
			}
		}
	}
	if len(assetMap) == 0 {
		return nil
	}

	toks := lexAmountTokens(text)
	var out []TypedAmount
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if t.kind == amtWord && t.numEnd > t.start {
			if amtCleanBefore(text, t.start) && amtCleanAfter(text, t.end) && !isAmtIdentifier(toks, i) {
				if sym, ok := matchAssetSymbol(assetMap, text[t.numEnd:t.end], false); ok {
					var code string
					if i > 0 && toks[i-1].kind == amtFiat {
						code = signTag(text, t.start)
					}
					out = append(out, TypedAmount{Start: t.start, End: t.numEnd, Asset: sym, Fiat: code})
				}
			}
			continue
		}
		if t.kind != amtNumber || t.glued {
			continue
		}
		if isAmtIdentifier(toks, i) {
			continue
		}

		fiat := i > 0 && toks[i-1].kind == amtFiat
		var code string
		if fiat {
			code = signTag(text, t.start)
		}
		j := i + 1

		// Skip scaled numbers like "5 thousand USDC".
		if j < len(toks) && toks[j].kind == amtWord && amtScaleWords[toks[j].low] {
			continue
		}
		// Skip percentages like "50%" or "50 percent".
		if j < len(toks) && (toks[j].text == "%" || (toks[j].kind == amtWord && toks[j].low == "percent")) {
			continue
		}
		// Optional currency sign directly after digits, like "5$ worth ETH".
		if !fiat && j < len(toks) && toks[j].kind == amtFiat && toks[j].start == t.end {
			fiat, code = true, signTag(text, toks[j].end)
			j++
		}
		// Optional trailing fiat code or noun directly after digits, like "50 USD of ETH" or "50 dollars of ETH".
		if j < len(toks) && toks[j].kind == amtWord {
			if wordCode, isFiatWord := amtFiatWordCodes[toks[j].low]; isFiatWord {
				fiat = true
				if code == "" {
					code = wordCode
				}
				j++
			}
		}
		// After a fiat prefix or suffix, allow up to 2 linking words ("of", "worth", "in").
		if fiat {
			for k := 0; k < 2 && j < len(toks) && toks[j].kind == amtWord && amtLinkWords[toks[j].low]; k++ {
				j++
			}
		}
		sym, ok := "", false
		if j < len(toks) && toks[j].kind == amtWord && !toks[j].glued {
			sym, ok = matchAssetSymbol(assetMap, toks[j].text, toks[j].ticker)
		}
		switch {
		case ok:
			a := TypedAmount{Start: t.start, End: t.end, Fiat: code}
			if j == i+1 {
				a.Asset = sym
			}
			out = append(out, a)
			i = j
		case code != "":
			out = append(out, TypedAmount{Start: t.start, End: t.end, Fiat: code})
		}
	}
	return out
}

func isAmtIdentifier(toks []amtTok, i int) bool {
	t := toks[i]
	digits := t.text
	if t.numEnd > t.start {
		digits = t.text[:t.numEnd-t.start]
	}
	if len(digits) > 1 && digits[0] == '0' && !strings.Contains(digits, ".") {
		return true
	}
	if i == 0 {
		return false
	}
	prev := toks[i-1]
	if prev.text == "#" || (prev.kind == amtWord && amtIdentifierWords[prev.low]) {
		return true
	}
	return i >= 2 &&
		prev.kind == amtWord && (prev.low == "number" || prev.low == "num" || prev.low == "no") &&
		toks[i-2].kind == amtWord && amtIdentifierWords[toks[i-2].low]
}

func isAmtFiatRune(r rune) bool {
	switch r {
	case '$', '\u20ac', '\u00a3', '\u20b9', '\u00a5':
		return true
	}
	return false
}

func isAmtQuoteRune(r rune) bool {
	switch r {
	case '"', '\'', '`', '\u201c', '\u201d', '\u201e', '\u2018', '\u2019', '\u00ab', '\u00bb':
		return true
	}
	return false
}

func isAmtAlnum(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

func isAmtASCIIDigit(r rune) bool { return r >= '0' && r <= '9' }

func amtRuneAt(s string, i int) rune {
	if i < 0 || i >= len(s) {
		return 0
	}
	r, _ := utf8.DecodeRuneInString(s[i:])
	return r
}

func amtRuneBefore(s string, i int) rune {
	if i <= 0 {
		return 0
	}
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	return r
}

func amtCleanBefore(s string, i int) bool {
	r := amtRuneBefore(s, i)
	return r == 0 || unicode.IsSpace(r) || r == '(' || isAmtQuoteRune(r) || isAmtFiatRune(r)
}

func amtCleanAfter(s string, i int) bool {
	r := amtRuneAt(s, i)
	switch {
	case isAmtQuoteRune(r):
		return !isAmtAlnum(amtRuneAt(s, i+utf8.RuneLen(r)))
	case r == 0 || unicode.IsSpace(r) || strings.ContainsRune("),;:!?", r):
		return true
	case r == '.':
		n := amtRuneAt(s, i+1)
		return n == 0 || unicode.IsSpace(n) || isAmtQuoteRune(n) || n == ')'
	}
	return false
}

func amtHandleLen(s string, i int) int {
	if i+2 >= len(s) || s[i] != '[' || s[i+1] < 'A' || s[i+1] > 'Z' {
		return 0
	}
	for j := i + 2; j < len(s) && j-i < 48; j++ {
		c := s[j]
		switch {
		case c == ']':
			return j - i + 1
		case (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_':
		default:
			return 0
		}
	}
	return 0
}

func lexAmountTokens(s string) []amtTok {
	var toks []amtTok
	i := 0
	for i < len(s) {
		r, w := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '\n' || r == '\r' || r == '\u2028' || r == '\u2029':
			toks = append(toks, amtTok{kind: amtBreak, text: s[i : i+w], start: i, end: i + w})
			i += w
		case unicode.IsSpace(r):
			i += w
		case r == '[' && amtHandleLen(s, i) > 0:
			n := amtHandleLen(s, i)
			toks = append(toks, amtTok{kind: amtHandle, text: s[i : i+n], low: s[i : i+n], start: i, end: i + n})
			i += n
		case isAmtASCIIDigit(r) || (r == '.' && isAmtASCIIDigit(amtRuneAt(s, i+1)) && !isAmtAlnum(amtRuneBefore(s, i))):
			j := i
			if r == '.' {
				j++
			}
			for j < len(s) {
				nr := amtRuneAt(s, j)
				if isAmtASCIIDigit(nr) {
					j++
					continue
				}
				if r != '.' && (nr == '.' || nr == ',') && isAmtASCIIDigit(amtRuneAt(s, j+1)) {
					j++
					continue
				}
				break
			}
			if nr := amtRuneAt(s, j); unicode.IsLetter(nr) || nr == '_' {
				// Glued alphanumeric like "5k" or "100USDC": record numEnd so TypedAmounts can
				// recognize known asset suffixes while still ignoring suffixes like "5k"/"10am".
				k := lexAmtWordEnd(s, j)
				raw := s[i:k]
				toks = append(toks, amtTok{kind: amtWord, text: raw, low: strings.ToLower(raw), start: i, end: k, numEnd: j, glued: true})
				i = k
				continue
			}
			// A currency sign may follow the number ("5$ worth ETH").
			glued := !amtCleanBefore(s, i) || !(amtCleanAfter(s, j) || amtRuneAt(s, j) == '%' || isAmtFiatRune(amtRuneAt(s, j)))
			toks = append(toks, amtTok{kind: amtNumber, text: s[i:j], low: s[i:j], start: i, end: j, glued: glued})
			i = j
		case unicode.IsLetter(r):
			j := lexAmtWordEnd(s, i)
			raw := s[i:j]
			toks = append(toks, amtTok{
				kind:  amtWord,
				text:  raw,
				low:   strings.ToLower(strings.ReplaceAll(raw, "\u2019", "'")),
				start: i,
				end:   j,
				glued: !amtCleanAfter(s, j),
			})
			i = j
		case isAmtFiatRune(r) && unicode.IsLetter(amtRuneAt(s, i+w)):
			// A sign that touches letters is a ticker, as in "$ETH": the word is the symbol.
			j := lexAmtWordEnd(s, i+w)
			raw := s[i+w : j]
			toks = append(toks, amtTok{kind: amtWord, text: raw, low: strings.ToLower(raw), start: i, end: j, ticker: true, glued: !amtCleanAfter(s, j)})
			i = j
		case isAmtFiatRune(r):
			toks = append(toks, amtTok{kind: amtFiat, text: s[i : i+w], low: s[i : i+w], start: i, end: i + w})
			i += w
		default:
			toks = append(toks, amtTok{kind: amtPunct, text: s[i : i+w], low: s[i : i+w], start: i, end: i + w})
			i += w
		}
	}
	return toks
}

func lexAmtWordEnd(s string, i int) int {
	j := i
	for j < len(s) {
		r, w := utf8.DecodeRuneInString(s[j:])
		if isAmtAlnum(r) || r == '_' {
			j += w
			continue
		}
		if (r == '\'' || r == '\u2019' || r == '-') && isAmtAlnum(amtRuneBefore(s, j)) && isAmtAlnum(amtRuneAt(s, j+w)) {
			j += w
			continue
		}
		break
	}
	return j
}
