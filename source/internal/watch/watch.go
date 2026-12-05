// Package watch is the pure logic of the contract watcher (DA-99): scan ranges, reorg
// checks, dedupe keys, log validation, code and proxy baselines, and approval decoding. It
// has no network, store or UI imports. The app passes a Source, so tests run without an
// RPC. The watcher only reads; it never signs, sends or prepares a transaction.
package watch

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"accesslayer/internal/core"

	"github.com/ethereum/go-ethereum/crypto"
)

// Severity of an alert.
type Severity string

const (
	Info     Severity = "info"
	Warning  Severity = "warning"
	Critical Severity = "critical"
)

// Defaults of the plan, section 3.3.
const (
	// ConfirmDepth keeps scans this many blocks behind the head, so a lagging log index
	// does not hide logs and most reorgs settle first.
	ConfirmDepth = 2
	// ReorgRewind is how far a cursor goes back after its block hash changed.
	ReorgRewind = 64
	// MaxChunksPerPass bounds catch-up work after the app was closed.
	MaxChunksPerPass = 5
	// MinChunk is the smallest log range after an RPC refuses a range as too large.
	MinChunk = 10
)

// ERC-1967 proxy slots: keccak256 of the label, minus one.
var (
	SlotImplementation = erc1967Slot("eip1967.proxy.implementation")
	SlotAdmin          = erc1967Slot("eip1967.proxy.admin")
	SlotBeacon         = erc1967Slot("eip1967.proxy.beacon")
)

func erc1967Slot(label string) string {
	n := new(big.Int).SetBytes(crypto.Keccak256([]byte(label)))
	n.Sub(n, big.NewInt(1))
	return "0x" + hex.EncodeToString(n.FillBytes(make([]byte, 32)))
}

// ApprovalTopic is the topic of ERC-20 Approval(address indexed owner, address indexed
// spender, uint256 value).
var ApprovalTopic = "0x" + hex.EncodeToString(crypto.Keccak256([]byte("Approval(address,address,uint256)")))

// Source is the read-only chain access the watcher needs. Call is one JSON-RPC request
// that returns the raw result; the app backs it with its egress-checked RPC clients.
type Source interface {
	ChainID() uint64
	Call(ctx context.Context, method string, args ...any) (json.RawMessage, error)
}

// Block is one block number and its hash.
type Block struct {
	Number uint64
	Hash   string
}

// Head reads the latest block.
func Head(ctx context.Context, s Source) (Block, error) {
	return blockByNumber(ctx, s, "latest")
}

// BlockAt reads block n.
func BlockAt(ctx context.Context, s Source, n uint64) (Block, error) {
	return blockByNumber(ctx, s, "0x"+strconv.FormatUint(n, 16))
}

func blockByNumber(ctx context.Context, s Source, tag string) (Block, error) {
	raw, err := s.Call(ctx, "eth_getBlockByNumber", tag, false)
	if err != nil {
		return Block{}, err
	}
	var b struct {
		Number string `json:"number"`
		Hash   string `json:"hash"`
	}
	if err := json.Unmarshal(raw, &b); err != nil || b.Hash == "" {
		return Block{}, fmt.Errorf("watch: block %s: malformed response", tag)
	}
	n, err := parseQuantity(b.Number)
	if err != nil {
		return Block{}, fmt.Errorf("watch: block %s: %w", tag, err)
	}
	return Block{Number: n, Hash: strings.ToLower(b.Hash)}, nil
}

// Code reads the code at addr at block n and returns its keccak256 hash, or "" when the
// address holds no code.
func CodeHash(ctx context.Context, s Source, addr core.Address, n uint64) (string, error) {
	raw, err := s.Call(ctx, "eth_getCode", addr.LowerHex(), "0x"+strconv.FormatUint(n, 16))
	if err != nil {
		return "", err
	}
	code, err := decodeHexResult(raw)
	if err != nil {
		return "", fmt.Errorf("watch: code of %s: %w", addr.Checksum(), err)
	}
	if len(code) == 0 {
		return "", nil
	}
	return "0x" + hex.EncodeToString(crypto.Keccak256(code)), nil
}

