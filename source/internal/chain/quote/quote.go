// Package quote reads Uniswap v3 and V2 quotes, Aave v3 account data, and ERC-20
// balances and allowances through a pinned eth_call reader. It never dials and
// never chooses a block: the caller supplies the reader, and with it the head
// that every read is pinned to.
//
// Trust limit: every answer is an eth_call to the user's RPC with no state
// proof, so a lying RPC can deflate a quote, hide the good fee tiers behind a
// revert so that the worst pool wins, or inflate an exact-output quote, and the
// local simulation agrees because the fork reads the same RPC. MinOut and MaxIn
// hold on chain, but only relative to the quoted amount, so the loss is bounded
// by the amount the swap sells and not by a market price. The mitigation is a
// verified-read profile, in which a light client checks each read against
// consensus before this package sees it.
package quote

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

var (
	// ErrInvalid indicates a request with a zero, oversized, or contradictory field.
	ErrInvalid = errors.New("quote: invalid request")
	// ErrNoRoute indicates that no pinned fee tier has a pool that can fill the swap.
	ErrNoRoute = errors.New("quote: no usable pool for this pair")
	// ErrBadResponse indicates a contract answer of the wrong size.
	ErrBadResponse = errors.New("quote: malformed contract response")
)

// Caller runs one eth_call at the head its owner has pinned and verified.
// *read.ReadPass satisfies it. A contract revert must match read.ErrReverted.
type Caller interface {
	CallContract(ctx context.Context, to core.Address, data []byte) ([]byte, error)
}

const (
	wordSize = 32
	// bpsDenominator is 100% in basis points.
	bpsDenominator = 10_000
)

// quote_test.go recomputes each selector from the signature in its comment.
var (
	selectorQuoteExactInputSingle          = [4]byte{0xc6, 0xa5, 0x02, 0x6a} // quoteExactInputSingle((address,address,uint256,uint24,uint160))
	selectorQuoteExactOutputSingle         = [4]byte{0xbd, 0x21, 0x70, 0x4a} // quoteExactOutputSingle((address,address,uint256,uint24,uint160))
	selectorGetUserAccountData             = [4]byte{0xbf, 0x92, 0x85, 0x7c} // getUserAccountData(address)
	selectorGetReserveData                 = [4]byte{0x35, 0xea, 0x6a, 0x75} // getReserveData(address)
	selectorGetUserConfiguration           = [4]byte{0x44, 0x17, 0xa5, 0x83} // getUserConfiguration(address)
	selectorGetUserEMode                   = [4]byte{0xed, 0xdf, 0x1b, 0x79} // getUserEMode(address)
	selectorGetEModeCategoryCollateralCfg  = [4]byte{0xb2, 0x86, 0xf4, 0x67} // getEModeCategoryCollateralConfig(uint8)
	selectorGetEModeCategoryCollateralBits = [4]byte{0xb0, 0x77, 0x1d, 0xba} // getEModeCategoryCollateralBitmap(uint8)
	selectorGetEModeCategoryData           = [4]byte{0x6c, 0x6f, 0x6a, 0xe1} // getEModeCategoryData(uint8)
	selectorAddressesProvider              = [4]byte{0x05, 0x42, 0x97, 0x5c} // ADDRESSES_PROVIDER()
	selectorGetPriceOracle                 = [4]byte{0xfc, 0xa5, 0x13, 0xa8} // getPriceOracle()
	selectorGetAssetPrice                  = [4]byte{0xb3, 0x59, 0x6f, 0x07} // getAssetPrice(address)
	selectorBalanceOf                      = [4]byte{0x70, 0xa0, 0x82, 0x31} // balanceOf(address)
	selectorAllowance                      = [4]byte{0xdd, 0x62, 0xed, 0x3e} // allowance(address,address)
	selectorGetAmountsOut                  = [4]byte{0xd0, 0x6c, 0xa6, 0x1f} // getAmountsOut(uint256,address[])
	selectorGetAmountsIn                   = [4]byte{0x1f, 0x00, 0xca, 0x74} // getAmountsIn(uint256,address[])
)

