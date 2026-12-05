package screen

import (
	"cmp"
	"math/big"
	"regexp"
	"slices"
	"strings"

	"accesslayer/internal/privacy/secret"
	"accesslayer/internal/privacy/vault"
)

// Bank account numbers (IBAN) and payment card numbers are masked by these Go rules, as email
// addresses and phone numbers are (DA-137), so they never depend on the detector helper. Each
// must pass its checksum: mod 97 for an IBAN, Luhn for a card, so amounts, dates, order
// numbers and hashes stay as they are.

// ibanRe matches two letters, two check digits and 11 to 30 more letters or digits,
// case-insensitively, either run together or in groups of up to four separated by spaces or hyphens.
var ibanRe = regexp.MustCompile(`(?i)\b[A-Z]{2}[0-9]{2}(?:[A-Z0-9]{11,30}|(?:[ -][A-Z0-9]{1,4}){3,8})\b`)

// ibanLengths are the IBAN lengths of common countries; another country needs 15 to 34.
var ibanLengths = map[string]int{"AT": 20, "BE": 16, "CH": 21, "DE": 22, "DK": 18, "ES": 24, "FI": 18, "FR": 27, "GB": 22,
	"IE": 22, "IT": 27, "LU": 20, "NL": 18, "NO": 15, "PL": 28, "PT": 25, "SE": 24, "AE": 23, "SA": 24}

// FinancialDetections finds IBANs and card numbers in text, as account identifiers.
func FinancialDetections(text string) []Detection {
	var out []Detection
	var taken [][2]int
	for _, m := range ibanRe.FindAllStringIndex(text, -1) {
		// A grouped match may run into a following word ("... 00 USDC"): keep the
		// longest prefix of groups that is a valid IBAN.
		raw := text[m[0]:m[1]]
		sep := " "
		if strings.ContainsRune(raw, '-') && !strings.ContainsRune(raw, ' ') {
			sep = "-"
		}
		groups := strings.Split(raw, sep)
		for k := len(groups); k >= 1; k-- {
			cand := strings.Join(groups[:k], sep)
			clean := strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(cand))
			if validIBAN(clean) {
				end := m[0] + len(cand)
				out = append(out, Detection{Start: m[0], End: end, Kind: vault.KindAccountID, Confidence: 1})
				taken = append(taken, [2]int{m[0], end})
				break
			}
		}
	}
	for _, s := range secret.CardNumberSpans(text) {
		if !overlaps(s[0], s[1], taken) {
			out = append(out, Detection{Start: s[0], End: s[1], Kind: vault.KindAccountID, Confidence: 1})
		}
	}
	return out
}

func validIBAN(s string) bool {
	if len(s) < 15 || len(s) > 34 {
		return false
	}
	if n, ok := ibanLengths[s[:2]]; ok && len(s) != n {
		return false
	}
	var num strings.Builder
	for _, r := range s[4:] + s[:4] {
		switch {
		case r >= '0' && r <= '9':
			num.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			num.WriteString(big.NewInt(int64(r - 'A' + 10)).String())
		default:
			return false
		}
	}
	n, ok := new(big.Int).SetString(num.String(), 10)
	return ok && new(big.Int).Mod(n, big.NewInt(97)).Int64() == 1
}

// GoPrivateDetections are the detections the Go rules make on their own: IBANs and card
// numbers, then the email addresses and phone numbers that do not overlap them, in order.
func GoPrivateDetections(text string) []Detection {
	out := FinancialDetections(text)
	var taken [][2]int
	for _, d := range out {
		taken = append(taken, [2]int{d.Start, d.End})
	}
	for _, d := range ContactPointDetections(text) {
		if !overlaps(d.Start, d.End, taken) {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(x, y Detection) int { return cmp.Compare(x.Start, y.Start) })
	return out
}
