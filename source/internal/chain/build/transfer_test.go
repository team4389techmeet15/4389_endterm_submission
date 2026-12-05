package build_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
)

func mustAddr(t *testing.T, raw string) core.Address {
	t.Helper()
	a, err := core.ParseAddress(raw)
	if err != nil {
		t.Fatalf("ParseAddress(%q): %v", raw, err)
	}
	return a
}

func mustUnits(t *testing.T, raw string) core.Units {
	t.Helper()
	u, err := core.ParseUnits(raw)
	if err != nil {
		t.Fatalf("ParseUnits(%q): %v", raw, err)
	}
	return u
}

func samplePayment(t *testing.T) chain.Payment {
	t.Helper()
	return chain.Payment{
		ChainID:  core.Sepolia,
		From:     mustAddr(t, "0x70997970c51812dc3a010c7d01b50e0d17dc79c8"),
		To:       mustAddr(t, "0x3c44cdddb6a900fa2b585dd299e03d12fa4293bc"),
		Asset:    "USDC",
		Token:    mustAddr(t, "0x5f3771a46759bb016b8fb96103d9583f2646d996"),
		Amount:   mustUnits(t, "7"),
		Decimals: 6,
	}
}

func TestERC20MatchesGoldenPayloadAndHash(t *testing.T) {
	want := samplePayment(t)
	payload, err := build.Transfer(want)
	if err != nil {
		t.Fatal(err)
	}
	wantData, _ := hex.DecodeString("a9059cbb0000000000000000000000003c44cdddb6a900fa2b585dd299e03d12fa4293bc0000000000000000000000000000000000000000000000000000000000000007")
	if payload.To != want.Token || !payload.Value.IsZero() || !bytes.Equal(payload.Data, wantData) {
		t.Fatalf("payload differs from canonical ERC-20 transfer: %+v", payload)
	}
	hash := payload.Hash()
	if got := hex.EncodeToString(hash[:]); got != "dfe4bc667ff1c4d3fd876b362820cc42895e36e03f3b2441e5bb6bbeec06e271" {
		t.Fatalf("payload hash = %s", got)
	}
	if diffs := decode.Compare(payload, want); len(diffs) != 0 {
		t.Fatalf("decoded differences: %v", diffs)
	}
}

func TestETHUsesRecipientAndWei(t *testing.T) {
	want := samplePayment(t)
	want.Asset, want.Token, want.Decimals = "ETH", core.Address{}, 18
	payload, err := build.Transfer(want)
	if err != nil {
		t.Fatal(err)
	}
	if payload.To != want.To || payload.Value != want.Amount || len(payload.Data) != 0 {
		t.Fatalf("ETH payload = %+v", payload)
	}
	if diffs := decode.Compare(payload, want); len(diffs) != 0 {
		t.Fatalf("decoded differences: %v", diffs)
	}
}

func TestTransferRejectsInvalidPaymentsAndMainnet(t *testing.T) {
	base := samplePayment(t)
	cases := []struct {
		name string
		edit func(*chain.Payment)
	}{
		{"zero chain", func(p *chain.Payment) { p.ChainID = 0 }},
		{"mainnet refused", func(p *chain.Payment) { p.ChainID = core.Mainnet }},
		{"unsupported chain", func(p *chain.Payment) { p.ChainID = core.ChainID(137) }},
		{"zero sender", func(p *chain.Payment) { p.From = core.Address{} }},
		{"zero recipient", func(p *chain.Payment) { p.To = core.Address{} }},
		{"zero amount", func(p *chain.Payment) { p.Amount = core.Units{} }},
		{"missing token", func(p *chain.Payment) { p.Token = core.Address{} }},
		{"ETH with token", func(p *chain.Payment) { p.Asset = "ETH" }},
		{"missing asset", func(p *chain.Payment) { p.Asset = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			changed := base
			tc.edit(&changed)
			if _, err := build.Transfer(changed); !errors.Is(err, build.ErrInvalidPayment) {
				t.Fatalf("err = %v, want ErrInvalidPayment", err)
			}
		})
	}
}
