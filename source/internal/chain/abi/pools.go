package abi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"accesslayer/internal/core"
)

// Uniswap pools and pairs are created by their factory, and almost none is verified on its
// own. A pool counts as verified when the pinned factory names it: Go asks the pool for its
// tokens and fee, then asks the factory for the pool of those tokens and fee, and the answer
// must be the pool itself. A contract can claim any tokens, but only the factory's own
// record decides, so the pinned pool ABI below is used only for a real pool.

// MatchFactory marks a contract that a pinned factory created and names.
const MatchFactory Match = "pinned_factory"

// Factories are the pinned factories of the active network; a zero address is absent.
type Factories struct {
	UniswapV3, UniswapV2 core.Address
}

var errNotFactoryMade = errors.New("abi: not made by a pinned factory")

const uniswapV3PoolABI = `[
{"type":"function","name":"factory","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"address"}]},
{"type":"function","name":"token0","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"address"}]},
{"type":"function","name":"token1","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"address"}]},
{"type":"function","name":"fee","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"uint24"}]},
{"type":"function","name":"tickSpacing","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"int24"}]},
{"type":"function","name":"liquidity","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"uint128"}]},
{"type":"function","name":"maxLiquidityPerTick","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"uint128"}]},
{"type":"function","name":"slot0","stateMutability":"view","inputs":[],"outputs":[
 {"name":"sqrtPriceX96","type":"uint160"},{"name":"tick","type":"int24"},{"name":"observationIndex","type":"uint16"},
 {"name":"observationCardinality","type":"uint16"},{"name":"observationCardinalityNext","type":"uint16"},
 {"name":"feeProtocol","type":"uint8"},{"name":"unlocked","type":"bool"}]},
{"type":"function","name":"feeGrowthGlobal0X128","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"uint256"}]},
{"type":"function","name":"feeGrowthGlobal1X128","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"uint256"}]},
{"type":"function","name":"protocolFees","stateMutability":"view","inputs":[],"outputs":[{"name":"token0","type":"uint128"},{"name":"token1","type":"uint128"}]},
{"type":"function","name":"ticks","stateMutability":"view","inputs":[{"name":"tick","type":"int24"}],"outputs":[
 {"name":"liquidityGross","type":"uint128"},{"name":"liquidityNet","type":"int128"},{"name":"feeGrowthOutside0X128","type":"uint256"},
 {"name":"feeGrowthOutside1X128","type":"uint256"},{"name":"tickCumulativeOutside","type":"int56"},
 {"name":"secondsPerLiquidityOutsideX128","type":"uint160"},{"name":"secondsOutside","type":"uint32"},{"name":"initialized","type":"bool"}]}]`

const uniswapV3FactoryABI = `[{"type":"function","name":"getPool","stateMutability":"view",
 "inputs":[{"name":"tokenA","type":"address"},{"name":"tokenB","type":"address"},{"name":"fee","type":"uint24"}],
 "outputs":[{"name":"pool","type":"address"}]}]`

const uniswapV2PairABI = `[
{"type":"function","name":"factory","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"address"}]},
{"type":"function","name":"token0","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"address"}]},
{"type":"function","name":"token1","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"address"}]},
{"type":"function","name":"getReserves","stateMutability":"view","inputs":[],"outputs":[
 {"name":"reserve0","type":"uint112"},{"name":"reserve1","type":"uint112"},{"name":"blockTimestampLast","type":"uint32"}]},
{"type":"function","name":"totalSupply","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"uint256"}]},
{"type":"function","name":"kLast","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"uint256"}]},
{"type":"function","name":"price0CumulativeLast","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"uint256"}]},
{"type":"function","name":"price1CumulativeLast","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"uint256"}]}]`

const uniswapV2FactoryABI = `[{"type":"function","name":"getPair","stateMutability":"view",
 "inputs":[{"name":"tokenA","type":"address"},{"name":"tokenB","type":"address"}],
 "outputs":[{"name":"pair","type":"address"}]}]`

// CheckFactoryPool counts addr as verified when a pinned Uniswap factory names it as one of
// its pools (v3) or pairs (v2). It returns a Checked with the pinned ABI, or ok false.
func CheckFactoryPool(ctx context.Context, r Reader, f Factories, addr core.Address) (Checked, bool, error) {
	c, err := Inspect(ctx, r, addr)
	if err != nil {
		return Checked{}, false, err
	}
	kinds := []struct {
		factory           core.Address
		name, pool, maker string
		fee               bool
	}{
		{f.UniswapV3, "UniswapV3Pool", uniswapV3PoolABI, uniswapV3FactoryABI, true},
		{f.UniswapV2, "UniswapV2Pair", uniswapV2PairABI, uniswapV2FactoryABI, false},
	}
	for _, k := range kinds {
		if k.factory.IsZero() {
			continue
		}
		err := madeBy(ctx, r, addr, k.factory, json.RawMessage(k.pool), json.RawMessage(k.maker), k.fee)
		if errors.Is(err, errNotFactoryMade) {
			continue
		}
		if err != nil {
			return Checked{}, false, err
		}
		fns, err := Functions(json.RawMessage(k.pool))
		if err != nil {
			return Checked{}, false, err
		}
		v := Verification{Match: MatchFactory, Name: k.name, ABI: json.RawMessage(k.pool), CodeHash: c.CodeHash}
		return Checked{Contract: c, Source: v, Logic: v, Verified: true, Functions: fns}, true, nil
	}
	return Checked{}, false, nil
}

// madeBy reports whether factory's record names addr for the tokens (and fee) addr claims.
func madeBy(ctx context.Context, r Reader, addr, factory core.Address, poolABI, factoryABI json.RawMessage, withFee bool) error {
	read := func(at core.Address, abiJSON json.RawMessage, name string, args ...string) (Output, error) {
		fn, err := View(abiJSON, name)
		if err != nil {
			return Output{}, err
		}
		data, err := EncodeView(abiJSON, fn, args)
		if err != nil {
			return Output{}, err
		}
		ret, err := r.CallContract(ctx, at, data)
		if err != nil {
			// A contract without the function is not a pool of this kind.
			return Output{}, errNotFactoryMade
		}
		outs, err := DecodeView(abiJSON, fn, ret)
		if err != nil || len(outs) != 1 {
			return Output{}, errNotFactoryMade
		}
		return outs[0], nil
	}
	claimed, err := read(addr, poolABI, "factory")
	if err != nil {
		return err
	}
	if claimed.Address == nil || *claimed.Address != factory {
		return errNotFactoryMade
	}
	t0, err := read(addr, poolABI, "token0")
	if err != nil {
		return err
	}
	t1, err := read(addr, poolABI, "token1")
	if err != nil {
		return err
	}
	if t0.Address == nil || t1.Address == nil {
		return errNotFactoryMade
	}
	args := []string{t0.Address.LowerHex(), t1.Address.LowerHex()}
	maker := "getPair"
	if withFee {
		fee, err := read(addr, poolABI, "fee")
		if err != nil {
			return err
		}
		if fee.Int == nil {
			return errNotFactoryMade
		}
		args, maker = append(args, fee.Int.String()), "getPool"
	}
	named, err := read(factory, factoryABI, maker, args...)
	if err != nil {
		return fmt.Errorf("abi: the pinned factory did not answer %s: %w", maker, err)
	}
	if named.Address == nil || *named.Address != addr {
		return errNotFactoryMade
	}
	return nil
}
