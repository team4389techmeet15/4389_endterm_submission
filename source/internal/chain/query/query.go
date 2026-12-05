// Package query executes bounded, header-verified chain queries (Balance,
// ExplainTx, Activity, and chunked ERC-20 TransferLogs) over internal/chain/read,
// internal/chain/registry, and internal/chain/decode.
package query

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strings"
	"time"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

const (
	// KindBalance queries native ETH and/or listed ERC-20 token balances.
	KindBalance = "balance"
	// KindExplainTx inspects and verifies a single transaction by hash.
	KindExplainTx = "explain_tx"
	// KindActivity scans a bounded recent block window for an account's transactions.
	KindActivity = "activity"

	// MaxActivityBlocks bounds the recent block window scanned by Activity.
	MaxActivityBlocks uint64 = 64
	// MaxActivityTxs bounds matches returned by the recent block scan.
	MaxActivityTxs = 20
	// MaxActivityReceiptHashes bounds supplemental settled wallet receipts.
	MaxActivityReceiptHashes = 5
)

var (
	// ErrRefused indicates an unsupported, ungrounded, or malformed query request.
	ErrRefused = errors.New("query: unsupported or ungrounded read")
	// ErrNotFound indicates a requested transaction hash was not found on the RPC.
	ErrNotFound = errors.New("query: transaction not found")
)

// Request describes one bounded chain query.
type Request struct {
	Kind    string
	Account core.Address
	Asset   string
	Hash    [32]byte
	// Assets applies to balance queries. A nil slice uses Asset, and an empty slice selects the full registry.
	Assets []string
	// Since is inclusive and Until is exclusive for activity. Zero times are unbounded.
	Since        time.Time
	Until        time.Time
	Counterparty core.Address
	OutgoingOnly bool // require Account to be the signed sender
	// ReceiptHashes supplements activity with previously settled local wallet transactions.
	ReceiptHashes [][32]byte
}

// Balance reports a single verified asset balance at the pinned head.
type Balance struct {
	Asset    string
	Units    core.Units
	Decimals uint8
}

// Transaction summarizes one verified on-chain or pending transaction.
type Transaction struct {
	Hash     string
	From     core.Address
	To       core.Address
	Asset    string
	Units    core.Units
	Decimals uint8
	Block    uint64
	Status   string
	Time     time.Time // zero while pending
	FeeWei   *big.Int  // nil when a matching receipt fee is unavailable
	// Flags mark a row that matches a known attack pattern, such as FlagZeroValue.
	Flags []string
}

// Result holds the verified output of a bounded chain query.
// Counterparties lists all distinct non-zero external addresses that interacted
// with the queried account, enabling Layer 4 lookalike address-poisoning checks.
type Result struct {
	Kind           string
	Head           read.Head
	Balances       []Balance
	Transactions   []Transaction
	Counterparties []core.Address
	Truncated      bool
	Incomplete     bool // the scan, page, or verified head did not cover the requested window
	// NotDeployed lists the symbols that a balance read of several assets left out, because
	// the token has no code on the local Anvil chain. Such a token has no entry in Balances.
	NotDeployed []string
}

// Service executes bounded queries against a verified Reader, RPC Caller, and Registry.
type Service struct {
	Reader   *read.Reader
	RPC      read.Caller
	Registry registry.Registry
}

// Balance queries native ETH and/or listed ERC-20 balances for account at one canonical head.
func (s *Service) Balance(ctx context.Context, account core.Address, asset string) (Result, error) {
	return s.Execute(ctx, Request{Kind: KindBalance, Account: account, Asset: asset})
}

// ExplainTx fetches and verifies a single transaction and its receipt/block header by hash.
func (s *Service) ExplainTx(ctx context.Context, hash [32]byte) (Result, error) {
	return s.Execute(ctx, Request{Kind: KindExplainTx, Hash: hash})
}

