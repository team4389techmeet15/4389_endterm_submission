package railgun

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"accesslayer/internal/core"
)

// Vectors from @railgun-community/engine 9.9.1 for the public Anvil/Hardhat test
// mnemonic (the only committed key material the repository allows).
const testMnemonic = "test test test test test test test test test test test junk"

var vectors = []struct {
	index                   uint32
	spending, viewing, vpub string
	mpk                     string
	all, sepolia            string
}{
	{0, "b0958f8bc286ae0832fa83b01b719a225a07ce7b861ff311323f221667b3bd50",
		"9da4b4f0b5493a6ba3f7df0611c3e0842f7e2bb3d640f313b235f1b75c1d80b9",
		"77d7aa7c5b978060be2ba78cbc0ef92a4f3aa3fc29803eaf47847cf510b986ea",
		"2c59cd4733f911ba740da68fb7ba3b873f21daece4e3a105aef12d6414e54ebf",
		"0zk1qyk9nn28x0u3rwn5pknglda68wrn7gw6anjw8gg94mcj6eq5u48tlrv7j6fe3z53lama02nutwtcqc979wnce0qwly4y7w4rls5cq040g7z8eagshxrw5ajy990",
		"0zk1qyk9nn28x0u3rwn5pknglda68wrn7gw6anjw8gg94mcj6eq5u48t7unpd9kx0h6c5ama02nutwtcqc979wnce0qwly4y7w4rls5cq040g7z8eagshxrw5m5vcdk"},
	{1, "b54486f7304ca8618bce1ba764b24473592c967fef9ee425b1dafcb1504fe210",
		"9960238a86a7ecff390b7f37f680e7468fa0c41ee3704fcc68f0be82d19be4b2",
		"45f25fda60af06969b609b94203e90bbeb54ccb7cca7c1060862dc2f5f7395ea",
		"22c3d1870a9f3bddf34492262f9a1ce280133fb2751f346aab32df97149bcd91",
		"0zk1qy3v85v8p20nhh0ngjfzvtu6rn3gqyelkf637dr24vedl9c5n0xerrv7j6fe3z53lazlyh76vzhsd95mvzdeggp7jza7k4xvklx20sgxpp3dct6lww27572l9cd",
		"0zk1qy3v85v8p20nhh0ngjfzvtu6rn3gqyelkf637dr24vedl9c5n0xezunpd9kx0h6c5azlyh76vzhsd95mvzdeggp7jza7k4xvklx20sgxpp3dct6lww275cvhcs5"},
}

func TestSeedMatchesBIP39(t *testing.T) {
	seed, err := Seed(testMnemonic)
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(seed) != "9dfc3c64c2f8bede1533b6a79f8570e5943e0b8fd1cf77107adf7b72cef42185d564a3aee24cab43f80e3c4538087d70fc824eabbad596a23c97b6ee8322ccc0" {
		t.Fatalf("seed %x", seed)
	}
}

func TestDeriveKeysMatchesEngine(t *testing.T) {
	for _, v := range vectors {
		k, err := DeriveKeys(testMnemonic, v.index)
		if err != nil {
			t.Fatal(err)
		}
		if hex.EncodeToString(k.Spending[:]) != v.spending || hex.EncodeToString(k.Viewing[:]) != v.viewing ||
			hex.EncodeToString(k.ViewingPublicKey()) != v.vpub {
			t.Fatalf("index %d: spending %x viewing %x vpub %x", v.index, k.Spending, k.Viewing, k.ViewingPublicKey())
		}
		k.Zero()
		if k.Spending != ([32]byte{}) || k.Viewing != ([32]byte{}) {
			t.Fatal("Zero left key bytes")
		}
	}
}

func TestParseAddress(t *testing.T) {
	for _, v := range vectors {
		all, err := ParseAddress(v.all)
		if err != nil || all.ChainID != 0 || hex.EncodeToString(all.MasterPublicKey[:]) != v.mpk || hex.EncodeToString(all.ViewingPublicKey[:]) != v.vpub {
			t.Fatalf("all-chains %+v, %v", all, err)
		}
		sep, err := ParseAddress(v.sepolia)
		if err != nil || sep.ChainID != core.Sepolia || sep.MasterPublicKey != all.MasterPublicKey {
			t.Fatalf("sepolia %+v, %v", sep, err)
		}
	}
	good := vectors[0].sepolia
	flipped := good[:20] + map[bool]string{true: "q", false: "p"}[good[20] != 'q'] + good[21:]
	for _, bad := range []string{"", "0zk1", strings.ToUpper(good), flipped, "0x" + good[3:], good + "q", strings.Replace(good, "0zk1", "bc1", 1)} {
		if _, err := ParseAddress(bad); !errors.Is(err, ErrInvalidAddress) {
			t.Fatalf("ParseAddress(%.24q) err = %v", bad, err)
		}
	}
}

func TestMnemonicGenerationAndValidation(t *testing.T) {
	m, err := NewMnemonic()
	if err != nil {
		t.Fatal(err)
	}
	if len(strings.Fields(m)) != 12 || ValidateMnemonic(m) != nil {
		t.Fatalf("generated %d words, valid=%v", len(strings.Fields(m)), ValidateMnemonic(m))
	}
	if ValidateMnemonic(testMnemonic) != nil {
		t.Fatal("test mnemonic rejected")
	}
	// BIP-39 vector: all-zero entropy.
	zero, _ := entropyToMnemonic(make([]byte, 16))
	if zero != "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about" {
		t.Fatalf("zero entropy: %q", zero)
	}
	for _, bad := range []string{"test test test", "test test test test test test test test test test test test", "notaword " + strings.Repeat("test ", 11)} {
		if err := ValidateMnemonic(bad); !errors.Is(err, ErrInvalidMnemonic) {
			t.Fatalf("ValidateMnemonic(%q) = %v", bad, err)
		}
	}
	for _, v := range vectors {
		a, _ := ParseAddress(v.sepolia)
		if got := core.EncodeZkAddress(a.MasterPublicKey, a.ViewingPublicKey, core.Sepolia); got != v.sepolia {
			t.Fatalf("encode = %s", got)
		}
		if got := core.EncodeZkAddress(a.MasterPublicKey, a.ViewingPublicKey, 0); got != v.all {
			t.Fatalf("encode all = %s", got)
		}
	}
}
