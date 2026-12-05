package secret

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	cardDigits      = regexp.MustCompile(`\b[0-9](?:[ -]?[0-9]){12,18}\b`)
	labeledCardCode = regexp.MustCompile(`(?i)\b(?:cvv|cvc|card pin|card security code)\b\s*(?:(?:is|equals)\s+|[:=]\s*)?[0-9]{3,6}\b`)
	// amountUnitAfter is a unit right after a number: the number is an amount.
	amountUnitAfter   = regexp.MustCompile(`^[ \t]*(?:(?i:g?wei)\b|[A-Z][A-Z0-9]{1,9}\b)`)
	labeledCardNumber = regexp.MustCompile(`(?i)\bcard number\b\s*(?:(?:is|equals)\s+|[:=]\s*)?[0-9](?:[ -]?[0-9]){11,18}\b`)
)

// normalizeForCardSpans strips invisible format/combining characters (Cf/Mn such as U+200B,
// U+FEFF, U+2060), folds full-width and mathematical digits/letters to ASCII, and maps
// Unicode horizontal spaces and dashes to ASCII space/hyphen. It returns normalized text
// plus start/end byte maps so any normalized span [ns, ne) maps cleanly to exact raw byte
// boundaries [rawStarts[ns], rawEnds[ne-1]).
func normalizeForCardSpans(text string) (string, []int, []int) {
	var b strings.Builder
	b.Grow(len(text))
	rawStarts := make([]int, 0, len(text))
	rawEnds := make([]int, 0, len(text))
	for pos, r := range text {
		rLen := utf8.RuneLen(r)
		if r == utf8.RuneError {
			_, rLen = utf8.DecodeRuneInString(text[pos:])
		}
		if invisible(r) {
			continue
		}
		mapped, _ := foldRune(r)
		switch {
		case mapped != '\n' && mapped != '\r' && unicode.IsSpace(mapped):
			mapped = ' '
		case unicode.Is(unicode.Pd, mapped) || mapped == '\u2212':
			mapped = '-'
		}
		var buf [utf8.UTFMax]byte
		n := utf8.EncodeRune(buf[:], mapped)
		b.Write(buf[:n])
		for k := 0; k < n; k++ {
			rawStarts = append(rawStarts, pos)
			rawEnds = append(rawEnds, pos+rLen)
		}
	}
	return b.String(), rawStarts, rawEnds
}

// ContainsCardCredential reports whether text holds a recognizable payment-card credential: a
// labeled CVV, PIN, security code or card number, or a card number that passes the Luhn
// check. Invisible format/combining characters and full-width/math digits are normalized
// before matching so zero-width or Unicode obfuscation cannot bypass detection.
func ContainsCardCredential(text string) bool {
	norm, _, _ := normalizeForCardSpans(text)
	if labeledCardCode.MatchString(norm) || labeledCardNumber.MatchString(norm) {
		return true
	}
	return len(cardNumberSpansInNorm(norm)) > 0
}

// CardNumberSpans returns the byte spans of the card numbers in text, by the rule
// ContainsCardCredential applies to a number: a Luhn-valid run of 13 to 19 digits written in
// groups, or a plain run that also has a card network's prefix and length. A plain run
// followed by wei, gwei or a token symbol in capitals is an amount, not a card.
func CardNumberSpans(text string) [][2]int {
	norm, rawStarts, rawEnds := normalizeForCardSpans(text)
	normSpans := cardNumberSpansInNorm(norm)
	if len(normSpans) == 0 {
		return nil
	}
	out := make([][2]int, 0, len(normSpans))
	for _, s := range normSpans {
		if s[0] < 0 || s[1] <= s[0] || s[1] > len(rawEnds) {
			continue
		}
		out = append(out, [2]int{rawStarts[s[0]], rawEnds[s[1]-1]})
	}
	return out
}

// CardCredentialSpans returns raw byte spans for all payment-card credentials in text
// (labeled CVV/PIN/security code, labeled card numbers, and Luhn-valid card numbers).
func CardCredentialSpans(text string) [][2]int {
	norm, rawStarts, rawEnds := normalizeForCardSpans(text)
	var normSpans [][2]int
	for _, m := range labeledCardCode.FindAllStringIndex(norm, -1) {
		normSpans = append(normSpans, [2]int{m[0], m[1]})
	}
	for _, m := range labeledCardNumber.FindAllStringIndex(norm, -1) {
		normSpans = append(normSpans, [2]int{m[0], m[1]})
	}
	normSpans = append(normSpans, cardNumberSpansInNorm(norm)...)
	if len(normSpans) == 0 {
		return nil
	}
	out := make([][2]int, 0, len(normSpans))
	for _, s := range normSpans {
		if s[0] < 0 || s[1] <= s[0] || s[1] > len(rawEnds) {
			continue
		}
		out = append(out, [2]int{rawStarts[s[0]], rawEnds[s[1]-1]})
	}
	return out
}

func cardNumberSpansInNorm(norm string) [][2]int {
	var out [][2]int
	for _, m := range cardDigits.FindAllStringIndex(norm, -1) {
		candidate := norm[m[0]:m[1]]
		digits := strings.NewReplacer(" ", "", "-", "").Replace(candidate)
		grouped := len(digits) != len(candidate)
		if !grouped && amountUnitAfter.MatchString(norm[m[1]:]) {
			continue
		}
		if luhn(digits) && (grouped || cardNetworkNumber(digits)) {
			out = append(out, [2]int{m[0], m[1]})
		}
	}
	return out
}

func luhn(digits string) bool {
	sum := 0
	for i := len(digits) - 1; i >= 0; i-- {
		n := int(digits[i] - '0')
		if (len(digits)-1-i)%2 == 1 {
			n *= 2
			if n > 9 {
				n -= 9
			}
		}
		sum += n
	}
	return sum != 0 && sum%10 == 0
}

// cardNetworkNumber reports whether digits start with the prefix of a major card network and
// have one of that network's lengths: Visa, Mastercard, American Express, Discover, JCB,
// Diners Club and UnionPay.
func cardNetworkNumber(digits string) bool {
	prefix := func(n int) int {
		v, _ := strconv.Atoi(digits[:n])
		return v
	}
	l := len(digits)
	switch {
	case digits[0] == '4':
		return l == 13 || l == 16 || l == 19
	case prefix(2) >= 51 && prefix(2) <= 55, prefix(4) >= 2221 && prefix(4) <= 2720:
		return l == 16
	case prefix(2) == 34, prefix(2) == 37:
		return l == 15
	case prefix(4) == 6011, prefix(2) == 65, prefix(3) >= 644 && prefix(3) <= 649:
		return l >= 16 && l <= 19
	case prefix(4) >= 3528 && prefix(4) <= 3589:
		return l >= 16 && l <= 19
	case prefix(3) >= 300 && prefix(3) <= 305, prefix(2) == 36, prefix(2) == 38, prefix(2) == 39:
		return l >= 14 && l <= 19
	case prefix(2) == 62:
		return l >= 16 && l <= 19
	}
	return false
}
