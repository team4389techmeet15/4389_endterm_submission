package core

import (
	"encoding/json"
	"errors"
	"math/big"
	"strconv"
	"strings"
)

var (
	// ErrInvalidUnits is returned when an integer base-unit amount is malformed or negative.
	ErrInvalidUnits = errors.New("units must be an unsigned decimal integer")
	// ErrUnitsOverflow is returned when an integer base-unit amount exceeds uint256.
	ErrUnitsOverflow = errors.New("units exceed uint256")
)

// Units stores a non-negative uint256 base-unit integer without floating-point rounding.
// The canonical zero value has decimal == "".
type Units struct {
	decimal string
}

// Wei is an alias for Units representing Ethereum base units (1 ETH = 10^18 wei).
type Wei = Units

// ZeroUnits returns the canonical zero Units value.
func ZeroUnits() Units {
	return Units{}
}

// ParseUnits accepts an unsigned decimal integer string fitting in uint256
// and stores its canonical decimal representation.
func ParseUnits(text string) (Units, error) {
	if text == "" {
		return Units{}, ErrInvalidUnits
	}
	for i := 0; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			return Units{}, ErrInvalidUnits
		}
	}
	trimmed := strings.TrimLeft(text, "0")
	if trimmed == "" {
		return Units{}, nil
	}
	if len(trimmed) > 78 {
		return Units{}, ErrUnitsOverflow
	}
	value, ok := new(big.Int).SetString(trimmed, 10)
	if !ok {
		return Units{}, ErrInvalidUnits
	}
	return UnitsFromBigInt(value)
}

// ParseWei parses an unsigned decimal integer wei string.
func ParseWei(text string) (Wei, error) {
	return ParseUnits(text)
}

// UnitsFromBigInt copies an unsigned *big.Int fitting in uint256.
func UnitsFromBigInt(value *big.Int) (Units, error) {
	if value == nil || value.Sign() < 0 {
		return Units{}, ErrInvalidUnits
	}
	if value.Sign() == 0 {
		return Units{}, nil
	}
	if value.BitLen() > 256 {
		return Units{}, ErrUnitsOverflow
	}
	return Units{decimal: value.String()}, nil
}

// WeiFromBigInt copies a non-negative uint256 wei value.
func WeiFromBigInt(value *big.Int) (Wei, error) {
	return UnitsFromBigInt(value)
}

// UnitsFromUint64 constructs a Units value from a uint64.
func UnitsFromUint64(v uint64) Units {
	if v == 0 {
		return Units{}
	}
	return Units{decimal: strconv.FormatUint(v, 10)}
}

// WeiFromUint64 constructs a Wei value from a uint64.
func WeiFromUint64(v uint64) Wei {
	return UnitsFromUint64(v)
}

// String returns the canonical unsigned decimal integer string.
func (u Units) String() string {
	if u.decimal == "" {
		return "0"
	}
	return u.decimal
}

// BigInt returns an independent *big.Int copy of the base-unit integer.
func (u Units) BigInt() *big.Int {
	value, _ := new(big.Int).SetString(u.String(), 10)
	return value
}

// IsZero reports whether the value equals zero.
func (u Units) IsZero() bool {
	return u.decimal == ""
}

// Cmp compares u and other numerically (-1, 0, or +1).
func (u Units) Cmp(other Units) int {
	return u.BigInt().Cmp(other.BigInt())
}

// FormatDecimals formats the base-unit integer with exact integer math and no floating point.
// Trailing fractional zeros are trimmed; whole numbers omit the decimal point.
func (u Units) FormatDecimals(decimals uint8) string {
	raw := u.String()
	if decimals == 0 || raw == "0" {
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

// FormatETH formats wei as an exact decimal ETH string (18 decimals).
func FormatETH(wei Wei) string {
	return wei.FormatDecimals(18)
}

// FormatETHBigInt validates and formats a *big.Int wei value as an exact ETH string.
func FormatETHBigInt(wei *big.Int) (string, error) {
	u, err := WeiFromBigInt(wei)
	if err != nil {
		return "", err
	}
	return FormatETH(u), nil
}

// MarshalText encodes the base-unit integer as decimal text.
func (u Units) MarshalText() ([]byte, error) {
	return []byte(u.String()), nil
}

// UnmarshalText parses an unsigned decimal integer into Units.
func (u *Units) UnmarshalText(text []byte) error {
	parsed, err := ParseUnits(string(text))
	if err != nil {
		return err
	}
	*u = parsed
	return nil
}

// MarshalJSON encodes the base-unit integer as a JSON string to prevent precision loss.
func (u Units) MarshalJSON() ([]byte, error) {
	return json.Marshal(u.String())
}

// UnmarshalJSON accepts only decimal integer strings.
func (u *Units) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	parsed, err := ParseUnits(text)
	if err != nil {
		return err
	}
	*u = parsed
	return nil
}
