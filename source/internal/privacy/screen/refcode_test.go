package screen

import (
	"strings"
	"testing"

	"accesslayer/internal/privacy/vault"
)

func TestReferenceCodeDetections(t *testing.T) {
	masked := []string{"MEM-379021", "BL-1820-810", "USDC-003250", "INV-2027-4940", "Q-2028-5125",
		"TIDE-9-420", "ORDER-0930-N", "FIX-KELP-9028", "inv-2027-4940", "Order-2027-4940"}
	for _, code := range masked {
		text := "Send 5 USDC, my note is " + code + " for the records."
		d := ReferenceCodeDetections(text)
		if len(d) != 1 || text[d[0].Start:d[0].End] != code || d[0].Kind != vault.KindAccountID {
			t.Errorf("%q: %+v", code, d)
		}
	}
	kept := []string{
		"Bridge before 2028-03-11T13:02:30Z",   // a date starts with a digit
		"call 555-0162 later",                  // a phone number
		"send 5-10 USDC",                       // a range
		"an ERC-20 token under EIP-1559 rules", // public standards
		"move it to layer-2 with gpt-4",        // lowercase terms
		"swap ETH-USDC on Base",                // no digit
		"pay [ACCOUNT_1] and [ADDR_2]",         // existing handles
		"the ÉCHO-1205-3 file",                 // not word-bounded at an ASCII start
		"the page is UTF-8 encoded",            // one short segment
		"hash it with SHA-256 first",           // one short segment
		"an L2-3 rollup",                       // one short segment
		"a COVID-19 test",                      // one short segment
		"see CVE-2024-1234 for details",        // a public prefix
		"TLS-1.3 only",                         // one short segment before the dot
		"the page is utf-8 encoded",            // lowercase, one short segment
		"hash it with sha-256 first",           // lowercase, one short segment
		"a covid-19 test",                      // lowercase, one short segment
		"tls-1.3 only",                         // lowercase, one short segment before the dot
		"an l2-3 rollup",                       // lowercase, one short segment
		"see cve-2024-1234 for details",        // a public prefix in lowercase
		// A first segment that is not all uppercase needs three segments and four digits.
		"lend on aave-v3-pool today",
		"route it through uniswap-v3-router",
		"the eth-usdc-0.05 pool",
		"ask gpt-4-turbo first",
		"run llama-3-8b locally",
		"from my iphone-15-pro",
		"paid in jan-2025",
		"in mid-2024 we moved",
		"my note mem-379021 is private", // two segments: left to the detector (design section 8)
		// Month names are public prefixes in any case.
		"due nov-27-2026 at noon",
		"due Nov-27-2026 at noon",
		"due NOV-27-2026 at noon",
		// Public technical standards, quarters, models, and 3-segment DEX pools.
		"see RIP-7560 for account abstraction",
		"encrypted with AES-256-GCM",
		"targets for Q4-2026 and FY-2027",
		"running LLAMA-3-1-8B and GPT-4-0613",
		"check the WETH-USDC-3000 and USDC-WETH-500 pools",
	}
	for _, text := range kept {
		if d := ReferenceCodeDetections(text); len(d) != 0 {
			t.Errorf("%q: unexpected %+v", text, d)
		}
	}
	// An uppercase code keeps its own span inside a longer hyphenated run, as before the
	// lowercase rule.
	text := "see ref-INV-2027-4940 now"
	if d := ReferenceCodeDetections(text); len(d) != 1 || text[d[0].Start:d[0].End] != "INV-2027-4940" {
		t.Errorf("%q: %+v", text, d)
	}
}

// The codes ride ahead of the detector's spans and become account aliases.
func TestReferenceCodesAreMaskedAsAccounts(t *testing.T) {
	v, _ := vault.New("c")
	text := "Send 12 USDC to [ADDR_1]. MEM-379021 is my private reference."
	out, _, _, err := ApplyDetectionsMap(v, text, ReferenceCodeDetections(text), nil, pinned, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "MEM-379021") || !strings.Contains(out, "[ACCOUNT_1]") || !strings.Contains(out, "12 USDC") {
		t.Fatalf("masked: %q", out)
	}
}
