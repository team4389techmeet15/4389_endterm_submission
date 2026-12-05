package core

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"golang.org/x/crypto/sha3"
)

var (
	// ErrInvalidAddress is returned when an Ethereum address is malformed.
	ErrInvalidAddress = errors.New("invalid ethereum address")
	// ErrInvalidChecksum is returned when a mixed-case Ethereum address fails EIP-55 verification.
	ErrInvalidChecksum = errors.New("invalid EIP-55 address checksum")
)

// Address represents a 20-byte Ethereum account address.
type Address [20]byte

// ParseAddress parses a 0x-prefixed 40-hex-character Ethereum address.
// All-lowercase and all-uppercase hex strings are accepted and normalized.
// Mixed-case strings must strictly satisfy EIP-55.
func ParseAddress(raw string) (Address, error) {
	if len(raw) != 42 || raw[0] != '0' || raw[1] != 'x' {
		return Address{}, ErrInvalidAddress
	}
	hexPart := raw[2:]
	var hasLower, hasUpper bool
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
			hasLower = true
		case c >= 'A' && c <= 'F':
			hasUpper = true
		default:
			return Address{}, ErrInvalidAddress
		}
	}

	var addr Address
	if _, err := hex.Decode(addr[:], []byte(hexPart)); err != nil {
		return Address{}, ErrInvalidAddress
	}
	if hasLower && hasUpper && raw != addr.Checksum() {
		return Address{}, ErrInvalidChecksum
	}
	return addr, nil
}

// Checksum returns the canonical EIP-55 checksummed hexadecimal representation.
func (a Address) Checksum() string {
	lower := hex.EncodeToString(a[:])
	hasher := sha3.NewLegacyKeccak256()
	_, _ = hasher.Write([]byte(lower))
	digest := hasher.Sum(nil)

	var out strings.Builder
	out.Grow(42)
	out.WriteString("0x")
	for i := 0; i < len(lower); i++ {
		c := lower[i]
		if c >= 'a' && c <= 'f' {
			nibble := digest[i/2]
			if i%2 == 0 {
				nibble >>= 4
			} else {
				nibble &= 0x0f
			}
			if nibble >= 8 {
				c -= 'a' - 'A'
			}
		}
		out.WriteByte(c)
	}
	return out.String()
}

// Hex returns the canonical EIP-55 checksummed address string.
func (a Address) Hex() string {
	return a.Checksum()
}

// String implements fmt.Stringer using the canonical EIP-55 form.
func (a Address) String() string {
	return a.Checksum()
}

// LowerHex returns the lowercase 0x-prefixed hex address.
func (a Address) LowerHex() string {
	return "0x" + hex.EncodeToString(a[:])
}

// IsZero reports whether all 20 bytes are zero.
func (a Address) IsZero() bool {
	return a == Address{}
}

// MarshalText encodes the address in EIP-55 checksummed form.
func (a Address) MarshalText() ([]byte, error) {
	return []byte(a.Checksum()), nil
}

// UnmarshalText parses a strict Ethereum address string.
func (a *Address) UnmarshalText(text []byte) error {
	parsed, err := ParseAddress(string(text))
	if err != nil {
		return err
	}
	*a = parsed
	return nil
}

// MarshalJSON encodes the address as a JSON string in EIP-55 form.
func (a Address) MarshalJSON() ([]byte, error) {
	return json.Marshal(a.Checksum())
}

// UnmarshalJSON decodes a JSON string into an Address with strict EIP-55 validation.
func (a *Address) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	parsed, err := ParseAddress(text)
	if err != nil {
		return err
	}
	*a = parsed
	return nil
}
