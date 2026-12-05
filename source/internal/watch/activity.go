package watch

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"strconv"
	"strings"

	"accesslayer/internal/core"

	"github.com/ethereum/go-ethereum/crypto"
)

// Activity reads: every transaction and token movement of the user's wallet, on any
// token, and the checks that turn some of them into alerts (fake tokens, address
// poisoning). All of it is read through the user's own RPC; nothing here signs.

// TransferTopic is the ERC-20 (and ERC-721) Transfer event.
var TransferTopic = "0x" + hex.EncodeToString(crypto.Keccak256([]byte("Transfer(address,address,uint256)")))

// TopicLogs reads logs of any address matching topics between from and to. It refuses
// the whole response if any log is outside the range or removed.
func TopicLogs(ctx context.Context, s Source, topics []any, from, to uint64) ([]Log, error) {
	filter := map[string]any{
		"fromBlock": "0x" + strconv.FormatUint(from, 16),
		"toBlock":   "0x" + strconv.FormatUint(to, 16),
		"topics":    topics,
	}
	raw, err := s.Call(ctx, "eth_getLogs", filter)
	if err != nil {
		if IsRangeError(err) {
			return nil, ErrRangeTooLarge
		}
		return nil, err
	}
	var logs []Log
	if err := json.Unmarshal(raw, &logs); err != nil {
		return nil, ErrInconsistent
	}
	for i := range logs {
		l := &logs[i]
		n, err := parseQuantity(l.BlockNumber)
		if err != nil || l.Removed || n < from || n > to {
			return nil, ErrInconsistent
		}
		idx, err := parseQuantity(l.LogIndex)
		if err != nil {
			return nil, ErrInconsistent
		}
		l.block, l.index = n, idx
		l.Address, l.BlockHash, l.TxHash = strings.ToLower(l.Address), strings.ToLower(l.BlockHash), strings.ToLower(l.TxHash)
	}
	return logs, nil
}

// Transfer is a decoded ERC-20 Transfer. NFT is set for an ERC-721 Transfer (the token ID
// is the fourth topic), whose Value is the token ID.
type Transfer struct {
	Token    core.Address
	From, To core.Address
	Value    *big.Int
	NFT      bool
}

// DecodeTransfer decodes a Transfer log. ok is false for any other log.
func DecodeTransfer(l Log) (Transfer, bool) {
	if len(l.Topics) < 3 || !strings.EqualFold(l.Topics[0], TransferTopic) {
		return Transfer{}, false
	}
	token, err := core.ParseAddress(l.Address)
	from, ok1 := topicAddress(l.Topics[1])
	to, ok2 := topicAddress(l.Topics[2])
	if err != nil || !ok1 || !ok2 {
		return Transfer{}, false
	}
	if len(l.Topics) == 4 {
		id, err := hex.DecodeString(strings.TrimPrefix(l.Topics[3], "0x"))
		if err != nil {
			return Transfer{}, false
		}
		return Transfer{Token: token, From: from, To: to, Value: new(big.Int).SetBytes(id), NFT: true}, true
	}
	data, err := hex.DecodeString(strings.TrimPrefix(l.Data, "0x"))
	if err != nil || len(data) != 32 {
		return Transfer{}, false
	}
	return Transfer{Token: token, From: from, To: to, Value: new(big.Int).SetBytes(data)}, true
}

// Tx is one transaction of a block body.
type Tx struct {
	Hash  string
	From  core.Address
	To    core.Address // zero for a contract creation
	Value *big.Int
	Input string
}

// BlockTxs reads block n with its transactions.
func BlockTxs(ctx context.Context, s Source, n uint64) (Block, []Tx, error) {
	raw, err := s.Call(ctx, "eth_getBlockByNumber", "0x"+strconv.FormatUint(n, 16), true)
	if err != nil {
		return Block{}, nil, err
	}
	var body struct {
		Number, Hash, Timestamp string
		Transactions            []struct {
			Hash, From, To, Value, Input string
		}
	}
	if err := json.Unmarshal(raw, &body); err != nil || body.Hash == "" {
		return Block{}, nil, ErrInconsistent
	}
	num, err := parseQuantity(body.Number)
	if err != nil || num != n {
		return Block{}, nil, ErrInconsistent
	}
	ts, _ := parseQuantity(body.Timestamp)
	out := make([]Tx, 0, len(body.Transactions))
	for _, t := range body.Transactions {
		from, err := core.ParseAddress(t.From)
		if err != nil {
			return Block{}, nil, ErrInconsistent
		}
		var to core.Address
		if t.To != "" {
			if to, err = core.ParseAddress(t.To); err != nil {
				return Block{}, nil, ErrInconsistent
			}
		}
		v, _ := new(big.Int).SetString(strings.TrimPrefix(t.Value, "0x"), 16)
		if v == nil {
			v = new(big.Int)
		}
		out = append(out, Tx{Hash: strings.ToLower(t.Hash), From: from, To: to, Value: v, Input: t.Input})
	}
	_ = ts
	return Block{Number: num, Hash: strings.ToLower(body.Hash)}, out, nil
}

// ReceiptStatus reads a transaction's receipt status: true when it succeeded.
func ReceiptStatus(ctx context.Context, s Source, hash string) (bool, error) {
	raw, err := s.Call(ctx, "eth_getTransactionReceipt", hash)
	if err != nil {
		return false, err
	}
	var r struct{ Status string }
	if err := json.Unmarshal(raw, &r); err != nil || r.Status == "" {
		return false, ErrInconsistent
	}
	return r.Status == "0x1", nil
}