// Activity scans up to MaxActivityBlocks recent blocks (respecting Helios LogChunk)
// and returns up to MaxActivityTxs verified transactions plus unique Counterparties.
func (s *Service) Activity(ctx context.Context, account core.Address) (Result, error) {
	return s.Execute(ctx, Request{Kind: KindActivity, Account: account})
}

// Execute answers a bounded query against one canonical chain snapshot.
func (s *Service) Execute(ctx context.Context, q Request) (Result, error) {
	if s == nil || s.Reader == nil || s.RPC == nil {
		return Result{}, ErrRefused
	}
	if err := s.Registry.ChainID.Validate(); err != nil {
		return Result{}, err
	}
	if s.Reader.ChainID() != s.Registry.ChainID {
		return Result{}, read.ErrWrongChain
	}

	var tokens []registry.Token
	switch q.Kind {
	case KindBalance:
		if q.Account.IsZero() {
			return Result{}, ErrRefused
		}
		var err error
		tokens, err = s.balanceTokens(q)
		if err != nil {
			return Result{}, err
		}
	case KindActivity:
		if q.Account.IsZero() || len(q.ReceiptHashes) > MaxActivityReceiptHashes ||
			(!q.Since.IsZero() && !q.Until.IsZero() && !q.Since.Before(q.Until)) {
			return Result{}, ErrRefused
		}
		if q.Asset != "" {
			tok, ok := s.Registry.BySymbol(q.Asset)
			if !ok {
				return Result{}, ErrRefused
			}
			q.Asset = tok.Symbol
		}
	case KindExplainTx:
		if q.Hash == ([32]byte{}) || (q.OutgoingOnly && q.Account.IsZero()) {
			return Result{}, ErrRefused
		}
	default:
		return Result{}, ErrRefused
	}

	var result Result
	head, err := s.Reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		result = Result{
			Kind:           q.Kind,
			Balances:       []Balance{},
			Transactions:   []Transaction{},
			Counterparties: []core.Address{},
		}

		switch q.Kind {
		case KindBalance:
			return s.execBalance(ctx, pass, q.Account, tokens, &result)
		case KindExplainTx:
			return s.execExplainTx(ctx, pass, q, &result)
		case KindActivity:
			if err := s.execActivity(ctx, pass, q, &result); err != nil {
				return err
			}
			if err := s.supplementActivity(ctx, pass, q, &result); err != nil {
				return err
			}
			FlagActivity(&result)
			return nil
		default:
			return ErrRefused
		}
	})
	if err != nil {
		return Result{}, err
	}
	result.Head = head
	return result, nil
}

func (s *Service) balanceTokens(q Request) ([]registry.Token, error) {
	assets := q.Assets
	if assets == nil && q.Asset != "" {
		assets = []string{q.Asset}
	}
	tokens := s.Registry.Tokens()
	if len(tokens) == 0 {
		return nil, ErrRefused
	}
	if len(assets) == 0 {
		return tokens, nil
	}
	selected := make(map[string]bool)
	for _, asset := range assets {
		tok, ok := s.Registry.BySymbol(asset)
		if !ok {
			return nil, ErrRefused
		}
		selected[tok.Symbol] = true
	}
	return slices.DeleteFunc(tokens, func(tok registry.Token) bool { return !selected[tok.Symbol] }), nil
}

