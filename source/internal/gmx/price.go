package gmx

import "math/big"

// ContractPrice converts a USD price to the price units GMX stores.
//
// gmx-io/gmx-synthetics README.md, section "Price values":
//   - line 51: prices represent the price of one unit of the token with 30
//     decimals of precision;
//   - lines 228-232: ETH (18 decimals) at 5,000 USD is 5000 * 10^12;
//   - line 246: BTC (8 decimals) at 60,000 USD is 60000 * 10^22;
//   - line 258: USDC (6 decimals) at 1 USD is 1 * 10^24.
//
// So a contract price is USD * 10^(30 - tokenDecimals). When the source is an
// oracle feed answer with its own decimals, the exponent also drops by
// feedDecimals, which is the same value: answer * 10^(30 - feedDecimals - tokenDecimals).
// Do not "fix" this to a full 1e30 scale: the token-decimal factor is part of
// GMX's rule.
func ContractPrice(answer *big.Int, feedDecimals, tokenDecimals uint8) *big.Int {
	if answer == nil || answer.Sign() <= 0 || feedDecimals > 30 || tokenDecimals > 30 {
		return nil
	}
	exp := 30 - int(feedDecimals) - int(tokenDecimals)
	if exp < 0 {
		return nil
	}
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(exp)), nil)
	return new(big.Int).Mul(new(big.Int).Set(answer), scale)
}
