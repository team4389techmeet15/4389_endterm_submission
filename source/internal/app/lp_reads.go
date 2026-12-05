package app

import (
	"context"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/lp"
	"accesslayer/internal/trade/price"
	"accesslayer/internal/trade/venue"

	"github.com/ethereum/go-ethereum/crypto"
)

type V3PoolRequest struct {
	Fee uint32 `json:"fee"`
}
type V3PoolState struct {
	Pool      string `json:"pool"`
	Price     string `json:"price"`
	USDC      string `json:"usdc"`
	WETH      string `json:"weth"`
	Liquidity string `json:"liquidity"`
	Tick      int32  `json:"tick"`
	Block     uint64 `json:"block"`
}
type V3QuoteRequest struct {
	Fee      uint32 `json:"fee"`
	AssetIn  string `json:"assetIn"`
	AssetOut string `json:"assetOut"`
	AmountIn string `json:"amountIn"`
}
type V3QuoteView struct {
	AssetOut  string `json:"assetOut"`
	AmountOut string `json:"amountOut"`
	Block     uint64 `json:"block"`
}
type LPListRequest struct {
	Offset uint64 `json:"offset"`
}
type LPPositionView struct {
	TokenID   string `json:"tokenId"`
	Fee       uint32 `json:"fee"`
	TickLower int32  `json:"tickLower"`
	TickUpper int32  `json:"tickUpper"`
	Liquidity string `json:"liquidity"`
	USDC      string `json:"usdc"`
	WETH      string `json:"weth"`
	FeesUSDC  string `json:"feesUsdc"`
	FeesWETH  string `json:"feesWeth"`
}
type LPListView struct {
	Positions []LPPositionView `json:"positions"`
	HasMore   bool             `json:"hasMore"`
	Block     uint64           `json:"block"`
}

func lpPool(v registry.V3TradeVenue, fee uint32) (registry.V3Pool, error) {
	for _, p := range v.Pools {
		if p.Fee == fee {
			return p, nil
		}
	}
	return registry.V3Pool{}, NewError("unsupported_pool", "Choose the 0.01%, 0.05%, 0.3%, or 1% WETH/USDC pool.")
}

func lpRead(ctx context.Context, p *read.ReadPass, target core.Address, words int, sig string, args ...[]byte) ([]byte, error) {
	data := append([]byte{}, crypto.Keccak256([]byte(sig))[:4]...)
	for _, arg := range args {
		data = append(data, arg...)
	}
	out, err := p.CallContract(ctx, target, data)
	if err != nil {
		return nil, err
	}
	if len(out) != words*32 {
		return nil, fmt.Errorf("unexpected %s response", sig)
	}
	return out, nil
}

func (a *API) GetPoolState(ctx context.Context, req V3PoolRequest) (V3PoolState, error) {
	var out V3PoolState
	rt, err := a.openChain(ctx, core.Sepolia)
	if err != nil {
		return out, err
	}
	defer rt.close()
	v, _ := rt.registry.V3TradeVenue()
	pool, err := lpPool(v, req.Fee)
	if err != nil {
		return out, err
	}
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		slot, err := venue.ReadSlot0(ctx, p, pool)
		if err != nil {
			return err
		}
		mark, err := lpPair().HumanFromSqrt(slot.SqrtPriceX96)
		if err != nil {
			return err
		}
		liquidity, err := lpRead(ctx, p, pool.Address, 1, "liquidity()")
		if err != nil {
			return err
		}
		usdc, err := lpRead(ctx, p, pool.Token0, 1, "balanceOf(address)", gmxAddrWord(pool.Address))
		if err != nil {
			return err
		}
		weth, err := lpRead(ctx, p, pool.Token1, 1, "balanceOf(address)", gmxAddrWord(pool.Address))
		if err != nil {
			return err
		}
		out = V3PoolState{Pool: pool.Address.Checksum(), Price: lpUSDText(mark), Tick: slot.Tick,
			Liquidity: new(big.Int).SetBytes(liquidity).String(),
			USDC:      formatBaseString(new(big.Int).SetBytes(usdc).String(), 6), WETH: formatBaseString(new(big.Int).SetBytes(weth).String(), 18)}
		return nil
	})
	if err != nil {
		return V3PoolState{}, mapChainAPIError(err)
	}
	out.Block = head.Number
	return out, nil
}

