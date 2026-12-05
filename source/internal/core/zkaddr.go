package core

import (
	"bytes"
	"errors"
	"math/big"
	"strings"
)

// ErrInvalidZkAddress reports a string that is not a valid Railgun 0zk address.
var ErrInvalidZkAddress = errors.New("core: invalid 0zk address")

// MaxZkAddressLen bounds a 0zk address (Railgun engine ADDRESS_LENGTH_LIMIT).
const MaxZkAddressLen = 127

// ZkAddress is a decoded Railgun 0zk address (DA-52).
type ZkAddress struct {
	Raw              string
	MasterPublicKey  [32]byte
	ViewingPublicKey [32]byte
	// ChainID is the chain the address is bound to; 0 means all chains.
	ChainID ChainID
}

// ParseZkAddress decodes a 0zk address as @railgun-community/engine 9.9.1 encodes it
// (key-derivation/bech32.js, read 2026-11-27): lowercase bech32m with prefix "0zk" over
// 73 bytes: version 1, master public key, network ID XORed with "railgun", viewing
// public key.
func ParseZkAddress(s string) (ZkAddress, error) {
	if len(s) > MaxZkAddressLen || strings.ToLower(s) != s || !strings.HasPrefix(s, "0zk1") {
		return ZkAddress{}, ErrInvalidZkAddress
	}
	hrp, data, err := bech32mDecode(s)
	if err != nil || hrp != "0zk" {
		return ZkAddress{}, ErrInvalidZkAddress
	}
	b, err := convertBits(data, 5, 8, false)
	if err != nil || len(b) != 73 || b[0] != 1 {
		return ZkAddress{}, ErrInvalidZkAddress
	}
	var a ZkAddress
	a.Raw = s
	copy(a.MasterPublicKey[:], b[1:33])
	network := bytes.Clone(b[33:41])
	for i, c := range []byte("railgun") {
		network[i] ^= c
	}
	copy(a.ViewingPublicKey[:], b[41:73])
	if !bytes.Equal(network, bytes.Repeat([]byte{0xff}, 8)) {
		a.ChainID = ChainID(new(big.Int).SetBytes(network[1:]).Uint64())
		// Chain type 0 is EVM; chain 0 would alias the all-chains encoding.
		if network[0] != 0 || a.ChainID == 0 {
			return ZkAddress{}, ErrInvalidZkAddress
		}
	}
	return a, nil
}

// EncodeZkAddress encodes a 0zk address; chainID 0 means all chains. It returns ""
// for a chain ID that does not fit the 7-byte field.
func EncodeZkAddress(masterPublicKey, viewingPublicKey [32]byte, chainID ChainID) string {
	if uint64(chainID) >= 1<<56 {
		return ""
	}
	network := bytes.Repeat([]byte{0xff}, 8)
	if chainID != 0 {
		network = make([]byte, 8)
		new(big.Int).SetUint64(uint64(chainID)).FillBytes(network[1:])
	}
	for i, c := range []byte("railgun") {
		network[i] ^= c
	}
	raw := append([]byte{1}, masterPublicKey[:]...)
	raw = append(raw, network...)
	raw = append(raw, viewingPublicKey[:]...)
	words, _ := convertBits(raw, 8, 5, true)
	return bech32mEncode("0zk", words)
}
