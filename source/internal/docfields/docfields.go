// Package docfields finds blockchain values in the lines of one reading of any document,
// such as a report, a strategy, an invoice or a screenshot, and resolves each value only
// when independent readings settle it. It never corrects a value.
//
// A value is found by its shape alone, wherever it stands. No label, layout or document
// type is assumed:
//   - an address is exactly 40 hex digits and a transaction hash exactly 64, with or
//     without a 0x in front; nothing else is checked;
//   - an ENS name is lower-case ASCII labels ending in .eth;
//   - a token amount is a number right before or after a symbol of the token list it is
//     given, or after a currency sign;
//   - a chain ID is a decimal after "chain id" or "chainId";
//   - a date is an ISO date that exists on the calendar.
//
// Anything else, such as names, notes and prose, is not a value here.
package docfields

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Kind is the type of a value.
type Kind string

const (
	KindAddress Kind = "address"
	KindTxHash  Kind = "tx_hash"
	KindENS     Kind = "ens"
	KindAmount  Kind = "token_amount"
	KindChainID Kind = "chain_id"
	KindDate    Kind = "date"
)

// Line is one line of a reading, with its box in points from the top-left corner.
type Line struct {
	Text                string
	X, Y, Width, Height float64
}

// Field is one value found in one reading.
type Field struct {
	Kind Kind
	// Value is the canonical form: a lower-case 0x address or hash, a lower-case name, an amount
	// without grouping commas and with its sign, a chain ID in decimal, an ISO date. It is
	// "" when the field is invalid.
	Value string
	// Raw is the text as read.
	Raw string
	// Token is the symbol or currency sign of a token amount.
	Token string
	// Problem says why a field is invalid, or is "".
	Problem string
	// Line indexes the line the field was found in.
	Line int
}

// Valid reports a field that fits its format.
func (f Field) Valid() bool { return f.Problem == "" }

var (
	// A token that may mean an address or a hash: an optional 0x and a long run of letters,
	// digits and the symbols OCR puts in their place (£ for f, l for 1). Such a token that
	// is not all hex digits, or has the wrong length, comes out invalid, never unseen.
	hexLikeRe = regexp.MustCompile(`^(?:0[xX])?[0-9A-Za-z£€¥§]{36,68}$`)
	hexRe     = regexp.MustCompile(`^[0-9a-fA-F]+$`)
	ensRe     = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+eth$`)
	isoDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	chainIDRe = regexp.MustCompile(`(?i)\bchain[\s_-]?id\s*[:=]?\s*(\d{1,12})\b`)
	numberRe  = regexp.MustCompile(`^(-?)([0-9]{1,3}(?:,[0-9]{3})+(?:\.[0-9]+)?|[0-9]+(?:\.[0-9]+)?)(-?)$`)
)

// currencySigns may stand right before an amount: "$350.50".
var currencySigns = []string{"$", "€", "£", "¥", "₹", "Ξ"}

// Extract finds the values of one reading. tokens are the symbols a token amount may name,
// such as the registry symbols of the supported chains.
func Extract(lines []Line, tokens []string) []Field {
	var out []Field
	for i, l := range lines {
		words := strings.Fields(l.Text)
		for j, raw := range words {
			w := strings.Trim(raw, "()[]{}<>,;:.\"'")
			if w == "" {
				continue
			}
			switch {
			case hexLikeRe.MatchString(w) && strings.ContainsAny(w, "0123456789"):
				out = append(out, hexField(w, i))
				continue
			case strings.HasSuffix(strings.ToLower(w), ".eth") && len(w) > 4:
				f := Field{Kind: KindENS, Raw: w, Line: i}
				if ensRe.MatchString(w) {
					f.Value = w
				} else {
					f.Problem = "an ENS name here must be lower-case ASCII labels ending in .eth"
				}
				out = append(out, f)
				continue
			case isoDateRe.MatchString(w):
				f := Field{Kind: KindDate, Raw: w, Line: i}
				if _, err := time.Parse("2006-01-02", w); err == nil {
					f.Value = w
				} else {
					f.Problem = "the date does not exist"
				}
				out = append(out, f)
				continue
			}
			if slices.Contains(tokens, w) {
				// The number right before the symbol, or else right after it.
				for _, k := range []int{j - 1, j + 1} {
					if k >= 0 && k < len(words) {
						if n, ok := parseNumber(words[k]); ok {
							out = append(out, Field{Kind: KindAmount, Value: n, Raw: words[k] + " " + w, Token: w, Line: i})
							break
						}
					}
				}
				continue
			}
			for _, sign := range currencySigns {
				if rest, ok := strings.CutPrefix(w, sign); ok {
					if n, ok := parseNumber(rest); ok {
						out = append(out, Field{Kind: KindAmount, Value: n, Raw: w, Token: sign, Line: i})
					}
					break
				}
			}
		}
		for _, m := range chainIDRe.FindAllStringSubmatch(l.Text, -1) {
			out = append(out, Field{Kind: KindChainID, Value: strings.TrimLeft(m[1], "0"), Raw: m[0], Line: i})
		}
	}
	return out
}

// hexField checks a token that may mean an address or a hash: after an optional 0x, every
// character must be a hex digit, and there must be exactly 40 (an address) or 64 (a hash).
func hexField(w string, line int) Field {
	body := w
	if len(w) > 2 && (w[:2] == "0x" || w[:2] == "0X") {
		body = w[2:]
	}
	n := utf8.RuneCountInString(body)
	f := Field{Raw: w, Line: line, Kind: KindAddress}
	if n > 52 {
		f.Kind = KindTxHash
	}
	switch {
	case !hexRe.MatchString(body):
		f.Problem = "it holds characters that are not hex digits"
	case f.Kind == KindAddress && n != 40:
		f.Problem = "an address has 40 hex digits, this has " + strconv.Itoa(n)
	case f.Kind == KindTxHash && n != 64:
		f.Problem = "a transaction hash has 64 hex digits, this has " + strconv.Itoa(n)
	default:
		f.Value = "0x" + strings.ToLower(body)
	}
	return f
}

// parseNumber returns a number token without grouping commas, with its sign. A trailing
// minus, as in "15.50-", counts as a minus. U+2212 is a minus.
func parseNumber(raw string) (string, bool) {
	w := strings.Trim(strings.ReplaceAll(raw, "−", "-"), "()[]:;,")
	m := numberRe.FindStringSubmatch(w)
	if m == nil || (m[1] != "" && m[3] != "") {
		return "", false
	}
	n := strings.ReplaceAll(m[2], ",", "")
	if m[1] != "" || m[3] != "" {
		n = "-" + n
	}
	return n, true
}
