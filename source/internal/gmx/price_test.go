package gmx

import (
	"math/big"
	"testing"
)

// TestContractPriceMatchesGMXReadme locks GMX's price rule with the examples
// from gmx-io/gmx-synthetics README.md, section "Price values" (line 51 and
// lines 228-232, 246, 258). A price is USD * 10^(30 - token decimals), so ETH
// at 1,686 USD is about 1.686e15 and not 1e30. Changing the scaling would
// break order creation on the real deployment.
func TestContractPriceMatchesGMXReadme(t *testing.T) {
	usd := func(s string) *big.Int {
		v, ok := new(big.Int).SetString(s, 10)
		if !ok {
			t.Fatalf("bad USD value %q", s)
		}
		return v
	}
	pow := func(base int64, exp int64) *big.Int {
		return new(big.Int).Mul(big.NewInt(base), new(big.Int).Exp(big.NewInt(10), big.NewInt(exp), nil))
	}
	cases := []struct {
		name          string
		answer        *big.Int
		feedDecimals  uint8
		tokenDecimals uint8
		want          *big.Int
	}{
		// README lines 228-232: ETH (18 decimals) at 5,000 USD.
		{"ETH 18 at 5000", usd("5000"), 0, 18, pow(5000, 12)},
		// README line 246: BTC (8 decimals) at 60,000 USD.
		{"BTC 8 at 60000", usd("60000"), 0, 8, pow(60000, 22)},
		// README line 258: USDC (6 decimals) at 1 USD.
		{"USDC 6 at 1", usd("1"), 0, 6, pow(1, 24)},
		// The live pipeline reads an 8-decimal ETH feed answer, so the same
		// USD value comes out with the feed decimals folded into the exponent.
		{"ETH 18 at 1686 from an 8-decimal feed", usd("168600000000"), 8, 18, pow(1686, 12)},
	}
	for _, c := range cases {
		got := ContractPrice(c.answer, c.feedDecimals, c.tokenDecimals)
		if got == nil || got.Cmp(c.want) != 0 {
			t.Fatalf("%s: got %v want %v", c.name, got, c.want)
		}
	}
	if ContractPrice(nil, 0, 18) != nil {
		t.Fatal("nil answer accepted")
	}
	if ContractPrice(big.NewInt(0), 8, 18) != nil {
		t.Fatal("zero answer accepted")
	}
	if ContractPrice(big.NewInt(-1), 8, 18) != nil {
		t.Fatal("negative answer accepted")
	}
	if ContractPrice(usd("1"), 8, 30) != nil {
		t.Fatal("exponent below zero accepted")
	}
}
