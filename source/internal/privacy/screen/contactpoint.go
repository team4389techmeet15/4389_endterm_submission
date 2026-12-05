package screen

import (
	"cmp"
	"regexp"
	"slices"
	"strings"

	"accesslayer/internal/privacy/vault"
)

// Email addresses and phone numbers are masked by these Go rules as well as by the detector
// helper, so a contact point never depends on the helper being installed or on its recall.
var (
	// emailRe matches local@domain.tld. A scanned page can break the address at the @, so one
	// line break (with spaces) may stand on either side of it; spaces alone may not, so
	// "5 USDC @ alice.eth" is not an address.
	emailRe = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9._%+-]*(?:[ \t]*\r?\n[ \t]*)?@(?:[ \t]*\r?\n[ \t]*)?[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)*\.[A-Za-z]{2,24}`)
	// intlPhoneRe matches a number written with a leading +, (+CC), or 00CC and 8 to 15 digits in groups.
	intlPhoneRe = regexp.MustCompile(`(?:\(\+[0-9]{1,3}\)[ .-]?|\+[0-9]|00[1-9][0-9]?[ .-])(?:[ .-]?\(?[0-9]+\)?)+`)
	// localPhoneRe matches ten-digit local shapes: US (415) 555-0100, 415-555-0100,
	// 415.555.0100, and Indian 5-5 mobile shapes (98765-43210, 98765 43210, 098765-43210).
	// Three groups split by spaces alone are too often a list of numbers.
	localPhoneRe = regexp.MustCompile(`(?:\([0-9]{3}\) ?|[0-9]{3}[.-])[0-9]{3}[.-][0-9]{4}|0?[6-9][0-9]{4}[ -][0-9]{5}`)
	// unitAfterRe matches a currency or token after a number, which makes the number an
	// amount, as in "+1 234 567.89 EUR", "+12 345 678 USDC", "+10000000 wei" or "+120 €".
	// Codes and symbols count only in capitals, so "Call +1 415 555 0100 link" stays a phone.
	unitAfterRe = regexp.MustCompile(`^[ \t\r\n]*(?:(?:USD|EUR|GBP|INR|JPY|CAD|AUD|ETH|WETH|STETH|WSTETH|RETH|USDC|USDT|DAI|WBTC|BTC|LINK)\b|(?i:g?wei)\b|[€£¥₹$])`)
	// centsEndRe matches a number that ends in a decimal point and two digits: a price.
	centsEndRe = regexp.MustCompile(`\.[0-9]{2}$`)
)

// ContactPointDetections finds email addresses and phone numbers in text. An address whose
// domain ends in .eth is an ENS name, not an email. A phone match must not touch another digit,
// a decimal point or a letter, so amounts, dates and reference codes stay as they are.
func ContactPointDetections(text string) []Detection {
	var out []Detection
	var taken [][2]int
	for _, m := range emailRe.FindAllStringIndex(text, -1) {
		if strings.HasSuffix(strings.ToLower(text[m[0]:m[1]]), ".eth") || !contactBoundary(text, m[0], m[1]) {
			continue
		}
		out = append(out, Detection{Start: m[0], End: m[1], Kind: vault.KindEmail, Confidence: 1})
		taken = append(taken, [2]int{m[0], m[1]})
	}
	for _, re := range []*regexp.Regexp{intlPhoneRe, localPhoneRe} {
		for _, m := range re.FindAllStringIndex(text, -1) {
			a, b := m[0], m[1]
			// A trailing separator or bracket is not part of the number.
			for b > a && strings.ContainsRune(" .-(", rune(text[b-1])) {
				b--
			}
			digits := 0
			for _, r := range text[a:b] {
				if r >= '0' && r <= '9' {
					digits++
				}
			}
			if digits < 8 || digits > 15 || (re == localPhoneRe && (digits != 10 && !(digits == 11 && text[a] == '0'))) ||
				overlaps(a, b, taken) || !phoneBoundary(text, a, b) || unitAfterRe.MatchString(text[b:]) ||
				(re == intlPhoneRe && centsEndRe.MatchString(text[a:b])) {
				continue
			}
			out = append(out, Detection{Start: a, End: b, Kind: vault.KindPhone, Confidence: 1})
			taken = append(taken, [2]int{a, b})
		}
	}
	slices.SortFunc(out, func(x, y Detection) int { return cmp.Compare(x.Start, y.Start) })
	return out
}

// contactBoundary reports whether text[a:b] is not glued to a word or handle on either side.
func contactBoundary(text string, a, b int) bool {
	glued := func(c byte) bool {
		return c == '_' || c == '[' || c == ']' || c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
	}
	return (a == 0 || !glued(text[a-1])) && (b == len(text) || !glued(text[b]))
}

// phoneBoundary reports whether text[a:b] stands alone: no digit, letter, decimal point,
// comma or handle bracket right before or after it.
func phoneBoundary(text string, a, b int) bool {
	glued := func(c byte) bool {
		return c == '.' || c == ',' || c == '_' || c == '[' || c == ']' || c == '$' ||
			c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
	}
	if a > 0 && glued(text[a-1]) {
		return false
	}
	// A sentence may end right after the number: "Call +1 415 555 0100."
	if b < len(text) && glued(text[b]) && !(text[b] == '.' || text[b] == ',') {
		return false
	}
	if b+1 < len(text) && (text[b] == '.' || text[b] == ',') && text[b+1] >= '0' && text[b+1] <= '9' {
		return false
	}
	return true
}