// LooksLike reports whether a is a lookalike of b: a different address that shares the
// first four and the last four hex characters, the shape address poisoning uses so a
// shortened address in a wallet's history looks the same.
func LooksLike(a, b core.Address) bool {
	if a == b {
		return false
	}
	x, y := strings.ToLower(a.LowerHex()[2:]), strings.ToLower(b.LowerHex()[2:])
	return x[:4] == y[:4] && x[len(x)-4:] == y[len(y)-4:]
}

// CanonicalSymbol normalizes a token symbol for comparison: upper case, without spaces,
// dots, dashes, and the look-alike characters scam tokens use.
func CanonicalSymbol(s string) string {
	r := strings.NewReplacer(" ", "", ".", "", "-", "", "_", "", "​", "", "Ꭺ", "A", "Ｕ", "U", "Ｓ", "S", "Ｄ", "D", "Ｃ", "C", "Ε", "E", "Τ", "T", "Η", "H", "О", "O", "С", "C")
	return strings.ToUpper(r.Replace(strings.TrimSpace(s)))
}

// ScamText reports whether a token name or symbol carries the marks of a scam airdrop: a
// web address or a call to claim or visit.
func ScamText(s string) bool {
	l := strings.ToLower(s)
	for _, w := range []string{"http", "www.", ".com", ".io", ".xyz", ".org", ".net", "t.me", "claim", "visit", "reward", "airdrop", "voucher", "free "} {
		if strings.Contains(l, w) {
			return true
		}
	}
	return false
}

// Receipt is one transaction receipt of a block, with its logs.
type Receipt struct {
	TxHash    string
	BlockHash string // lowercase; empty when the RPC omits it
	From      core.Address
	To        core.Address // zero for a contract creation
	OK        bool
	Logs      []Log
	FeeWei    string // gas used times effective gas price; empty when the receipt omits either
}

// BlockReceipts reads every receipt of block n in one call (eth_getBlockReceipts).
func BlockReceipts(ctx context.Context, s Source, n uint64) ([]Receipt, error) {
	raw, err := s.Call(ctx, "eth_getBlockReceipts", "0x"+strconv.FormatUint(n, 16))
	if err != nil {
		return nil, err
	}
	var body []struct {
		TransactionHash, BlockHash, From, To, Status, BlockNumber string
		GasUsed, EffectiveGasPrice                                string
		Logs                                                      []Log
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, ErrInconsistent
	}
	out := make([]Receipt, 0, len(body))
	for _, b := range body {
		num, err := parseQuantity(b.BlockNumber)
		from, err2 := core.ParseAddress(b.From)
		if err != nil || err2 != nil || num != n {
			return nil, ErrInconsistent
		}
		var to core.Address
		if b.To != "" {
			if to, err = core.ParseAddress(b.To); err != nil {
				return nil, ErrInconsistent
			}
		}
		r := Receipt{TxHash: strings.ToLower(b.TransactionHash), BlockHash: strings.ToLower(b.BlockHash), From: from, To: to, OK: b.Status == "0x1", FeeWei: receiptFee(b.GasUsed, b.EffectiveGasPrice)}
		if len(out) > 0 && out[0].BlockHash != r.BlockHash {
			return nil, ErrInconsistent
		}
		for _, l := range b.Logs {
			idx, err := parseQuantity(l.LogIndex)
			if err != nil || l.Removed {
				return nil, ErrInconsistent
			}
			l.block, l.index = n, idx
			l.Address, l.BlockHash, l.TxHash = strings.ToLower(l.Address), strings.ToLower(l.BlockHash), strings.ToLower(l.TxHash)
			r.Logs = append(r.Logs, l)
		}
		out = append(out, r)
	}
	return out, nil
}

// receiptFee is gasUsed times effectiveGasPrice in wei, or "" when either is missing or malformed.
func receiptFee(gasUsed, price string) string {
	g, ok1 := new(big.Int).SetString(strings.TrimPrefix(gasUsed, "0x"), 16)
	p, ok2 := new(big.Int).SetString(strings.TrimPrefix(price, "0x"), 16)
	if !ok1 || !ok2 || !strings.HasPrefix(gasUsed, "0x") || !strings.HasPrefix(price, "0x") {
		return ""
	}
	return g.Mul(g, p).String()
}

// NamesAddress reports whether one of a log's indexed topics (after the event
// signature) is addr.
func NamesAddress(l Log, addr core.Address) bool {
	want := AddressTopic(addr)
	for _, t := range l.Topics[min(1, len(l.Topics)):] {
		if strings.EqualFold(t, want) {
			return true
		}
	}
	return false
}

// TxValue reads a transaction's ETH value.
func TxValue(ctx context.Context, s Source, hash string) (*big.Int, error) {
	raw, err := s.Call(ctx, "eth_getTransactionByHash", hash)
	if err != nil {
		return nil, err
	}
	var tx struct{ Value string }
	if err := json.Unmarshal(raw, &tx); err != nil || tx.Value == "" {
		return nil, ErrInconsistent
	}
	v, ok := new(big.Int).SetString(strings.TrimPrefix(tx.Value, "0x"), 16)
	if !ok {
		return nil, ErrInconsistent
	}
	return v, nil
}
