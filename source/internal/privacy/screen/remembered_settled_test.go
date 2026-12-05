package screen

import "testing"

// With the payee settled earlier in the chat, only "verb number" at the end of a clause binds.
func TestRememberedAmountForSettledPayee(t *testing.T) {
	assets := []string{"ETH", "USDC", "LINK"}
	for text, want := range map[string]bool{
		"Pay 5.":               true,
		"pay 5":                true,
		"Send 12.5":            true,
		"Pay 5 to me.":         false,
		"Pay 5%.":              false,
		"Pay 5 ETH.":           false,
		"Pay [ADDR_1] 5.":      false,
		"Pay 5 tomorrow.":      false,
		"What if I pay 5?":     false,
		"Pay 5 for 3 tickets.": false,
		"Option 2":             false,
	} {
		got, ok := RememberedAmountForSettledPayee(text, assets, "LINK")
		if ok != want || (ok && got.Asset != "LINK") {
			t.Errorf("%q: got %+v ok=%v, want %v", text, got, ok, want)
		}
	}
}
