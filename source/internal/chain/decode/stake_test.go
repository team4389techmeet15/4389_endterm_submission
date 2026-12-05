package decode

import (
	"errors"
	"strings"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
)

const (
	defiStETH       = "0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84"
	defiWstETH      = "0x7f39C581F595B53c5cb19bD0b3f8dA6c935E2Ca0"
	defiDepositPool = "0xCE15294273CFb9D9b628F4D61636623decDF4fdC"
)

// The staking vectors were recorded with the pinned cast 1.10.0 on 2026-11-27:
//
//	cast calldata "submit(address)" 0x0000000000000000000000000000000000000000
//	cast calldata "wrap(uint256)" 1000000000000000000
//	cast calldata "deposit()"
//
// unwrap(uint256) is the same layout as wrap; its selector is keccak256("unwrap(uint256)")[:4],
// which the layout test recomputes.
var stakeVectors = []defiVector{
	{
		name: "lido_submit", target: defiStETH, value: "1000000000000000000",
		hex: "a1903eab" + "0000000000000000000000000000000000000000000000000000000000000000",
		want: DefiCall{
			Kind: KindLidoSubmit, Target: defiAddr(defiStETH),
			ValueWei: defiUnits("1000000000000000000"), Amount: defiUnits("1000000000000000000"),
		},
		words: []string{""},
	},
	{
		name: "lido_stake_wrap", target: defiWstETH, value: "1000000000000000000", hex: "",
		want: DefiCall{
			Kind: KindLidoStakeWrap, Target: defiAddr(defiWstETH),
			ValueWei: defiUnits("1000000000000000000"), Amount: defiUnits("1000000000000000000"),
		},
	},
	{
		name: "wsteth_wrap", target: defiWstETH, value: "0",
		hex: "ea598cb0" + "0000000000000000000000000000000000000000000000000de0b6b3a7640000",
		want: DefiCall{
			Kind: KindWstETHWrap, Target: defiAddr(defiWstETH), Token: defiAddr(defiStETH),
			Amount: defiUnits("1000000000000000000"),
		},
		words: []string{"Amount"},
	},
	{
		name: "wsteth_unwrap", target: defiWstETH, value: "0",
		hex:   "de0e9a3e" + "0000000000000000000000000000000000000000000000000de0b6b3a7640000",
		want:  DefiCall{Kind: KindWstETHUnwrap, Target: defiAddr(defiWstETH), Amount: defiUnits("1000000000000000000")},
		words: []string{"Amount"},
	},
	{
		name: "rocketpool_deposit", target: defiDepositPool, value: "1000000000000000000", hex: "d0e30db0",
		want: DefiCall{
			Kind: KindRocketPoolDeposit, Target: defiAddr(defiDepositPool),
			ValueWei: defiUnits("1000000000000000000"), Amount: defiUnits("1000000000000000000"),
		},
	},
}

func TestStakeRoundTrip(t *testing.T) {
	protocols, tokens := defiRegistries(t)
	targets := NewTargets(protocols, tokens)
	if protocols.RocketPool.DepositPool != defiAddr(defiDepositPool) {
		t.Fatalf("the vectors name deposit pool %s, the list pins %s", defiDepositPool, protocols.RocketPool.DepositPool.Checksum())
	}
	for _, v := range stakeVectors {
		got, err := DecodeCall(v.payload(t), targets)
		if err != nil || got != v.want {
			t.Fatalf("%s: decoded %+v, %v\nwant %+v", v.name, got, err, v.want)
		}
		if err := CheckOwnProceeds(got, defiAddr(defiOwner)); err != nil {
			t.Fatalf("%s: CheckOwnProceeds: %v", v.name, err)
		}
		if err := CheckTargets(got, protocols, tokens); err != nil {
			t.Fatalf("%s: CheckTargets: %v", v.name, err)
		}
	}
}

// TestDecodeKeysOnTarget sends the same deposit() bytes with value to WETH, to the Rocket
// Pool deposit pool and to other targets: only the target tells the two calls apart.
func TestDecodeKeysOnTarget(t *testing.T) {
	protocols, tokens := defiRegistries(t)
	targets := NewTargets(protocols, tokens)
	deposit := chain.Payload{
		ChainID: core.Anvil, From: defiAddr(defiOwner), Value: defiUnits("1000000000000000000"),
		Data: []byte{0xd0, 0xe3, 0x0d, 0xb0},
	}
	for to, want := range map[core.Address]DefiKind{
		protocols.WETH:                   KindWETHDeposit,
		protocols.RocketPool.DepositPool: KindRocketPoolDeposit,
	} {
		p := deposit
		p.To = to
		got, err := DecodeCall(p, targets)
		if err != nil || got.Kind != want || got.Target != to || got.ValueWei != p.Value {
			t.Errorf("deposit() to %s = %+v, %v, want %s", to.Checksum(), got, err, want)
		}
	}
	for name, to := range map[string]core.Address{
		"stETH":           protocols.Lido.StETH,
		"wstETH":          protocols.Lido.WstETH,
		"rETH":            protocols.RocketPool.RETH,
		"RocketStorage":   protocols.RocketPool.Storage,
		"a stranger":      defiAddr(defiStranger),
		"the swap router": protocols.UniswapV3.Router02,
	} {
		p := deposit
		p.To = to
		if got, err := DecodeCall(p, targets); !errors.Is(err, ErrUnknownCall) {
			t.Errorf("deposit() to %s = %+v, %v, want ErrUnknownCall", name, got, err)
		}
	}
}