// SlotAddress reads a storage slot that holds an address, such as an ERC-1967 slot, and
// returns it lowercased, or "" when the slot is empty.
func SlotAddress(ctx context.Context, s Source, addr core.Address, slot string, n uint64) (string, error) {
	raw, err := s.Call(ctx, "eth_getStorageAt", addr.LowerHex(), slot, "0x"+strconv.FormatUint(n, 16))
	if err != nil {
		return "", err
	}
	word, err := decodeHexResult(raw)
	if err != nil || len(word) != 32 {
		return "", fmt.Errorf("watch: slot of %s: malformed response", addr.Checksum())
	}
	if new(big.Int).SetBytes(word).Sign() == 0 {
		return "", nil
	}
	return "0x" + hex.EncodeToString(word[12:]), nil
}

// CallUint is an eth_call at block n that returns one uint256 word.
func CallUint(ctx context.Context, s Source, to core.Address, data []byte, n uint64) (*big.Int, error) {
	raw, err := s.Call(ctx, "eth_call", map[string]string{"to": to.LowerHex(), "data": "0x" + hex.EncodeToString(data)}, "0x"+strconv.FormatUint(n, 16))
	if err != nil {
		return nil, err
	}
	out, err := decodeHexResult(raw)
	if err != nil || len(out) < 32 {
		return nil, fmt.Errorf("watch: call to %s: malformed response", to.Checksum())
	}
	return new(big.Int).SetBytes(out[:32]), nil
}

// Log is one event log as eth_getLogs returns it.
type Log struct {
	Address     string   `json:"address"`
	Topics      []string `json:"topics"`
	Data        string   `json:"data"`
	BlockNumber string   `json:"blockNumber"`
	BlockHash   string   `json:"blockHash"`
	TxHash      string   `json:"transactionHash"`
	LogIndex    string   `json:"logIndex"`
	Removed     bool     `json:"removed"`
	block       uint64
	index       uint64
}

// Block is the log's block number, set by Logs.
func (l Log) Block() uint64 { return l.block }

// Index is the log's index in its block, set by Logs.
func (l Log) Index() uint64 { return l.index }

// ErrInconsistent is a log response that cannot be trusted: a log outside the range,
// a removed log, or a log from another address. The scan keeps its cursor.
var ErrInconsistent = errors.New("watch: inconsistent log response")

// ErrRangeTooLarge is an RPC refusal of the log range; the caller halves the chunk.
var ErrRangeTooLarge = errors.New("watch: log range too large")