func (a *API) GetQuote(ctx context.Context, req V3QuoteRequest) (V3QuoteView, error) {
	var out V3QuoteView
	rt, err := a.openChain(ctx, core.Sepolia)
	if err != nil {
		return out, err
	}
	defer rt.close()
	v, _ := rt.registry.V3TradeVenue()
	pool, err := lpPool(v, req.Fee)
	if err != nil {
		return out, err
	}
	asset := func(symbol string) tradeAsset {
		switch strings.ToUpper(strings.TrimSpace(symbol)) {
		case "ETH":
			return tradeAsset{Symbol: "ETH", Decimals: 18, Token: v.WETH9}
		case "WETH", "WETH9":
			return tradeAsset{Symbol: "WETH", Decimals: 18, Token: v.WETH9}
		case "USDC":
			return tradeAsset{Symbol: "USDC", Decimals: 6, Token: pool.Token0}
		default:
			return tradeAsset{}
		}
	}
	in, dst := asset(req.AssetIn), asset(req.AssetOut)
	amount, err := decimalToBase(req.AmountIn, in.Decimals)
	if err != nil || amount.Sign() <= 0 || !pool.Has(in.Token) || !pool.Has(dst.Token) || dst.Token != pool.Other(in.Token) {
		return out, NewError("invalid_quote", "Enter a positive amount and quote WETH or USDC against the other token.")
	}
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		quote, err := venue.ReadQuote(ctx, p, v, pool, in.Token, dst.Token, amount)
		if err != nil {
			return err
		}
		out.AssetOut, out.AmountOut = dst.Symbol, formatBaseString(quote.AmountOut.String(), dst.Decimals)
		return nil
	})
	if err != nil {
		return V3QuoteView{}, mapChainAPIError(err)
	}
	out.Block = head.Number
	return out, nil
}

func (a *API) ListMyPositions(ctx context.Context, req LPListRequest) (LPListView, error) {
	var out LPListView
	if err := a.requireStore(); err != nil {
		return out, err
	}
	wallet, err := a.store.GetWalletState(ctx)
	if err != nil || wallet == nil {
		return out, NewError("wallet_not_set", "Connect or watch a wallet to read its liquidity positions.")
	}
	rt, err := a.openChain(ctx, core.Sepolia)
	if err != nil {
		return out, err
	}
	defer rt.close()
	v, _ := rt.registry.V3TradeVenue()
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		out = LPListView{Positions: []LPPositionView{}}
		countRaw, err := lpRead(ctx, p, lp.Manager(), 1, "balanceOf(address)", gmxAddrWord(wallet.Address))
		if err != nil {
			return err
		}
		count := new(big.Int).SetBytes(countRaw)
		index := new(big.Int).SetUint64(req.Offset)
		for checked := 0; checked < 20 && index.Cmp(count) < 0; checked++ {
			id, err := lpRead(ctx, p, lp.Manager(), 1, "tokenOfOwnerByIndex(address,uint256)", gmxAddrWord(wallet.Address), index.FillBytes(make([]byte, 32)))
			if err != nil {
				return err
			}
			position, err := lpRead(ctx, p, lp.Manager(), 12, "positions(uint256)", id)
			if err != nil {
				return err
			}
			view, err := lpReadPosition(ctx, p, v, new(big.Int).SetBytes(id).String(), position)
			if err != nil {
				return err
			}
			if view.TokenID != "" {
				out.Positions = append(out.Positions, view)
			}
			index.Add(index, big.NewInt(1))
		}
		out.HasMore = index.Cmp(count) < 0
		return nil
	})
	if err != nil {
		return LPListView{}, mapChainAPIError(err)
	}
	out.Block = head.Number
	return out, nil
}

