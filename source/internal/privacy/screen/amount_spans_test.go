package screen

import (
	"slices"
	"testing"
)

func TestTypedAmountsFindTypedDigits(t *testing.T) {
	assets := []string{"ETH", "USDC"}
	for _, tc := range []struct {
		text string
		want []string
	}{
		{"send 5 USDC to [ADDR_1]", []string{"5"}},
		{"send 1,000.50 usdc to [ADDR_1]", []string{"1,000.50"}},
		{"with a fee under 0.001 ETH", []string{"0.001"}},
		{"invoice 125 for 5 USDC", []string{"5"}},
		{"send 2 ETH and 3 USDC to [ADDR_1]", []string{"2", "3"}},
		{"send $5 of ETH to [ADDR_1]", []string{"5"}},
		{"send 5 USD worth of ETH to [ADDR_1]", []string{"5"}},
		{"send 50% of my USDC", nil},
		{"send five USDC", nil},
		{"send 5 to [ADDR_1]", nil},
		{"show my last 5 transactions", nil},
		{"send 5 thousand USDC to [ADDR_1]", nil},
		{"pay [PERSON_1] 7 usdc", []string{"7"}},
		{"send 5k USDC to [ADDR_1]", nil},
		{"order #125 ETH", nil},
		{"send 007 ETH", nil},
		{"pay 0.5 ETH, then 10 USDC.", []string{"0.5", "10"}},
		{"swap 50 dollar to ETH", []string{"50"}},
		{"swap $50 to ETH", []string{"50"}},
		{"swap 50 dollars for ETH", []string{"50"}},
		{"send 5$ worth ETH to [ADDR_1]", []string{"5"}},
	} {
		var got []string
		for _, a := range TypedAmounts(tc.text, assets) {
			got = append(got, tc.text[a.Start:a.End])
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%q: spans %q, want %q", tc.text, got, tc.want)
		}
	}
}

func TestTypedAmountsNameTheAsset(t *testing.T) {
	assets := []string{"ETH", "USDC"}
	got := TypedAmounts("send 2 ether and 3 usdc, or $5 of ETH, to [ADDR_1]", assets)
	want := []string{"ETH", "USDC", ""}
	if len(got) != len(want) {
		t.Fatalf("typed amounts = %+v", got)
	}
	for i, a := range got {
		if a.Asset != want[i] {
			t.Errorf("amount %d = %+v, want asset %q", i, a, want[i])
		}
	}
}

// A fiat tag needs a currency sign that touches the digits; a sign that touches letters is a
// ticker. The word lists find digits to hide but set no binding (spec 7.2 rule 2).
func TestTypedAmountsTagOnlyTouchingSigns(t *testing.T) {
	assets := []string{"ETH", "USDC"}
	for _, tc := range []struct {
		text, digits, asset, fiat string
	}{
		{"send $50 of ETH to [ADDR_1]", "50", "", "USD"},
		{"send 50 $ETH to [ADDR_1]", "50", "ETH", ""},
		{"send 50 $usdc to [ADDR_1]", "50", "USDC", ""},
		{"send $50 to [ADDR_1]", "50", "", "USD"},
		{"pay €20 USDC", "20", "USDC", "EUR"},
		{"pay £10 in ETH", "10", "", "GBP"},
		{"pay $ 50 of ETH", "50", "", ""},
		{"pay 50 USD worth of ETH", "50", "", "USD"},
		{"pay 50 dollars of ETH", "50", "", "USD"},
		{"pay 500 rupees of USDC", "500", "", "INR"},
		{"pay 2 ether", "2", "ETH", ""},
		// Letters before a dollar sign name another dollar; only US$ is USD.
		{"pay US$50 of USDC", "50", "", "USD"},
		{"pay us$50 of USDC", "50", "", "USD"},
		{"pay A$50 of USDC", "50", "", "A$"},
		{"pay C$50 of USDC", "50", "", "C$"},
		{"pay HK$50 of USDC", "50", "", "HK$"},
		// A sign right after the digits tags them too.
		{"send 5$ worth of ETH", "5", "", "USD"},
		{"pay 20€ of USDC", "20", "", "EUR"},
		// A sign glued to an asset is the asset's ticker sign: 5 ETH, not dollars.
		{"send 5$ETH to [ADDR_1]", "5", "ETH", ""},
	} {
		got := TypedAmounts(tc.text, assets)
		if len(got) != 1 || tc.text[got[0].Start:got[0].End] != tc.digits || got[0].Asset != tc.asset || got[0].Fiat != tc.fiat {
			t.Errorf("%q: typed amounts %+v, want %s with asset %q and fiat %q", tc.text, got, tc.digits, tc.asset, tc.fiat)
		}
	}
	for _, text := range []string{"buy $ETH now", "send 50% of $ETH", "$5k to [ADDR_1]"} {
		if got := TypedAmounts(text, assets); len(got) != 0 {
			t.Errorf("%q: typed amounts %+v, want none", text, got)
		}
	}
}

func TestTypedAmountsGluedAssetsAndAmbiguousLink(t *testing.T) {
	assets := []string{"ETH", "USDC", "LINK"}
	for _, tc := range []struct {
		text, digits, asset, fiat string
	}{
		{"send 100USDC to [ADDR_1]", "100", "USDC", ""},
		{"swap 0.5ETH for USDC", "0.5", "ETH", ""},
		{"pay 50usdc to [ADDR_1]", "50", "USDC", ""},
		{"send 5 LINK to [ADDR_1]", "5", "LINK", ""},
		{"send 5 $link to [ADDR_1]", "5", "LINK", ""},
		{"send 5LINK to [ADDR_1]", "5", "LINK", ""},
		{"pay $100USDC", "100", "USDC", "USD"},
	} {
		got := TypedAmounts(tc.text, assets)
		if len(got) != 1 || tc.text[got[0].Start:got[0].End] != tc.digits || got[0].Asset != tc.asset || got[0].Fiat != tc.fiat {
			t.Errorf("%q: typed amounts %+v, want %s asset=%q fiat=%q", tc.text, got, tc.digits, tc.asset, tc.fiat)
		}
	}
	for _, text := range []string{
		"check 1 link on that page",
		"2 link items remaining",
		"send 1 Link to review",
		"check 1link now",
		"order #125USDC",
		"send 007ETH",
		"meeting at 10am",
	} {
		if got := TypedAmounts(text, assets); len(got) != 0 {
			t.Errorf("%q: typed amounts %+v, want none", text, got)
		}
	}
}
