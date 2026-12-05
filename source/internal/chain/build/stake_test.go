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

// Recorded with the pinned cast 1.10.0 on 2026-11-27:
//
//	cast calldata "submit(address)" 0x0000000000000000000000000000000000000000
//	cast calldata "wrap(uint256)" 1000000000000000000
//	cast calldata "deposit()"
const (
	castLidoSubmit = "a1903eab0000000000000000000000000000000000000000000000000000000000000000"
	castWstETHWrap = "ea598cb00000000000000000000000000000000000000000000000000de0b6b3a7640000"
	// unwrap(uint256): keccak256("unwrap(uint256)")[:4] with the same argument word.
	castWstETHUnwrap = "de0e9a3e0000000000000000000000000000000000000000000000000de0b6b3a7640000"
	castDeposit      = "d0e30db0"
)

func TestStakeBuildersRoundTrip(t *testing.T) {
	protocols, tokens, targets := swapTargets(t)
	owner := mustAddr(t, defiOwner)
	one := mustUnits(t, "1000000000000000000")
	steth, wsteth, pool := protocols.Lido.StETH, protocols.Lido.WstETH, protocols.RocketPool.DepositPool
	submit, err := build.LidoSubmit(core.Anvil, owner, steth, one)
	if err != nil {
		t.Fatal(err)
	}
	stakeWrap, err := build.LidoStakeWrap(core.Anvil, owner, wsteth, one)
	if err != nil {
		t.Fatal(err)
	}
	wrap, err := build.WstETHWrap(core.Anvil, owner, wsteth, one)
	if err != nil {
		t.Fatal(err)
	}
	unwrap, err := build.WstETHUnwrap(core.Anvil, owner, wsteth, one)
	if err != nil {
		t.Fatal(err)
	}
	deposit, err := build.RocketDeposit(core.Anvil, owner, pool, one)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		payload chain.Payload
		to      core.Address
		cast    string
		value   core.Units
		want    decode.DefiCall
	}{
		{"lido submit", submit, steth, castLidoSubmit, one, decode.DefiCall{Kind: decode.KindLidoSubmit, Target: steth, ValueWei: one, Amount: one}},
		{"lido stake wrap", stakeWrap, wsteth, "", one, decode.DefiCall{Kind: decode.KindLidoStakeWrap, Target: wsteth, ValueWei: one, Amount: one}},
		{"wsteth wrap", wrap, wsteth, castWstETHWrap, core.ZeroUnits(), decode.DefiCall{Kind: decode.KindWstETHWrap, Target: wsteth, Token: steth, Amount: one}},
		{"wsteth unwrap", unwrap, wsteth, castWstETHUnwrap, core.ZeroUnits(), decode.DefiCall{Kind: decode.KindWstETHUnwrap, Target: wsteth, Amount: one}},
		{"rocket deposit", deposit, pool, castDeposit, one, decode.DefiCall{Kind: decode.KindRocketPoolDeposit, Target: pool, ValueWei: one, Amount: one}},
	} {
		want, _ := hex.DecodeString(tc.cast)
		if !bytes.Equal(tc.payload.Data, want) || (tc.cast == "" && len(tc.payload.Data) != 0) {
			t.Fatalf("%s calldata\n got %x\nwant %x", tc.name, tc.payload.Data, want)
		}
		if tc.payload.To != tc.to || tc.payload.From != owner || tc.payload.Value != tc.value || tc.payload.ChainID != core.Anvil {
			t.Fatalf("%s envelope = %+v", tc.name, tc.payload)
		}
		got, err := decode.DecodeCall(tc.payload, targets)
		if err != nil || got != tc.want {
			t.Fatalf("%s decoded %+v, %v\nwant %+v", tc.name, got, err, tc.want)
		}
		if err := decode.CheckTargets(got, protocols, tokens); err != nil {
			t.Fatalf("%s: CheckTargets: %v", tc.name, err)
		}
	}
}

func TestStakeBuildersRefuseInvalidInputs(t *testing.T) {
	from := mustAddr(t, defiOwner)
	target := mustAddr(t, "0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84")
	one, zero, maxUnits := mustUnits(t, "1"), core.ZeroUnits(), mustUnits(t, uint256Max)
	var none core.Address
	for name, call := range map[string]func() (chain.Payload, error){
		"submit mainnet":      func() (chain.Payload, error) { return build.LidoSubmit(core.Mainnet, from, target, one) },
		"submit zero value":   func() (chain.Payload, error) { return build.LidoSubmit(core.Anvil, from, target, zero) },
		"submit max value":    func() (chain.Payload, error) { return build.LidoSubmit(core.Anvil, from, target, maxUnits) },
		"submit zero target":  func() (chain.Payload, error) { return build.LidoSubmit(core.Anvil, from, none, one) },
		"submit zero sender":  func() (chain.Payload, error) { return build.LidoSubmit(core.Anvil, none, target, one) },
		"stake wrap zero":     func() (chain.Payload, error) { return build.LidoStakeWrap(core.Anvil, from, target, zero) },
		"stake wrap to self":  func() (chain.Payload, error) { return build.LidoStakeWrap(core.Anvil, from, from, one) },
		"wrap zero":           func() (chain.Payload, error) { return build.WstETHWrap(core.Anvil, from, target, zero) },
		"wrap max":            func() (chain.Payload, error) { return build.WstETHWrap(core.Anvil, from, target, maxUnits) },
		"wrap unknown chain":  func() (chain.Payload, error) { return build.WstETHWrap(core.ChainID(137), from, target, one) },
		"unwrap zero":         func() (chain.Payload, error) { return build.WstETHUnwrap(core.Anvil, from, target, zero) },
		"unwrap max":          func() (chain.Payload, error) { return build.WstETHUnwrap(core.Anvil, from, target, maxUnits) },
		"deposit zero":        func() (chain.Payload, error) { return build.RocketDeposit(core.Anvil, from, target, zero) },
		"deposit zero target": func() (chain.Payload, error) { return build.RocketDeposit(core.Anvil, from, none, one) },
	} {
		payload, err := call()
		if !errors.Is(err, build.ErrInvalidCall) || payload.Data != nil || !payload.Value.IsZero() {
			t.Errorf("%s: payload %+v, err = %v, want ErrInvalidCall", name, payload, err)
		}
	}
}