func lpReadPosition(ctx context.Context, p *read.ReadPass, v registry.V3TradeVenue, id string, data []byte) (LPPositionView, error) {
	var out LPPositionView
	at := func(i int) *big.Int { return new(big.Int).SetBytes(data[i*32 : (i+1)*32]) }
	fee := at(4)
	if fee.BitLen() > 24 {
		return out, fmt.Errorf("invalid V3 position fee")
	}
	pool, err := lpPool(v, uint32(fee.Uint64()))
	if err != nil || at(2).Cmp(new(big.Int).SetBytes(pool.Token0[:])) != 0 || at(3).Cmp(new(big.Int).SetBytes(pool.Token1[:])) != 0 {
		return out, nil
	}
	lo, hi := int32(at(5).Int64()), int32(at(6).Int64())
	slot, err := venue.ReadSlot0(ctx, p, pool)
	if err != nil {
		return out, err
	}
	l, err := price.SqrtRatioAtTick(lo)
	if err != nil {
		return out, err
	}
	h, err := price.SqrtRatioAtTick(hi)
	if err != nil || l.Cmp(h) >= 0 {
		return out, fmt.Errorf("invalid V3 position range")
	}
	liquidity := at(7)
	a0, a1 := lpAmounts(liquidity, l, h, slot.SqrtPriceX96)
	fees0, fees1 := at(10), at(11)
	if liquidity.Sign() != 0 {
		if err := lpAccrue(ctx, p, pool, slot.Tick, lo, hi, liquidity, at(8), at(9), fees0, fees1); err != nil {
			return out, err
		}
	}
	out = LPPositionView{TokenID: id, Fee: pool.Fee, TickLower: lo, TickUpper: hi, Liquidity: liquidity.String(),
		USDC: formatBaseString(a0.String(), 6), WETH: formatBaseString(a1.String(), 18),
		FeesUSDC: formatBaseString(fees0.String(), 6), FeesWETH: formatBaseString(fees1.String(), 18)}
	return out, nil
}

func lpAmounts(liquidity, lo, hi, sqrt *big.Int) (*big.Int, *big.Int) {
	clamped := sqrt
	if sqrt.Cmp(lo) < 0 {
		clamped = lo
	}
	if sqrt.Cmp(hi) > 0 {
		clamped = hi
	}
	amount0 := new(big.Int).Sub(hi, clamped)
	amount0.Mul(amount0, liquidity).Lsh(amount0, 96)
	amount0.Div(amount0, new(big.Int).Mul(hi, clamped))
	amount1 := new(big.Int).Sub(clamped, lo)
	amount1.Mul(amount1, liquidity).Rsh(amount1, 96)
	return amount0, amount1
}

func lpAccrue(ctx context.Context, p *read.ReadPass, pool registry.V3Pool, tick, lo, hi int32, liquidity, last0, last1, owed0, owed1 *big.Int) error {
	word := func(t int32) []byte {
		n := big.NewInt(int64(t))
		if t < 0 {
			n.Add(n, new(big.Int).Lsh(big.NewInt(1), 256))
		}
		return n.FillBytes(make([]byte, 32))
	}
	lower, err := lpRead(ctx, p, pool.Address, 8, "ticks(int24)", word(lo))
	if err != nil {
		return err
	}
	upper, err := lpRead(ctx, p, pool.Address, 8, "ticks(int24)", word(hi))
	if err != nil {
		return err
	}
	modulus := new(big.Int).Lsh(big.NewInt(1), 256)
	for i, part := range []struct {
		sig        string
		last, owed *big.Int
	}{
		{"feeGrowthGlobal0X128()", last0, owed0}, {"feeGrowthGlobal1X128()", last1, owed1},
	} {
		raw, err := lpRead(ctx, p, pool.Address, 1, part.sig)
		if err != nil {
			return err
		}
		global := new(big.Int).SetBytes(raw)
		below := new(big.Int).SetBytes(lower[(2+i)*32 : (3+i)*32])
		above := new(big.Int).SetBytes(upper[(2+i)*32 : (3+i)*32])
		if tick < lo {
			below.Sub(global, below)
		}
		if tick >= hi {
			above.Sub(global, above)
		}
		inside := new(big.Int).Sub(global, below)
		inside.Sub(inside, above).Sub(inside, part.last).Mod(inside, modulus)
		inside.Mul(inside, liquidity).Rsh(inside, 128)
		part.owed.Add(part.owed, inside)
	}
	return nil
}

func lpUSDText(r *big.Rat) string {
	if r == nil {
		return "0.00"
	}

	whole, frac, _ := strings.Cut(r.FloatString(2), ".")
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	return whole + "." + frac
}

func parsePriceRatio(s string) (*big.Rat, error) { return price.ParseDecimal(s) }

func lpPair() price.Pair { return price.Pair{Decimals0: 6, Decimals1: 18, BaseIsToken0: false} }
