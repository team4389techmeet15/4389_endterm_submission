// Package abi finds what a contract is before the model may call it
// (docs/design/contract-calls.md, sections 3 and 4): its code, the proxy kind and
// implementation read from the chain, and the verified source Sourcify holds for that code.
// It reads the chain through a pinned read pass and Sourcify through a fixed-path endpoint,
// both passed in, so it holds no network code of its own.
package abi

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"accesslayer/internal/core"
	"golang.org/x/crypto/sha3"
)

// Reader reads chain state at one pinned block (read.ReadPass).
type Reader interface {
	Code(ctx context.Context, account core.Address) ([]byte, error)
	Storage(ctx context.Context, account core.Address, slot [32]byte) ([32]byte, error)
	CallContract(ctx context.Context, to core.Address, data []byte) ([]byte, error)
}

// ProxyKind is how a contract hands its calls to other code, as read from the chain.
type ProxyKind string

const (
	ProxyNone ProxyKind = ""
	// ProxyEIP1967 keeps its implementation in the EIP-1967 implementation slot.
	ProxyEIP1967 ProxyKind = "eip1967"
	// ProxyBeacon keeps a beacon in the EIP-1967 beacon slot; the beacon's implementation()
	// names the implementation.
	ProxyBeacon ProxyKind = "eip1967_beacon"
	// ProxyClone is an EIP-1167 minimal clone, whose code holds the implementation.
	ProxyClone ProxyKind = "eip1167"
	// ProxyImplementationCall answers implementation() with the implementation that
	// Sourcify resolved, such as an Aragon app proxy.
	ProxyImplementationCall ProxyKind = "implementation_call"
)

var (
	// ErrNoCode means the address holds no code, or only an EIP-7702 delegation: it is not a
	// contract.
	ErrNoCode = errors.New("abi: no code at the address")
	// ErrProxyUnsupported means the contract hands its calls to code Go cannot name.
	ErrProxyUnsupported = errors.New("abi: proxy kind not supported")
)

// Contract is what the chain says about a contract at the pinned block.
type Contract struct {
	Address  core.Address
	CodeHash [32]byte
	Proxy    ProxyKind
	// Beacon is set for ProxyBeacon.
	Beacon core.Address
	// Implementation and its code hash are set for every proxy kind.
	Implementation         core.Address
	ImplementationCodeHash [32]byte
}

var (
	// implementationSlot is bytes32(uint256(keccak256("eip1967.proxy.implementation")) - 1).
	implementationSlot = mustSlot("360894a13ba1a3210667c828492db98dca3e2076cc3735a920a3ca505d382bbc")
	// beaconSlot is bytes32(uint256(keccak256("eip1967.proxy.beacon")) - 1).
	beaconSlot = mustSlot("a3f0ad74e5423aebfd80d3ef4346578335a9a72aeaee59ff6cb3582b35133d50")
	// implementationSelector is implementation().
	implementationSelector = []byte{0x5c, 0x60, 0xda, 0x1b}

	// delegationPrefix starts the code of an account delegated with EIP-7702.
	delegationPrefix = []byte{0xef, 0x01, 0x00}

	cloneHead = []byte{0x36, 0x3d, 0x3d, 0x37, 0x3d, 0x3d, 0x3d, 0x36, 0x3d, 0x73}
	cloneTail = []byte{0x5a, 0xf4, 0x3d, 0x82, 0x80, 0x3e, 0x90, 0x3d, 0x91, 0x60, 0x2b, 0x57, 0xfd, 0x5b, 0xf3}
)