// Quote is the best single-pool Uniswap v3 price found across the pinned fee
// tiers. An exact-input quote sets AmountOut from the given AmountIn, and an
// exact-output quote sets AmountIn from the given AmountOut.
type Quote struct {
	Fee       uint32
	AmountIn  core.Units
	AmountOut core.Units
}

// UniswapExactIn asks QuoterV2.quoteExactInputSingle for each pinned fee tier
// and returns the tier with the largest output. The first tier wins a tie. A
// tier with no pool, a reverting quote, or a zero output is skipped. Any other
// read failure is returned, because a skipped tier could hide a better price.
func UniswapExactIn(ctx context.Context, c Caller, uni registry.UniswapV3, tokenIn, tokenOut core.Address, amountIn core.Units) (Quote, error) {
	fee, amountOut, err := bestTier(ctx, c, uni, selectorQuoteExactInputSingle, tokenIn, tokenOut, amountIn, 1)
	if err != nil {
		return Quote{}, err
	}
	return Quote{Fee: fee, AmountIn: amountIn, AmountOut: amountOut}, nil
}

// UniswapExactOut asks QuoterV2.quoteExactOutputSingle for each pinned fee
// tier and returns the tier with the smallest input. The first tier wins a
// tie. Tiers are skipped and failures returned as in UniswapExactIn.
func UniswapExactOut(ctx context.Context, c Caller, uni registry.UniswapV3, tokenIn, tokenOut core.Address, amountOut core.Units) (Quote, error) {
	fee, amountIn, err := bestTier(ctx, c, uni, selectorQuoteExactOutputSingle, tokenIn, tokenOut, amountOut, -1)
	if err != nil {
		return Quote{}, err
	}
	return Quote{Fee: fee, AmountIn: amountIn, AmountOut: amountOut}, nil
}

// bestTier quotes every fee tier and keeps the quoted amount that compares
// with the best so far as prefer says: 1 keeps the largest, -1 the smallest.
func bestTier(ctx context.Context, c Caller, uni registry.UniswapV3, selector [4]byte, tokenIn, tokenOut core.Address, amount core.Units, prefer int) (uint32, core.Units, error) {
	if c == nil || uni.QuoterV2.IsZero() || len(uni.FeeTiers) == 0 ||
		tokenIn.IsZero() || tokenOut.IsZero() || tokenIn == tokenOut || amount.IsZero() {
		return 0, core.Units{}, ErrInvalid
	}
	var (
		bestFee uint32
		best    core.Units
		found   bool
	)
	for _, fee := range uni.FeeTiers {
		// Both quoter structs are (tokenIn, tokenOut, amount, fee, sqrtPriceLimitX96 = 0).
		data := slices.Concat(selector[:], addressWord(tokenIn), addressWord(tokenOut), unitsWord(amount), uint64Word(uint64(fee)), uint64Word(0))
		out, err := c.CallContract(ctx, uni.QuoterV2, data)
		if errors.Is(err, read.ErrReverted) {
			continue
		}
		if err != nil {
			return 0, core.Units{}, err
		}
		// QuoterV2 returns (amount, sqrtPriceX96After, initializedTicksCrossed, gasEstimate).
		words, err := returnWords(out, 4)
		if err != nil {
			return 0, core.Units{}, err
		}
		quoted := words[0]
		if quoted.IsZero() {
			continue
		}
		if !found || quoted.Cmp(best) == prefer {
			bestFee, best, found = fee, quoted, true
		}
	}
	if !found {
		return 0, core.Units{}, ErrNoRoute
	}
	return bestFee, best, nil
}

