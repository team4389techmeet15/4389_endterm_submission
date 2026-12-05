package quote

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

var (
	// ErrStakingPaused indicates that Lido staking or Rocket Pool deposits are off.
	ErrStakingPaused = errors.New("quote: staking is paused")
	// ErrAboveStakeLimit indicates an amount above Lido's current stake limit.
	ErrAboveStakeLimit = errors.New("quote: amount is above the current stake limit")
	// ErrDepositBounds indicates a deposit outside the Rocket Pool minimum and maximum.
	ErrDepositBounds = errors.New("quote: deposit is outside the Rocket Pool bounds")
	// ErrDepositPoolMoved indicates that RocketStorage no longer resolves the deposit pool
	// to the pinned address, as after an upgrade.
	ErrDepositPoolMoved = errors.New("quote: the Rocket Pool deposit pool moved")
)

// stake_test.go recomputes each selector and key from its signature or name.
var (
	selectorIsStakingPaused         = [4]byte{0x1e, 0xa7, 0xca, 0x89} // isStakingPaused()
	selectorGetCurrentStakeLimit    = [4]byte{0x60, 0x9c, 0x4c, 0x6c} // getCurrentStakeLimit()
	selectorTokensPerStEth          = [4]byte{0x95, 0x76, 0xa0, 0xc8} // tokensPerStEth()
	selectorGetAddress              = [4]byte{0x21, 0xf8, 0xa7, 0x21} // getAddress(bytes32)
	selectorGetDepositEnabled       = [4]byte{0x6a, 0xda, 0x78, 0x47} // getDepositEnabled()
	selectorGetMinimumDeposit       = [4]byte{0x03, 0x5c, 0xf1, 0x42} // getMinimumDeposit()
	selectorGetDepositFee           = [4]byte{0x0d, 0xe7, 0x05, 0xb5} // getDepositFee()
	selectorGetMaximumDepositAmount = [4]byte{0x1e, 0xdd, 0xb6, 0x26} // getMaximumDepositAmount()
	selectorGetExchangeRate         = [4]byte{0xe6, 0xaa, 0x21, 0x6c} // getExchangeRate()

	// RocketStorage keys: keccak256("contract.address" + name).
	rocketKeyDepositPool     = [32]byte{0x65, 0xdd, 0x92, 0x3d, 0xdf, 0xc8, 0xd8, 0xae, 0x60, 0x88, 0xf8, 0x00, 0x77, 0x20, 0x1d, 0x24, 0x03, 0xcb, 0xd5, 0x65, 0xf0, 0xba, 0x25, 0xe0, 0x98, 0x41, 0xe2, 0x79, 0x9e, 0xc9, 0x0b, 0xb2}
	rocketKeySettingsDeposit = [32]byte{0x87, 0x6d, 0x8a, 0x49, 0x8b, 0x53, 0x41, 0xa6, 0xb5, 0x89, 0x7a, 0x82, 0x39, 0xbf, 0xb0, 0x34, 0x7e, 0x2b, 0x8d, 0x81, 0xfe, 0x94, 0x01, 0xd3, 0x55, 0xc1, 0xe4, 0xb0, 0xec, 0xeb, 0xed, 0xaa}
)

// oneEther is 1e18, the unit of the Rocket Pool deposit fee and of the token rates.
var oneEther = big.NewInt(1_000_000_000_000_000_000)

// LidoStateView is what a Lido stake depends on: whether staking is paused, and the
// current stake limit in wei.
type LidoStateView struct {
	Paused     bool
	StakeLimit core.Units
}

// RocketStateView is what a Rocket Pool deposit depends on, read at one head. DepositPool
// is the address that RocketStorage resolves now, which CheckStake compares with the
// pinned one. FeeBps is the deposit fee in basis points, rounded up, and RETHRate is the
// ETH value of one rETH with 18 decimals.
type RocketStateView struct {
	DepositPool    core.Address
	DepositEnabled bool
	MinDeposit     core.Units
	MaxDeposit     core.Units
	FeeBps         uint32
	RETHRate       core.Units
}

// LidoState reads stETH.isStakingPaused() and stETH.getCurrentStakeLimit().
func LidoState(ctx context.Context, c Caller, lido registry.Lido) (paused bool, stakeLimit core.Units, err error) {
	if c == nil || lido.StETH.IsZero() {
		return false, core.Units{}, ErrInvalid
	}
	if paused, err = readBool(ctx, c, lido.StETH, selectorIsStakingPaused[:]); err != nil {
		return false, core.Units{}, err
	}
	if stakeLimit, err = readUint(ctx, c, lido.StETH, selectorGetCurrentStakeLimit[:]); err != nil {
		return false, core.Units{}, err
	}
	return paused, stakeLimit, nil
}

// WstETHPerStETH reads wstETH.tokensPerStEth(): the wstETH that one stETH wraps into, with
// 18 decimals.
func WstETHPerStETH(ctx context.Context, c Caller, lido registry.Lido) (core.Units, error) {
	if c == nil || lido.WstETH.IsZero() {
		return core.Units{}, ErrInvalid
	}
	return readUint(ctx, c, lido.WstETH, selectorTokensPerStEth[:])
}