// Inspect reads a contract's code and finds an EIP-1167, EIP-1967 or EIP-1967 beacon proxy.
// An address without code returns ErrNoCode, so the caller never asks Sourcify about an
// address that is not a contract.
func Inspect(ctx context.Context, r Reader, addr core.Address) (Contract, error) {
	code, err := r.Code(ctx, addr)
	if err != nil {
		return Contract{}, err
	}
	// An account delegated with EIP-7702 holds only the delegation designator: it is a person's
	// account, not a contract.
	if len(code) == 0 || len(code) == 23 && bytes.HasPrefix(code, delegationPrefix) {
		return Contract{}, ErrNoCode
	}
	c := Contract{Address: addr, CodeHash: keccak(code)}
	if impl, ok := cloneTarget(code); ok {
		c.Proxy, c.Implementation = ProxyClone, impl
		return c, setImplementation(ctx, r, &c)
	}
	word, err := r.Storage(ctx, addr, implementationSlot)
	if err != nil {
		return Contract{}, err
	}
	if impl, ok, err := slotAddress(word); err != nil {
		return Contract{}, err
	} else if ok {
		c.Proxy, c.Implementation = ProxyEIP1967, impl
		return c, setImplementation(ctx, r, &c)
	}
	word, err = r.Storage(ctx, addr, beaconSlot)
	if err != nil {
		return Contract{}, err
	}
	beacon, ok, err := slotAddress(word)
	if err != nil {
		return Contract{}, err
	}
	if !ok {
		return c, nil
	}
	impl, err := callImplementation(ctx, r, beacon)
	if err != nil {
		return Contract{}, err
	}
	c.Proxy, c.Beacon, c.Implementation = ProxyBeacon, beacon, impl
	return c, setImplementation(ctx, r, &c)
}

// ConfirmImplementation makes a contract that Inspect found no proxy for a proxy of claimed,
// the implementation Sourcify resolved, when the contract's own implementation() answers
// claimed at the pinned block. Any other answer returns ErrProxyUnsupported.
func ConfirmImplementation(ctx context.Context, r Reader, c *Contract, claimed core.Address) error {
	if c.Proxy != ProxyNone {
		if c.Implementation != claimed {
			return fmt.Errorf("%w: the chain names another implementation", ErrProxyUnsupported)
		}
		return nil
	}
	impl, err := callImplementation(ctx, r, c.Address)
	if err != nil || impl != claimed {
		return fmt.Errorf("%w: implementation() does not name the resolved implementation", ErrProxyUnsupported)
	}
	c.Proxy, c.Implementation = ProxyImplementationCall, impl
	return setImplementation(ctx, r, c)
}

func setImplementation(ctx context.Context, r Reader, c *Contract) error {
	code, err := r.Code(ctx, c.Implementation)
	if err != nil {
		return err
	}
	if len(code) == 0 {
		return fmt.Errorf("%w: the implementation has no code", ErrProxyUnsupported)
	}
	c.ImplementationCodeHash = keccak(code)
	return nil
}

func callImplementation(ctx context.Context, r Reader, at core.Address) (core.Address, error) {
	out, err := r.CallContract(ctx, at, implementationSelector)
	if err != nil {
		return core.Address{}, fmt.Errorf("%w: implementation(): %v", ErrProxyUnsupported, err)
	}
	if len(out) != 32 {
		return core.Address{}, fmt.Errorf("%w: implementation() answered %d bytes", ErrProxyUnsupported, len(out))
	}
	impl, ok, err := slotAddress([32]byte(out))
	if err != nil || !ok {
		return core.Address{}, fmt.Errorf("%w: implementation() answered no address", ErrProxyUnsupported)
	}
	return impl, nil
}

// slotAddress reads an address word. A zero word is no address; a word with bits above the
// low 20 bytes is refused.
func slotAddress(word [32]byte) (core.Address, bool, error) {
	if !bytes.Equal(word[:12], make([]byte, 12)) {
		return core.Address{}, false, fmt.Errorf("%w: the slot holds no address", ErrProxyUnsupported)
	}
	var a core.Address
	copy(a[:], word[12:])
	return a, !a.IsZero(), nil
}

func cloneTarget(code []byte) (core.Address, bool) {
	if len(code) != len(cloneHead)+20+len(cloneTail) || !bytes.HasPrefix(code, cloneHead) || !bytes.HasSuffix(code, cloneTail) {
		return core.Address{}, false
	}
	var a core.Address
	copy(a[:], code[len(cloneHead):len(cloneHead)+20])
	return a, true
}

func keccak(b []byte) [32]byte {
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write(b)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func mustSlot(h string) [32]byte {
	b, err := hex.DecodeString(h)
	if err != nil || len(b) != 32 {
		panic("abi: bad slot " + h)
	}
	return [32]byte(b)
}