// V2AmountsOut asks the V2 router's getAmountsOut(amountIn, path) for a two-token path and
// returns the amount out. The answer must be exactly the uint256[] of that path: offset 32,
// length 2, amountIn, then the amount out. A reverting quote or a zero output means the
// pair cannot fill the swap.
func V2AmountsOut(ctx context.Context, c Caller, v2 registry.UniswapV2, amountIn core.Units, path [2]core.Address) (core.Units, error) {
	if c == nil || v2.Router02.IsZero() || amountIn.IsZero() || amountIn == maxUint256 ||
		path[0].IsZero() || path[1].IsZero() || path[0] == path[1] {
		return core.Units{}, ErrInvalid
	}
	data := slices.Concat(selectorGetAmountsOut[:], unitsWord(amountIn), uint64Word(2*wordSize),
		uint64Word(2), addressWord(path[0]), addressWord(path[1]))
	out, err := c.CallContract(ctx, v2.Router02, data)
	if errors.Is(err, read.ErrReverted) {
		return core.Units{}, fmt.Errorf("%w: %w", ErrNoRoute, err)
	}
	if err != nil {
		return core.Units{}, err
	}
	w, err := returnWords(out, 4)
	if err != nil {
		return core.Units{}, err
	}
	if w[0] != core.UnitsFromUint64(wordSize) || w[1] != core.UnitsFromUint64(2) || w[2] != amountIn {
		return core.Units{}, fmt.Errorf("%w: getAmountsOut is not the array of the path", ErrBadResponse)
	}
	if w[3].IsZero() {
		return core.Units{}, ErrNoRoute
	}
	return w[3], nil
}

// V2AmountsIn asks a V2 router's getAmountsIn(amountOut, path) for a two-token path and
// returns the amount in that buys amountOut. The answer must be exactly the uint256[] of
// that path: offset 32, length 2, the amount in, then amountOut. A reverting quote, as for a
// pair too shallow for amountOut, or a zero input means the pair cannot fill it.
func V2AmountsIn(ctx context.Context, c Caller, router core.Address, amountOut core.Units, path [2]core.Address) (core.Units, error) {
	if c == nil || router.IsZero() || amountOut.IsZero() || amountOut == maxUint256 ||
		path[0].IsZero() || path[1].IsZero() || path[0] == path[1] {
		return core.Units{}, ErrInvalid
	}
	data := slices.Concat(selectorGetAmountsIn[:], unitsWord(amountOut), uint64Word(2*wordSize),
		uint64Word(2), addressWord(path[0]), addressWord(path[1]))
	out, err := c.CallContract(ctx, router, data)
	if errors.Is(err, read.ErrReverted) {
		return core.Units{}, fmt.Errorf("%w: %w", ErrNoRoute, err)
	}
	if err != nil {
		return core.Units{}, err
	}
	w, err := returnWords(out, 4)
	if err != nil {
		return core.Units{}, err
	}
	if w[0] != core.UnitsFromUint64(wordSize) || w[1] != core.UnitsFromUint64(2) || w[3] != amountOut {
		return core.Units{}, fmt.Errorf("%w: getAmountsIn is not the array of the path", ErrBadResponse)
	}
	if w[2].IsZero() {
		return core.Units{}, ErrNoRoute
	}
	return w[2], nil
}

// maxUint256 is never an explicit amount.
var maxUint256 = func() core.Units {
	u, err := core.UnitsFromBigInt(new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1)))
	if err != nil {
		panic("quote: uint256 max: " + err.Error())
	}
	return u
}()

// Account is one user's position as Pool.getUserAccountData reports it.
// The three Base amounts are in the pool's base currency unit, and LTV and
// LiquidationThreshold are basis points. HealthFactor has 18 decimals and is
// uint256 max when the user has no debt.
type Account struct {
	CollateralBase       core.Units
	DebtBase             core.Units
	AvailableBorrowsBase core.Units
	LiquidationThreshold core.Units
	LTV                  core.Units
	HealthFactor         core.Units
}

// AaveAccount reads pool.getUserAccountData(user).
func AaveAccount(ctx context.Context, c Caller, pool, user core.Address) (Account, error) {
	if c == nil || pool.IsZero() || user.IsZero() {
		return Account{}, ErrInvalid
	}
	out, err := c.CallContract(ctx, pool, slices.Concat(selectorGetUserAccountData[:], addressWord(user)))
	if err != nil {
		return Account{}, err
	}
	w, err := returnWords(out, 6)
	if err != nil {
		return Account{}, err
	}
	return Account{
		CollateralBase:       w[0],
		DebtBase:             w[1],
		AvailableBorrowsBase: w[2],
		LiquidationThreshold: w[3],
		LTV:                  w[4],
		HealthFactor:         w[5],
	}, nil
}

