package screen

import (
	"cmp"
	"regexp"
	"slices"
	"strings"

	"accesslayer/internal/privacy/vault"
)

// upperCodeRe matches a hyphenated code whose first segment is uppercase letters and
// digits: "MEM-379021", "BL-1820-810", "INV-2027-4940", "Q-2028-5125".
var upperCodeRe = regexp.MustCompile(`[A-Z][A-Z0-9]*(?:-[A-Za-z0-9]+)+`)

// anyCodeRe also matches a code whose first segment is not all uppercase, such as
// "inv-2027-4940" or "Order-2027-4940".
var anyCodeRe = regexp.MustCompile(`[A-Za-z][A-Za-z0-9]*(?:-[A-Za-z0-9]+)+`)

// upperSegmentRe is a first segment with no lowercase letter.
var upperSegmentRe = regexp.MustCompile(`^[A-Z][A-Z0-9]*$`)

// digitRun4 is a run of four digits, which the version numbers and sizes in
// public names such as "UTF-8", "SHA-256" and "COVID-19" do not reach.
var digitRun4 = regexp.MustCompile(`[0-9]{4}`)

// publicCodePrefixes name public standards, identifiers, quarters, AI models and months,
// never private references ("ERC-20", "EIP-1559", "RIP-7560", "AES-256-GCM", "Q4-2026",
// "LLAMA-3-1-8B", "CVE-2024-1234", "nov-27-2026"). They compare in upper case.
var publicCodePrefixes = map[string]bool{
	"ERC": true, "EIP": true, "BIP": true, "CAIP": true, "RIP": true,
	"RFC": true, "ISO": true, "UTC": true, "GMT": true, "SLIP": true, "CVE": true, "UTF": true,
	"SHA": true, "SHA2": true, "SHA3": true, "AES": true, "RSA": true, "ECDSA": true, "BLS": true,
	"TLS": true, "HTTP": true, "HTTPS": true, "FIPS": true, "NIST": true, "IEEE": true,
	"ANSI": true, "POSIX": true, "ASCII": true, "JSON": true, "YAML": true, "HTML": true,
	"CSS": true, "SQL": true, "GRPC": true,
	"Q1": true, "Q2": true, "Q3": true, "Q4": true, "FY": true,
	"GPT": true, "CLAUDE": true, "LLAMA": true, "GEMINI": true, "QWEN": true, "DEEPSEEK": true, "MISTRAL": true,
	"JAN": true, "FEB": true, "MAR": true, "APR": true, "MAY": true, "JUN": true,
	"JUL": true, "AUG": true, "SEP": true, "OCT": true, "NOV": true, "DEC": true,
	"JANUARY": true, "FEBRUARY": true, "MARCH": true, "APRIL": true, "JUNE": true, "JULY": true,
	"AUGUST": true, "SEPTEMBER": true, "OCTOBER": true, "NOVEMBER": true, "DECEMBER": true,
}

var publicPoolTokens = map[string]bool{
	"ETH": true, "WETH": true, "USDC": true, "USDT": true, "DAI": true, "WBTC": true,
	"STETH": true, "WSTETH": true, "RETH": true, "LINK": true, "UNI": true, "AAVE": true,
	"ARB": true, "OP": true, "MATIC": true, "POL": true, "SOL": true, "BTC": true,
}

var publicPoolTiers = map[string]bool{
	"1": true, "5": true, "30": true, "100": true, "500": true, "3000": true, "10000": true,
	"V2": true, "V3": true, "V4": true,
}

// isPublicPoolIdentifier reports whether segments form a public DEX pool identifier such
// as "WETH-USDC-3000" or "USDC-WETH-V3". Two-segment codes like "USDC-003250" stay masked.
func isPublicPoolIdentifier(segments []string) bool {
	if len(segments) != 3 {
		return false
	}
	a, b, tier := strings.ToUpper(segments[0]), strings.ToUpper(segments[1]), strings.ToUpper(segments[2])
	return a != b && publicPoolTokens[a] && publicPoolTokens[b] && publicPoolTiers[tier]
}

// ReferenceCodeDetections proposes deterministic account-ID spans for private
// reference codes. A code with an uppercase first segment needs a digit, and two or
// more segments after the first or a run of four digits. A code whose first segment
// is not all uppercase needs two or more segments after the first and a run of four
// digits, so names such as "gpt-4-turbo" and dates such as "mid-2024" stay. Dates,
// phone numbers and ranges never start with a letter and so never match.
func ReferenceCodeDetections(text string) []Detection {
	var out []Detection
	var taken [][2]int
	for _, m := range upperCodeRe.FindAllStringIndex(text, -1) {
		if referenceCode(text, m[0], m[1], false) {
			out = append(out, Detection{Start: m[0], End: m[1], Kind: vault.KindAccountID, Confidence: 1})
			taken = append(taken, [2]int{m[0], m[1]})
		}
	}
	for _, m := range anyCodeRe.FindAllStringIndex(text, -1) {
		first, _, _ := strings.Cut(text[m[0]:m[1]], "-")
		if upperSegmentRe.MatchString(first) || overlaps(m[0], m[1], taken) || !referenceCode(text, m[0], m[1], true) {
			continue
		}
		out = append(out, Detection{Start: m[0], End: m[1], Kind: vault.KindAccountID, Confidence: 1})
	}
	slices.SortFunc(out, func(x, y Detection) int { return cmp.Compare(x.Start, y.Start) })
	return out
}

// referenceCode applies the code rule to text[a:b]. strict is the rule for a first
// segment that is not all uppercase.
func referenceCode(text string, a, b int, strict bool) bool {
	code := text[a:b]
	segments := strings.Split(code, "-")
	shape := len(segments) >= 3 || digitRun4.MatchString(code)
	if strict {
		shape = len(segments) >= 3 && digitRun4.MatchString(code)
	}
	return strings.ContainsAny(code, "0123456789") && wordBoundary(text, a, b) && shape &&
		!publicCodePrefixes[strings.ToUpper(segments[0])] && !isPublicPoolIdentifier(segments) && !IsPublicTerm(code)
}

func overlaps(a, b int, taken [][2]int) bool {
	for _, t := range taken {
		if a < t[1] && t[0] < b {
			return true
		}
	}
	return false
}
