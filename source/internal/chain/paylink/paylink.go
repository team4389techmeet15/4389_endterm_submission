// Package paylink parses ERC-681 payment links of the form
// ethereum:[pay-]<address or name>[@chain][/transfer][?params]
// (https://eips.ethereum.org/EIPS/eip-681, checked 2026-11-27).
//
// It accepts only a value transfer or an ERC-20 transfer with an exact positive amount.
// Every other function, key or number form fails, so a link can never ask for an approval,
// call data or a fractional base unit. The package does no I/O.
package paylink

import (
	"errors"
	"maps"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"accesslayer/internal/core"
)

// MaxLength bounds a link in bytes.
const MaxLength = 512

var (
	ErrSyntax      = errors.New("paylink: malformed payment link")
	ErrFunction    = errors.New("paylink: only a value transfer or an ERC-20 transfer is accepted")
	ErrChain       = errors.New("paylink: malformed chain ID")
	ErrMainnetLink = errors.New("paylink: Ethereum mainnet links are refused")
	ErrBadAddress  = errors.New("paylink: invalid address")
	ErrBadTarget   = errors.New("paylink: invalid link target")
	ErrUnknownKey  = errors.New("paylink: unknown link field")
	ErrNumber      = errors.New("paylink: malformed number")
	ErrFraction    = errors.New("paylink: amount is not a whole number of base units")
	ErrZeroAmount  = errors.New("paylink: amount is zero")
	ErrAmountRange = errors.New("paylink: amount is out of range")
	ErrNoAmount    = errors.New("paylink: link has no amount")
)

// FunctionTransfer is the only function a link may name.
const FunctionTransfer = "transfer"

// Link is one parsed payment link.
type Link struct {
	// Target is the link target as written: the recipient of a value transfer, or the
	// token contract of a transfer.
	Target   string
	ChainID  core.ChainID
	HasChain bool
	// Function is empty for a value transfer, or "transfer".
	Function string
	// Token is the token contract of a transfer, and zero for a value transfer.
	Token core.Address
	// To is the recipient. It is zero when the recipient is a name (ENS).
	To core.Address
	// Amount is in base units: wei for a value transfer, token units for a transfer.
	Amount *big.Int
	// IgnoredFields lists the fee fields of the link, sorted. The wallet sets the fee.
	IgnoredFields []string
	// ENS is the recipient name in lower case when the recipient is a name.
	ENS string
}

var (
	findRe   = regexp.MustCompile(`(?i)\bethereum:[^\s<>"'` + "`" + `]+`)
	numberRe = regexp.MustCompile(`^([0-9]+)(?:\.([0-9]+))?(?:[eE]([0-9]+))?$`)
	labelRe  = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)
	feeKeys  = []string{"gas", "gasLimit", "gasPrice"}
	// uint256Digits is the number of decimal digits of 2^256 - 1.
	uint256Digits = 78
)

// Find returns the byte spans of the link candidates in text, without trailing
// punctuation. A candidate still has to pass Parse. Plain prose references such as
// "ethereum:sepolia" or CAIP-style "ethereum:1" without an address, name, pay- prefix,
// chain marker, function path, or query are ignored.
func Find(text string) [][2]int {
	var spans [][2]int
	for _, m := range findRe.FindAllStringIndex(text, -1) {
		schemeEnd := m[0] + len("ethereum:")
		end := m[1]
		for end > schemeEnd && strings.ContainsRune(".,;:!?)]}", rune(text[end-1])) {
			end--
		}
		if end <= schemeEnd {
			continue
		}
		rest := text[schemeEnd:end]
		low := strings.ToLower(rest)
		if !strings.HasPrefix(low, "pay-") && !strings.HasPrefix(low, "0x") && !strings.ContainsAny(rest, ".?/@") {
			continue
		}
		spans = append(spans, [2]int{m[0], end})
	}
	return spans
}

