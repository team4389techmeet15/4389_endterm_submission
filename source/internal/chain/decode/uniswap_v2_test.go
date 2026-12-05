package decode

import (
	"bytes"
	"math/big"
	"strings"
	"testing"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

func v2Fixture(t *testing.T) (registry.V2Venue, core.Address, core.Address) {
	t.Helper()
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := reg.V2Venue()
	usdc, okTok := reg.BySymbol("USDC")
	if !ok || !okTok {
		t.Fatal("Sepolia has no V2 venue or USDC")
	}
	return v, usdc.Address, core.Address{0x12, 0x34}
}

// v2Words is swapExactETHForTokens's calldata, assembled word by word
// apart from the builder: minOut, path offset, to, deadline, len, path.
func v2Words(minOut int64, offset int, to core.Address, deadline uint64, n int, path ...core.Address) []byte {
	out := []byte{0x7f, 0xf3, 0x6a, 0xb5}
	out = append(out, encInt(int(minOut))...)
	out = append(out, encInt(offset)...)
	out = append(out, encAddress(to)...)
	out = append(out, encInt(int(deadline))...)
	out = append(out, encInt(n)...)
	for _, a := range path {
		out = append(out, encAddress(a)...)
	}
	return out
}

func TestReadV2Swap(t *testing.T) {
	v, usdc, me := v2Fixture(t)
	value := core.UnitsFromUint64(1e15)
	good := v2Words(31_000_000, 128, me, 1_800_000_000, 2, v.WETH, usdc)
	got, diffs := ReadV2Swap(v.Router, value, good, v, usdc, me)
	if len(diffs) != 0 || got.MinOut.Cmp(big.NewInt(31_000_000)) != 0 || got.Deadline != 1_800_000_000 {
		t.Fatalf("good call: %+v %v", got, diffs)
	}

	highBytes := bytes.Clone(good)
	highBytes[4+2*wordSize] = 1 // the recipient word's high bytes
	other := core.Address{0x99}
	for name, tc := range map[string]struct {
		to    core.Address
		value core.Units
		data  []byte
		want  string
	}{
		"other router":       {other, value, good, "not the V2 router"},
		"no ETH":             {v.Router, core.Units{}, good, "sells no ETH"},
		"other selector":     {v.Router, value, append([]byte{0x38, 0xed, 0x17, 0x39}, good[4:]...), "not swapExactETHForTokens"},
		"trailing byte":      {v.Router, value, append(bytes.Clone(good), 0), "not swapExactETHForTokens"},
		"zero minimum":       {v.Router, value, v2Words(0, 128, me, 1_800_000_000, 2, v.WETH, usdc), "minimum out is zero"},
		"path moved":         {v.Router, value, v2Words(1, 160, me, 1_800_000_000, 2, v.WETH, usdc), "not in place"},
		"paid to another":    {v.Router, value, v2Words(1, 128, other, 1_800_000_000, 2, v.WETH, usdc), "not paid to the sender"},
		"dirty address word": {v.Router, value, highBytes, "not paid to the sender"},
		"no deadline":        {v.Router, value, v2Words(1, 128, me, 0, 2, v.WETH, usdc), "deadline"},
		"three-token length": {v.Router, value, v2Words(1, 128, me, 1_800_000_000, 3, v.WETH, usdc), "not two tokens"},
		"not from WETH":      {v.Router, value, v2Words(1, 128, me, 1_800_000_000, 2, other, usdc), "start at WETH"},
		"other token":        {v.Router, value, v2Words(1, 128, me, 1_800_000_000, 2, v.WETH, other), "end at the token"},
	} {
		t.Run(name, func(t *testing.T) {
			_, diffs := ReadV2Swap(tc.to, tc.value, tc.data, v, usdc, me)
			if !strings.Contains(strings.Join(diffs, "; "), tc.want) {
				t.Fatalf("diffs %v, want one with %q", diffs, tc.want)
			}
		})
	}
	if _, diffs := ReadV2Swap(v.Router, value, good, v, v.WETH, me); len(diffs) == 0 {
		t.Fatal("buying WETH read as a swap")
	}
	if !IsV2SwapCall(good) || IsV2SwapCall(good[:3]) {
		t.Fatal("IsV2SwapCall")
	}
}

// The answer of getAmountsOut(0.001 ETH, [WETH, USDC]) on Sepolia's
// Router02, read 2026-11-24.
func TestV2AmountsOut(t *testing.T) {
	in := core.UnitsFromUint64(1e15)
	ret := bytes.Join([][]byte{encInt(32), encInt(2), encUnits(in), encInt(0x1df218f)}, nil)
	out, err := V2AmountsOut(ret, in)
	if err != nil || out.Cmp(big.NewInt(31_400_335)) != 0 {
		t.Fatalf("V2AmountsOut = %v, %v", out, err)
	}
	if _, err := V2AmountsOut(ret, core.UnitsFromUint64(2e15)); err == nil {
		t.Fatal("another amount in accepted")
	}
	if _, err := V2AmountsOut(ret[:3*wordSize], in); err == nil {
		t.Fatal("short answer accepted")
	}
	three := bytes.Join([][]byte{encInt(32), encInt(3), encUnits(in), encInt(1), encInt(2)}, nil)
	if _, err := V2AmountsOut(three, in); err == nil {
		t.Fatal("three amounts accepted")
	}
}
