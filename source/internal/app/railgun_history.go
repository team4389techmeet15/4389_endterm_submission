package app

import (
	"context"
	"errors"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// Private transaction history (DA-80, Proposed): the background engine decrypts the
// wallet's Railgun history with the viewing key it already holds, and Go checks it
// (walletbridge.parseRailgunHistory) before the window sees it. Nothing leaves the Mac
// for this beyond the engine's usual sync traffic.

// railgunHistoryWait bounds one history read, which the engine answers from its synced
// local data.
const railgunHistoryWait = 2 * time.Minute

// RailgunHistoryAmountView is one token amount of a history item.
type RailgunHistoryAmountView struct {
	Kind     string `json:"kind"` // receive, send, unshield, change, fee
	Asset    string `json:"asset"`
	Token    string `json:"token"`
	Amount   string `json:"amount"` // decimal, in the token's units; raw base units for an unlisted token
	Listed   bool   `json:"listed"`
	Decimals int    `json:"decimals,omitempty"`
	// Counterparty is the other 0zk (or 0x for an unshield) address, when known.
	Counterparty string `json:"counterparty,omitempty"`
	POIValid     bool   `json:"poiValid"`
}

// RailgunHistoryItemView is one private transaction.
type RailgunHistoryItemView struct {
	TxID        string                     `json:"txid"`
	BlockNumber uint64                     `json:"blockNumber,omitempty"`
	TimestampMs int64                      `json:"timestampMs,omitempty"`
	Category    string                     `json:"category"`
	Amounts     []RailgunHistoryAmountView `json:"amounts"`
}

// RailgunHistoryView is the wallet's private history, newest first.
type RailgunHistoryView struct {
	Items []RailgunHistoryItemView `json:"items"`
}

// RailgunHistory reads the private wallet's history from the background engine.
func (a *API) RailgunHistory(ctx context.Context, _ RailgunWalletRequest) (RailgunHistoryView, error) {
	scope, err := a.grantScope(ctx)
	if err != nil {
		return RailgunHistoryView{}, err
	}
	if scope.profile.ChainID != core.Sepolia {
		return RailgunHistoryView{}, NewError("railgun_unsupported_network", "Railgun private payments run on Sepolia only.")
	}
	if err := a.requireRailgunEnabled(ctx); err != nil {
		return RailgunHistoryView{}, err
	}
	w, err := a.store.GetRailgunWallet(ctx, uint64(scope.profile.ChainID), scope.owner.Checksum())
	if errors.Is(err, store.ErrNotFound) {
		return RailgunHistoryView{}, NewError("railgun_no_wallet", "Create a private wallet first.")
	}
	if err != nil {
		return RailgunHistoryView{}, err
	}
	if w.SyncedAtMs == 0 {
		return RailgunHistoryView{}, NewError("railgun_sync_incomplete", "The private balance is still syncing. The history shows once the first sync has finished.")
	}
	eb, ok := a.railgunEngineReady(ctx, railgunEngineWait)
	if !ok {
		return RailgunHistoryView{}, NewError("railgun_history_unavailable", "The private history needs the background Railgun engine, which is not running. Try again in a moment.")
	}
	rctx, cancel := context.WithTimeout(ctx, railgunHistoryWait)
	defer cancel()
	reply, err := eb.RunEngine(rctx, walletbridge.EngineCommand{Kind: walletbridge.EngineHistory})
	switch {
	case errors.Is(err, walletbridge.ErrEngineBusy):
		return RailgunHistoryView{}, NewError("railgun_history_busy", "The Railgun engine is busy with a sync or a proof. Try again when it has finished.")
	case err != nil:
		logCause("railgun history", err)
		return RailgunHistoryView{}, NewError("railgun_history_failed", "The private history could not be read. Try again after the next sync.")
	}
	reg, err := registry.Load(scope.profile.ChainID)
	if err != nil {
		return RailgunHistoryView{}, err
	}
	return railgunHistoryView(reply.History, railgunTokens(reg)), nil
}

// railgunHistoryView names each token from the registry; an unlisted token shows by
// address with its raw amount.
func railgunHistoryView(items []walletbridge.RailgunHistoryItem, tokens []walletbridge.RailgunToken) RailgunHistoryView {
	byAddr := map[core.Address]walletbridge.RailgunToken{}
	for _, t := range tokens {
		byAddr[t.Address] = t
	}
	out := RailgunHistoryView{Items: make([]RailgunHistoryItemView, 0, len(items))}
	for _, it := range items {
		v := RailgunHistoryItemView{TxID: it.TxID, BlockNumber: it.BlockNumber, Category: it.Category, Amounts: []RailgunHistoryAmountView{}}
		if it.Timestamp > 0 {
			v.TimestampMs = it.Timestamp * 1000
		}
		for _, am := range it.Amounts {
			av := RailgunHistoryAmountView{Kind: am.Kind, Token: am.Token.Checksum(), Counterparty: am.Counterparty, POIValid: am.POIValid}
			if t, ok := byAddr[am.Token]; ok {
				av.Asset, av.Listed, av.Decimals = t.Symbol, true, int(t.Decimals)
				av.Amount = am.Amount.FormatDecimals(t.Decimals)
			} else {
				av.Asset = "unlisted token"
				av.Amount = am.Amount.BigInt().String()
			}
			v.Amounts = append(v.Amounts, av)
		}
		out.Items = append(out.Items, v)
	}
	return out
}