func (s *Service) execBalance(ctx context.Context, pass *read.ReadPass, account core.Address, tokens []registry.Token, result *Result) error {
	// One JSON-RPC batch answers every asset when the read has an ERC-20 token; the
	// call-by-call loop below gives the exact error whenever the batch cannot answer.
	if slices.ContainsFunc(tokens, func(t registry.Token) bool { return !t.IsNative() }) {
		batch, err := pass.BatchBalances(ctx, s.Registry, tokens, account)
		if err == nil {
			for _, b := range batch {
				result.Balances = append(result.Balances, Balance{Asset: b.Token.Symbol, Units: b.Units, Decimals: b.Token.Decimals})
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	for _, tok := range tokens {
		var units core.Units
		var err error
		if tok.IsNative() {
			units, err = pass.Balance(ctx, account)
		} else {
			// A local Anvil chain can lack a registry token: a plain node has none until a
			// fixture plants them. A read of several assets leaves such a token out and names
			// it in NotDeployed, so the answer tells "not deployed" from "not asked". A read
			// of that one token still fails.
			if s.Registry.ChainID == core.Anvil && len(tokens) > 1 {
				code, cErr := pass.Code(ctx, tok.Address)
				if cErr != nil {
					return cErr
				}
				if len(code) == 0 {
					result.NotDeployed = append(result.NotDeployed, tok.Symbol)
					continue
				}
			}
			if err = pass.VerifyToken(ctx, s.Registry, tok); err == nil {
				units, err = pass.TokenBalance(ctx, s.Registry, tok, account)
			}
		}
		if err != nil {
			return err
		}
		result.Balances = append(result.Balances, Balance{
			Asset:    tok.Symbol,
			Units:    units,
			Decimals: tok.Decimals,
		})
	}
	return nil
}

func (s *Service) execExplainTx(ctx context.Context, pass *read.ReadPass, q Request, result *Result) error {
	item, extraParties, err := s.verifiedTransaction(ctx, pass, q.Hash)
	if err != nil {
		return err
	}
	if q.OutgoingOnly && item.From != q.Account {
		return nil
	}
	result.Transactions = append(result.Transactions, item)
	result.addCounterparties(q.Account, item.From, item.To)
	result.addCounterparties(q.Account, extraParties...)
	return nil
}

func (s *Service) verifiedTransaction(ctx context.Context, pass *read.ReadPass, hash common.Hash) (Transaction, []core.Address, error) {
	m, err := read.Mined(ctx, s.RPC, hash)
	if err != nil {
		return Transaction{}, nil, err
	}
	if m.Tx == nil {
		return Transaction{}, nil, ErrNotFound
	}
	status := "pending"
	var feeWei *big.Int
	if m.Receipt != nil {
		n := m.Header.Number.Uint64()
		if n > pass.Head.Number {
			return Transaction{}, nil, read.ErrInconsistent
		}
		if n == pass.Head.Number && m.Receipt.BlockHash != pass.Head.Hash {
			return Transaction{}, nil, read.ErrReorg
		}
		feeWei, status, err = receiptDetails(m.Tx, m.Receipt, m.Header)
		if err != nil {
			return Transaction{}, nil, err
		}
	}
	item, extraParties, err := s.decodeTransaction(m.Tx, status)
	if err != nil {
		return Transaction{}, nil, err
	}
	item.FeeWei = feeWei
	if m.Header != nil {
		ts, err := blockTime(m.Header.Time)
		if err != nil {
			return Transaction{}, nil, err
		}
		if m.Header.Time > pass.Head.TimeUnix {
			return Transaction{}, nil, read.ErrInconsistent
		}
		item.Block = m.Header.Number.Uint64()
		item.Time = ts
	}
	return item, extraParties, nil
}

func (s *Service) execActivity(ctx context.Context, pass *read.ReadPass, q Request, result *Result) error {
	tipTime, err := blockTime(pass.Head.TimeUnix)
	if err != nil {
		return err
	}
	if !q.Since.IsZero() && q.Since.After(tipTime) {
		result.Incomplete = true
		return nil
	}
	result.Incomplete = !q.Until.IsZero() && q.Until.After(tipTime)

	window := min(MaxActivityBlocks, s.Reader.LogChunk())
	start := uint64(0)
	if pass.Head.Number >= window {
		start = pass.Head.Number - (window - 1)
	}

	expectedHash := pass.Head.Hash
	newestTime := tipTime
	for n := pass.Head.Number; ; n-- {
		raw, err := s.RPC.Call(ctx, "eth_getBlockByNumber", hexutil.EncodeUint64(n), true)
		if err != nil {
			return err
		}
		if isNull(raw) {
			if n == pass.Head.Number {
				return read.ErrReorg
			}
			result.Incomplete = true
			return nil
		}
		head, err := read.VerifyHeaderJSON(raw)
		if err != nil {
			return err
		}
		if head.Number != n {
			return read.ErrInconsistent
		}
		if head.Hash != expectedHash {
			if n == pass.Head.Number {
				return read.ErrReorg
			}
			return read.ErrInconsistent
		}
		ts, err := blockTime(head.TimeUnix)
		if err != nil {
			return err
		}
		if ts.After(newestTime) {
			return read.ErrInconsistent
		}
		if !q.Since.IsZero() && ts.Before(q.Since) {
			return nil
		}

		var header types.Header
		if err := json.Unmarshal(raw, &header); err != nil {
			return read.ErrBadResponse
		}
		expectedHash = header.ParentHash
		newestTime = ts
		if q.Until.IsZero() || ts.Before(q.Until) {
			blockTxs, err := blockTransactions(raw, &header, head.Hash)
			if err != nil {
				return err
			}
			var blockReceipts types.Receipts
			receiptsLoaded := false
			for i, tx := range blockTxs {
				if !tx.Protected() {
					// A legacy transaction without a chain ID (pre-EIP-155) is still
					// valid on Sepolia. One from a stranger must not fail the whole
					// scan, so it is skipped unless it may involve the account; then
					// decodeTransaction refuses it as before.
					involved, err := unprotectedInvolves(tx, q.Account)
					if err != nil {
						return err
					}
					if !involved {
						continue
					}
				}
				item, extraParties, err := s.decodeTransaction(tx, "included")
				if err != nil {
					return err
				}

				peers, matches := activityMatch(q, item, extraParties)
				if !matches {
					continue
				}
				if len(result.Transactions) == MaxActivityTxs {
					result.Truncated = true
					result.Incomplete = true
					return nil
				}

				item.Block = n
				item.Time = ts
				if !receiptsLoaded {
					receiptsLoaded = true
					blockReceipts, err = read.VerifyBlockReceipts(ctx, s.RPC, &header, head.Hash, blockTxs, nil, nil, nil)
					if err != nil && !errors.Is(err, read.ErrNoReceipt) {
						return err
					}
				}
				if blockReceipts != nil {
					if err := applyVerifiedActivityReceipt(tx, blockReceipts[i], &header, &item); err != nil {
						return err
					}
				}
				if strings.HasPrefix(item.Status, "included") {
					result.Incomplete = true
				}
				result.Transactions = append(result.Transactions, item)
				result.addCounterparties(q.Account, peers...)
			}
		}
		if n == 0 {
			return nil
		}
		if n == start {
			result.Truncated = true
			result.Incomplete = true
			return nil
		}
	}
}

// unprotectedInvolves reports whether an unprotected legacy transaction is from
// or to account, or carries account in its calldata. decodeTransaction takes its
// extra parties from the calldata, so the byte search covers every way that
// activityMatch could match the transaction.
func unprotectedInvolves(tx *types.Transaction, account core.Address) (bool, error) {
	sender, err := types.Sender(types.HomesteadSigner{}, tx)
	if err != nil {
		return false, read.ErrBadResponse
	}
	if core.Address(sender) == account {
		return true, nil
	}
	if to := tx.To(); to != nil && core.Address(*to) == account {
		return true, nil
	}
	return bytes.Contains(tx.Data(), account[:]), nil
}

func (s *Service) supplementActivity(ctx context.Context, pass *read.ReadPass, q Request, result *Result) error {
	if len(q.ReceiptHashes) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(q.ReceiptHashes)+len(result.Transactions))
	for _, tx := range result.Transactions {
		seen[tx.Hash] = true
	}
	for _, rawHash := range q.ReceiptHashes {
		hash := common.Hash(rawHash)
		if hash == (common.Hash{}) || seen[hash.Hex()] {
			continue
		}
		seen[hash.Hex()] = true
		item, extraParties, err := s.verifiedTransaction(ctx, pass, hash)
		if errors.Is(err, ErrNotFound) || errors.Is(err, read.ErrNoBlock) {
			continue
		}
		if err != nil {
			return err
		}
		if item.Time.IsZero() || (!q.Since.IsZero() && item.Time.Before(q.Since)) ||
			(!q.Until.IsZero() && !item.Time.Before(q.Until)) {
			continue
		}
		peers, matches := activityMatch(q, item, extraParties)
		if matches {
			result.Transactions = append(result.Transactions, item)
			result.addCounterparties(q.Account, peers...)
		}
	}
	slices.SortStableFunc(result.Transactions, func(a, b Transaction) int { return cmp.Compare(b.Block, a.Block) })
	return nil
}

func activityMatch(q Request, item Transaction, extraParties []core.Address) ([]core.Address, bool) {
	if (q.Asset != "" && q.Asset != item.Asset) || (q.OutgoingOnly && item.From != q.Account) {
		return nil, false
	}
	peers, involvesAccount := activityPeers(q.Account, item, extraParties)
	matchesPeer := q.Counterparty.IsZero() || (q.Counterparty != q.Account && slices.Contains(peers, q.Counterparty))
	return peers, involvesAccount && matchesPeer
}

func (r *Result) addCounterparties(account core.Address, addresses ...core.Address) {
	for _, addr := range addresses {
		if !addr.IsZero() && addr != account && !slices.Contains(r.Counterparties, addr) {
			r.Counterparties = append(r.Counterparties, addr)
		}
	}
}

func activityPeers(account core.Address, item Transaction, extraParties []core.Address) ([]core.Address, bool) {
	switch {
	case item.From == account:
		return append(extraParties, item.To), true
	case item.To == account || slices.Contains(extraParties, account):
		return []core.Address{item.From}, true
	default:
		return nil, false
	}
}

func blockTransactions(raw json.RawMessage, h *types.Header, hash common.Hash) (types.Transactions, error) {
	return read.VerifyBlockTransactions(raw, h, hash)
}

func blockTime(unix uint64) (time.Time, error) {
	if unix > math.MaxInt64 {
		return time.Time{}, read.ErrBadResponse
	}
	return time.Unix(int64(unix), 0).UTC(), nil
}

func isNull(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || bytes.Equal(raw, []byte("null"))
}

func applyVerifiedActivityReceipt(tx *types.Transaction, receipt *types.Receipt, h *types.Header, item *Transaction) error {
	fee, status, err := receiptDetails(tx, receipt, h)
	if err != nil {
		return err
	}
	item.FeeWei = fee
	item.Status = status + strings.TrimPrefix(item.Status, "included")
	return nil
}

func receiptDetails(tx *types.Transaction, receipt *types.Receipt, h *types.Header) (*big.Int, string, error) {
	var status string
	switch receipt.Status {
	case types.ReceiptStatusSuccessful:
		status = "confirmed"
	case types.ReceiptStatusFailed:
		status = "reverted"
	default:
		return nil, "", read.ErrInconsistent
	}
	if receipt.Type != tx.Type() || receipt.GasUsed == 0 || receipt.GasUsed > tx.Gas() ||
		receipt.CumulativeGasUsed < receipt.GasUsed || (h.BlockAccessListHash == nil && receipt.CumulativeGasUsed > h.GasUsed) ||
		receipt.EffectiveGasPrice == nil {
		return nil, "", read.ErrInconsistent
	}
	tip, err := tx.EffectiveGasTip(h.BaseFee)
	if err != nil {
		return nil, "", read.ErrInconsistent
	}
	if h.BaseFee != nil {
		tip.Add(tip, h.BaseFee)
	}
	if tip.Cmp(receipt.EffectiveGasPrice) != 0 {
		return nil, "", read.ErrInconsistent
	}
	fee := new(big.Int).Mul(new(big.Int).SetUint64(receipt.GasUsed), receipt.EffectiveGasPrice)
	if tx.Type() == types.BlobTxType {
		if receipt.BlobGasPrice == nil {
			return nil, status, nil
		}
		if receipt.BlobGasUsed != tx.BlobGas() || receipt.BlobGasPrice.Sign() <= 0 ||
			receipt.BlobGasPrice.Cmp(tx.BlobGasFeeCap()) > 0 {
			return nil, "", read.ErrInconsistent
		}
		fee.Add(fee, new(big.Int).Mul(new(big.Int).SetUint64(receipt.BlobGasUsed), receipt.BlobGasPrice))
	}
	return fee, status, nil
}

func (s *Service) decodeTransaction(tx *types.Transaction, status string) (Transaction, []core.Address, error) {
	if tx.ChainId() == nil || tx.ChainId().Cmp(new(big.Int).SetUint64(uint64(s.Registry.ChainID))) != 0 {
		return Transaction{}, nil, read.ErrWrongChain
	}
	sender, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
	if err != nil {
		return Transaction{}, nil, read.ErrBadResponse
	}
	units, err := core.UnitsFromBigInt(tx.Value())
	if err != nil {
		return Transaction{}, nil, read.ErrBadResponse
	}

	item := Transaction{
		Hash:     tx.Hash().Hex(),
		From:     core.Address(sender),
		Asset:    "ETH",
		Units:    units,
		Decimals: 18,
		Status:   status,
	}
	if tx.To() != nil {
		item.To = core.Address(*tx.To())
	}

	var extraParties []core.Address
	if len(tx.Data()) != 0 {
		item.Status += "; contract call"
		if tx.To() != nil {
			toAddr := core.Address(*tx.To())
			// 1. Direct listed ERC-20 transfer.
			if tok, ok := s.Registry.ByAddress(toAddr); ok {
				if recipient, amount, err := decode.Transfer(tx.Data()); err == nil {
					item.To = recipient
					item.Asset = tok.Symbol
					item.Units = amount
					item.Decimals = tok.Decimals
				}
			} else if toAddr == item.From {
				// 2. EIP-7702 / ERC-7821 atomic batch self-call.
				if calls, err := decode.Batch(tx.Data()); err == nil {
					item.Status = status + "; atomic batch"
					for _, c := range calls {
						if _, isTok := s.Registry.ByAddress(c.To); isTok {
							if recip, _, err := decode.Transfer(c.Data); err == nil {
								extraParties = append(extraParties, recip)
								continue
							}
						}
						extraParties = append(extraParties, c.To)
					}
				}
			} else if toAddr == registry.FrameworkAddress(registry.DelegationManager) {
				// 3. MetaMask Delegation Framework redemption.
				if reds, err := decode.RedeemAll(tx.Data()); err == nil {
					item.Status = status + "; delegated redemption"
					for _, r := range reds {
						if len(r.Delegations) == 1 {
							extraParties = append(extraParties, r.Delegations[0].Delegator)
						}
						if _, isTok := s.Registry.ByAddress(r.Target); isTok {
							if recip, _, err := decode.Transfer(r.Data); err == nil {
								extraParties = append(extraParties, recip)
								continue
							}
						}
						extraParties = append(extraParties, r.Target)
					}
				}
			}
		}
	}
	return item, extraParties, nil
}

// TransferLog represents one verified ERC-20 Transfer log entry.
type TransferLog struct {
	Token       core.Address
	From        core.Address
	To          core.Address
	Amount      core.Units
	BlockNumber uint64
	TxHash      string
}

// TransferLogs queries listed ERC-20 Transfer logs in [fromBlock, toBlock]
// strictly chunked by s.Reader.LogChunk() (500 on Helios, 50000 on normal RPC)
// and filters for entries involving account.
func (s *Service) TransferLogs(ctx context.Context, account core.Address, fromBlock, toBlock uint64) ([]TransferLog, error) {
	if s == nil || s.Reader == nil || s.RPC == nil || account.IsZero() || fromBlock > toBlock {
		return nil, ErrRefused
	}
	var tokenAddrs []string
	for _, tok := range s.Registry.Tokens() {
		if !tok.IsNative() {
			tokenAddrs = append(tokenAddrs, tok.Address.LowerHex())
		}
	}
	if len(tokenAddrs) == 0 {
		return nil, nil
	}

	chunk := s.Reader.LogChunk()
	if chunk == 0 {
		chunk = read.DefaultLogChunk
	}
	topic0 := "0x" + hex.EncodeToString(registry.TopicTransfer[:])

	var out []TransferLog
	for cur := fromBlock; cur <= toBlock; {
		hi := toBlock
		if hi-cur+1 > chunk {
			hi = cur + chunk - 1
		}
		filter := map[string]any{
			"fromBlock": hexutil.EncodeUint64(cur),
			"toBlock":   hexutil.EncodeUint64(hi),
			"address":   tokenAddrs,
			"topics":    []any{topic0},
		}
		raw, err := s.RPC.Call(ctx, "eth_getLogs", filter)
		if err != nil {
			return nil, err
		}
		var logs []types.Log
		if err := json.Unmarshal(raw, &logs); err != nil {
			return nil, read.ErrBadResponse
		}
		for _, lg := range logs {
			if lg.Removed || lg.BlockNumber < cur || lg.BlockNumber > hi {
				return nil, read.ErrInconsistent
			}
			if len(lg.Topics) != 3 || lg.Topics[0] != common.Hash(registry.TopicTransfer) || len(lg.Data) != 32 {
				continue
			}
			token := core.Address(lg.Address)
			if !s.Registry.IsTokenContract(token) {
				return nil, read.ErrInconsistent
			}
			from := core.Address(common.BytesToAddress(lg.Topics[1].Bytes()))
			to := core.Address(common.BytesToAddress(lg.Topics[2].Bytes()))
			if from != account && to != account {
				continue
			}
			amt, err := core.UnitsFromBigInt(new(big.Int).SetBytes(lg.Data))
			if err != nil {
				return nil, read.ErrBadResponse
			}
			out = append(out, TransferLog{
				Token:       token,
				From:        from,
				To:          to,
				Amount:      amt,
				BlockNumber: lg.BlockNumber,
				TxHash:      lg.TxHash.Hex(),
			})
		}
		if hi == toBlock {
			break
		}
		cur = hi + 1
	}
	return out, nil
}

// Display renders verified query facts without floating-point formatting.
func (r Result) Display() string {
	var lines []string
	for _, b := range r.Balances {
		lines = append(lines, fmt.Sprintf("%s %s", b.Units.FormatDecimals(b.Decimals), b.Asset))
	}
	for _, tx := range r.Transactions {
		lines = append(lines, fmt.Sprintf("%s: %s %s from %s to %s (%s)",
			tx.Hash, tx.Units.FormatDecimals(tx.Decimals), tx.Asset, tx.From.Checksum(), tx.To.Checksum(), tx.Status))
	}
	if len(lines) == 0 {
		lines = append(lines, "No matching transactions in the checked window.")
	}
	if r.Truncated {
		lines = append(lines, "Activity scans up to 20 matching transactions in the latest 64 blocks. The requested window is incomplete.")
	} else if r.Incomplete {
		lines = append(lines, "The requested activity window is incomplete.")
	}
	return strings.Join(lines, "\n")
}
