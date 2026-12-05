package app

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/core"
	"accesslayer/internal/gmx"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

// gmxMarketName returns the display symbol for a pinned GMX market.
func gmxMarketName(market string) string {
	if strings.EqualFold(market, gmx.BTCMarket.Checksum()) {
		return "BTC"
	}
	return "ETH"
}

// gmxUSDText formats base units as USD with two decimals and thousands commas.
func gmxUSDText(v *big.Int, decimals int) string {
	if v == nil {
		return "0.00"
	}
	r := new(big.Rat).SetFrac(v, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil))
	out := r.FloatString(2)
	whole, frac, _ := strings.Cut(out, ".")
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	if frac == "" {
		frac = "00"
	}
	return whole + "." + frac
}

func gmxTokenText(v *big.Int, decimals int) string {
	if v == nil {
		return "0"
	}
	s := new(big.Rat).SetFrac(v, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)).FloatString(decimals)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}

// GMXPosition is one live position read from GMX's Reader.
type GMXPosition struct {
	Market           string `json:"market"`
	Side             string `json:"side"`
	SizeUSD          string `json:"sizeUsd"`
	Collateral       string `json:"collateral"`
	CollateralAsset  string `json:"collateralAsset"`
	EntryPrice       string `json:"entryPrice"`
	MarkPrice        string `json:"markPrice"`
	PnL              string `json:"pnl"`
	LiquidationPrice string `json:"liquidationPrice"`
	// Health is ok, warning, critical or liquidatable; empty when the liquidation price is
	// unknown. DistancePct is the distance to liquidation in percent of the mark price, and
	// Leverage the size over the collateral value, both with two decimals.
	Health           string `json:"health,omitempty"`
	DistancePct      string `json:"distancePct,omitempty"`
	Leverage         string `json:"leverage,omitempty"`
	sizeUSD          *big.Int
	nativeCollateral bool
	long             bool
	markUSD          *big.Int // 8 decimals
	liquidationUSD   *big.Int // 8 decimals
	health           gmxHealthReport
	key              string // market, collateral token and side: one GMX position
	marketAddr       core.Address
}

var gmxReaderSelector = crypto.Keccak256([]byte("getAccountPositions(address,address,uint256,uint256)"))[:4]

// gmxLivePositions reads the account's open positions from GMX's Reader and
// enriches them with the on-chain index price for entry, mark, and P&L.
func (a *API) gmxLivePositions(ctx context.Context) ([]GMXPosition, error) {
	return a.readGMXPositions(ctx, true)
}

