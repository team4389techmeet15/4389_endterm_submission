package app

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"

	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/gmx"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	gmxUSDC                 = mustGMXAddress("0x3253a335E7bFfB4790Aa4C25C4250d206E9b9773")
	gmxLiquidatableSelector = crypto.Keccak256([]byte("isPositionLiquidatable(address,address,bytes32,(address,address,address,address),((uint256,uint256),(uint256,uint256),(uint256,uint256)),bool,bool)"))[:4]
)

type gmxLiquidationReader struct {
	client    *rpc.Client
	close     func()
	block     string
	referral  core.Address
	usdcPrice *big.Int
}

// Compare candidate index prices at one block using the deployed Reader's
// liquidation predicate. Hold the USDC quote constant across the scenarios.
func (a *API) openGMXLiquidationReader(ctx context.Context) (*gmxLiquidationReader, error) {
	quote, err := a.gmxPrice(ctx, gmxUSDC)
	if err != nil {
		return nil, err
	}
	usdc := gmx.ContractPrice(quote, 8, 6)
	if usdc == nil {
		return nil, fmt.Errorf("GMX USDC price unavailable")
	}
	client, closeClient, err := a.openDestinationRPC(ctx, uint64(gmx.ChainID))
	if err != nil {
		return nil, err
	}
	r := &gmxLiquidationReader{client: client, close: closeClient, usdcPrice: usdc}
	if err := r.loadSnapshot(ctx); err != nil {
		closeClient()
		return nil, err
	}
	return r, nil
}

func (r *gmxLiquidationReader) loadSnapshot(ctx context.Context) error {
	raw, err := r.client.Call(ctx, "eth_blockNumber")
	if err != nil {
		return err
	}
	if json.Unmarshal(raw, &r.block) != nil {
		return fmt.Errorf("GMX block response")
	}
	if _, err := hexutil.DecodeUint64(r.block); err != nil {
		return err
	}
	selector := crypto.Keccak256([]byte("referralStorage()"))[:4]
	raw, err = r.client.Call(ctx, "eth_call", map[string]string{"to": gmx.OrderHandler.LowerHex(), "data": hexutil.Encode(selector)}, r.block)
	if err != nil {
		return err
	}
	var encoded string
	if json.Unmarshal(raw, &encoded) != nil {
		return fmt.Errorf("GMX referral storage response")
	}
	addr, err := hexutil.Decode(encoded)
	if err != nil || len(addr) != 32 {
		return fmt.Errorf("GMX referral storage response")
	}
	copy(r.referral[:], addr[12:])
	if r.referral.IsZero() {
		return fmt.Errorf("GMX referral storage unavailable")
	}
	return nil
}

// estimate returns the liquidation price in USD with 8 decimals, or nil when it cannot be
// bracketed.
func (r *gmxLiquidationReader) estimate(ctx context.Context, owner, market, index, collateral core.Address, decimals int, long bool, markUSD *big.Int) *big.Int {
	if collateral != index && collateral != gmxUSDC {
		return nil
	}
	side := gmxUintWord(0)
	if long {
		side = gmxUintWord(1)
	}
	key := crypto.Keccak256(gmxAddrWord(owner), gmxAddrWord(market), gmxAddrWord(collateral), side)
	prefix := append([]byte{}, gmxLiquidatableSelector...)
	for _, word := range [][]byte{gmxAddrWord(gmx.DataStore), gmxAddrWord(r.referral), key, gmxAddrWord(market), gmxAddrWord(index), gmxAddrWord(index), gmxAddrWord(gmxUSDC)} {
		prefix = append(prefix, word...)
	}
	check := func(prices []*big.Int) ([]bool, error) {
		calls := make([]rpc.BatchCall, 0, len(prices))
		for _, usd := range prices {
			price := gmx.ContractPrice(usd, 8, uint8(decimals))
			if price == nil {
				return nil, fmt.Errorf("GMX price outside contract range")
			}
			data := append([]byte{}, prefix...)
			for _, p := range []*big.Int{price, price, price, price, r.usdcPrice, r.usdcPrice} {
				data = append(data, p.FillBytes(make([]byte, 32))...)
			}
			data = append(data, gmxUintWord(1)...)
			data = append(data, gmxUintWord(1)...)
			calls = append(calls, rpc.BatchCall{Method: "eth_call", Args: []any{map[string]string{"to": gmx.Reader.LowerHex(), "data": hexutil.Encode(data)}, r.block}})
		}
		results, err := r.client.CallBatch(ctx, calls)
		if err != nil {
			return nil, err
		}
		liquidatable := make([]bool, len(results))
		for i, result := range results {
			if result.Err != nil {
				return nil, result.Err
			}
			var encoded string
			_ = json.Unmarshal(result.Result, &encoded)
			data, err := hexutil.Decode(encoded)
			if err != nil || len(data) < 64 {
				return nil, fmt.Errorf("GMX liquidation response")
			}
			flag := new(big.Int).SetBytes(data[:32])
			if flag.BitLen() > 1 {
				return nil, fmt.Errorf("GMX liquidation flag")
			}
			liquidatable[i] = flag.Sign() != 0
		}
		return liquidatable, nil
	}
	return gmxFindLiquidationPrice(markUSD, long, check)
}

// Bracket the change from safe to liquidatable. Test several prices per RPC
// round and return the boundary on the liquidatable side.
func gmxFindLiquidationPrice(mark *big.Int, long bool, check func([]*big.Int) ([]bool, error)) *big.Int {
	const subdivisions = 8
	const maxRounds = 10
	cent := big.NewInt(1_000_000)
	lo, hi := new(big.Int).Set(cent), new(big.Int).Mul(mark, big.NewInt(4))
	if hi.Cmp(lo) <= 0 {
		return nil
	}
	edges, err := check([]*big.Int{lo, hi})
	if err != nil || len(edges) != 2 || edges[0] != long || edges[1] == long {
		return nil
	}
	for round := 0; round < maxRounds; round++ {
		width := new(big.Int).Sub(hi, lo)
		if width.Cmp(cent) <= 0 {
			break
		}
		prices := make([]*big.Int, 0, subdivisions-1)
		for i := 1; i < subdivisions; i++ {
			offset := new(big.Int).Mul(width, big.NewInt(int64(i)))
			offset.Div(offset, big.NewInt(subdivisions))
			prices = append(prices, offset.Add(offset, lo))
		}
		flags, err := check(prices)
		if err != nil || len(flags) != len(prices) {
			return nil
		}
		crossed := false
		for i, flag := range flags {
			if flag == long {
				if crossed {
					return nil
				}
				lo = prices[i]
			} else if !crossed {
				hi = prices[i]
				crossed = true
			}
		}
	}
	if new(big.Int).Sub(hi, lo).Cmp(cent) > 0 {
		return nil
	}
	if long {
		return lo
	}
	return hi
}