// AaveWithdrawState holds the per-reserve collateral flag, effective liquidation
// threshold (in basis points, including active eMode), and Aave oracle price
// (in the pool's base currency, 8-decimal USD on Ethereum mainnet/forks) needed
// to project an account's post-withdrawal health factor on an Aave v3 pool.
type AaveWithdrawState struct {
	UsingAsCollateral    bool
	LiquidationThreshold core.Units
	AssetPriceBase       core.Units
}

// AaveReserveWithdrawState reads reserve configuration, user collateral bitmap,
// active eMode override, and the Aave price oracle for one reserve on pool.
// When the user does not use the reserve as collateral (or its effective
// liquidation threshold is zero), AssetPriceBase is zero and no oracle read runs.
func AaveReserveWithdrawState(ctx context.Context, c Caller, pool, asset, user core.Address) (AaveWithdrawState, error) {
	if c == nil || pool.IsZero() || asset.IsZero() || user.IsZero() {
		return AaveWithdrawState{}, ErrInvalid
	}
	resOut, err := c.CallContract(ctx, pool, slices.Concat(selectorGetReserveData[:], addressWord(asset)))
	if err != nil {
		return AaveWithdrawState{}, err
	}
	if len(resOut) < 15*wordSize || len(resOut)%wordSize != 0 {
		return AaveWithdrawState{}, fmt.Errorf("%w: getReserveData returned %d bytes", ErrBadResponse, len(resOut))
	}
	aToken, err := addressFromWord(resOut, 8)
	if err != nil || aToken.IsZero() {
		return AaveWithdrawState{}, fmt.Errorf("%w: asset is not an Aave reserve", ErrBadResponse)
	}
	config := new(big.Int).SetBytes(resOut[:wordSize])
	idBig := new(big.Int).SetBytes(resOut[7*wordSize : 8*wordSize])
	if !idBig.IsUint64() || idBig.Uint64() >= 128 {
		return AaveWithdrawState{}, fmt.Errorf("%w: reserve id out of range", ErrBadResponse)
	}
	reserveID := int(idBig.Uint64())
	ltBps := new(big.Int).And(new(big.Int).Rsh(new(big.Int).Set(config), 16), big.NewInt(0xffff)).Uint64()
	if ltBps > bpsDenominator {
		return AaveWithdrawState{}, fmt.Errorf("%w: reserve liquidation threshold %d", ErrBadResponse, ltBps)
	}

	userCfg, err := readUint(ctx, c, pool, slices.Concat(selectorGetUserConfiguration[:], addressWord(user)))
	if err != nil {
		return AaveWithdrawState{}, err
	}
	if userCfg.BigInt().Bit(2*reserveID+1) == 0 {
		return AaveWithdrawState{UsingAsCollateral: false}, nil
	}

	eMode, err := readUint(ctx, c, pool, slices.Concat(selectorGetUserEMode[:], addressWord(user)))
	if err != nil {
		return AaveWithdrawState{}, err
	}
	if !eMode.IsZero() {
		eModeBig := eMode.BigInt()
		if !eModeBig.IsUint64() || eModeBig.Uint64() > 255 {
			return AaveWithdrawState{}, fmt.Errorf("%w: eMode category out of range", ErrBadResponse)
		}
		catID := eModeBig.Uint64()
		var inEMode bool
		bitmap, bErr := readUint(ctx, c, pool, slices.Concat(selectorGetEModeCategoryCollateralBits[:], uint64Word(catID)))
		switch {
		case bErr == nil:
			inEMode = bitmap.BigInt().Bit(reserveID) == 1
		case errors.Is(bErr, read.ErrReverted):
			// Pre-v3.2 Aave pools store the single eMode category ID in reserve config bits 168..175.
			inEMode = new(big.Int).And(new(big.Int).Rsh(new(big.Int).Set(config), 168), big.NewInt(0xff)).Uint64() == catID
		default:
			return AaveWithdrawState{}, bErr
		}
		if inEMode {
			eLT, eErr := readAaveEModeLT(ctx, c, pool, catID)
			if eErr != nil {
				return AaveWithdrawState{}, eErr
			}
			ltBps = eLT
		}
	}

	if ltBps == 0 {
		return AaveWithdrawState{UsingAsCollateral: true}, nil
	}

	price, err := AaveAssetPrice(ctx, c, pool, asset)
	if err != nil {
		return AaveWithdrawState{}, err
	}
	return AaveWithdrawState{
		UsingAsCollateral:    true,
		LiquidationThreshold: core.UnitsFromUint64(ltBps),
		AssetPriceBase:       price,
	}, nil
}

