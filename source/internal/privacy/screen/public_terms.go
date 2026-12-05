package screen

import (
	_ "embed"
	"strings"
)

//go:embed public_terms.txt
var publicTermsText string

var publicTerms = func() map[string]bool {
	out := map[string]bool{}
	for _, line := range strings.Split(publicTermsText, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			out[strings.ToLower(line)] = true
		}
	}
	return out
}()

// genericKinshipRoles is the closed allowlist of generic kinship and social relationship nouns.
// When NOT bound to a saved contact in Stage 2, the detector allowlist keeps these readable
// in prose (for example "Bob is my friend" -> "[PERSON_1] is my friend").
var genericKinshipRoles = map[string]bool{
	"mom": true, "mother": true, "dad": true, "father": true, "parent": true,
	"brother": true, "sister": true, "sibling": true,
	"wife": true, "husband": true, "spouse": true, "partner": true,
	"friend": true, "landlord": true, "roommate": true, "coworker": true, "boss": true,
}

// IsPublicTerm reports whether surface, as a whole, names a public network, asset,
// protocol, or EVM/DeFi concept from public_terms.txt.
func IsPublicTerm(surface string) bool {
	return publicTerms[strings.ToLower(strings.TrimSpace(surface))]
}

// IsGenericKinshipRole reports whether surface is one of the closed allowlist of generic
// kinship/social role nouns.
func IsGenericKinshipRole(surface string) bool {
	return genericKinshipRoles[strings.ToLower(strings.TrimSpace(surface))]
}

// IsDetectorAllowlisted reports whether surface should not be masked by the PII detector
// (either a public term or a generic kinship/social role noun).
func IsDetectorAllowlisted(surface string) bool {
	low := strings.ToLower(strings.TrimSpace(surface))
	return publicTerms[low] || genericKinshipRoles[low]
}

// NewAllowlistMatcher builds a detector PublicTerm matcher combining static public terms,
// the closed generic kinship/social role allowlist, and dynamic active-chain registry symbols/names.
func NewAllowlistMatcher(dynamicTerms []string) func(string) bool {
	if len(dynamicTerms) == 0 {
		return IsDetectorAllowlisted
	}
	extra := make(map[string]bool, len(dynamicTerms))
	for _, t := range dynamicTerms {
		if low := strings.ToLower(strings.TrimSpace(t)); low != "" {
			extra[low] = true
		}
	}
	return func(surface string) bool {
		low := strings.ToLower(strings.TrimSpace(surface))
		return publicTerms[low] || genericKinshipRoles[low] || extra[low]
	}
}
