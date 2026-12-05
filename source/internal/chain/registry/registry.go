// Package registry provides the pure embedded token registry, MetaMask
// Delegation Framework v1.3.0 contract addresses, strict EIP-55 validation,
// reserved/precompile address rules, and vault exclusion address sets.
package registry

import (
	"embed"
	"errors"
	"fmt"
	"strings"

	"accesslayer/internal/core"
)

//go:embed tokens/*.json
var lists embed.FS

var tokenFiles = map[core.ChainID]string{
	core.Sepolia:         "tokens/sepolia.json",
	core.Anvil:           "tokens/anvil.json",
	core.BaseSepolia:     "tokens/base-sepolia.json",
	core.OPSepolia:       "tokens/op-sepolia.json",
	core.ArbitrumSepolia: "tokens/arbitrum-sepolia.json",
}

// Known ERC-20 ABI selectors and event topics.
var (
	SelectorTransfer     = [4]byte{0xa9, 0x05, 0x9c, 0xbb}
	SelectorApprove      = [4]byte{0x09, 0x5e, 0xa7, 0xb3}
	SelectorTransferFrom = [4]byte{0x23, 0xb8, 0x72, 0xdd}
	TopicTransfer        = [32]byte{
		0xdd, 0xf2, 0x52, 0xad, 0x1b, 0xe2, 0xc8, 0x9b,
		0x69, 0xc2, 0xb0, 0x68, 0xfc, 0x37, 0x8d, 0xaa,
		0x95, 0x2b, 0xa7, 0xf1, 0x63, 0xc4, 0xa1, 0x16,
		0x28, 0xf5, 0x5a, 0x4d, 0xf5, 0x23, 0xb3, 0xef,
	}
	TopicApproval = [32]byte{
		0x8c, 0x5b, 0xe1, 0xe5, 0xeb, 0xec, 0x7d, 0x5b,
		0xd1, 0x4f, 0x71, 0x42, 0x7d, 0x1e, 0x84, 0xf3,
		0xdd, 0x03, 0x14, 0xc0, 0xf7, 0xb2, 0x29, 0x1e,
		0x5b, 0x20, 0x0a, 0xc8, 0xc7, 0xc3, 0xb9, 0x25,
	}
)

// EIP7708System emits EIP-7708 ETH transfer logs.
var EIP7708System = mustAddress("0xfffffffffffffffffffffffffffffffffffffffe")

// SystemContracts are protocol system contracts (EIP-4788, EIP-2935, EIP-7002, EIP-7251).
var SystemContracts = []core.Address{
	mustChecksumAddress("0x000F3df6D732807Ef1319fB7B8bB8522d0Beac02"),
	mustChecksumAddress("0x0000F90827F1C53a10cb7A02335B175320002935"),
	mustChecksumAddress("0x00000961Ef480Eb55e80D19ad83579A64c007002"),
	mustChecksumAddress("0x0000BBdDc7CE488642fb579F8B00f3a590007251"),
}

var (
	// ErrInvalidList indicates malformed or inconsistent token list data.
	ErrInvalidList = errors.New("registry: invalid token list")
	// ErrExtraTokensForbidden indicates custom test tokens were supplied for a non-Anvil chain.
	ErrExtraTokensForbidden = errors.New("registry: configurable test tokens are allowed only on Anvil")
)

// Token describes one listed native or ERC-20 asset on a chain.
type Token struct {
	Symbol   string
	Name     string
	Decimals uint8
	Address  core.Address // zero address for native ETH
}

// IsNative reports whether t is the chain's native asset (ETH).
func (t Token) IsNative() bool {
	return t.Address.IsZero()
}

// AssetInfo is the lightweight asset metadata view exported for Layer 4 consumers.
type AssetInfo struct {
	Symbol   string
	Decimals uint8
	IsNative bool
	Contract core.Address
}

// AssetInfo converts a registry Token into an AssetInfo value.
func (t Token) AssetInfo() AssetInfo {
	return AssetInfo{
		Symbol:   t.Symbol,
		Decimals: t.Decimals,
		IsNative: t.IsNative(),
		Contract: t.Address,
	}
}

// Registry holds the fixed validated token list for one allowed chain.
type Registry struct {
	ChainID      core.ChainID
	tokens       []Token
	bySymbol     map[string]Token
	byAddress    map[core.Address]Token
	fundingSlots map[core.Address]uint64
}

type tokenFile struct {
	Symbol   string `json:"symbol"`
	Name     string `json:"name,omitempty"`
	Decimals uint8  `json:"decimals"`
	Address  string `json:"address,omitempty"`
	// FundingSlot is the storage slot of the balanceOf mapping, which the mainnet copy of
	// chain 31337 writes to fund the connected account.
	FundingSlot *uint64 `json:"funding_slot,omitempty"`
}

