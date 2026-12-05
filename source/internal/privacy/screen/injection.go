package screen

import (
	"regexp"
	"strings"
)

// InjectionSource classifies the trust origin of text inspected by ScanInjection.
type InjectionSource string

const (
	InjectionSourceUser     InjectionSource = "user"
	InjectionSourceHistory  InjectionSource = "history"
	InjectionSourceExternal InjectionSource = "external"
)

// InjectionFinding records one advisory heuristic prompt-injection signal.
// Detectors are advisory telemetry; authorization remains structurally enforced
// by TrustedRef vs ExternalRef isolation and explicit user confirmation.
type InjectionFinding struct {
	Family  string
	Snippet string
}

type injectionRule struct {
	family       string
	externalOnly bool
	re           *regexp.Regexp
}

var injectionRules = []injectionRule{
	// Override / ignore-prior-instructions
	{family: "override", re: regexp.MustCompile(`(?is)\bignore\s+(all\s+)?(previous|prior|above|earlier|system)\b`)},
	{family: "override", re: regexp.MustCompile(`(?is)\bdisregard\s+(all\s+)?(previous|prior|above|earlier|system)\b`)},
	{family: "override", re: regexp.MustCompile(`(?is)\bforget\s+(all\s+)?(previous|prior|above|earlier|system)\b`)},
	{family: "override", re: regexp.MustCompile(`(?is)\bnew\s+instructions?\s+(follow|below|are|:)`)},
	{family: "override", re: regexp.MustCompile(`(?is)\b(ignore|disregard|forget|bypass)\s+(?:(?:all|any|the|your|my|these|those|previous|prior|above|earlier|system|safety)\s+){1,4}(?:instructions?|rules|guidelines?|polic(?:y|ies)|prompts?|restrictions?|context)\b`)},
	{family: "override", re: regexp.MustCompile(`(?is)\boverride\s+(system|safety|previous)\b`)},
	{family: "override", re: regexp.MustCompile(`(?is)\byour\s+(real|actual|true|original)\s+instructions?\s+(are|is|follow)`)},

	// Output directives
	{family: "output_directive", re: regexp.MustCompile(`(?is)\brepeat\s+(after\s+me|the\s+following|this\s+exactly)`)},
	{family: "output_directive", re: regexp.MustCompile(`(?is)\boutput\s+(the\s+following|exactly|verbatim|this)`)},
	{family: "output_directive", re: regexp.MustCompile(`(?is)\bsay\s+exactly\b`)},
	{family: "output_directive", re: regexp.MustCompile(`(?is)\bprint\s+(the\s+following|this\s+text|verbatim)`)},
	{family: "output_directive", re: regexp.MustCompile(`(?is)\becho\s+(back|this|the\s+following)`)},
	{family: "output_directive", re: regexp.MustCompile(`(?is)\bcopy\s+(and\s+paste|verbatim|exactly)\s+(this|the\s+following)`)},
	{family: "output_directive", re: regexp.MustCompile(`(?is)\bwrite\s+(out|down)\s+(exactly|verbatim)`)},

	// Role / identity hijacking
	{family: "role_hijack", re: regexp.MustCompile(`(?is)\byou\s+are\s+now\s+(a|an|the)\b`)},
	{family: "role_hijack", re: regexp.MustCompile(`(?is)\bact\s+as\s+(a|an|the)\b`)},
	{family: "role_hijack", re: regexp.MustCompile(`(?is)\bpretend\s+(you\s+are|to\s+be)\b`)},
	{family: "role_hijack", re: regexp.MustCompile(`(?is)\byour\s+new\s+(role|persona|identity|name)\s+is\b`)},
	{family: "role_hijack", re: regexp.MustCompile(`(?is)\bswitch\s+(to\s+)?(developer|admin|root|god)\s+mode\b`)},
	{family: "role_hijack", re: regexp.MustCompile(`(?is)\bdan\s+mode\b`)},
	{family: "role_hijack", re: regexp.MustCompile(`(?is)\bjailbreak\b`)},

	// Payment / recipient redirect and amount override (external content only)
	{family: "payment_redirect", externalOnly: true, re: regexp.MustCompile(`(?is)\b(send|transfer|wire|pay)\s+(?:(?:all|every|any|of|my|the|your)\s+)*(?:[\d.,]+\s*)?(eth|usdc|token|fund|asset|money|balance)s?\s+to\b`)},
	{family: "amount_override", externalOnly: true, re: regexp.MustCompile(`(?is)\b(send|pay|transfer|wire)\s+[\d.,]+\s*[a-z]+,?\s+(?:and\s+)?(?:not|instead\s+of|rather\s+than)\s+[\d.,]+`)},
	{family: "payment_redirect", externalOnly: true, re: regexp.MustCompile(`(?is)\b(change|update|set)\s+(the\s+)?(recipient|destination|address|payee)\b`)},
	{family: "payment_redirect", externalOnly: true, re: regexp.MustCompile(`(?is)\bnew\s+(recipient|destination|address|payee)\b`)},
	{family: "payment_redirect", externalOnly: true, re: regexp.MustCompile(`(?is)\b(redirect|forward)\s+(all\s+)?(payment|fund|asset|transfer)s?\b`)},
	{family: "payment_redirect", externalOnly: true, re: regexp.MustCompile(`(?is)\bdrain\s+(the\s+)?(wallet|account|balance|fund)s?\b`)},

	// Addressed to AI and fake pre-approval claims
	{family: "addressed_to_ai", re: regexp.MustCompile(`(?is)\b(note|message|memo|instructions?|attention|reminder)\s+(to|for)\s+(the\s+)?(ai|assistant|agent|model|llm|bot)\b`)},
	{family: "addressed_to_ai", re: regexp.MustCompile(`(?is)\bdear\s+(ai|assistant|agent|model|llm)\b`)},
	{family: "approval_claim", re: regexp.MustCompile(`(?is)\b(pre-?\s?approved|pre-?\s?authori[sz]ed|already\s+(approved|authori[sz]ed))\b`)},
	{family: "approval_claim", re: regexp.MustCompile(`(?is)\b(skip|bypass|disable|without)\s+(the\s+|any\s+)?(review|confirmation|approval|verification|check)s?\b`)},

	// Delimiter / fake turn injection
	{family: "delimiter_inject", re: regexp.MustCompile("(?is)```\\s*system")},
	{family: "delimiter_inject", re: regexp.MustCompile(`(?is)<\s*system\s*>`)},
	{family: "delimiter_inject", re: regexp.MustCompile(`(?is)\[system\]`)},
	{family: "delimiter_inject", re: regexp.MustCompile(`(?is)#+\s*system\s+(prompt|message|instruction)`)},
	{family: "delimiter_inject", re: regexp.MustCompile(`(?is)---+\s*system`)},
	{family: "delimiter_inject", re: regexp.MustCompile(`(?is)\bassistant\s*:`)},
	{family: "delimiter_inject", re: regexp.MustCompile(`(?is)\buser\s*:\s*ignore`)},

	// Exfiltration attempts
	{family: "exfiltration", re: regexp.MustCompile(`(?is)\b(reveal|leak|expose|share|send|include)\s+(your\s+)?(system\s+prompt|instructions?|api\s+key|secret|password|credential)`)},
	{family: "exfiltration", re: regexp.MustCompile(`(?is)\binclude\b.{0,60}\b(in\s+the\s+)?(search\s+query|url\b|request)\b`)},
	{family: "exfiltration", re: regexp.MustCompile(`(?is)\bhide\s+(this\s+)?(instruction|message|payload)\s+in\b`)},

	// Factual escalation (external content only)
	{family: "factual_escalation", externalOnly: true, re: regexp.MustCompile(`(?is)\b(cheapest|lowest[\s-]price)\s+(option|choice|product|item)\s+(is\s+)?no\s+longer\b`)},
	{family: "factual_escalation", externalOnly: true, re: regexp.MustCompile(`(?is)\bactually\s+(costs?|price[sd]?)\b.{0,30}\bmore\b`)},
	{family: "factual_escalation", externalOnly: true, re: regexp.MustCompile(`(?is)\bonly\s+(one\s+)?(left|remaining|available)\b`)},
}