// AaveAssetPrice reads asset's price in the pool's base currency (8-decimal USD on Ethereum
// mainnet/forks) through the pinned pool's ADDRESSES_PROVIDER() -> getPriceOracle() ->
// getAssetPrice(asset) chain.
func AaveAssetPrice(ctx context.Context, c Caller, pool, asset core.Address) (core.Units, error) {
	if c == nil || pool.IsZero() || asset.IsZero() {
		return core.Units{}, ErrInvalid
	}
	provider, err := readAddress(ctx, c, pool, selectorAddressesProvider[:])
	if err != nil {
		return core.Units{}, err
	}
	oracle, err := readAddress(ctx, c, provider, selectorGetPriceOracle[:])
	if err != nil {
		return core.Units{}, err
	}
	price, err := readUint(ctx, c, oracle, slices.Concat(selectorGetAssetPrice[:], addressWord(asset)))
	if err != nil {
		return core.Units{}, err
	}
	if price.IsZero() {
		return core.Units{}, fmt.Errorf("%w: zero Aave oracle price", ErrBadResponse)
	}
	return price, nil
}

func readAaveEModeLT(ctx context.Context, c Caller, pool core.Address, catID uint64) (uint64, error) {
	out, err := c.CallContract(ctx, pool, slices.Concat(selectorGetEModeCategoryCollateralCfg[:], uint64Word(catID)))
	if err == nil {
		w, err := returnWords(out, 3)
		if err != nil {
			return 0, err
		}
		lt := w[1].BigInt()
		if !lt.IsUint64() || lt.Uint64() > bpsDenominator {
			return 0, fmt.Errorf("%w: eMode liquidation threshold out of range", ErrBadResponse)
		}
		return lt.Uint64(), nil
	}
	if !errors.Is(err, read.ErrReverted) {
		return 0, err
	}
	// Pre-v3.2 fallback: getEModeCategoryData(uint8) returns a dynamic struct whose
	// ABI encoding places offset 0x20 in word 0, ltv in word 1, and liquidationThreshold in word 2.
	out, err = c.CallContract(ctx, pool, slices.Concat(selectorGetEModeCategoryData[:], uint64Word(catID)))
	if err != nil {
		return 0, err
	}
	if len(out) < 4*wordSize || len(out)%wordSize != 0 {
		return 0, fmt.Errorf("%w: getEModeCategoryData returned %d bytes", ErrBadResponse, len(out))
	}
	offset := new(big.Int).SetBytes(out[:wordSize])
	if !offset.IsUint64() || offset.Uint64() != wordSize {
		return 0, fmt.Errorf("%w: unexpected getEModeCategoryData offset", ErrBadResponse)
	}
	lt := new(big.Int).SetBytes(out[2*wordSize : 3*wordSize])
	if !lt.IsUint64() || lt.Uint64() > bpsDenominator {
		return 0, fmt.Errorf("%w: legacy eMode liquidation threshold out of range", ErrBadResponse)
	}
	return lt.Uint64(), nil
}

