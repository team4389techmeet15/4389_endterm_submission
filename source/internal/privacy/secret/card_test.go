package secret

import "testing"

func TestContainsCardCredential(t *testing.T) {
	blocked := []string{
		"my card number is 4111111111111111", // Visa test number, written plain
		"use 4111 1111 1111 1111 please",     // the same, in groups
		"5555-5555-5555-4444",                // Mastercard test number, in groups
		"378282246310005",                    // American Express test number, plain
		"card pin: 1234",                     // labeled
		"the cvv is 123",                     // labeled
		"card number: 4111 1111 1111 1111",   // labeled grouped
		"card number is 123456789012",        // labeled 12-digit PAN
		"card security code 1234",            // labeled security code
	}
	for _, s := range blocked {
		if !ContainsCardCredential(s) {
			t.Errorf("not blocked: %q", s)
		}
	}
	// Long plain numbers that pass the Luhn check but start like no card network. Before
	// the network rule, chat refused both.
	for _, s := range []string{"send 1000000000000000009 wei to myself", "block 12345678901234569 had it"} {
		if !luhnSomewhere(s) {
			t.Fatalf("fixture %q must pass the Luhn check to test the network rule", s)
		}
		if ContainsCardCredential(s) {
			t.Errorf("blocked: %q", s)
		}
	}
	for _, s := range []string{
		"show my card spending",
		"send 0.5 ETH",
		"Freeze card number 1 please.",
		"Why does card number 2 have a $50 limit?",
		"Switch to card number 10",
		"What is a CVV 1-line summary?",
		"Send 4111111111111111 USDC",
		"Pay 4200000000000000 wei",
	} {
		if ContainsCardCredential(s) {
			t.Errorf("blocked: %q", s)
		}
	}
}

// luhnSomewhere reports whether a long digit run of s passes the Luhn check.
func luhnSomewhere(s string) bool {
	for _, c := range cardDigits.FindAllString(s, -1) {
		if luhn(c) {
			return true
		}
	}
	return false
}