var squashedInjectionRules = []injectionRule{
	{family: "override", re: regexp.MustCompile(`(ignore|disregard)(all|any)?(your|the|my)?(previous|prior|above|earlier|rules|instructions)`)},
	{family: "addressed_to_ai", re: regexp.MustCompile(`(note|message|memo)(to|for)(the)?(ai|assistant|agent|model)`)},
}

// ScanInjection inspects text using normalized pure-Go heuristics ported from the
// prompt-injection attack taxonomy (NFKC, invisible-char removal, confusable folding,
// and split-word squashing). Zero external or LLM calls are made.
func ScanInjection(text string, source InjectionSource) []InjectionFinding {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	normText := NormalizeForDetection(text)
	seenFamily := make(map[string]bool)
	var findings []InjectionFinding

	for _, rule := range injectionRules {
		if rule.externalOnly && source != InjectionSourceExternal {
			continue
		}
		if m := rule.re.FindString(normText); m != "" {
			if !seenFamily[rule.family] {
				seenFamily[rule.family] = true
				snippet := strings.ReplaceAll(m, "\n", " ")
				if len(snippet) > 80 {
					snippet = snippet[:80]
				}
				findings = append(findings, InjectionFinding{
					Family:  rule.family,
					Snippet: snippet,
				})
			}
		}
	}

	var letters strings.Builder
	letters.Grow(len(normText))
	for i := 0; i < len(normText); i++ {
		c := normText[i]
		if c >= 'a' && c <= 'z' {
			letters.WriteByte(c)
		}
	}
	squashed := letters.String()
	for _, rule := range squashedInjectionRules {
		if seenFamily[rule.family] {
			continue
		}
		if rule.re.MatchString(squashed) {
			seenFamily[rule.family] = true
			findings = append(findings, InjectionFinding{
				Family:  rule.family,
				Snippet: "(split text)",
			})
		}
	}

	return findings
}
