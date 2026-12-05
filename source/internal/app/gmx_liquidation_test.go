package app

import (
	"math/big"
	"testing"
)

func TestGMXLiquidationPriceBoundary(t *testing.T) {
	mark := big.NewInt(2_000_000_000_000)
	for _, tc := range []struct {
		name      string
		long      bool
		threshold int64
		mark      *big.Int
	}{
		{"long", true, 1_200_000_000_000, mark},
		{"short", false, 3_500_000_000_000, mark},
		{"BTC", true, 8_000_000_000_000, big.NewInt(10_000_000_000_000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			threshold := big.NewInt(tc.threshold)
			check := func(prices []*big.Int) ([]bool, error) {
				flags := make([]bool, len(prices))
				for i, price := range prices {
					if tc.long {
						flags[i] = price.Cmp(threshold) <= 0
					} else {
						flags[i] = price.Cmp(threshold) >= 0
					}
				}
				return flags, nil
			}
			price := gmxFindLiquidationPrice(tc.mark, tc.long, check)
			if price == nil {
				t.Fatal("missing boundary")
			}
			distance := new(big.Int).Abs(new(big.Int).Sub(price, threshold))
			flags, _ := check([]*big.Int{price})
			if distance.Cmp(big.NewInt(1_000_000)) > 0 || !flags[0] {
				t.Fatalf("boundary %s, threshold %s, liquidatable %t", price, threshold, flags[0])
			}
		})
	}
	if price := gmxFindLiquidationPrice(mark, true, func(prices []*big.Int) ([]bool, error) {
		return make([]bool, len(prices)), nil
	}); price != nil {
		t.Fatalf("unbracketed threshold reported as %s", price)
	}
}
