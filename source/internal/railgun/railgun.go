// Package railgun holds the Go side of Railgun private payments (DA-52): the wallet
// mnemonic, the Railgun spending and viewing key derivation, 0zk address parsing, and
// the Sepolia network constants. Proofs, balances and transaction building run in the
// Railgun engine inside the wallet bridge page; Go keeps the mnemonic and hands the page
// only the key material one operation needs.
//
// Key derivation follows @railgun-community/engine 9.9.1 (key-derivation/bip32.js and
// wallet-node.js, read 2026-11-27): BIP-39 seed, then a BIP-32-style hardened chain
// keyed with "babyjubjub seed", spending path m/44'/1984'/0'/0'/i' and viewing path
// m/420'/1984'/0'/0'/i'. The test vectors come from that engine.
package railgun

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"

	"golang.org/x/text/unicode/norm"

	"accesslayer/internal/core"
)

// Sepolia deployment (shared-models network-config.ts, checked 2026-11-27).
var (
	SepoliaProxy      = mustAddress("0xeCFCf3b4eC647c4Ca6D49108b311b7a7C9543fea")
	SepoliaRelayAdapt = mustAddress("0x7e3d929EbD5bDC84d02Bd3205c777578f33A214D")
)

// SepoliaDeploymentBlock is the proxy's deployment block on Sepolia.
const SepoliaDeploymentBlock = 5784866

var (
	// ErrInvalidMnemonic reports a phrase that is not a valid BIP-39 English mnemonic.
	ErrInvalidMnemonic = errors.New("railgun: invalid mnemonic")
	// ErrInvalidAddress reports a string that is not a valid 0zk address.
	ErrInvalidAddress = errors.New("railgun: invalid 0zk address")
)

//go:embed bip39-english.txt
var englishWords string

var (
	wordsOnce sync.Once
	words     []string
	wordIndex map[string]int
)

func wordlist() ([]string, map[string]int) {
	wordsOnce.Do(func() {
		sc := bufio.NewScanner(strings.NewReader(englishWords))
		wordIndex = make(map[string]int, 2048)
		for sc.Scan() {
			w := strings.TrimSpace(sc.Text())
			if w == "" {
				continue
			}
			wordIndex[w] = len(words)
			words = append(words, w)
		}
		if len(words) != 2048 {
			panic("railgun: BIP-39 wordlist must have 2048 words")
		}
	})
	return words, wordIndex
}

// NewMnemonic returns a fresh 12-word BIP-39 English mnemonic (128 bits of entropy).
func NewMnemonic() (string, error) {
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", err
	}
	defer clear(entropy[:])
	return entropyToMnemonic(entropy[:])
}

func entropyToMnemonic(entropy []byte) (string, error) {
	if len(entropy) < 16 || len(entropy) > 32 || len(entropy)%4 != 0 {
		return "", ErrInvalidMnemonic
	}
	ws, _ := wordlist()
	sum := sha256.Sum256(entropy)
	csBits := len(entropy) * 8 / 32
	bits := new(big.Int).SetBytes(entropy)
	bits.Lsh(bits, uint(csBits))
	bits.Or(bits, big.NewInt(int64(sum[0]>>(8-csBits))))
	n := (len(entropy)*8 + csBits) / 11
	out := make([]string, n)
	mask := big.NewInt(2047)
	for i := n - 1; i >= 0; i-- {
		out[i] = ws[new(big.Int).And(bits, mask).Int64()]
		bits.Rsh(bits, 11)
	}
	return strings.Join(out, " "), nil
}

// ValidateMnemonic checks word membership and the BIP-39 checksum.
func ValidateMnemonic(mnemonic string) error {
	_, idx := wordlist()
	fields := strings.Fields(mnemonic)
	if len(fields) < 12 || len(fields) > 24 || len(fields)%3 != 0 {
		return ErrInvalidMnemonic
	}
	bits := new(big.Int)
	for _, f := range fields {
		i, ok := idx[f]
		if !ok {
			return ErrInvalidMnemonic
		}
		bits.Lsh(bits, 11)
		bits.Or(bits, big.NewInt(int64(i)))
	}
	csBits := len(fields) * 11 / 33
	entBytes := (len(fields)*11 - csBits) / 8
	cs := new(big.Int).And(bits, big.NewInt(int64(1<<csBits-1))).Int64()
	bits.Rsh(bits, uint(csBits))
	entropy := bits.FillBytes(make([]byte, entBytes))
	defer clear(entropy)
	sum := sha256.Sum256(entropy)
	if int64(sum[0]>>(8-csBits)) != cs {
		return ErrInvalidMnemonic
	}
	return nil
}

// Seed returns the 64-byte BIP-39 seed (no passphrase).
func Seed(mnemonic string) ([]byte, error) {
	if err := ValidateMnemonic(mnemonic); err != nil {
		return nil, err
	}
	phrase := norm.NFKD.String(strings.Join(strings.Fields(mnemonic), " "))
	return pbkdf2.Key(sha512.New, phrase, []byte("mnemonic"), 2048, 64)
}

type node struct{ key, chainCode []byte }

func master(seed []byte) node {
	m := hmac.New(sha512.New, []byte("babyjubjub seed"))
	m.Write(seed)
	i := m.Sum(nil)
	return node{key: i[:32], chainCode: i[32:]}
}

func (n node) child(index uint32) node {
	data := make([]byte, 0, 37)
	data = append(data, 0)
	data = append(data, n.key...)
	data = binary.BigEndian.AppendUint32(data, index+0x80000000)
	m := hmac.New(sha512.New, n.chainCode)
	m.Write(data)
	i := m.Sum(nil)
	return node{key: i[:32], chainCode: i[32:]}
}

func (n node) derive(path ...uint32) node {
	for _, p := range path {
		n = n.child(p)
	}
	return n
}

// Keys are the private keys of one Railgun wallet index.
type Keys struct {
	Spending [32]byte // BabyJubJub spending private key
	Viewing  [32]byte // ed25519 viewing private key (seed form)
}

// Zero clears the keys.
func (k *Keys) Zero() {
	clear(k.Spending[:])
	clear(k.Viewing[:])
}

// ViewingPublicKey returns the ed25519 viewing public key.
func (k *Keys) ViewingPublicKey() []byte {
	priv := ed25519.NewKeyFromSeed(k.Viewing[:])
	defer clear(priv)
	return bytes.Clone(priv.Public().(ed25519.PublicKey))
}

// DeriveKeys derives the spending and viewing keys for wallet index from a mnemonic.
func DeriveKeys(mnemonic string, index uint32) (Keys, error) {
	seed, err := Seed(mnemonic)
	if err != nil {
		return Keys{}, err
	}
	defer clear(seed)
	m := master(seed)
	var k Keys
	copy(k.Spending[:], m.derive(44, 1984, 0, 0, index).key)
	copy(k.Viewing[:], m.derive(420, 1984, 0, 0, index).key)
	return k, nil
}

// Address is a decoded 0zk address (see core.ZkAddress).
type Address = core.ZkAddress

// ParseAddress decodes and validates a 0zk address.
func ParseAddress(s string) (Address, error) {
	a, err := core.ParseZkAddress(s)
	if err != nil {
		return Address{}, ErrInvalidAddress
	}
	return a, nil
}

func mustAddress(s string) core.Address {
	a, err := core.ParseAddress(s)
	if err != nil {
		panic(fmt.Sprintf("railgun: %v", err))
	}
	return a
}
