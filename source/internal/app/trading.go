package app

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/trade/pnl"
	"accesslayer/internal/trade/venue"
)

// Trading API (DA-84). Positions are
// read only: they replay verified fills from the local ledger and mark them
// to a QuoterV2 exit quote at one header-verified block.

const tradeQuote = "ETH"

type GetPositionsRequest struct{}

type positionView struct {
	Asset    string `json:"asset"`
	Decimals uint8  `json:"decimals"`
	// Held is the wallet balance in base units, including holdings with no recorded cost.
	Held string `json:"held"`
	// Tracked is the quantity bought through recorded fills and not yet sold.
	Tracked   string `json:"tracked"`
	Untracked string `json:"untracked"`
	// Quote amounts are wei (the quote asset is ETH).
	CostWei       string `json:"costWei"`
	ExitValueWei  string `json:"exitValueWei,omitempty"`
	UnrealizedWei string `json:"unrealizedWei,omitempty"`
	RealizedWei   string `json:"realizedWei"`
	FeesWei       string `json:"feesWei"`
	// Prices are asset per ETH, as plain decimals.
	EntryPrice string `json:"entryPrice,omitempty"`
	MarkPrice  string `json:"markPrice,omitempty"`
	Fills      int    `json:"fills"`
}

type GetPositionsResponse struct {
	ChainID   uint64         `json:"chainId"`
	Quote     string         `json:"quote"`
	Block     uint64         `json:"block"`
	Positions []positionView `json:"positions"`
	Skipped   int            `json:"skipped"`
}

// GetPositions returns the wallet's positions and P&L against ETH on the active chain.
func (a *API) GetPositions(ctx context.Context, _ GetPositionsRequest) (GetPositionsResponse, error) {
	if err := a.requireStore(); err != nil {
		return GetPositionsResponse{}, err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return GetPositionsResponse{}, err
	}
	if ws == nil {
		return GetPositionsResponse{}, NewError("wallet_not_set", "Connect or watch an account before reading positions.")
	}
	rt, err := a.openChain(ctx, 0)
	if err != nil {
		return GetPositionsResponse{}, paymentError(err)
	}
	defer rt.close()
	return a.positions(ctx, rt.reader, rt.registry, ws.Address)
}

func (a *API) positions(ctx context.Context, reader *read.Reader, reg registry.Registry, owner core.Address) (GetPositionsResponse, error) {
	v, ok := reg.V3TradeVenue()
	if !ok {
		return GetPositionsResponse{}, NewError("trading_unavailable", "Trading is available on Sepolia only.")
	}
	stored, err := a.store.ListTradeFills(ctx, reg.ChainID, owner)
	if err != nil {
		return GetPositionsResponse{}, err
	}
	fills, err := ledgerFills(stored)
	if err != nil {
		return GetPositionsResponse{}, err
	}
	book, err := pnl.Replay(tradeQuote, fills)
	if err != nil {
		return GetPositionsResponse{}, err
	}
	type row struct {
		tok   registry.Token
		held  core.Units
		exit  *big.Int
		quote bool
	}
	var rows []row
	for _, tok := range reg.Tokens() {
		if tok.IsNative() || len(v.PoolsFor(tok.Address, v.WETH9)) == 0 {
			continue
		}
		rows = append(rows, row{tok: tok})
	}
	head, err := reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		for i := range rows {
			held, err := p.TokenBalance(ctx, reg, rows[i].tok, owner)
			if err != nil {
				return err
			}
			rows[i].held = held
			pos := book.Positions[rows[i].tok.Symbol]
			if pos == nil || pos.Qty.Sign() == 0 {
				continue
			}
			q, err := venue.BestQuote(ctx, p, v, rows[i].tok.Address, v.WETH9, pos.Qty)
			if err == nil {
				rows[i].exit, rows[i].quote = q.AmountOut, true
			} else if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		return nil
	})
	if err != nil {
		return GetPositionsResponse{}, mapChainAPIError(err)
	}
	out := GetPositionsResponse{ChainID: uint64(reg.ChainID), Quote: tradeQuote, Block: head.Number, Skipped: book.Skipped}
	for _, r := range rows {
		view := positionView{
			Asset: r.tok.Symbol, Decimals: r.tok.Decimals, Held: r.held.String(),
			Tracked: "0", Untracked: "0", CostWei: "0", RealizedWei: "0", FeesWei: "0",
		}
		if pos := book.Positions[r.tok.Symbol]; pos != nil {
			view.Tracked, view.Untracked = pos.Qty.String(), pos.Untracked.String()
			view.CostWei, view.RealizedWei = pnl.Floor(pos.Cost).String(), pnl.Floor(pos.Realized).String()
			view.FeesWei, view.Fills = pos.FeesWei.String(), pos.Fills
			if pos.Qty.Sign() > 0 {
				view.EntryPrice = assetPerETH(pos.Qty, pos.Cost, r.tok.Decimals)
				if r.quote {
					val, err := pos.Value(r.exit)
					if err == nil {
						view.ExitValueWei = val.ExitValue.String()
						view.UnrealizedWei = pnl.Floor(val.Unrealized).String()
						view.MarkPrice = assetPerETH(pos.Qty, new(big.Rat).SetInt(r.exit), r.tok.Decimals)
					}
				}
			}
		}
		out.Positions = append(out.Positions, view)
	}
	return out, nil
}

