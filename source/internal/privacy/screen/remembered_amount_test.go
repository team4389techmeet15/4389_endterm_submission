package screen

import (
	"strings"
	"testing"
)

func TestRememberedAmount(t *testing.T) {
	assets := []string{"ETH", "USDC", "WETH", "LINK"}
	for _, tc := range []struct {
		text, asset, want string
	}{
		{"Pay [CONTACT_1] 5.", "USDC", "5"},
		{"Pay [CONTACT_1] 5", "USDC", "5"},
		{"Send 5 to [CONTACT_2].", "USDC", "5"},
		{"Pay 5 to [ADDR_1]", "USDC", "5"},
		{"Transfer [NAME_1] 2.5 now", "USDC", "2.5"},
		{"Please pay [CONTACT_1] 0.25 please", "USDC", "0.25"},
		{"Pay [CONTACT_1] 1,000.", "USDC", "1,000"},
		{"Send [PERSON_1] 5?\nThanks", "USDC", "5"},
		// No saved asset: nothing binds.
		{"Pay [CONTACT_1] 5.", "", ""},
		// An amount typed with an asset or a sign is a typed amount already.
		{"Pay [CONTACT_1] 5 USDC.", "USDC", ""},
		{"Pay [CONTACT_1] $5.", "USDC", ""},
		{"Pay [CONTACT_1] 5 dollars.", "USDC", ""},
		// An asset, a currency sign or a currency word anywhere in the text.
		{"Pay [CONTACT_1] Rs. 500", "USDC", ""},
		{"Pay [CONTACT_1] Rs 500", "USDC", ""},
		{"Pay [CONTACT_1] INR 500", "USDC", ""},
		{"Pay [CONTACT_1] EUR 20", "USDC", ""},
		{"Pay [CONTACT_1] ETH 0.5", "USDC", ""},
		{"Pay [CONTACT_1] in ETH, 0.5", "USDC", ""},
		{"Pay [CONTACT_1] 5 (in ETH)", "USDC", ""},
		{"Send 5 to [CONTACT_1] in ETH", "USDC", ""},
		{"Send 5 to [CONTACT_1] in ether", "USDC", ""},
		{"Pay [CONTACT_1] 5 €", "USDC", ""},
		// Not a payment, or not the payment's amount.
		{"2", "USDC", ""},
		{"Option 2", "USDC", ""},
		{"Summarize document 2.", "USDC", ""},
		{"Show my last 3 please", "USDC", ""},
		{"Meet [CONTACT_1] at 5", "USDC", ""},
		{"Pay [CONTACT_1] on Dec 5", "USDC", ""},
		{"Pay rent for flat 5", "USDC", ""},
		{"[CONTACT_1] 5", "USDC", ""},
		{"5 to [CONTACT_1], pay it", "USDC", ""},
		{"Send 5 [CONTACT_1]", "USDC", ""},
		{"Pay [CONTACT_1] for the 3 tickets, 40 each.", "USDC", ""},
		{"Pay [CONTACT_1] 5 and [CONTACT_2] 3.", "USDC", ""},
		{"Pay [CONTACT_1] 5 on Monday.", "USDC", ""},
		{"Pay invoice 125.", "USDC", ""},
		{"Pay [CONTACT_1] 5k.", "USDC", ""},
		{"Pay [CONTACT_1] 50%.", "USDC", ""},
		{"Pay [CONTACT_1] 5 thousand.", "USDC", ""},
		{"Pay [CONTACT_1] 012.", "USDC", ""},
		{"Pay [CONTACT_1] 12/05.", "USDC", ""},
		{"Pay [CONTACT_1] 5 [CONTACT_2].", "USDC", ""},
		{"Pay [CONTACT_1] [AMT_1].", "USDC", ""},
		{"Pay [CONTACT_1].", "USDC", ""},
		// A negation, a question about the past, or a unit outside the registry.
		{"Don't pay [CONTACT_1] 5", "USDC", ""},
		{"Never send 5 to [CONTACT_1].", "USDC", ""},
		{"Did I pay [CONTACT_1] 5?", "USDC", ""},
		{"How do I send 5 to [CONTACT_1]?", "USDC", ""},
		{"Pay [CONTACT_1] 5, in gwei", "USDC", ""},
		{"Pay [CONTACT_1] 5, wei", "USDC", ""},
		{"Pay [CONTACT_1] 5, in bitcoin", "USDC", ""},
		{"Pay [CONTACT_1] 5, in tether", "USDC", ""},
		{"Pay [CONTACT_1] 5, in matic", "USDC", ""},
		{"Can you pay [CONTACT_1] 5?", "USDC", "5"},
		{"Should I pay [CONTACT_1] 5?", "USDC", ""},
		{"Is it ok to pay [CONTACT_1] 5?", "USDC", ""},
		{"If I pay [CONTACT_1] 5, what is left?", "USDC", ""},
		// A time or a repeat, or a joke.
		{"Send 5 to [CONTACT_1] tomorrow.", "USDC", ""},
		{"Send 5 to [CONTACT_1] each week.", "USDC", ""},
		{"Pay [CONTACT_1] 5 every month.", "USDC", ""},
		{"Pay [CONTACT_1] 5 lol jk", "USDC", ""},
		{"Send 5 to [CONTACT_1]? Actually no.", "USDC", ""},
		// "to" must lead to a payee handle.
		{"Send 5 to me.", "USDC", ""},
		{"Send 5 to [MY_WALLET].", "USDC", ""},
		{"Send 5 to [EXT_ADDR_1].", "USDC", ""},
		{"Send 5 to my friend.", "USDC", ""},
		// Digits that are no plain decimal, or too long to keep.
		{"Pay [CONTACT_1] 1,5.", "USDC", ""},
		{"Pay [CONTACT_1] 1,2,3.", "USDC", ""},
		{"Pay [CONTACT_1] 1.5.2.", "USDC", ""},
		{"Pay [CONTACT_1] " + strings.Repeat("9", 78) + ".", "USDC", ""},
	} {
		got, ok := RememberedAmount(tc.text, assets, tc.asset)
		if tc.want == "" {
			if ok {
				t.Errorf("%q: bound %q, want none", tc.text, tc.text[got.Start:got.End])
			}
			continue
		}
		if !ok || tc.text[got.Start:got.End] != tc.want || got.Asset != tc.asset || got.Fiat != "" {
			t.Errorf("%q: got %+v ok=%v, want %q in %s", tc.text, got, ok, tc.want, tc.asset)
		}
	}
}