func TestLidoSubmitRefusesReferral(t *testing.T) {
	targets := defiTargets(t)
	for _, at := range []int{4 + 31, 4 + 12, 4} {
		p := vectorByName(t, "lido_submit").payload(t)
		p.Data[at] = 0x01
		if got, err := DecodeCall(p, targets); !errors.Is(err, ErrMalformed) || !strings.Contains(err.Error(), "referral must be the zero address") {
			t.Errorf("referral byte %d: %+v, %v", at, got, err)
		}
	}
	noValue := vectorByName(t, "lido_submit").payload(t)
	noValue.Value = core.ZeroUnits()
	if _, err := DecodeCall(noValue, targets); !errors.Is(err, ErrMalformed) {
		t.Fatalf("submit without value: %v", err)
	}
}

func TestStakeWrapOnlyToWstETH(t *testing.T) {
	protocols, tokens := defiRegistries(t)
	targets := NewTargets(protocols, tokens)
	stake := vectorByName(t, "lido_stake_wrap").payload(t)
	for name, to := range map[string]core.Address{
		"WETH":         protocols.WETH,
		"stETH":        protocols.Lido.StETH,
		"deposit pool": protocols.RocketPool.DepositPool,
		"USDC":         defiAddr(defiUSDC),
	} {
		p := stake
		p.To = to
		if got, err := DecodeCall(p, targets); !errors.Is(err, ErrMalformed) {
			t.Errorf("empty data with value to %s = %+v, %v, want ErrMalformed", name, got, err)
		}
	}
	stranger := stake
	stranger.To = defiAddr(defiStranger)
	if _, err := DecodeCall(stranger, targets); !errors.Is(err, ErrUnknownCall) {
		t.Fatalf("empty data to a stranger: %v, want ErrUnknownCall", err)
	}
	noValue := stake
	noValue.Value = core.ZeroUnits()
	if _, err := DecodeCall(noValue, targets); !errors.Is(err, ErrMalformed) {
		t.Fatalf("empty data without value to wstETH: %v", err)
	}
}

func TestWrapRefusesValue(t *testing.T) {
	targets := defiTargets(t)
	p := vectorByName(t, "wsteth_wrap").payload(t)
	p.Value = core.UnitsFromUint64(1)
	if got, err := DecodeCall(p, targets); !errors.Is(err, ErrMalformed) || !strings.Contains(err.Error(), "must not carry value") {
		t.Fatalf("wrap with value: %+v, %v", got, err)
	}
	zero := vectorByName(t, "wsteth_wrap").payload(t)
	copy(zero.Data[4:], make([]byte, 32))
	if _, err := DecodeCall(zero, targets); !errors.Is(err, ErrMalformed) {
		t.Fatalf("wrap of zero: %v", err)
	}
}

func TestStakeCheckTargets(t *testing.T) {
	protocols, tokens := defiRegistries(t)
	stranger := defiAddr(defiStranger)
	for name, tc := range map[string]struct {
		vector string
		edit   func(*DefiCall)
		why    string
	}{
		"submit to another contract": {"lido_submit", func(c *DefiCall) { c.Target = stranger }, "target is not the registry stETH"},
		"stake wrap elsewhere":       {"lido_stake_wrap", func(c *DefiCall) { c.Target = protocols.Lido.StETH }, "target is not the registry wstETH"},
		"wrap elsewhere":             {"wsteth_wrap", func(c *DefiCall) { c.Target = stranger }, "target is not the registry wstETH"},
		"wrap of another token":      {"wsteth_wrap", func(c *DefiCall) { c.Token = defiAddr(defiUSDC) }, "wrap does not spend the registry stETH"},
		"unwrap elsewhere":           {"wsteth_unwrap", func(c *DefiCall) { c.Target = stranger }, "target is not the registry wstETH"},
		"deposit elsewhere":          {"rocketpool_deposit", func(c *DefiCall) { c.Target = stranger }, "target is not the registry deposit pool"},
	} {
		c := vectorByName(t, tc.vector).want
		if err := CheckTargets(c, protocols, tokens); err != nil {
			t.Fatalf("%s: unchanged call refused: %v", name, err)
		}
		tc.edit(&c)
		if err := CheckTargets(c, protocols, tokens); !errors.Is(err, ErrForeignTarget) || !strings.Contains(err.Error(), tc.why) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.why)
		}
	}
	sepolia, _ := defiRegistries(t)
	sepolia.Lido, sepolia.RocketPool = nil, nil
	for _, v := range stakeVectors {
		if err := CheckTargets(v.want, sepolia, tokens); !errors.Is(err, ErrForeignTarget) {
			t.Errorf("%s on a list without staking: %v", v.name, err)
		}
	}
}