// RocketState resolves the deposit pool and the deposit settings through RocketStorage,
// because Rocket Pool says not to hard-code them, and reads the deposit bounds, the fee
// and the rETH rate.
func RocketState(ctx context.Context, c Caller, rp registry.RocketPool) (RocketStateView, error) {
	if c == nil || rp.Storage.IsZero() || rp.RETH.IsZero() {
		return RocketStateView{}, ErrInvalid
	}
	var out RocketStateView
	var err error
	if out.DepositPool, err = readAddress(ctx, c, rp.Storage, slices.Concat(selectorGetAddress[:], rocketKeyDepositPool[:])); err != nil {
		return RocketStateView{}, err
	}
	settings, err := readAddress(ctx, c, rp.Storage, slices.Concat(selectorGetAddress[:], rocketKeySettingsDeposit[:]))
	if err != nil {
		return RocketStateView{}, err
	}
	if out.DepositEnabled, err = readBool(ctx, c, settings, selectorGetDepositEnabled[:]); err != nil {
		return RocketStateView{}, err
	}
	if out.MinDeposit, err = readUint(ctx, c, settings, selectorGetMinimumDeposit[:]); err != nil {
		return RocketStateView{}, err
	}
	fee, err := readUint(ctx, c, settings, selectorGetDepositFee[:])
	if err != nil {
		return RocketStateView{}, err
	}
	if fee.BigInt().Cmp(oneEther) > 0 {
		return RocketStateView{}, fmt.Errorf("%w: deposit fee above 100%%", ErrBadResponse)
	}
	bps := new(big.Int).Mul(fee.BigInt(), big.NewInt(bpsDenominator))
	bps.Add(bps, new(big.Int).Sub(oneEther, big.NewInt(1)))
	out.FeeBps = uint32(bps.Quo(bps, oneEther).Uint64())
	if out.MaxDeposit, err = readUint(ctx, c, out.DepositPool, selectorGetMaximumDepositAmount[:]); err != nil {
		return RocketStateView{}, err
	}
	if out.RETHRate, err = readUint(ctx, c, rp.RETH, selectorGetExchangeRate[:]); err != nil {
		return RocketStateView{}, err
	}
	return out, nil
}

// CheckStake is the pre-check of a staking call. A Lido stake, plain or through wstETH,
// needs staking on and an amount at most the current stake limit. A Rocket Pool deposit
// needs the deposit pool that RocketStorage resolves now to be the pinned one, deposits
// on, and an amount within the minimum and maximum. A wrap of stETH stakes nothing and
// passes. Any other kind is not a staking call.
func CheckStake(kind decode.DefiKind, amount core.Units, lido LidoStateView, rp RocketStateView, pinned registry.RocketPool) error {
	if amount.IsZero() {
		return ErrInvalid
	}
	switch kind {
	case decode.KindLidoSubmit, decode.KindLidoStakeWrap:
		if lido.Paused {
			return ErrStakingPaused
		}
		if amount.Cmp(lido.StakeLimit) > 0 {
			return ErrAboveStakeLimit
		}
		return nil
	case decode.KindRocketPoolDeposit:
		if pinned.DepositPool.IsZero() || rp.DepositPool != pinned.DepositPool {
			return ErrDepositPoolMoved
		}
		if !rp.DepositEnabled {
			return ErrStakingPaused
		}
		if amount.Cmp(rp.MinDeposit) < 0 || amount.Cmp(rp.MaxDeposit) > 0 {
			return ErrDepositBounds
		}
		return nil
	case decode.KindWstETHWrap:
		return nil
	}
	return fmt.Errorf("%w: %q is not a staking call", ErrInvalid, kind)
}

// readBool reads one word that must be 0 or 1.
func readBool(ctx context.Context, c Caller, to core.Address, data []byte) (bool, error) {
	v, err := readUint(ctx, c, to, data)
	if err != nil {
		return false, err
	}
	switch {
	case v.IsZero():
		return false, nil
	case v == core.UnitsFromUint64(1):
		return true, nil
	}
	return false, fmt.Errorf("%w: bool word %s", ErrBadResponse, v)
}

// readAddress reads one word that must hold a non-zero address.
func readAddress(ctx context.Context, c Caller, to core.Address, data []byte) (core.Address, error) {
	out, err := c.CallContract(ctx, to, data)
	if err != nil {
		return core.Address{}, err
	}
	if len(out) != wordSize {
		return core.Address{}, fmt.Errorf("%w: got %d bytes, want %d", ErrBadResponse, len(out), wordSize)
	}
	for _, b := range out[:12] {
		if b != 0 {
			return core.Address{}, fmt.Errorf("%w: address word with high bytes", ErrBadResponse)
		}
	}
	a := core.Address(out[12:])
	if a.IsZero() {
		return core.Address{}, fmt.Errorf("%w: zero address", ErrBadResponse)
	}
	return a, nil
}
