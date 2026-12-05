package screen

import (
	"math/big"
	"strings"
)

var (
	bigZero = big.NewInt(0)
	bigTwo  = big.NewInt(2)
	bigTen  = big.NewInt(10)
	bigTenK = big.NewInt(10000)
)

// FormatBalanceForModel formats an integer base-unit balance or amount for model context.
// Local models receive the exact decimal string. Hosted models receive "<0.0001" below 0.0001
// units and otherwise one significant digit rounded half-up (for example "~3 ETH" or "~0.04 USDC"),
// computed with pure integer big.Int math. Hosted chain reads show this form only for a balance,
// never for a transfer line, a total or a fee (see screenChainResult).
// Rule (internal/app/reident_test.go): the smallest median error that leaves at most 1% of one
// transfer's amounts uniquely identified on a 64-block mainnet window, ETH and direct USDC
// transfers, counted by distinct senders. It measures single transfer amounts, not balances.
// The test also reports recipient sets, accounts and two Sepolia windows, where more amounts
// stay unique. Its output, with the rates, is docs/results/reident-anonymity.md.
// Exact wei values are always rendered separately by trusted Go UI code.
func FormatBalanceForModel(wei *big.Int, decimals uint8, symbol string, isHosted bool) string {
	sym := strings.TrimSpace(symbol)
	suffix := ""
	if sym != "" {
		suffix = " " + sym
	}
	if wei == nil || wei.Sign() <= 0 {
		return "0" + suffix
	}
	if !isHosted {
		return formatExactBigInt(wei, decimals) + suffix
	}
	if new(big.Int).Mul(wei, bigTenK).Cmp(pow10(int(decimals))) < 0 {
		return "<0.0001" + suffix
	}
	return "~" + formatExactBigInt(roundIntSigFigs(wei, 1), decimals) + suffix
}

// HostedFormOfExact returns what a hosted model sees for an exact display amount such as
// "250.12 USDC": the same rounding as FormatBalanceForModel, here "~300 USDC". It returns ""
// for text that is not a decimal and a symbol.
func HostedFormOfExact(exact string) string {
	number, symbol, ok := strings.Cut(exact, " ")
	whole, frac, _ := strings.Cut(number, ".")
	units, valid := new(big.Int).SetString(whole+frac, 10)
	if !ok || !valid || units.Sign() < 0 || len(frac) > 255 || symbol == "" || strings.ContainsAny(symbol, " ") {
		return ""
	}
	return FormatBalanceForModel(units, uint8(len(frac)), symbol, true)
}

func pow10(exp int) *big.Int {
	if exp <= 0 {
		return big.NewInt(1)
	}
	return new(big.Int).Exp(bigTen, big.NewInt(int64(exp)), nil)
}

// roundScaledHalfUp computes round_half_up(wei * 10^dp / scale) using exact integer arithmetic.
func roundScaledHalfUp(wei, scale *big.Int, dp int) *big.Int {
	pow := pow10(dp)
	num := new(big.Int).Mul(wei, pow)
	num.Mul(num, bigTwo)
	num.Add(num, scale)
	den := new(big.Int).Mul(scale, bigTwo)
	return num.Quo(num, den)
}

// roundIntSigFigs rounds a positive integer half-up to sig significant decimal digits.
func roundIntSigFigs(n *big.Int, sig int) *big.Int {
	if n == nil || n.Sign() <= 0 {
		return big.NewInt(0)
	}
	digits := len(n.String())
	if digits <= sig {
		return new(big.Int).Set(n)
	}
	factor := pow10(digits - sig)
	rounded := roundScaledHalfUp(n, factor, 0)
	return rounded.Mul(rounded, factor)
}

func formatExactBigInt(v *big.Int, decimals uint8) string {
	if v == nil || v.Cmp(bigZero) <= 0 {
		return "0"
	}
	raw := v.String()
	if decimals == 0 {
		return raw
	}
	d := int(decimals)
	if len(raw) <= d {
		frac := strings.Repeat("0", d-len(raw)) + raw
		frac = strings.TrimRight(frac, "0")
		if frac == "" {
			return "0"
		}
		return "0." + frac
	}
	whole := raw[:len(raw)-d]
	frac := strings.TrimRight(raw[len(raw)-d:], "0")
	if frac == "" {
		return whole
	}
	return whole + "." + frac
}
