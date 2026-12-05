package screen

import (
	"testing"

	"accesslayer/internal/privacy/vault"
)

func TestFinancialDetectionsFindsIBANsAndCards(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"Refund account IBAN: DE89 3704 0044 0532 0130 00", "DE89 3704 0044 0532 0130 00"},
		{"IBAN DE89370400440532013000 please", "DE89370400440532013000"},
		{"Pay to GB82 WEST 1234 5698 7654 32 today", "GB82 WEST 1234 5698 7654 32"},
		{"IBAN: DE89 3704 0044 0532 0130 00 USDC 26", "DE89 3704 0044 0532 0130 00"},
		{"lowercase iban de89 3704 0044 0532 0130 00 ok", "de89 3704 0044 0532 0130 00"},
		{"hyphenated DE89-3704-0044-0532-0130-00", "DE89-3704-0044-0532-0130-00"},
		{"Card on file: 4111 1111 1111 1111", "4111 1111 1111 1111"},
		{"card 4111-1111-1111-1111.", "4111-1111-1111-1111"},
		{"Amex 378282246310005 on file", "378282246310005"},
	} {
		got := FinancialDetections(tc.text)
		if len(got) != 1 || tc.text[got[0].Start:got[0].End] != tc.want || got[0].Kind != vault.KindAccountID || got[0].Confidence != 1 {
			t.Fatalf("%q: got %+v, want %q", tc.text, got, tc.want)
		}
	}
}

func TestFinancialDetectionsLeavesOtherNumbersAlone(t *testing.T) {
	for _, text := range []string{
		"IBAN DE88 3704 0044 0532 0130 00 has a wrong check digit",
		"Card 4111 1111 1111 1112 fails Luhn",
		"Send 1,234,567.89 USDC on 2025-09-25",
		"Invoice INV-2024-000123, order 4000123456789",
		"Pay 1000000000000000000 wei",
		"Pay 4200000000000000 wei",
		"Send 4111111111111111 USDC",
		"0x71C7656EC7ab88b098defB751B7401B5f6d8976F",
		"tx 0x5c504ed432cb51138bcf09aa5e8a410dd4a1e204ef84bfed1be16dfba1b22060",
		"Block 19000000, nonce 42",
		"Call +1 415 555 0100",
	} {
		if got := FinancialDetections(text); len(got) != 0 {
			t.Fatalf("%q: got %+v, want none", text, got)
		}
	}
}

func TestGoPrivateDetectionsMergesContactPoints(t *testing.T) {
	text := "Mail pat@example.com, IBAN DE89 3704 0044 0532 0130 00, call +1 415 555 0100"
	got := GoPrivateDetections(text)
	want := []string{"pat@example.com", "DE89 3704 0044 0532 0130 00", "+1 415 555 0100"}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i, d := range got {
		if text[d.Start:d.End] != want[i] {
			t.Fatalf("detection %d = %q, want %q", i, text[d.Start:d.End], want[i])
		}
	}
}
