package app

import (
	"context"
	"strings"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

type ActivityUSDQuote struct {
	ChainID     core.ChainID `json:"chainId"`
	Asset       string       `json:"asset"`
	PriceUSD    string       `json:"priceUSD"`
	Feed        string       `json:"feed"`
	UpdatedAtMs int64        `json:"updatedAtMs"`
	Block       uint64       `json:"block"`
}

// Restores native ETH metadata and identifies registry-backed tokens eligible for oracle pricing.
func activityAsset(row store.WatchActivity) WatchActivityRow {
	out := WatchActivityRow{WatchActivity: row}
	if row.Kind == "tx_sent" || row.Kind == "tx_received" ||
		((row.Kind == "token_sent" || row.Kind == "token_received") && strings.EqualFold(row.Token, registry.EIP7708System.Checksum())) {
		out.Symbol, out.Decimals, out.PriceAsset = "ETH", 18, "ETH"
		return out
	}
	if row.Kind != "token_sent" && row.Kind != "token_received" {
		return out
	}
	address, err := core.ParseAddress(row.Token)
	if err != nil {
		return out
	}
	reg, err := registry.Load(core.ChainID(row.ChainID))
	if err != nil {
		return out
	}
	token, ok := reg.ByAddress(address)
	if !ok {
		return out
	}
	out.Symbol, out.Decimals = token.Symbol, int(token.Decimals)
	if token.Symbol == "WETH" && row.Flag == "" {
		out.PriceAsset = "ETH"
	}
	return out
}

// Reads the active network's validated Chainlink quote without making activity depend on feed availability.
func (a *API) activityUSDQuote(ctx context.Context) *ActivityUSDQuote {
	settings, err := a.store.GetSettings(ctx)
	if err != nil || settings.ActiveRPCID == "" {
		return nil
	}
	profile, err := a.store.GetRPCProfile(ctx, settings.ActiveRPCID)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	scope := &toolScope{api: a}
	quote, err := scope.readUSDQuote(ctx, profile)
	if err != nil {
		return nil
	}
	answer, err := core.UnitsFromBigInt(quote.Answer)
	if err != nil {
		return nil
	}
	return &ActivityUSDQuote{ChainID: profile.ChainID, Asset: "ETH", PriceUSD: answer.FormatDecimals(quote.Decimals),
		Feed: quote.Feed.Checksum(), UpdatedAtMs: quote.UpdatedAt.UnixMilli(), Block: quote.Block.Number}
}