// Logs reads the logs of addresses with topics between from and to, inclusive. It refuses
// the whole response if any log is outside the range, removed, or from another address.
func Logs(ctx context.Context, s Source, addresses []core.Address, topics []any, from, to uint64) ([]Log, error) {
	addrs := make([]string, len(addresses))
	want := make(map[string]bool, len(addresses))
	for i, a := range addresses {
		addrs[i] = a.LowerHex()
		want[addrs[i]] = true
	}
	filter := map[string]any{
		"address":   addrs,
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
		if err != nil || l.Removed || n < from || n > to || !want[strings.ToLower(l.Address)] {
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

// IsRangeError reports whether an RPC error refuses a log range as too large. Providers
// word it differently, so this matches the common phrases.
func IsRangeError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"block range", "range too large", "too many blocks", "query returned more than", "exceed maximum block range", "limit exceeded", "range limit"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// IsRateLimit reports whether an RPC error is a rate limit.
func IsRateLimit(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "429") || strings.Contains(msg, "rate limit") || strings.Contains(msg, "too many requests")
}

// Cursor is the scan state of one event rule for one owner on one chain.
type Cursor struct {
	Next     uint64 // first block not yet scanned
	LastHash string // hash of block Next-1 when it was scanned, "" before the first scan
}

// NextRange is the next scan range from cursor next, never past head-confirm and at most
// chunk blocks wide. ok is false when the cursor is caught up.
func NextRange(next, head, confirm, chunk uint64) (from, to uint64, ok bool) {
	if chunk == 0 || head < confirm {
		return 0, 0, false
	}
	safe := head - confirm
	if next > safe {
		return 0, 0, false
	}
	to = next + chunk - 1
	if to > safe || to < next {
		to = safe
	}
	return next, to, true
}

// CheckReorg reports whether the chain moved under a cursor: the stored hash of the last
// scanned block no longer matches the chain's hash for that block.
func CheckReorg(storedHash, actualHash string) bool {
	return storedHash != "" && !strings.EqualFold(storedHash, actualHash)
}

// Rewind is the cursor after a reorg: depth blocks back, never below floor.
func Rewind(next, depth, floor uint64) uint64 {
	if next < floor+depth {
		return floor
	}
	return next - depth
}

// DedupeKey is the stable key of an alert. For a log it includes the block hash, so a log
// that a reorg moved to a new block can alert again, and a re-scan of the same block cannot.
func DedupeKey(chainID uint64, ruleID string, parts ...string) string {
	h := crypto.Keccak256([]byte(strconv.FormatUint(chainID, 10) + "|" + ruleID + "|" + strings.ToLower(strings.Join(parts, "|"))))
	return hex.EncodeToString(h[:16])
}

// Approval is one decoded ERC-20 Approval log.
type Approval struct {
	Token   core.Address
	Owner   core.Address
	Spender core.Address
	Value   *big.Int
}

// DecodeApproval decodes an Approval log. ok is false for any other log.
func DecodeApproval(l Log) (Approval, bool) {
	if len(l.Topics) != 3 || !strings.EqualFold(l.Topics[0], ApprovalTopic) {
		return Approval{}, false
	}
	token, err1 := core.ParseAddress(l.Address)
	owner, ok1 := topicAddress(l.Topics[1])
	spender, ok2 := topicAddress(l.Topics[2])
	data, err2 := hex.DecodeString(strings.TrimPrefix(l.Data, "0x"))
	if err1 != nil || !ok1 || !ok2 || err2 != nil || len(data) != 32 {
		return Approval{}, false
	}
	return Approval{Token: token, Owner: owner, Spender: spender, Value: new(big.Int).SetBytes(data)}, true
}

// AddressTopic is addr as a 32-byte log topic.
func AddressTopic(addr core.Address) string {
	return "0x000000000000000000000000" + strings.TrimPrefix(addr.LowerHex(), "0x")
}

func topicAddress(topic string) (core.Address, bool) {
	b, err := hex.DecodeString(strings.TrimPrefix(topic, "0x"))
	if err != nil || len(b) != 32 || new(big.Int).SetBytes(b[:12]).Sign() != 0 {
		return core.Address{}, false
	}
	var a core.Address
	copy(a[:], b[12:])
	return a, true
}

// Baseline is the recorded code hash and proxy slots of one pinned contract.
type Baseline struct {
	CodeHash string
	Impl     string
	Admin    string
	Beacon   string
	Block    uint64
}

// Changes lists what differs between a recorded baseline and the current state, in plain
// words, such as "proxy implementation". An empty list means nothing changed.
func (b Baseline) Changes(now Baseline) []string {
	var out []string
	if !strings.EqualFold(b.CodeHash, now.CodeHash) {
		if now.CodeHash == "" {
			out = append(out, "code removed")
		} else {
			out = append(out, "code")
		}
	}
	if !strings.EqualFold(b.Impl, now.Impl) {
		out = append(out, "proxy implementation")
	}
	if !strings.EqualFold(b.Admin, now.Admin) {
		out = append(out, "proxy admin")
	}
	if !strings.EqualFold(b.Beacon, now.Beacon) {
		out = append(out, "proxy beacon")
	}
	return out
}

// ReadBaseline reads the code hash and the three ERC-1967 slots of addr at block n.
func ReadBaseline(ctx context.Context, s Source, addr core.Address, n uint64) (Baseline, error) {
	code, err := CodeHash(ctx, s, addr, n)
	if err != nil {
		return Baseline{}, err
	}
	b := Baseline{CodeHash: code, Block: n}
	for _, slot := range []struct {
		slot string
		out  *string
	}{{SlotImplementation, &b.Impl}, {SlotAdmin, &b.Admin}, {SlotBeacon, &b.Beacon}} {
		if *slot.out, err = SlotAddress(ctx, s, addr, slot.slot, n); err != nil {
			return Baseline{}, err
		}
	}
	return b, nil
}

func decodeHexResult(raw json.RawMessage) ([]byte, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil || !strings.HasPrefix(s, "0x") {
		return nil, errors.New("not a hex string")
	}
	return hex.DecodeString(s[2:])
}

func parseQuantity(s string) (uint64, error) {
	if !strings.HasPrefix(s, "0x") || len(s) < 3 {
		return 0, fmt.Errorf("bad quantity %q", s)
	}
	return strconv.ParseUint(s[2:], 16, 64)
}
