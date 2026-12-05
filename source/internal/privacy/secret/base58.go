package secret

import (
	"crypto/sha256"
	"math/big"
	"strings"
)

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

// base58Check decodes a base58check string and returns its payload when
// the 4-byte double-SHA-256 checksum holds.
func base58Check(s string) ([]byte, bool) {
	n := new(big.Int)
	for _, c := range []byte(s) {
		i := strings.IndexByte(base58Alphabet, c)
		if i < 0 {
			return nil, false
		}
		n.Mul(n, big.NewInt(58))
		n.Add(n, big.NewInt(int64(i)))
	}
	b := n.Bytes()
	for _, c := range []byte(s) {
		if c != '1' {
			break
		}
		b = append([]byte{0}, b...)
	}
	if len(b) < 5 {
		return nil, false
	}
	payload, sum := b[:len(b)-4], b[len(b)-4:]
	s1 := sha256.Sum256(payload)
	s2 := sha256.Sum256(s1[:])
	if string(s2[:4]) != string(sum) {
		return nil, false
	}
	return payload, true
}
