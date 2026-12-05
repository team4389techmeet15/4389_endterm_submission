package screen

import (
	"testing"

	"accesslayer/internal/privacy/vault"
)

func TestContactPointDetectionsFindsEmailsAndPhones(t *testing.T) {
	cases := []struct {
		text string
		want []string
		kind []vault.Kind
	}{
		{"Mail pat.a1@example.com today.", []string{"pat.a1@example.com"}, []vault.Kind{vault.KindEmail}},
		{"Contact: pat.a1\n@example.com\nTotal 12 USDC", []string{"pat.a1\n@example.com"}, []vault.Kind{vault.KindEmail}},
		{"Contact: pat.a1@\n example.com", []string{"pat.a1@\n example.com"}, []vault.Kind{vault.KindEmail}},
		{"Call +1 415 555 0100.", []string{"+1 415 555 0100"}, []vault.Kind{vault.KindPhone}},
		{"Call +44 (20) 7946-0958, then pay.", []string{"+44 (20) 7946-0958"}, []vault.Kind{vault.KindPhone}},
		{"Office (415) 555-0100 or 415.555.0101", []string{"(415) 555-0100", "415.555.0101"}, []vault.Kind{vault.KindPhone, vault.KindPhone}},
		{"Call +14155550100 today", []string{"+14155550100"}, []vault.Kind{vault.KindPhone}},
		{"john\n@gmail.com", []string{"john\n@gmail.com"}, []vault.Kind{vault.KindEmail}},
		{"Call +1 415 555 0100 link", []string{"+1 415 555 0100"}, []vault.Kind{vault.KindPhone}},
		{"pat@example.com, +1 415 555 0100", []string{"pat@example.com", "+1 415 555 0100"}, []vault.Kind{vault.KindEmail, vault.KindPhone}},
		{"Call (+91) 98765 43210 today", []string{"(+91) 98765 43210"}, []vault.Kind{vault.KindPhone}},
		{"Dial 0091 98765 43210 now", []string{"0091 98765 43210"}, []vault.Kind{vault.KindPhone}},
		{"Mobile 98765-43210 or 098765 43210.", []string{"98765-43210", "098765 43210"}, []vault.Kind{vault.KindPhone, vault.KindPhone}},
	}
	for _, tc := range cases {
		got := ContactPointDetections(tc.text)
		if len(got) != len(tc.want) {
			t.Fatalf("%q: got %d detections %v, want %q", tc.text, len(got), got, tc.want)
		}
		for i, d := range got {
			if s := tc.text[d.Start:d.End]; s != tc.want[i] || d.Kind != tc.kind[i] || d.Confidence != 1 {
				t.Fatalf("%q: detection %d = %q (%s, %v), want %q (%s)", tc.text, i, s, d.Kind, d.Confidence, tc.want[i], tc.kind[i])
			}
		}
	}
}

func TestContactPointDetectionsLeavesOtherTextAlone(t *testing.T) {
	for _, text := range []string{
		"Pay 5 USDC @ alice.eth",
		"Send it to alice@vault.eth",
		"Send 1,234,567.89 USDC on 2025-09-25",
		"Amounts 1000 2000 3000 4000",
		"Pay +5 USDC more",
		"Invoice INV-2024-000123 and order 415-555-01005",
		"Version 1.2.3, block 19000000",
		"Reply to @alice on the forum",
		"0x71C7656EC7ab88b098defB751B7401B5f6d8976F",
		"[ADDR_1] and [AMT_2] USDC",
		"Refund +1 234 567.89 EUR and +12 345 678 USDC",
		"Fee +10000000 wei",
		"Counts 100 200 3000",
		"Total +1 234 567.89",
		"Refund +1 234 567.89\nEUR",
		"Refund +120 000 000 €",
	} {
		if got := ContactPointDetections(text); len(got) != 0 {
			t.Fatalf("%q: got %v, want none", text, got)
		}
	}
}
