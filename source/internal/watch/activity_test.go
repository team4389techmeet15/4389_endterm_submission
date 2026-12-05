package watch

import (
	"testing"

	"accesslayer/internal/core"
)

func mustAddr(s string) core.Address {
	a, err := core.ParseAddress(s)
	if err != nil {
		panic(err)
	}
	return a
}

func TestLooksLike(t *testing.T) {
	real := mustAddr("0x1234567890abcdef1234567890abcdef12345678")
	fake := mustAddr("0x1234000000000000000000000000000000005678")
	other := mustAddr("0x9999000000000000000000000000000000005678")
	if !LooksLike(fake, real) || LooksLike(real, real) || LooksLike(other, real) {
		t.Fatal("lookalike check")
	}
}

func TestSymbolsAndScamText(t *testing.T) {
	if CanonicalSymbol(" u.s-d c ") != "USDC" || CanonicalSymbol("ＵSDC") != "USDC" {
		t.Fatalf("canonical %q", CanonicalSymbol("ＵSDC"))
	}
	for _, s := range []string{"Visit usdc-claim.com", "REWARD", "t.me/drop"} {
		if !ScamText(s) {
			t.Errorf("%q is not flagged", s)
		}
	}
	if ScamText("USD Coin") || ScamText("Wrapped Ether") {
		t.Error("a real token name is flagged")
	}
}

func TestDecodeTransfer(t *testing.T) {
	l := Log{Address: "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238", Topics: []string{TransferTopic,
		AddressTopic(mustAddr("0x1111111111111111111111111111111111111111")), AddressTopic(mustAddr("0x2222222222222222222222222222222222222222"))},
		Data: "0x00000000000000000000000000000000000000000000000000000000000f4240"}
	tr, ok := DecodeTransfer(l)
	if !ok || tr.Value.Int64() != 1_000_000 || tr.NFT {
		t.Fatalf("%+v %v", tr, ok)
	}
	l.Topics = append(l.Topics, "0x0000000000000000000000000000000000000000000000000000000000000007")
	l.Data = "0x"
	if tr, ok := DecodeTransfer(l); !ok || !tr.NFT || tr.Value.Int64() != 7 {
		t.Fatalf("nft %+v %v", tr, ok)
	}
}
