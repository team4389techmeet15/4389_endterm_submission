package app

import (
	"context"
	"encoding/json"
	"math/big"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"accesslayer/internal/chain/query"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// Activity between two timestamps. The recent-block scan of query.Service reads only the
// latest MaxActivityBlocks blocks, so an older range ("yesterday 10:00 to today 09:00")
// takes this path: both bounds become blocks by a binary search on verified headers; the
// connected wallet's transactions and token movements come from what the contract watcher
// recorded (DA-101); and the registry tokens' transfers of any account come from log
// queries. The result goes through the same lookalike flags and privacy screen as any read.

// rangeActivityAfter is how old since must be for the range path; a newer since stays on
// the recent-block scan, which also sees pending and unrecorded transactions.
const rangeActivityAfter = 10 * time.Minute

// plainSymbol is the token symbol shape the privacy vault accepts for an amount.
var plainSymbol = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,15}$`)

// unverifiedSymbol stands for the symbol of a token whose contract the chain's pinned
// registry does not list, and flagUnknownSymbol flags its row. A token contract returns any
// symbol() it likes: a scam token airdropped to the wallet can name itself USDC, or write a
// link or an instruction for the model. Only the registry's own symbol reaches the model.
const (
	unverifiedSymbol  = "TOKEN"
	flagUnknownSymbol = "unknown_symbol"
)

// pinnedTokenSymbol is the registry symbol of the token contract token on chain. ok is false
// for an address the chain's pinned registry does not list, or that does not parse.
func pinnedTokenSymbol(chain core.ChainID, token string) (string, bool) {
	addr, err := core.ParseAddress(token)
	if err != nil {
		return "", false
	}
	reg, err := registry.Load(chain)
	if err != nil {
		return "", false
	}
	tok, ok := reg.ByAddress(addr)
	if !ok || !plainSymbol.MatchString(tok.Symbol) {
		return "", false
	}
	return tok.Symbol, true
}

// rangeActivityRows bounds the rows one range read returns.
const rangeActivityRows = 100

// useRangeActivity reports whether an activity request needs the range path.
func (s *toolScope) useRangeActivity(req query.Request) bool {
	if req.Kind != query.KindActivity || req.Since.IsZero() {
		return false
	}
	return req.Since.Before(s.api.clock().Add(-rangeActivityAfter))
}

// defaultActivityWindow is how far back an activity read without since goes.
const defaultActivityWindow = 30 * 24 * time.Hour

// rangeActivity reads req's account activity in [req.Since, req.Until), merged with recent:
// rows of the recent-block scan that the range read may not have yet.
func (s *toolScope) rangeActivity(ctx context.Context, rt *chainRuntime, req query.Request, recent []query.Transaction) (query.Result, error) {
	result := query.Result{Kind: query.KindActivity}
	raw, err := rt.rpc.Call(ctx, "eth_blockNumber")
	if err != nil {
		return result, err
	}
	var hex string
	if err := json.Unmarshal(raw, &hex); err != nil {
		return result, err
	}
	n, err := hexutil.DecodeUint64(hex)
	if err != nil {
		return result, err
	}
	head, err := query.HeaderAt(ctx, rt.rpc, n)
	if err != nil {
		return result, err
	}
	result.Head = head
	from, to, ok, clipped, err := query.RangeBlocks(ctx, rt.rpc, head, req.Since, req.Until)
	if err != nil {
		return result, err
	}
	result.Incomplete = clipped || (!req.Until.IsZero() && req.Until.After(time.Unix(int64(head.TimeUnix), 0)))
	if !ok {
		return result, nil
	}

	rows := slices.Clone(recent)
	// Token transfers of any account, for the registry's tokens.
	if req.Asset != "ETH" {
		tokens := rt.registry.Tokens()
		if req.Asset != "" {
			tokens = nil
			for _, t := range rt.registry.Tokens() {
				if strings.EqualFold(t.Symbol, req.Asset) {
					tokens = append(tokens, t)
				}
			}
		}
		got, incomplete, err := query.TokenTransfers(ctx, rt.rpc, tokens, req.Account, from, to, rt.reader.LogChunk())
		if err != nil {
			return result, err
		}
		rows = append(rows, got...)
		result.Incomplete = result.Incomplete || incomplete
	}
	// The connected wallet: every transaction and token movement the watcher recorded,
	// including plain ETH sends and tokens outside the registry.
	if s.hasWallet && req.Account == s.wallet && s.api.store != nil {
		recorded, err := s.api.store.ListWatchActivityRange(ctx, req.Account.Checksum(), uint64(s.rpcProfile.ChainID), from, to, 1000)
		if err != nil {
			return result, err
		}
		times := map[uint64]time.Time{}
		for _, a := range recorded {
			tx, ok := watchRowAsTransaction(a, s.rpcProfile.ChainID, req.Account)
			if !ok || (req.Asset != "" && !strings.EqualFold(tx.Asset, req.Asset)) {
				continue
			}
			if slices.Contains(tx.Flags, flagUnknownSymbol) {
				// The model reads that an unverified token moved, so the conversation now
				// holds outside data and effects after it need the user's approval.
				turn.MarkUntrustedData(ctx)
			}
			if _, ok := times[a.Block]; !ok {
				if h, err := query.HeaderAt(ctx, rt.rpc, a.Block); err == nil {
					times[a.Block] = time.Unix(int64(h.TimeUnix), 0).UTC()
				}
			}
			tx.Time = times[a.Block]
			rows = append(rows, tx)
		}
	}

	seen := map[string]bool{}
	counterparties := map[core.Address]bool{}
	for _, tx := range rows {
		key := tx.Hash + "|" + tx.Asset + "|" + tx.From.LowerHex() + "|" + tx.To.LowerHex() + "|" + tx.Units.String()
		if seen[key] {
			continue
		}
		if !req.Counterparty.IsZero() && tx.From != req.Counterparty && tx.To != req.Counterparty {
			continue
		}
		if req.OutgoingOnly && tx.From != req.Account {
			continue
		}
		seen[key] = true
		result.Transactions = append(result.Transactions, tx)
		for _, a := range []core.Address{tx.From, tx.To} {
			if a != req.Account && !a.IsZero() {
				counterparties[a] = true
			}
		}
	}
	sort.SliceStable(result.Transactions, func(i, j int) bool { return result.Transactions[i].Block > result.Transactions[j].Block })
	if len(result.Transactions) > rangeActivityRows {
		result.Transactions, result.Truncated = result.Transactions[:rangeActivityRows], true
	}
	for a := range counterparties {
		result.Counterparties = append(result.Counterparties, a)
	}
	sort.Slice(result.Counterparties, func(i, j int) bool { return result.Counterparties[i].LowerHex() < result.Counterparties[j].LowerHex() })
	query.FlagActivity(&result)
	return result, nil
}

// watchRowAsTransaction turns one recorded watcher row into an activity row. Approvals
// and other events are not transfers, so they are left out.
func watchRowAsTransaction(a store.WatchActivity, chain core.ChainID, account core.Address) (query.Transaction, bool) {
	amount, ok := new(big.Int).SetString(a.Amount, 10)
	if !ok {
		return query.Transaction{}, false
	}
	units, err := core.UnitsFromBigInt(amount)
	if err != nil {
		return query.Transaction{}, false
	}
	other, _ := core.ParseAddress(a.Counterparty)
	tx := query.Transaction{Hash: strings.ToLower(a.TxHash), Units: units, Block: a.Block, Status: "confirmed"}
	if !a.OK {
		tx.Status = "failed"
	}
	switch a.Kind {
	case "tx_sent":
		tx.From, tx.To, tx.Asset, tx.Decimals = account, other, "ETH", 18
	case "tx_received":
		tx.From, tx.To, tx.Asset, tx.Decimals = other, account, "ETH", 18
	case "token_sent":
		tx.From, tx.To, tx.Asset, tx.Decimals = account, other, a.Symbol, uint8(a.Decimals)
	case "token_received":
		tx.From, tx.To, tx.Asset, tx.Decimals = other, account, a.Symbol, uint8(a.Decimals)
	default:
		return query.Transaction{}, false
	}
	// A recorded token can carry any symbol (empty, spaced, a scam name with a link, or a
	// plain name such as USDC that a scam contract copies). Only a contract the pinned
	// registry lists keeps the registry's symbol; any other row shows as TOKEN and is
	// flagged, instead of failing the whole read or naming a copied asset.
	if a.Kind == "token_sent" || a.Kind == "token_received" {
		if sym, ok := pinnedTokenSymbol(chain, a.Token); ok {
			tx.Asset = sym
		} else {
			tx.Asset = unverifiedSymbol
			tx.Flags = append(tx.Flags, flagUnknownSymbol)
		}
	}
	if a.Flag != "" {
		tx.Flags = append(tx.Flags, a.Flag)
	}
	return tx, true
}
