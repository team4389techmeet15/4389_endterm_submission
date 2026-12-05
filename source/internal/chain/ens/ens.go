// Package ens resolves .eth names through the ENS Universal Resolver
// (https://docs.ens.domains/resolvers/universal, checked 2026-11-27) at a pinned head.
//
// Names are normalized with ENSIP-15 (github.com/adraffy/go-ens-normalize), which also
// refuses mixed-script and confusable labels. It never follows an EIP-3668 OffchainLookup:
// a name that needs an outside gateway fails with ErrOffchainLookup and no request leaves
// for the gateway.
//
// Trust limit: every answer is an eth_call to the user's RPC with no proof, so an RPC can
// name another address. The reverse check and the second resolution at dispatch catch an
// RPC that changes its answer, not one that lies the same way twice.
package ens

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"strings"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"github.com/adraffy/go-ens-normalize/ensip15"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	// ErrInvalidName indicates a name that fails the ENSIP-15 .eth rule of Normalize.
	ErrInvalidName = errors.New("ens: name is not a valid .eth name")
	// ErrNoResolver indicates a chain without a pinned Universal Resolver.
	ErrNoResolver = errors.New("ens: no resolver on this chain")
	// ErrOffchainLookup indicates a name whose answer needs an outside gateway (EIP-3668).
	ErrOffchainLookup = errors.New("ens: the name needs an outside lookup service")
	// ErrNoAddress indicates a name with no resolver or no Ethereum address.
	ErrNoAddress = errors.New("ens: the name has no address")
	// ErrBadResponse indicates a resolver answer that breaks the ABI layout.
	ErrBadResponse = errors.New("ens: malformed resolver answer")
	// ErrNoENS indicates an empty answer from the pinned resolver: no contract there, so this
	// network has no ENS (for example a local test network).
	ErrNoENS = errors.New("ens: no ENS contract on this network")
)

// ens_test.go recomputes each selector from the signature in its comment.
var (
	selectorResolve        = [4]byte{0x90, 0x61, 0xb9, 0x23} // resolve(bytes,bytes)
	selectorReverse        = [4]byte{0x5d, 0x78, 0xa2, 0x17} // reverse(bytes,uint256)
	selectorAddr           = [4]byte{0x3b, 0x3b, 0x57, 0xde} // addr(bytes32)
	selectorOffchainLookup = [4]byte{0x55, 0x6f, 0x18, 0x30} // OffchainLookup(address,string[],bytes,bytes4,bytes)
)

const (
	wordSize = 32
	// coinTypeETH is the SLIP-44 coin type of Ethereum, as ENSIP-11 uses it.
	coinTypeETH = 60
	maxNameLen  = 255
	maxLabelLen = 63
)

// Caller runs one eth_call at the head its owner has pinned. *read.ReadPass satisfies it.
type Caller interface {
	CallContract(ctx context.Context, to core.Address, data []byte) ([]byte, error)
}

// Result is a resolved name: its address, and whether the address's primary name is the
// same name.
type Result struct {
	Address    core.Address
	PointsBack bool
}

// Normalize applies ENSIP-15 to a .eth name. The result has at least two labels, ends in
// "eth", and fits DNS wire form: each label 1 to 63 bytes, the name at most 255 bytes.
// A name that ENSIP-15 refuses, such as one with mixed scripts, fails.
func Normalize(name string) (string, error) {
	if len(name) == 0 || len(name) > maxNameLen {
		return "", ErrInvalidName
	}
	out, err := ensip15.Shared().Normalize(name)
	if err != nil || len(out) > maxNameLen {
		return "", ErrInvalidName
	}
	labels := strings.Split(out, ".")
	if len(labels) < 2 || labels[len(labels)-1] != "eth" {
		return "", ErrInvalidName
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > maxLabelLen {
			return "", ErrInvalidName
		}
	}
	return out, nil
}

// Namehash is the EIP-137 node of a normalized name. The empty name is the zero node.
func Namehash(name string) [32]byte {
	var node [32]byte
	if name == "" {
		return node
	}
	labels := strings.Split(name, ".")
	for i := len(labels) - 1; i >= 0; i-- {
		copy(node[:], crypto.Keccak256(node[:], crypto.Keccak256([]byte(labels[i]))))
	}
	return node
}

// DNSEncode writes a normalized name in DNS wire form: each label after its length byte,
// then a zero byte.
func DNSEncode(name string) []byte {
	var out []byte
	for _, label := range strings.Split(name, ".") {
		out = append(append(out, byte(len(label))), label...)
	}
	return append(out, 0)
}