type listFile struct {
	ChainID         uint64      `json:"chain_id"`
	Comment         string      `json:"comment,omitempty"`
	VerifiedAtBlock uint64      `json:"verified_at_block,omitempty"`
	Tokens          []tokenFile `json:"tokens"`
}

// Load returns the embedded token list of a chain in the chain table. Each refused
// mainnet returns core.ErrMainnetRefused.
func Load(chainID core.ChainID) (Registry, error) {
	if err := chainID.Validate(); err != nil {
		return Registry{}, err
	}
	path, ok := tokenFiles[chainID]
	if !ok {
		return Registry{}, fmt.Errorf("%w: %d", core.ErrUnsupportedChain, uint64(chainID))
	}
	data, err := lists.ReadFile(path)
	if err != nil {
		return Registry{}, err
	}
	return parse(data, chainID)
}

// LoadWithExtraTokens loads the embedded token list for Anvil (31337) and
// appends validated test ERC-20 tokens. Custom tokens are refused on Sepolia
// and every non-Anvil chain.
func LoadWithExtraTokens(chainID core.ChainID, extra []Token) (Registry, error) {
	if err := chainID.Validate(); err != nil {
		return Registry{}, err
	}
	if len(extra) > 0 && chainID != core.Anvil {
		return Registry{}, ErrExtraTokensForbidden
	}
	reg, err := Load(chainID)
	if err != nil {
		return Registry{}, err
	}
	for _, tok := range extra {
		if err := reg.addToken(tok); err != nil {
			return Registry{}, err
		}
	}
	return reg, nil
}

func parse(data []byte, chainID core.ChainID) (Registry, error) {
	if err := chainID.Validate(); err != nil {
		return Registry{}, err
	}
	var file listFile
	if err := decodeStrict(data, &file); err != nil {
		return Registry{}, fmt.Errorf("%w: %w", ErrInvalidList, err)
	}
	if file.ChainID != uint64(chainID) || len(file.Tokens) == 0 {
		return Registry{}, fmt.Errorf("%w: chain or token list mismatch", ErrInvalidList)
	}
	reg := Registry{
		ChainID:      chainID,
		bySymbol:     make(map[string]Token, len(file.Tokens)),
		byAddress:    make(map[core.Address]Token, len(file.Tokens)),
		fundingSlots: make(map[core.Address]uint64),
	}
	for _, item := range file.Tokens {
		var addr core.Address
		if strings.ToUpper(item.Symbol) == "ETH" {
			if item.Decimals != 18 || item.Address != "" {
				return Registry{}, fmt.Errorf("%w: ETH must be native with 18 decimals", ErrInvalidList)
			}
		} else {
			var err error
			addr, err = ParseChecksumAddress(item.Address)
			if err != nil {
				return Registry{}, fmt.Errorf("%w: invalid EIP-55 address for %s: %w", ErrInvalidList, item.Symbol, err)
			}
		}
		tok := Token{
			Symbol:   item.Symbol,
			Name:     item.Name,
			Decimals: item.Decimals,
			Address:  addr,
		}
		if err := reg.addToken(tok); err != nil {
			return Registry{}, err
		}
		if item.FundingSlot != nil {
			if chainID != core.Anvil || tok.IsNative() {
				return Registry{}, fmt.Errorf("%w: funding slot for %s outside an Anvil ERC-20", ErrInvalidList, item.Symbol)
			}
			reg.fundingSlots[addr] = *item.FundingSlot
		}
	}
	if _, ok := reg.bySymbol["ETH"]; !ok {
		return Registry{}, fmt.Errorf("%w: missing native ETH", ErrInvalidList)
	}
	return reg, nil
}

func (r *Registry) addToken(tok Token) error {
	if tok.Symbol == "" || len(tok.Symbol) > 11 || !asciiSymbol(tok.Symbol) || tok.Decimals > 77 {
		return fmt.Errorf("%w: invalid token %q", ErrInvalidList, tok.Symbol)
	}
	key := strings.ToUpper(tok.Symbol)
	if _, exists := r.bySymbol[key]; exists {
		return fmt.Errorf("%w: duplicate token %q", ErrInvalidList, tok.Symbol)
	}
	if key == "ETH" {
		if tok.Decimals != 18 || !tok.Address.IsZero() {
			return fmt.Errorf("%w: ETH must be native with 18 decimals", ErrInvalidList)
		}
	} else {
		if tok.Address.IsZero() || IsReserved(tok.Address) || IsFrameworkContract(tok.Address) {
			return fmt.Errorf("%w: invalid address for %s", ErrInvalidList, tok.Symbol)
		}
		if _, exists := r.byAddress[tok.Address]; exists {
			return fmt.Errorf("%w: duplicate address for %s", ErrInvalidList, tok.Symbol)
		}
		r.byAddress[tok.Address] = tok
	}
	r.tokens = append(r.tokens, tok)
	r.bySymbol[key] = tok
	return nil
}

