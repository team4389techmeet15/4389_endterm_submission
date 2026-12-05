package build

import (
	"encoding/binary"
	"slices"

	"accesslayer/internal/core"
	"golang.org/x/crypto/sha3"
)

const abiWord = 32

func keccak256Bytes(parts ...[]byte) []byte {
	h := sha3.NewLegacyKeccak256()
	for _, p := range parts {
		_, _ = h.Write(p)
	}
	return h.Sum(nil)
}

func keccak256Hash(parts ...[]byte) [32]byte {
	var out [32]byte
	copy(out[:], keccak256Bytes(parts...))
	return out
}

func abiUintWord(u core.Units) []byte {
	w := make([]byte, abiWord)
	u.BigInt().FillBytes(w)
	return w
}

func abiUint64Word(v uint64) []byte {
	w := make([]byte, abiWord)
	binary.BigEndian.PutUint64(w[abiWord-8:], v)
	return w
}

func abiAddressWord(a core.Address) []byte {
	w := make([]byte, abiWord)
	copy(w[abiWord-20:], a[:])
	return w
}

func abiEncodeBytes(b []byte) []byte {
	pad := (abiWord - len(b)%abiWord) % abiWord
	out := make([]byte, 0, abiWord+len(b)+pad)
	out = append(out, abiUint64Word(uint64(len(b)))...)
	out = append(out, b...)
	if pad > 0 {
		out = append(out, make([]byte, pad)...)
	}
	return out
}

// abiEncodeTuple packs static head words and dynamic tail payloads into canonical
// Solidity ABI encoding. A nil tail slot marks a static field whose 32-byte word
// sits in heads[i]; a non-nil tail slot writes the relative byte offset in the head.
func abiEncodeTuple(heads [][]byte, tails [][]byte) []byte {
	headLen := abiWord * len(heads)
	var tailLen int
	for _, t := range tails {
		tailLen += len(t)
	}
	head := make([]byte, 0, headLen)
	tail := make([]byte, 0, tailLen)
	for i, h := range heads {
		if tails[i] == nil {
			head = append(head, h...)
			continue
		}
		head = append(head, abiUint64Word(uint64(headLen+len(tail)))...)
		tail = append(tail, tails[i]...)
	}
	return append(head, tail...)
}

// abiEncodeDynamicArray packs a dynamic Solidity array of dynamic elements
// (e.g., bytes[], tuple[]), writing uint256(len) followed by relative element offsets
// and concatenated element encodings.
func abiEncodeDynamicArray(encodedElems [][]byte) []byte {
	heads := make([][]byte, len(encodedElems))
	return append(abiUint64Word(uint64(len(encodedElems))), abiEncodeTuple(heads, encodedElems)...)
}

// abiEncodeBytes32Array packs a Solidity bytes32[] array: uint256(len) followed by
// consecutive 32-byte elements.
func abiEncodeBytes32Array(elems [][32]byte) []byte {
	out := make([]byte, 0, abiWord*(1+len(elems)))
	out = append(out, abiUint64Word(uint64(len(elems)))...)
	for i := range elems {
		out = append(out, elems[i][:]...)
	}
	return out
}

func concatBytes(parts ...[]byte) []byte {
	return slices.Concat(parts...)
}
