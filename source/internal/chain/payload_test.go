package chain

import (
	"encoding/hex"
	"testing"

	"accesslayer/internal/core"
)

func TestPayloadHashMatchesGoldenVector(t *testing.T) {
	from, _ := core.ParseAddress("0x70997970c51812dc3a010c7d01b50e0d17dc79c8")
	to, _ := core.ParseAddress("0x5f3771a46759bb016b8fb96103d9583f2646d996")
	data, _ := hex.DecodeString("a9059cbb0000000000000000000000003c44cdddb6a900fa2b585dd299e03d12fa4293bc0000000000000000000000000000000000000000000000000000000000000007")

	p := Payload{
		ChainID: core.Sepolia,
		From:    from,
		To:      to,
		Value:   core.ZeroUnits(),
		Data:    data,
	}
	got := p.Hash()
	const want = "dfe4bc667ff1c4d3fd876b362820cc42895e36e03f3b2441e5bb6bbeec06e271"
	if hex.EncodeToString(got[:]) != want {
		t.Fatalf("Payload.Hash() = %x, want %s", got, want)
	}

	// Mutating any field changes the deterministic hash.
	p2 := p
	p2.Value = core.UnitsFromUint64(1)
	if p2.Hash() == got {
		t.Fatal("mutating Value did not change Payload.Hash()")
	}
}
