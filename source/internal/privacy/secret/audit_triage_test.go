package secret

import (
	"strings"
	"testing"
)

func TestVHA001Hex63AndTxSuffixNeverBypass(t *testing.T) {
	key63 := "0x" + strings.Repeat("1a2b3c4d", 7) + "1a2b3c4" // 63 hex chars (valid secp256k1 key with omitted leading zero)
	key64 := "0x" + strings.Repeat("1a2b3c4d", 8)

	cases := []struct {
		name     string
		input    string
		wantKind SecretKind
	}{
		{"63-hex after tx word", "tx " + key63, UnclearHex},
		{"63-hex after /tx/ path", "https://sepolia.etherscan.io/tx/" + key63, UnclearHex},
		{"64-hex with key word before /tx/", "my private key https://sepolia.etherscan.io/tx/" + key64, PrivateKey},
		{"64-hex with /tx/ and trailing non-hex letter", "https://sepolia.etherscan.io/tx/" + key64 + "z", UnclearHex},
		{"64-hex with key word and /tx/ trailing letter", "my private key /tx/" + key64 + "z", PrivateKey},
		{"64-hex with /tx/ and zero-width char", "https://sepolia.etherscan.io/tx/0x" + strings.Repeat("1a2b3c4d", 4) + "\u200b" + strings.Repeat("1a2b3c4d", 4), UnclearHex},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := Find(tc.input, nil)
			if len(fs) == 0 {
				t.Fatalf("Find(%q) returned no findings; want %s", tc.input, tc.wantKind)
			}
			found := false
			for _, f := range fs {
				if f.Kind == tc.wantKind {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("Find(%q) = %+v; want finding of kind %s", tc.input, fs, tc.wantKind)
			}
		})
	}
}

func TestVHA008CardCredentialUnicodeObfuscationAndRedaction(t *testing.T) {
	obfuscated := []struct {
		name string
		text string
	}{
		{"zero-width space in grouped card", "pay with 4111\u200b1111 1111 1111"},
		{"BOM in plain card", "use 4111\ufeff111111111111"},
		{"word joiner in card", "card 5555\u2060-5555-5555-4444"},
		{"fullwidth digits grouped", "use \uff14\uff11\uff11\uff11 \uff11\uff11\uff11\uff11 \uff11\uff11\uff11\uff11 \uff11\uff11\uff11\uff11"},
		{"unicode en-dash grouped", "5555\u20135555\u20135555\u20134444"},
		{"zero-width space in cvv label", "c\u200bvv: 123"},
		{"nbsp in labeled card number", "card\u00a0number: 4111 1111 1111 1111"},
	}
	for _, tc := range obfuscated {
		t.Run(tc.name, func(t *testing.T) {
			if !ContainsCardCredential(tc.text) {
				t.Fatalf("ContainsCardCredential(%q) = false, want true", tc.text)
			}
			redacted, fs := RedactSecrets(tc.text, nil)
			if len(fs) == 0 || !strings.Contains(redacted, "[[redacted]]") {
				t.Fatalf("RedactSecrets(%q) = (%q, %+v); want redacted", tc.text, redacted, fs)
			}
		})
	}

	// Verify CardNumberSpans maps normalized spans back to exact raw byte indices.
	raw := "Card 4111\u200b1111 1111 1111 ok"
	spans := CardNumberSpans(raw)
	if len(spans) != 1 {
		t.Fatalf("CardNumberSpans(%q) = %v, want 1 span", raw, spans)
	}
	got := raw[spans[0][0]:spans[0][1]]
	if got != "4111\u200b1111 1111 1111" {
		t.Fatalf("raw span = %q, want %q", got, "4111\u200b1111 1111 1111")
	}
}