// Resolve reads the name's Ethereum address through the Universal Resolver, then the
// address's primary name, and reports whether the two match. A resolve that reverts with
// OffchainLookup fails with ErrOffchainLookup before any other request.
func Resolve(ctx context.Context, c Caller, resolver core.Address, name string) (Result, error) {
	if resolver.IsZero() {
		return Result{}, ErrNoResolver
	}
	if normalized, err := Normalize(name); err != nil || normalized != name {
		return Result{}, ErrInvalidName
	}
	node := Namehash(name)
	out, err := c.CallContract(ctx, resolver, slices.Concat(selectorResolve[:], encodeDynamic(DNSEncode(name), slices.Concat(selectorAddr[:], node[:]))))
	if err != nil {
		return Result{}, revertError(err)
	}
	if len(out) == 0 {
		return Result{}, ErrNoENS
	}
	addr, err := decodeResolve(out)
	if err != nil {
		return Result{}, err
	}
	res := Result{Address: addr}
	out, err = c.CallContract(ctx, resolver, slices.Concat(selectorReverse[:], encodeReverse(addr)))
	if err != nil {
		// A reverse lookup that fails, even one that needs a gateway, leaves the name
		// unconfirmed. The caller shows that, so it is not an error.
		if errors.Is(err, read.ErrReverted) {
			return res, nil
		}
		return Result{}, err
	}
	primary, err := decodeReverse(out)
	if err != nil {
		return Result{}, err
	}
	if normalized, err := Normalize(primary); err == nil && normalized == name {
		res.PointsBack = true
	}
	return res, nil
}

// revertError maps a failed resolve. A revert with OffchainLookup data needs a gateway,
// and any other revert means the name has no resolver or no address.
func revertError(err error) error {
	if !errors.Is(err, read.ErrReverted) {
		return err
	}
	var rd interface{ RevertData() []byte }
	if errors.As(err, &rd) && bytes.HasPrefix(rd.RevertData(), selectorOffchainLookup[:]) {
		return ErrOffchainLookup
	}
	return ErrNoAddress
}

// encodeDynamic ABI-encodes two dynamic bytes arguments.
func encodeDynamic(a, b []byte) []byte {
	head := slices.Concat(uintWord(2*wordSize), uintWord(uint64(2*wordSize+len(tail(a)))))
	return slices.Concat(head, tail(a), tail(b))
}

// encodeReverse ABI-encodes reverse(bytes lookupAddress, uint256 coinType).
func encodeReverse(addr core.Address) []byte {
	return slices.Concat(uintWord(2*wordSize), uintWord(coinTypeETH), tail(addr[:]))
}

func tail(b []byte) []byte {
	padded := make([]byte, (len(b)+wordSize-1)/wordSize*wordSize)
	copy(padded, b)
	return slices.Concat(uintWord(uint64(len(b))), padded)
}

func uintWord(v uint64) []byte {
	w := make([]byte, wordSize)
	binary.BigEndian.PutUint64(w[wordSize-8:], v)
	return w
}

// decodeResolve reads (bytes result, address resolver) whose result is one address word.
func decodeResolve(out []byte) (core.Address, error) {
	if len(out) != 4*wordSize || !isUint(out[0:wordSize], 2*wordSize) || !isAddressWord(out[wordSize:2*wordSize]) ||
		!isUint(out[2*wordSize:3*wordSize], wordSize) || !isAddressWord(out[3*wordSize:]) {
		return core.Address{}, ErrBadResponse
	}
	addr := core.Address(out[3*wordSize+12:])
	if addr.IsZero() {
		return core.Address{}, ErrNoAddress
	}
	return addr, nil
}

// decodeReverse reads (string primary, address resolver, address reverseResolver).
func decodeReverse(out []byte) (string, error) {
	if len(out) < 4*wordSize || !isUint(out[0:wordSize], 3*wordSize) || !isAddressWord(out[wordSize:2*wordSize]) ||
		!isAddressWord(out[2*wordSize:3*wordSize]) || !bytes.Equal(out[3*wordSize:4*wordSize-8], make([]byte, wordSize-8)) {
		return "", ErrBadResponse
	}
	n := binary.BigEndian.Uint64(out[4*wordSize-8 : 4*wordSize])
	if n > maxNameLen || uint64(len(out)) != uint64(4*wordSize)+(n+wordSize-1)/wordSize*wordSize {
		return "", ErrBadResponse
	}
	body := out[4*wordSize:]
	if !bytes.Equal(body[n:], make([]byte, len(body)-int(n))) {
		return "", ErrBadResponse
	}
	return string(body[:n]), nil
}

func isUint(w []byte, v uint64) bool {
	return bytes.Equal(w[:wordSize-8], make([]byte, wordSize-8)) && binary.BigEndian.Uint64(w[wordSize-8:]) == v
}

func isAddressWord(w []byte) bool {
	return bytes.Equal(w[:12], make([]byte, 12))
}
