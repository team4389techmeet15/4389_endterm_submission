package core

import (
	"errors"
	"fmt"
	"strconv"
)

// ChainID identifies an EVM network.
type ChainID uint64

const (
	// Mainnet is Ethereum Mainnet, refused by name (DA-13 / A-09).
	Mainnet ChainID = 1
	// Sepolia is the Ethereum Sepolia testnet.
	Sepolia ChainID = 11155111
	// Anvil is a local Anvil development node.
	Anvil ChainID = 31337
	// BaseSepolia, OPSepolia and ArbitrumSepolia are the L2 test networks.
	BaseSepolia     ChainID = 84532
	OPSepolia       ChainID = 11155420
	ArbitrumSepolia ChainID = 421614
)

var (
	// ErrMainnetRefused is returned for every mainnet chain of the refused list.
	ErrMainnetRefused = errors.New("mainnet chain is refused")
	// ErrUnsupportedChain is returned when a chain ID is outside the chain table.
	ErrUnsupportedChain = errors.New("unsupported chain id")
	// ErrInvalidChainID is returned when a chain ID representation cannot be parsed.
	ErrInvalidChainID = errors.New("invalid chain id")
)

// Chain is one row of the chain table.
type Chain struct {
	ID   ChainID
	Name string
	L2   bool
}

// chains is the one chain table: the app reads and signs only on these networks.
var chains = []Chain{
	{Sepolia, "Sepolia", false},
	{Anvil, "Anvil", false},
	{BaseSepolia, "Base Sepolia", true},
	{OPSepolia, "OP Sepolia", true},
	{ArbitrumSepolia, "Arbitrum Sepolia", true},
}

// refused names the mainnets that are never accepted, so the error says which one it was.
var refused = map[ChainID]string{
	Mainnet: "Ethereum Mainnet",
	10:      "OP Mainnet",
	8453:    "Base",
	42161:   "Arbitrum One",
	42170:   "Arbitrum Nova",
}

func lookup(c ChainID) (Chain, bool) {
	for _, ch := range chains {
		if ch.ID == c {
			return ch, true
		}
	}
	return Chain{}, false
}

// AllowedChains returns a fresh slice of the chain table's IDs.
func AllowedChains() []ChainID {
	out := make([]ChainID, len(chains))
	for i, ch := range chains {
		out[i] = ch.ID
	}
	return out
}

// IsAllowed reports whether the chain ID is in the chain table.
func (c ChainID) IsAllowed() bool {
	_, ok := lookup(c)
	return ok
}

// IsL2 reports whether the chain ID is one of the table's L2 test networks.
func (c ChainID) IsL2() bool {
	ch, _ := lookup(c)
	return ch.L2
}

// Validate accepts the chain table and refuses each listed mainnet by name.
func (c ChainID) Validate() error {
	if c.IsAllowed() {
		return nil
	}
	if name, ok := refused[c]; ok {
		return fmt.Errorf("%w: %s (chain %d)", ErrMainnetRefused, name, uint64(c))
	}
	return fmt.Errorf("%w: %d", ErrUnsupportedChain, uint64(c))
}

// Name returns a stable display label for known chains.
func (c ChainID) Name() string {
	if ch, ok := lookup(c); ok {
		return ch.Name
	}
	if name, ok := refused[c]; ok {
		return name
	}
	return fmt.Sprintf("Chain %d", uint64(c))
}

// Hex returns the canonical 0x-prefixed minimal JSON-RPC quantity encoding.
func (c ChainID) Hex() string {
	return fmt.Sprintf("0x%x", uint64(c))
}

// ParseChainIDHex parses a strict JSON-RPC hex quantity (0x-prefixed, no leading zeros except 0x0).
func ParseChainIDHex(raw string) (ChainID, error) {
	if len(raw) < 3 || raw[0] != '0' || raw[1] != 'x' {
		return 0, ErrInvalidChainID
	}
	hexPart := raw[2:]
	if len(hexPart) > 1 && hexPart[0] == '0' {
		return 0, ErrInvalidChainID
	}
	if len(hexPart) > 16 {
		return 0, ErrInvalidChainID
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return 0, ErrInvalidChainID
		}
	}
	v, err := strconv.ParseUint(hexPart, 16, 64)
	if err != nil {
		return 0, ErrInvalidChainID
	}
	return ChainID(v), nil
}
