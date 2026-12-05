package lending

import (
	"errors"
	"testing"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
)

func TestReservesAreSepoliaOnly(t *testing.T) {
	all, err := Reserves(core.Sepolia)
	if err != nil || len(all) != 3 {
		t.Fatalf("Reserves = %d, %v", len(all), err)
	}
	for _, chain := range []core.ChainID{core.Anvil, core.ChainID(1), core.ChainID(421614)} {
		if _, err := Reserves(chain); err == nil {
			t.Errorf("chain %d has lending reserves", chain)
		}
	}
	if _, err := Reserve(core.Sepolia, "DAI"); !errors.Is(err, ErrUnknownReserve) {
		t.Errorf("DAI: %v", err)
	}
	usdc, _ := Sepolia(core.Sepolia)
	if usdc.Symbol != "USDC" || usdc.Decimals != 6 {
		t.Errorf("Sepolia() = %+v", usdc)
	}
}

// TestBuildDecodesIndependently checks every built call against the bridge's
// independent decoder in internal/chain/decode.
func TestBuildDecodesIndependently(t *testing.T) {
	owner := core.Address{19: 0x42}
	amount := core.UnitsFromUint64(1_234_567)
	all, _ := Reserves(core.Sepolia)
	for _, m := range all {
		for _, action := range []string{"approve", "supply", "withdraw"} {
			to, data, err := Build(m, action, owner, amount)
			if err != nil {
				t.Fatalf("%s %s: %v", m.Symbol, action, err)
			}
			call, err := decode.AaveV3Call(data)
			if err != nil || call.Action != action || call.Amount.Cmp(amount.BigInt()) != 0 {
				t.Fatalf("%s %s: decoded %+v, %v", m.Symbol, action, call, err)
			}
			switch action {
			case "approve":
				if to != m.Underlying || call.Spender != m.Pool {
					t.Errorf("%s approve: to %s spender %s", m.Symbol, to.Checksum(), call.Spender.Checksum())
				}
			default:
				if to != m.Pool || call.Asset != m.Underlying || call.Beneficiary != owner {
					t.Errorf("%s %s: to %s asset %s beneficiary %s", m.Symbol, action, to.Checksum(), call.Asset.Checksum(), call.Beneficiary.Checksum())
				}
			}
		}
	}
}

func TestBuildRefusals(t *testing.T) {
	m, _ := Reserve(core.Sepolia, "WETH")
	owner := core.Address{19: 1}
	forged := m
	forged.Pool = core.Address{19: 0xee}
	cases := map[string]func() error{
		"unlisted market": func() error { _, _, err := Build(forged, "supply", owner, core.UnitsFromUint64(1)); return err },
		"zero amount":     func() error { _, _, err := Build(m, "supply", owner, core.ZeroUnits()); return err },
		"zero signer":     func() error { _, _, err := Build(m, "supply", core.Address{}, core.UnitsFromUint64(1)); return err },
		"borrow":          func() error { _, _, err := Build(m, "borrow", owner, core.UnitsFromUint64(1)); return err },
	}
	for name, f := range cases {
		if f() == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
