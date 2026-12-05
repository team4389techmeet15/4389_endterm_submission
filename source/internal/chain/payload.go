// Package chain defines canonical transaction payloads and payment descriptors
// shared across chain builders, decoders, and preflight checks.
package chain

import (
	"encoding/binary"
	"strings"

	"accesslayer/internal/core"
	"golang.org/x/crypto/sha3"
)

// Payment describes an intended native ETH or ERC-20 transfer in canonical base units.
type Payment struct {
	ChainID  core.ChainID
	From     core.Address
	To       core.Address
	Asset    string
	Token    core.Address // zero address for native ETH
	Amount   core.Units
	Decimals uint8
}

// IsNative reports whether p is a native ETH payment.
func (p Payment) IsNative() bool {
	return strings.EqualFold(p.Asset, "ETH") && p.Token.IsZero()
}

// Payload holds the unsigned transaction fields fixed before approval or signing.
type Payload struct {
	ChainID core.ChainID
	From    core.Address
	To      core.Address
	Value   core.Units
	Data    []byte
}

// Hash computes the deterministic keccak256 digest over the canonical 160-byte
// ABI packing: uint256(chainId) || address(from) || address(to) || uint256(value) || keccak256(data).
func (p Payload) Hash() [32]byte {
	var encoded [160]byte
	binary.BigEndian.PutUint64(encoded[24:32], uint64(p.ChainID))
	copy(encoded[44:64], p.From[:])
	copy(encoded[76:96], p.To[:])
	p.Value.BigInt().FillBytes(encoded[96:128])
	dataHash := keccak256(p.Data)
	copy(encoded[128:160], dataHash[:])
	return keccak256(encoded[:])
}

func keccak256(data []byte) [32]byte {
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write(data)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}