// Parse reads one ERC-681 link. Chain 1 fails with ErrMainnetLink. A chain that the app
// does not allow still parses, and the caller compares it with the active chain.
func Parse(raw string) (Link, error) {
	if len(raw) > MaxLength {
		return Link{}, ErrSyntax
	}
	for i := 0; i < len(raw); i++ {
		if c := raw[i]; c <= ' ' || c > '~' || c == '%' || c == '#' {
			return Link{}, ErrSyntax
		}
	}
	const scheme = "ethereum:"
	if len(raw) < len(scheme) || !strings.EqualFold(raw[:len(scheme)], scheme) {
		return Link{}, ErrSyntax
	}
	rest := strings.TrimPrefix(raw[len(scheme):], "pay-")
	path, query, hasQuery := strings.Cut(rest, "?")
	targetChain, function, hasFunction := strings.Cut(path, "/")
	if hasFunction && function != FunctionTransfer {
		return Link{}, ErrFunction
	}
	target, chainText, hasChain := strings.Cut(targetChain, "@")
	l := Link{Target: target, Function: function, HasChain: hasChain}
	if hasChain {
		id, err := parseChain(chainText)
		if err != nil {
			return Link{}, err
		}
		l.ChainID = id
	}
	params, err := parseParams(query, hasQuery)
	if err != nil {
		return Link{}, err
	}
	amountKey, recipient := "value", target
	if function == FunctionTransfer {
		if !strings.HasPrefix(target, "0x") {
			return Link{}, ErrBadTarget
		}
		if l.Token, err = parseAddress(target); err != nil {
			return Link{}, err
		}
		amountKey, recipient = "uint256", params["address"]
		if recipient == "" {
			return Link{}, ErrBadTarget
		}
	}
	keys := slices.Sorted(maps.Keys(params))
	for _, key := range keys {
		value := params[key]
		switch {
		case key == amountKey:
		case function == FunctionTransfer && key == "address":
		case slices.Contains(feeKeys, key):
			// A fee field must still be a number, so a malformed link fails as a whole.
			if _, err := parseNumber(value); err != nil {
				return Link{}, err
			}
			l.IgnoredFields = append(l.IgnoredFields, key)
		default:
			return Link{}, ErrUnknownKey
		}
	}
	if strings.HasPrefix(recipient, "0x") {
		if l.To, err = parseAddress(recipient); err != nil {
			return Link{}, err
		}
	} else if l.ENS, err = parseName(recipient); err != nil {
		return Link{}, err
	}
	value, ok := params[amountKey]
	if !ok {
		return Link{}, ErrNoAmount
	}
	if l.Amount, err = parseNumber(value); err != nil {
		return Link{}, err
	}
	if l.Amount.Sign() == 0 {
		return Link{}, ErrZeroAmount
	}
	return l, nil
}

func parseChain(text string) (core.ChainID, error) {
	if text == "" || len(text) > 20 || text[0] == '0' {
		return 0, ErrChain
	}
	id, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return 0, ErrChain
	}
	if core.ChainID(id) == core.Mainnet {
		return 0, ErrMainnetLink
	}
	return core.ChainID(id), nil
}

func parseParams(query string, present bool) (map[string]string, error) {
	params := make(map[string]string)
	if !present {
		return params, nil
	}
	for _, pair := range strings.Split(query, "&") {
		key, value, ok := strings.Cut(pair, "=")
		if _, dup := params[key]; !ok || key == "" || value == "" || dup {
			return nil, ErrSyntax
		}
		params[key] = value
	}
	return params, nil
}

func parseAddress(text string) (core.Address, error) {
	a, err := core.ParseAddress(text)
	if err != nil || a.IsZero() {
		return core.Address{}, ErrBadAddress
	}
	return a, nil
}

// parseName accepts an ASCII .eth name and folds it to lower case. The app applies the
// full name rule before it resolves the name.
func parseName(text string) (string, error) {
	name := strings.ToLower(text)
	if len(name) > 255 || !strings.HasSuffix(name, ".eth") {
		return "", ErrBadTarget
	}
	for _, label := range strings.Split(name, ".") {
		if !labelRe.MatchString(label) {
			return "", ErrBadTarget
		}
	}
	return name, nil
}

// parseNumber reads the ERC-681 number form without a sign. A fraction must vanish after
// the exponent, so 1.5e0 fails and 1.50e1 is 15.
func parseNumber(text string) (*big.Int, error) {
	m := numberRe.FindStringSubmatch(text)
	if m == nil {
		return nil, ErrNumber
	}
	whole, fraction, exponentText := m[1], m[2], m[3]
	exponent := 0
	if exponentText != "" {
		if len(exponentText) > 3 {
			return nil, ErrAmountRange
		}
		exponent, _ = strconv.Atoi(exponentText)
	}
	mantissa := whole + fraction
	scale := exponent - len(fraction)
	if scale < 0 {
		cut := len(mantissa) + scale
		if strings.Trim(mantissa[cut:], "0") != "" {
			return nil, ErrFraction
		}
		mantissa = mantissa[:cut]
	}
	if scale > 0 {
		if len(strings.TrimLeft(mantissa, "0"))+scale > uint256Digits {
			return nil, ErrAmountRange
		}
		mantissa += strings.Repeat("0", scale)
	}
	v, ok := new(big.Int).SetString(mantissa, 10)
	if !ok {
		return nil, ErrNumber
	}
	if v.BitLen() > 256 {
		return nil, ErrAmountRange
	}
	return v, nil
}