// assetPerETH is (qty / 10^dec) / (wei / 10^18) as a plain decimal with 6 places.
func assetPerETH(qty *big.Int, wei *big.Rat, dec uint8) string {
	if wei.Sign() <= 0 {
		return ""
	}
	r := new(big.Rat).SetFrac(qty, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(dec)), nil))
	r.Quo(r, new(big.Rat).Quo(wei, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))))
	return r.FloatString(6)
}

func ledgerFills(stored []store.TradeFill) ([]pnl.Fill, error) {
	out := make([]pnl.Fill, 0, len(stored))
	for _, f := range stored {
		in, ok1 := new(big.Int).SetString(f.AmountIn, 10)
		got, ok2 := new(big.Int).SetString(f.AmountOut, 10)
		fee, ok3 := new(big.Int).SetString(f.FeeWei, 10)
		if !ok1 || !ok2 || !ok3 {
			return nil, fmt.Errorf("app: stored fill %s has a malformed amount", f.ID)
		}
		out = append(out, pnl.Fill{Seq: f.Seq, AssetIn: f.AssetIn, AmountIn: in, AssetOut: f.AssetOut, AmountOut: got, FeeWei: fee})
	}
	return out, nil
}

// positionsTool runs get_positions for the chat turn. Every amount goes through the result
// builder, so a masked mode sees handles; never addresses.
func (s *toolScope) positionsTool(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	resp, err := s.api.GetPositions(ctx, GetPositionsRequest{})
	if err != nil {
		return nil, err
	}
	type line struct {
		Asset      string `json:"asset"`
		Held       string `json:"held"`
		Tracked    string `json:"tracked"`
		Cost       string `json:"cost"`
		Value      string `json:"value,omitempty"`
		Unrealized string `json:"unrealized,omitempty"`
		Realized   string `json:"realized"`
		Fees       string `json:"fees"`
	}
	out := struct {
		Quote     string  `json:"quote"`
		Block     *uint64 `json:"block,omitempty"`
		Positions []line  `json:"positions"`
		Note      string  `json:"note,omitempty"`
	}{Quote: tradeQuote, Block: s.out.block(resp.Block)}
	amounts := s.out.amounts()
	for _, p := range resp.Positions {
		out.Positions = append(out.Positions, line{Asset: p.Asset})
		i := len(out.Positions) - 1
		for _, f := range []struct {
			v        string
			decimals uint8
			symbol   string
			set      func(string)
		}{
			{p.Held, p.Decimals, p.Asset, func(v string) { out.Positions[i].Held = v }},
			{p.Tracked, p.Decimals, p.Asset, func(v string) { out.Positions[i].Tracked = v }},
			{p.CostWei, 18, tradeQuote, func(v string) { out.Positions[i].Cost = v }},
			{p.RealizedWei, 18, tradeQuote, func(v string) { out.Positions[i].Realized = v }},
			{p.FeesWei, 18, tradeQuote, func(v string) { out.Positions[i].Fees = v }},
			{p.ExitValueWei, 18, tradeQuote, func(v string) { out.Positions[i].Value = v }},
			{p.UnrealizedWei, 18, tradeQuote, func(v string) { out.Positions[i].Unrealized = v }},
		} {
			if n, ok := new(big.Int).SetString(f.v, 10); ok {
				amounts.signed(n, f.decimals, f.symbol, f.set)
			} else if f.v != "" {
				f.set("unknown")
			}
		}
	}
	if out.Note, err = amounts.register(ctx); err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

func wantsPositions(text string) bool {
	for _, w := range []string{"position", "portfolio", "p&l", "pnl", "profit", "loss", "entry price", "unrealized", "realized"} {
		if strings.Contains(text, w) {
			return true
		}
	}
	return false
}