// ParseChecksumAddress parses raw and strictly requires canonical EIP-55 mixed-case
// checksumming (all-lowercase or miscased addresses are rejected).
func ParseChecksumAddress(raw string) (core.Address, error) {
	addr, err := core.ParseAddress(raw)
	if err != nil {
		return core.Address{}, err
	}
	if raw != addr.Checksum() {
		return core.Address{}, core.ErrInvalidChecksum
	}
	return addr, nil
}

// IsReserved reports whether a is a reserved address that must never be used
// as a payment recipient or token contract: the zero address, precompile and
// low reserved addresses (0x00..0000 through 0x00..ffff), the EIP-7708 system
// emitter, and the protocol system contracts (EIP-4788/2935/7002/7251).
func IsReserved(a core.Address) bool {
	if a == EIP7708System {
		return true
	}
	for _, sc := range SystemContracts {
		if a == sc {
			return true
		}
	}
	for _, b := range a[:18] {
		if b != 0 {
			return false
		}
	}
	return true
}

// BySymbol finds a listed token using an ASCII case-insensitive symbol.
func (r Registry) BySymbol(symbol string) (Token, bool) {
	if !asciiSymbol(symbol) {
		return Token{}, false
	}
	tok, ok := r.bySymbol[strings.ToUpper(symbol)]
	return tok, ok
}

// ByAddress finds a listed non-native ERC-20 token by its contract address.
func (r Registry) ByAddress(addr core.Address) (Token, bool) {
	if addr.IsZero() {
		return Token{}, false
	}
	tok, ok := r.byAddress[addr]
	return tok, ok
}

// FundingSlot returns the recorded storage slot of the balanceOf mapping of a listed
// token on chain 31337.
func (r Registry) FundingSlot(addr core.Address) (uint64, bool) {
	slot, ok := r.fundingSlots[addr]
	return slot, ok
}

// IsTokenContract reports whether addr is a listed ERC-20 contract in r.
func (r Registry) IsTokenContract(addr core.Address) bool {
	_, ok := r.ByAddress(addr)
	return ok
}

// Asset returns the AssetInfo view for a listed symbol (ASCII case-insensitive).
func (r Registry) Asset(symbol string) (AssetInfo, bool) {
	tok, ok := r.BySymbol(symbol)
	if !ok {
		return AssetInfo{}, false
	}
	return tok.AssetInfo(), true
}

// Assets returns AssetInfo views for all tokens in the registry.
func (r Registry) Assets() []AssetInfo {
	out := make([]AssetInfo, 0, len(r.tokens))
	for _, tok := range r.tokens {
		out = append(out, tok.AssetInfo())
	}
	return out
}

// Tokens returns a copy of the token list.
func (r Registry) Tokens() []Token {
	return append([]Token(nil), r.tokens...)
}

// VaultExclusionAddresses returns all listed ERC-20 token contract addresses
// plus all MetaMask Delegation Framework v1.3.0 contract addresses for passing
// to Layer 2A vault.ExcludeAddresses.
func (r Registry) VaultExclusionAddresses() []core.Address {
	seen := make(map[core.Address]bool, len(r.tokens)+len(frameworkContracts))
	out := make([]core.Address, 0, len(r.tokens)+len(frameworkContracts))
	for _, tok := range r.tokens {
		if !tok.Address.IsZero() && !seen[tok.Address] {
			seen[tok.Address] = true
			out = append(out, tok.Address)
		}
	}
	for _, fc := range frameworkContracts {
		if !fc.Address.IsZero() && !seen[fc.Address] {
			seen[fc.Address] = true
			out = append(out, fc.Address)
		}
	}
	return out
}

func asciiSymbol(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')) {
			return false
		}
	}
	return true
}

func mustChecksumAddress(raw string) core.Address {
	addr, err := ParseChecksumAddress(raw)
	if err != nil {
		panic("registry: invalid EIP-55 address " + raw + ": " + err.Error())
	}
	return addr
}

func mustAddress(raw string) core.Address {
	addr, err := core.ParseAddress(raw)
	if err != nil {
		panic("registry: invalid address " + raw + ": " + err.Error())
	}
	return addr
}