func (a *API) readGMXPositions(ctx context.Context, includeLiquidation bool) ([]GMXPosition, error) {
	ws, e := a.store.GetWalletState(ctx)
	if e != nil || ws == nil {
		return nil, fmt.Errorf("wallet")
	}
	args := append([]byte{}, gmxReaderSelector...)
	for _, w := range [][]byte{gmxAddrWord(gmx.DataStore), gmxAddrWord(ws.Address), gmxUintWord(0), gmxUintWord(20)} {
		args = append(args, w...)
	}
	raw, e := a.destinationCall(ctx, 421614, "eth_call", map[string]string{"to": gmx.Reader.LowerHex(), "data": hexutil.Encode(args)}, "latest")
	if e != nil {
		return nil, e
	}
	var q string
	if json.Unmarshal(raw, &q) != nil {
		return nil, fmt.Errorf("reader response")
	}
	b, _ := hexutil.Decode(q)
	if len(b) < 64 {
		return nil, fmt.Errorf("reader response")
	}
	word := func(off int) *big.Int { return new(big.Int).SetBytes(b[off : off+32]) }
	arrayOff := int(word(0).Int64())
	if arrayOff != 32 {
		return nil, fmt.Errorf("reader response")
	}
	n := int(word(arrayOff).Int64())
	stride, layoutErr := gmxPositionStride(b)
	if layoutErr != nil {
		return nil, fmt.Errorf("reader response")
	}
	out := []GMXPosition{}
	var liquidation *gmxLiquidationReader
	if includeLiquidation && n > 0 {
		liquidation, _ = a.openGMXLiquidationReader(ctx)
		if liquidation != nil {
			defer liquidation.close()
		}
	}
	for i := 0; i < n; i++ {
		base := arrayOff + 32 + i*stride
		if base+stride > len(b) {
			break
		}
		at := func(k int) *big.Int { return word(base + k*32) }
		sizeUsd := at(3)
		sizeTokens := at(4)
		collateral := at(5)
		if sizeUsd.Sign() <= 0 || sizeTokens.Sign() <= 0 {
			continue
		}
		marketAddr := common.BytesToAddress(at(1).Bytes())
		if marketAddr != common.Address(gmx.ETHMarket) && marketAddr != common.Address(gmx.BTCMarket) {
			continue
		}
		market := "ETH"
		indexDecimals := 18
		indexToken := gmx.WETH
		if marketAddr == common.Address(gmx.BTCMarket) {
			market = "BTC"
			indexDecimals = 8
			indexToken = mustGMXAddress("0xF79cE1Cf38A09D572b021B4C5548b75A14082F12")
		}
		collateralToken := core.Address(common.BytesToAddress(at(2).Bytes()))
		native := collateralToken == gmx.WETH
		collText, collAsset := collateral.String(), "base units ("+common.BytesToAddress(at(2).Bytes()).Hex()+")"
		if native {
			collText, collAsset = gmxTokenText(collateral, 18), "ETH"
		}
		sizeUSD := gmxUSDText(sizeUsd, 30)
		entryDen := new(big.Int).Mul(sizeTokens, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(30-indexDecimals)), nil))
		entry := new(big.Rat).SetFrac(sizeUsd, entryDen)
		markText, pnlText := "", ""
		markUSD, priceErr := a.gmxPrice(ctx, indexToken)
		if priceErr == nil && markUSD.Sign() > 0 {
			mark := new(big.Rat).SetFrac(markUSD, big.NewInt(1e8))
			diff := new(big.Rat).Sub(new(big.Rat).Quo(mark, entry), big.NewRat(1, 1))
			if at(stride/32-1).Sign() == 0 {
				diff.Neg(diff)
			}
			pnl := diff.Mul(diff, new(big.Rat).SetFrac(sizeUsd, new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil)))
			markText, pnlText = mark.FloatString(2), pnl.FloatString(2)
			if !strings.HasPrefix(pnlText, "-") {
				pnlText = "+" + pnlText
			}
		}
		side := "Long"
		if at(stride/32-1).Sign() == 0 {
			side = "Short"
		}
		long := side == "Long"
		pos := GMXPosition{
			Market: market, Side: side, SizeUSD: sizeUSD, Collateral: collText,
			CollateralAsset: collAsset, sizeUSD: sizeUsd, nativeCollateral: native, EntryPrice: entry.FloatString(2), MarkPrice: markText, PnL: pnlText,
			long: long, key: market + "/" + collateralToken.Checksum() + "/" + strings.ToLower(side), marketAddr: core.Address(marketAddr),
		}
		if markText != "" {
			pos.markUSD = markUSD
			if native {
				pos.Leverage = gmxLeverageText(sizeUsd, collateral, markUSD)
			}
		}
		if liquidation != nil && markText != "" {
			if price := liquidation.estimate(ctx, ws.Address, core.Address(marketAddr), indexToken, collateralToken, indexDecimals, long, markUSD); price != nil {
				pos.liquidationUSD = price
				pos.LiquidationPrice = gmxUSDText(price, 8)
				if r, ok := gmxHealth(markUSD, price, long); ok {
					pos.health, pos.Health, pos.DistancePct = r, r.Level, gmxPercentText(r.DistanceBps)
				}
			}
		}
		out = append(out, pos)
	}
	return out, nil
}

var _ = core.Address{}

func gmxAddrWord(a core.Address) []byte { w := make([]byte, 32); copy(w[12:], a[:]); return w }
func gmxUintWord(n uint64) []byte       { return new(big.Int).SetUint64(n).FillBytes(make([]byte, 32)) }
