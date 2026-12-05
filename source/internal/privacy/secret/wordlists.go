// Package secret detects cryptographic secrets, API keys, labeled credentials,
// and recognizable Ethereum address literals purely in memory with no network I/O.
package secret

import (
	"crypto/sha256"
	"embed"
	"math/big"
	"strings"
)

//go:embed wordlists/*.txt
var wordFiles embed.FS

type wordlist struct {
	name  string
	words []string
	index map[string]int
	// plain and prefix are the lookups that buildIndex makes.
	plain, prefix map[string]int
}

// bip39 holds the English list and the Latin-script lists (§7.2), English
// first. slip39 is SLIP-39's list of 1,024 words. The files are already in
// NFKD form and lower case, as matching expects.
var (
	bip39    = []*wordlist{load("english"), load("spanish"), load("french"), load("italian"), load("czech"), load("portuguese")}
	slip39   = loadFile("slip39", "wordlists/slip39.txt")
	allLists = append(append([]*wordlist{}, bip39...), slip39)
)

func load(lang string) *wordlist { return loadFile(lang, "wordlists/bip39-"+lang+".txt") }

func loadFile(name, path string) *wordlist {
	b, err := wordFiles.ReadFile(path)
	if err != nil {
		panic("screen: missing wordlist " + path)
	}
	l := &wordlist{name: name, words: strings.Fields(string(b)), index: map[string]int{}}
	for i, w := range l.words {
		l.index[w] = i
	}
	l.buildIndex()
	return l
}

// bip39Checksum reports whether the word indices of a 12, 15, 18, 21 or
// 24-word phrase carry a valid BIP-39 checksum: each word is 11 bits, and
// the last n/3 bits are the first bits of SHA-256 of the rest.
func bip39Checksum(idx []int) bool {
	n := len(idx)
	if n < 12 || n > 24 || n%3 != 0 {
		return false
	}
	bits := new(big.Int)
	for _, i := range idx {
		bits.Lsh(bits, 11)
		bits.Or(bits, big.NewInt(int64(i)))
	}
	csBits := uint(n / 3)
	entBits := uint(n)*11 - csBits
	cs := new(big.Int).And(bits, new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), csBits), big.NewInt(1)))
	ent := new(big.Int).Rsh(bits, csBits).FillBytes(make([]byte, entBits/8))
	sum := sha256.Sum256(ent)
	want := new(big.Int).Rsh(new(big.Int).SetBytes(sum[:]), 256-csBits)
	return cs.Cmp(want) == 0
}
