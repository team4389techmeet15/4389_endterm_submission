package decode

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
)

func testAddr(last byte) core.Address {
	var a core.Address
	a[19] = last
	return a
}

func testUnits(t *testing.T, text string) core.Units {
	t.Helper()
	u, err := core.ParseUnits(text)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestCompareFindsChangedFields(t *testing.T) {
	want := chain.Payment{
		ChainID: core.Sepolia,
		From:    testAddr(1),
		To:      testAddr(2),
		Asset:   "USDC",
		Token:   testAddr(3),
		Amount:  testUnits(t, "20"),
	}
	data := make([]byte, 68)
	copy(data[:4], []byte{0xa9, 0x05, 0x9c, 0xbb})
	copy(data[16:36], want.To[:])
	data[67] = 20
	payload := chain.Payload{ChainID: core.Sepolia, From: want.From, To: want.Token, Data: data}
	if diffs := Compare(payload, want); len(diffs) != 0 {
		t.Fatalf("exact payload differs: %v", diffs)
	}

	cases := []struct {
		name string
		edit func(*chain.Payload)
		want string
	}{
		{"chain", func(p *chain.Payload) { p.ChainID = core.Anvil }, "chain"},
		{"sender", func(p *chain.Payload) { p.From = testAddr(4) }, "sender"},
		{"token", func(p *chain.Payload) { p.To = testAddr(4) }, "token"},
		{"ETH value", func(p *chain.Payload) { p.Value = testUnits(t, "1") }, "value"},
		{"recipient", func(p *chain.Payload) { p.Data[35] = 4 }, "recipient"},
		{"amount", func(p *chain.Payload) { p.Data[67] = 21 }, "amount"},
		{"trailing data", func(p *chain.Payload) { p.Data = append(p.Data, 0) }, "data"},
		{"dirty address", func(p *chain.Payload) { p.Data[4] = 1 }, "data"},
		{"approve call", func(p *chain.Payload) { p.Data[0] = 0x09 }, "data"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			changed := payload
			changed.Data = bytes.Clone(payload.Data)
			tc.edit(&changed)
			if diffs := Compare(changed, want); !slices.Contains(diffs, tc.want) {
				t.Fatalf("diffs = %v, want %s", diffs, tc.want)
			}
		})
	}
}

func TestTransferRejectsNonCanonicalData(t *testing.T) {
	data := make([]byte, 68)
	copy(data[:4], []byte{0xa9, 0x05, 0x9c, 0xbb})
	for name, changed := range map[string][]byte{
		"short":         data[:67],
		"extra":         append(bytes.Clone(data), 0),
		"selector":      append([]byte{0x09}, data[1:]...),
		"dirty address": func() []byte { b := bytes.Clone(data); b[4] = 1; return b }(),
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := Transfer(changed); !errors.Is(err, ErrMalformedTransfer) {
				t.Fatalf("err = %v, want ErrMalformedTransfer", err)
			}
		})
	}
}

func TestERC20CallClassification(t *testing.T) {
	if c, err := ERC20Call(nil); err != nil || c.Kind != NoData {
		t.Fatalf("empty: %+v, %v", c, err)
	}
	if _, err := ERC20Call([]byte{0xa9, 0x05}); !errors.Is(err, ErrMalformed) {
		t.Fatalf("short selector: %v", err)
	}
	if c, err := ERC20Call([]byte{0xde, 0xad, 0xbe, 0xef, 0x01}); err != nil || c.Kind != UnknownCall {
		t.Fatalf("unknown: %+v, %v", c, err)
	}

	// transferFrom(from, to, amount)
	tf := make([]byte, 4+96)
	copy(tf[:4], []byte{0x23, 0xb8, 0x72, 0xdd})
	tf[35] = 0x0a
	tf[67] = 0x0b
	tf[99] = 0x2a
	c, err := ERC20Call(tf)
	if err != nil || c.Kind != TransferFromCall || c.From != testAddr(0x0a) || c.To != testAddr(0x0b) || c.Amount.String() != "42" {
		t.Fatalf("transferFrom: %+v, %v", c, err)
	}
}
