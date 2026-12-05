package build

import (
	"encoding/hex"
	"errors"
	"testing"

	"accesslayer/internal/core"
)

var (
	testWETH = core.Address{0xff, 0xf9, 0x97, 0x67, 0x82, 0xd4, 0x6c, 0xc0, 0x56, 0x30, 0xd1, 0xf6, 0xeb, 0xab, 0x18, 0xb2, 0x32, 0x4d, 0x6b, 0x14}
	testUSDC = core.Address{0x1c, 0x7d, 0x4b, 0x19, 0x6c, 0xb0, 0xc7, 0xb0, 0x1d, 0x74, 0x3f, 0xbc, 0x61, 0x16, 0xa9, 0x02, 0x37, 0x9c, 0x72, 0x38}
)

// The quote call that Sepolia's Router02 answered on 2026-11-24.
func TestV2AmountsOutCall(t *testing.T) {
	got, err := V2AmountsOutCall(core.UnitsFromUint64(1e15), testWETH, testUSDC)
	want := "d06ca61f" +
		"00000000000000000000000000000000000000000000000000038d7ea4c68000" +
		"0000000000000000000000000000000000000000000000000000000000000040" +
		"0000000000000000000000000000000000000000000000000000000000000002" +
		"000000000000000000000000fff9976782d46cc05630d1f6ebab18b2324d6b14" +
		"0000000000000000000000001c7d4b196cb0c7b01d743fbc6116a902379c7238"
	if err != nil || hex.EncodeToString(got) != want {
		t.Fatalf("V2AmountsOutCall =\n%x, %v\nwant\n%s", got, err, want)
	}
}

func TestV2SwapCall(t *testing.T) {
	me := core.Address{0x12, 0x34}
	got, err := V2SwapCall(core.UnitsFromUint64(31_000_000), testWETH, testUSDC, me, 1_800_000_000)
	want := "7ff36ab5" +
		"0000000000000000000000000000000000000000000000000000000001d905c0" + // minOut
		"0000000000000000000000000000000000000000000000000000000000000080" + // path offset
		"0000000000000000000000001234000000000000000000000000000000000000" + // to
		"000000000000000000000000000000000000000000000000000000006b49d200" + // deadline
		"0000000000000000000000000000000000000000000000000000000000000002" +
		"000000000000000000000000fff9976782d46cc05630d1f6ebab18b2324d6b14" +
		"0000000000000000000000001c7d4b196cb0c7b01d743fbc6116a902379c7238"
	if err != nil || hex.EncodeToString(got) != want {
		t.Fatalf("V2SwapCall =\n%x, %v\nwant\n%s", got, err, want)
	}
	one := core.UnitsFromUint64(1)
	for name, call := range map[string]func() ([]byte, error){
		"zero minimum":  func() ([]byte, error) { return V2SwapCall(core.Units{}, testWETH, testUSDC, me, 1) },
		"no recipient":  func() ([]byte, error) { return V2SwapCall(one, testWETH, testUSDC, core.Address{}, 1) },
		"no deadline":   func() ([]byte, error) { return V2SwapCall(one, testWETH, testUSDC, me, 0) },
		"WETH for WETH": func() ([]byte, error) { return V2SwapCall(one, testWETH, testWETH, me, 1) },
		"zero quote":    func() ([]byte, error) { return V2AmountsOutCall(core.Units{}, testWETH, testUSDC) },
	} {
		if _, err := call(); !errors.Is(err, ErrSwap) {
			t.Errorf("%s: err %v, want ErrSwap", name, err)
		}
	}
}