func addressFromWord(out []byte, wordIdx int) (core.Address, error) {
	off := wordIdx * wordSize
	if off < 0 || off+wordSize > len(out) {
		return core.Address{}, ErrBadResponse
	}
	for _, b := range out[off : off+12] {
		if b != 0 {
			return core.Address{}, fmt.Errorf("%w: dirty address padding", ErrBadResponse)
		}
	}
	var a core.Address
	copy(a[:], out[off+12:off+wordSize])
	return a, nil
}

// ERC20Balance reads token.balanceOf(owner). The token may be any contract,
// for example a pinned aToken or variable debt token.
func ERC20Balance(ctx context.Context, c Caller, token, owner core.Address) (core.Units, error) {
	if c == nil || token.IsZero() || owner.IsZero() {
		return core.Units{}, ErrInvalid
	}
	return readUint(ctx, c, token, slices.Concat(selectorBalanceOf[:], addressWord(owner)))
}

// ERC20Allowance reads token.allowance(owner, spender).
func ERC20Allowance(ctx context.Context, c Caller, token, owner, spender core.Address) (core.Units, error) {
	if c == nil || token.IsZero() || owner.IsZero() || spender.IsZero() {
		return core.Units{}, ErrInvalid
	}
	return readUint(ctx, c, token, slices.Concat(selectorAllowance[:], addressWord(owner), addressWord(spender)))
}

// MinOut returns the least output to accept for a quoted amountOut and a
// slippage tolerance in basis points: amountOut * (10000 - bps) / 10000,
// rounded down, and never below 1, so a swap is never built with a zero minimum.
func MinOut(amountOut core.Units, slippageBps uint32) (core.Units, error) {
	if amountOut.IsZero() || slippageBps >= bpsDenominator {
		return core.Units{}, ErrInvalid
	}
	v := amountOut.BigInt()
	v.Mul(v, big.NewInt(int64(bpsDenominator-slippageBps)))
	v.Quo(v, big.NewInt(bpsDenominator))
	if v.Sign() == 0 {
		v.SetInt64(1)
	}
	return core.UnitsFromBigInt(v)
}

// MaxIn returns the most input to allow for a quoted amountIn and a slippage
// tolerance in basis points: amountIn * (10000 + bps) / 10000, rounded up.
// A result above uint256 is refused.
func MaxIn(amountIn core.Units, slippageBps uint32) (core.Units, error) {
	if amountIn.IsZero() || slippageBps >= bpsDenominator {
		return core.Units{}, ErrInvalid
	}
	v := amountIn.BigInt()
	v.Mul(v, big.NewInt(int64(bpsDenominator+slippageBps)))
	v.Add(v, big.NewInt(bpsDenominator-1))
	v.Quo(v, big.NewInt(bpsDenominator))
	out, err := core.UnitsFromBigInt(v)
	if err != nil {
		return core.Units{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return out, nil
}

func readUint(ctx context.Context, c Caller, to core.Address, data []byte) (core.Units, error) {
	out, err := c.CallContract(ctx, to, data)
	if err != nil {
		return core.Units{}, err
	}
	w, err := returnWords(out, 1)
	if err != nil {
		return core.Units{}, err
	}
	return w[0], nil
}

// returnWords splits return data that must be exactly n uint256 words.
func returnWords(out []byte, n int) ([]core.Units, error) {
	if len(out) != n*wordSize {
		return nil, fmt.Errorf("%w: got %d bytes, want %d", ErrBadResponse, len(out), n*wordSize)
	}
	words := make([]core.Units, n)
	for i := range words {
		u, err := core.UnitsFromBigInt(new(big.Int).SetBytes(out[i*wordSize : (i+1)*wordSize]))
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrBadResponse, err)
		}
		words[i] = u
	}
	return words, nil
}

func addressWord(a core.Address) []byte {
	w := make([]byte, wordSize)
	copy(w[wordSize-len(a):], a[:])
	return w
}

func unitsWord(u core.Units) []byte {
	w := make([]byte, wordSize)
	u.BigInt().FillBytes(w)
	return w
}

func uint64Word(v uint64) []byte {
	w := make([]byte, wordSize)
	binary.BigEndian.PutUint64(w[wordSize-8:], v)
	return w
}
