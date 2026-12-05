package x402

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/core"
)

// A signature malleated to high s, (r, N-s, v^1), still recovers the signer, but
// OpenZeppelin ECDSA on chain refuses it, so signedBy must too.
func TestSignedByRefusesHighS(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	signer := core.Address(crypto.PubkeyToAddress(key.PublicKey))
	d := build.Delegation{Delegate: core.Address{0x11}, Delegator: signer}
	h := d.SigningHash(core.Sepolia)
	sig, err := crypto.Sign(h[:], key)
	if err != nil {
		t.Fatal(err)
	}
	d.Signature = append([]byte{}, sig...)
	d.Signature[64] += 27
	if !signedBy(d, core.Sepolia, signer) {
		t.Fatal("canonical signature refused")
	}
	s := new(big.Int).SetBytes(sig[32:64])
	new(big.Int).Sub(crypto.S256().Params().N, s).FillBytes(d.Signature[32:64])
	d.Signature[64] = (sig[64] ^ 1) + 27
	if signedBy(d, core.Sepolia, signer) {
		t.Fatal("high-s signature verified")
	}
}
