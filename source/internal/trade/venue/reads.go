package venue

import (
	"bytes"
	"context"
	"errors"
	"math/big"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/trade/price"
)

// Caller runs eth_call against a contract. *read.ReadPass satisfies it, so
// every venue read is pinned to one header-verified block.
type Caller interface {
	CallContract(ctx context.Context, to core.Address, data []byte) ([]byte, error)
}

// ErrNoQuote reports that no allowed pool returned a quote.
var ErrNoQuote = errors.New("venue: no pool quoted this trade")

// Slot0 is the part of a pool's slot0 the trading layer uses.
type Slot0 struct {
	SqrtPriceX96           *big.Int
	Tick                   int32
	ObservationCardinality uint16
}

// ReadSlot0 reads pool.slot0() and checks that the tick matches the sqrt price.
func ReadSlot0(ctx context.Context, c Caller, pool registry.V3Pool) (Slot0, error) {
	out, err := c.CallContract(ctx, pool.Address, SelSlot0[:])
	if err != nil {
		return Slot0{}, err
	}
	if len(out) != 7*word {
		return Slot0{}, errorf("slot0 returned an unexpected length")
	}
	sqrt := new(big.Int).SetBytes(out[0:word])
	tick, ok := wordInt64(out[word : 2*word])
	if !ok || tick < int64(price.MinTick) || tick > int64(price.MaxTick) {
		return Slot0{}, errorf("slot0 tick is malformed")
	}
	card, ok := wordUint64(out[3*word : 4*word])
	if !ok || card > 65535 {
		return Slot0{}, errorf("slot0 cardinality is malformed")
	}
	want, err := price.TickAtSqrtRatio(sqrt)
	if err != nil || int64(want) != tick {
		return Slot0{}, errorf("slot0 tick does not match its sqrt price")
	}
	return Slot0{SqrtPriceX96: sqrt, Tick: int32(tick), ObservationCardinality: uint16(card)}, nil
}

// ReadMeanTick returns the pool's arithmetic mean tick over the last window
// seconds from observe([window, 0]). It fails if the pool's history is shorter.
func ReadMeanTick(ctx context.Context, c Caller, pool registry.V3Pool, window uint32) (int32, error) {
	if window == 0 {
		return 0, errorf("observation window must be positive")
	}
	data := append([]byte{}, SelObserve[:]...)
	data = append(data, uintWord(word)...) // offset of uint32[]
	data = append(data, uintWord(2)...)
	data = append(data, uintWord(uint64(window))...)
	data = append(data, uintWord(0)...)
	out, err := c.CallContract(ctx, pool.Address, data)
	if err != nil {
		return 0, err
	}
	cums, err := parseObserve(out)
	if err != nil {
		return 0, err
	}
	return price.MeanTick(cums[0], cums[1], window)
}

// parseObserve reads (int56[] tickCumulatives, uint160[] secondsPerLiquidity)
// with two elements each, in canonical layout.
func parseObserve(out []byte) ([2]int64, error) {
	var cums [2]int64
	// head(2) + arr1(len + 2) + arr2(len + 2) = 8 words
	if len(out) != 8*word {
		return cums, errorf("observe returned an unexpected length")
	}
	o1, ok1 := wordUint64(out[0:word])
	o2, ok2 := wordUint64(out[word : 2*word])
	if !ok1 || !ok2 || o1 != 2*word || o2 != 5*word {
		return cums, errorf("observe offsets are not canonical")
	}
	if n, ok := wordUint64(out[2*word : 3*word]); !ok || n != 2 {
		return cums, errorf("observe returned the wrong number of cumulatives")
	}
	for i := 0; i < 2; i++ {
		v, ok := wordInt64(out[(3+i)*word : (4+i)*word])
		if !ok || v < -(1<<55) || v >= 1<<55 {
			return cums, errorf("tick cumulative is not an int56")
		}
		cums[i] = v
	}
	return cums, nil
}

// Quote is one QuoterV2 exact-input quote on one pool.
type Quote struct {
	Pool        registry.V3Pool
	AmountOut   *big.Int
	GasEstimate uint64
}

// ReadQuote calls QuoterV2.quoteExactInputSingle for amountIn on pool with no price limit.
func ReadQuote(ctx context.Context, c Caller, v registry.V3TradeVenue, pool registry.V3Pool, tokenIn, tokenOut core.Address, amountIn *big.Int) (Quote, error) {
	if tokenIn == tokenOut || !pool.Has(tokenIn) || !pool.Has(tokenOut) || !positive256(amountIn) {
		return Quote{}, errorf("quote request does not match the pool")
	}
	data := append([]byte{}, SelQuoteExactInput1[:]...)
	data = append(data, addrWord(tokenIn)...)
	data = append(data, addrWord(tokenOut)...)
	data = append(data, bigWord(amountIn)...)
	data = append(data, uintWord(uint64(pool.Fee))...)
	data = append(data, uintWord(0)...)
	out, err := c.CallContract(ctx, v.Quoter, data)
	if err != nil {
		return Quote{}, err
	}
	if len(out) != 4*word {
		return Quote{}, errorf("quote returned an unexpected length")
	}
	gas, ok := wordUint64(out[3*word:])
	if !ok {
		return Quote{}, errorf("quote gas estimate is malformed")
	}
	amountOut := new(big.Int).SetBytes(out[0:word])
	if amountOut.Sign() <= 0 {
		return Quote{}, errorf("quote returned zero output")
	}
	return Quote{Pool: pool, AmountOut: amountOut, GasEstimate: gas}, nil
}

// BestQuote quotes every allowed pool for the pair and returns the largest
// output. Pools that cannot quote (for example with no liquidity in range) are skipped.
func BestQuote(ctx context.Context, c Caller, v registry.V3TradeVenue, tokenIn, tokenOut core.Address, amountIn *big.Int) (Quote, error) {
	var best Quote
	for _, p := range v.PoolsFor(tokenIn, tokenOut) {
		q, err := ReadQuote(ctx, c, v, p, tokenIn, tokenOut, amountIn)
		if err != nil {
			if ctx.Err() != nil {
				return Quote{}, ctx.Err()
			}
			continue
		}
		if best.AmountOut == nil || q.AmountOut.Cmp(best.AmountOut) > 0 {
			best = q
		}
	}
	if best.AmountOut == nil {
		return Quote{}, ErrNoQuote
	}
	return best, nil
}

// wordInt64 reads a sign-extended two's complement int256 word that fits int64.
func wordInt64(w []byte) (int64, bool) {
	if len(w) != word {
		return 0, false
	}
	neg := w[word-8]&0x80 != 0
	fill := byte(0x00)
	if neg {
		fill = 0xff
	}
	if !bytes.Equal(w[:word-8], bytes.Repeat([]byte{fill}, word-8)) {
		return 0, false
	}
	var v uint64
	for _, b := range w[word-8:] {
		v = v<<8 | uint64(b)
	}
	return int64(v), true
}
