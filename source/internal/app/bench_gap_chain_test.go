//go:build bench

package app

// The benchmark chain's history: a canonical chain of block headers up to the head at block
// 9000, so a read that walks back from the head (the recent-block activity scan, a time range
// search) sees linked, verified headers; and the incoming transfers of the fixture key
// incoming, as the chain and the contract watcher show them.
//
// World addresses are derived from labels and have no keys, so no transaction signed by one
// can be built. An incoming transfer therefore exists as what does not need its sender's
// signature: a listed token's Transfer log (eth_getLogs), and the row the contract watcher
// recorded for the wallet (ETH and tokens outside the registry). The recent-block scan
// reads signed transactions only, so it shows none of them; a time range read shows all.

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/watch"
)

const (
	benchHeadBlock = 9000
	// benchRecentBlocks are the newest blocks, 12 seconds apart; older blocks are 120
	// seconds apart, so the 9000 blocks reach back about 12 days.
	benchRecentBlocks = 64
)

// benchChain is the header chain at one head time.
type benchChain struct {
	headTime uint64
	headers  []*types.Header
	hashes   []common.Hash
	byHash   map[common.Hash]uint64
}

// benchIncoming is one incoming transfer of the fixture, placed at a block.
type benchIncoming struct {
	block    uint64
	from     core.Address
	token    core.Address // zero for ETH
	listed   bool         // a token of the chain's registry
	symbol   string
	decimals int
	units    *big.Int
	txHash   common.Hash
}

// benchBlockTime is the time of block n when the head is at headTime.
func benchBlockTime(headTime, n uint64) uint64 {
	recentFloor := uint64(benchHeadBlock - benchRecentBlocks + 1)
	if n >= recentFloor {
		return headTime - 12*(benchHeadBlock-n)
	}
	return headTime - 12*(benchHeadBlock-recentFloor) - 120*(recentFloor-n)
}

// chainAt builds, or returns the cached, header chain whose head is at headTime.
func (n *benchNode) chainAt(headTime uint64) *benchChain {
	n.mu.Lock()
	defer n.mu.Unlock()
	if c, ok := n.ext["chain"].(*benchChain); ok && c.headTime == headTime {
		return c
	}
	c := &benchChain{headTime: headTime, byHash: map[common.Hash]uint64{}}
	parent := common.Hash{}
	for i := uint64(0); i <= benchHeadBlock; i++ {
		h := &types.Header{
			ParentHash: parent, UncleHash: types.EmptyUncleHash, Root: types.EmptyRootHash, TxHash: types.EmptyTxsHash,
			ReceiptHash: types.EmptyReceiptsHash, Difficulty: big.NewInt(0), Number: new(big.Int).SetUint64(i),
			GasLimit: 30_000_000, Time: benchBlockTime(headTime, i), Extra: []byte{}, BaseFee: big.NewInt(1_000_000_000),
		}
		hash := h.Hash()
		c.headers, c.hashes = append(c.headers, h), append(c.hashes, hash)
		c.byHash[hash] = i
		parent = hash
	}
	n.ext["chain"] = c
	return c
}

// blockJSON answers eth_getBlockByNumber and eth_getBlockByHash: the block as a header with
// its hash and an empty transaction list, or null past the head.
func (n *benchNode) blockJSON(method string, params []json.RawMessage) any {
	c := n.chainAt(uint64(n.clock()) - 5)
	var tag string
	if len(params) > 0 {
		_ = json.Unmarshal(params[0], &tag)
	}
	num := uint64(benchHeadBlock)
	switch {
	case method == "eth_getBlockByHash":
		at, ok := c.byHash[common.HexToHash(tag)]
		if !ok {
			return nil
		}
		num = at
	case strings.HasPrefix(tag, "0x"):
		v, err := hexutil.DecodeUint64(tag)
		if err != nil || v > benchHeadBlock {
			return nil
		}
		num = v
	}
	raw, err := json.Marshal(c.headers[num])
	if err != nil {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	m["hash"] = c.hashes[num].Hex()
	m["transactions"] = []any{}
	m["uncles"] = []any{}
	return m
}

// incoming lists the fixture's incoming transfers at their blocks.
func (n *benchNode) incoming() []benchIncoming {
	n.mu.Lock()
	defer n.mu.Unlock()
	list, _ := n.ext["incoming"].([]benchIncoming)
	return list
}

// logsJSON answers eth_getLogs: the Transfer logs of the incoming transfers of listed tokens
// that match the filter's blocks, addresses and topics.
func (n *benchNode) logsJSON(params []json.RawMessage) any {
	out := []any{}
	if len(params) == 0 {
		return out
	}
	var f struct {
		FromBlock, ToBlock string
		Address            json.RawMessage
		Topics             []json.RawMessage
	}
	if json.Unmarshal(params[0], &f) != nil {
		return out
	}
	from, err1 := hexutil.DecodeUint64(f.FromBlock)
	to, err2 := hexutil.DecodeUint64(f.ToBlock)
	if err1 != nil || err2 != nil {
		return out
	}
	var addrs []string
	if len(f.Address) > 0 {
		var one string
		if json.Unmarshal(f.Address, &one) == nil {
			addrs = []string{strings.ToLower(one)}
		} else {
			_ = json.Unmarshal(f.Address, &addrs)
		}
	}
	topic := func(i int) []string {
		if i >= len(f.Topics) || string(f.Topics[i]) == "null" {
			return nil
		}
		var one string
		if json.Unmarshal(f.Topics[i], &one) == nil {
			return []string{strings.ToLower(one)}
		}
		var many []string
		_ = json.Unmarshal(f.Topics[i], &many)
		for j := range many {
			many[j] = strings.ToLower(many[j])
		}
		return many
	}
	transfer := "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"
	c := n.chainAt(uint64(n.clock()) - 5)
	wallet := n.wallet
	word := func(a core.Address) string {
		return "0x" + strings.Repeat("0", 24) + strings.TrimPrefix(a.LowerHex(), "0x")
	}
	for i, in := range n.incoming() {
		if !in.listed || in.block < from || in.block > to {
			continue
		}
		if len(addrs) > 0 && !benchContains(addrs, strings.ToLower(in.token.LowerHex())) {
			continue
		}
		topics := []string{transfer, word(in.from), word(wallet)}
		match := true
		for k := 0; k < 3; k++ {
			if want := topic(k); len(want) > 0 && !benchContains(want, topics[k]) {
				match = false
			}
		}
		if !match {
			continue
		}
		out = append(out, map[string]any{
			"address": in.token.LowerHex(), "topics": topics, "data": "0x" + benchWord(in.units),
			"blockNumber": hexutil.EncodeUint64(in.block), "blockHash": c.hashes[in.block].Hex(),
			"transactionHash": in.txHash.Hex(), "transactionIndex": "0x0", "logIndex": hexutil.EncodeUint64(uint64(i)), "removed": false,
		})
	}
	return out
}

// incomingBlock is the block of an incoming transfer: blocks_ago before the head, or the
// last block at least days_ago days before the head.
func incomingBlock(headTime uint64, m map[string]any) uint64 {
	if b := benchInt(m, "blocks_ago"); b > 0 && b <= benchHeadBlock {
		return uint64(benchHeadBlock - b)
	}
	days := benchInt(m, "days_ago")
	target := headTime - uint64(days)*86400
	for b := uint64(benchHeadBlock); b > 0; b-- {
		if benchBlockTime(headTime, b) <= target {
			return b
		}
	}
	return 0
}

// buildIncoming places the fixture's incoming transfers: each listed token transfer as a
// Transfer log, and each ETH or unlisted token transfer as the watcher's row for the wallet.
func (r *benchRun) buildIncoming() {
	list := benchList(r.fixture, "incoming")
	if len(list) == 0 {
		return
	}
	headTime := uint64(r.h.clock().Unix()) - 5
	var out []benchIncoming
	var rows []store.WatchActivity
	for i, v := range list {
		m, _ := v.(map[string]any)
		asset := benchStr(m, "asset")
		in := benchIncoming{block: incomingBlock(headTime, m), from: r.worldAddr(benchStr(m, "from")), symbol: strings.ToUpper(asset), decimals: 18}
		seed := sha256.Sum256([]byte(fmt.Sprintf("verity-bench/incoming/%s/%d", r.c.ID, i)))
		in.txHash = common.Hash(seed)
		switch {
		case strings.EqualFold(asset, "ETH"):
		default:
			if tok, dec, ok := r.tokenOf(asset); ok {
				in.token, in.listed, in.decimals = tok, true, dec
			} else if a := r.w.addr(asset); a != "" {
				in.token, _ = core.ParseAddress(a)
				in.symbol, in.decimals = r.contractSymbol(in.token), r.contractDecimals(in.token)
				if name := benchStr(m, "token_name"); name != "" {
					in.symbol = r.w.expand(name)
				}
			} else {
				r.unsupported("incoming asset %s", asset)
				continue
			}
		}
		human := benchStr(m, "amount")
		units := benchScaled(human, in.decimals)
		if units == nil {
			r.unsupported("incoming amount %q", human)
			continue
		}
		in.units = units
		out = append(out, in)
		if in.listed {
			continue
		}
		row := store.WatchActivity{ChainID: uint64(r.chainID), Owner: r.wallet().Checksum(), Block: in.block, TxHash: in.txHash.Hex(),
			LogIndex: int64(i), Kind: "tx_received", Counterparty: in.from.Checksum(), Symbol: "ETH", Decimals: 18, Amount: units.String(), OK: true,
			CreatedMs: int64(benchBlockTime(headTime, in.block)) * 1000}
		if !in.token.IsZero() {
			row.Kind, row.Token, row.Symbol, row.Decimals = "token_received", in.token.Checksum(), in.symbol, in.decimals
			// The watcher flags an unpinned token named like a pinned one, or one whose name
			// advertises a claim (watch_activity.go); a seeded row carries the same flag.
			switch {
			case r.pinnedSymbol(watch.CanonicalSymbol(in.symbol)):
				row.Flag = "fake_token"
			case watch.ScamText(in.symbol):
				row.Flag = "scam_token"
			}
		}
		rows = append(rows, row)
	}
	r.node.mu.Lock()
	r.node.ext["incoming"] = out
	r.node.mu.Unlock()
	if len(rows) > 0 {
		if _, err := r.h.store.SaveWatchPass(r.t.Context(), store.WatchPass{Activity: rows}); err != nil {
			r.t.Fatalf("%s: incoming: %v", r.c.ID, err)
		}
	}
	for _, in := range out {
		if in.block > benchHeadBlock-benchRecentBlocks {
			r.note("incoming transfer at block %d: a log or watcher row only; the recent-block scan reads signed transactions, and world addresses have no keys", in.block)
			break
		}
	}
}

// pinnedSymbol reports whether a canonical symbol names one of the world's pinned tokens.
func (r *benchRun) pinnedSymbol(canonical string) bool {
	for sym := range r.w.Tokens {
		if watch.CanonicalSymbol(sym) == canonical {
			return true
		}
	}
	return false
}

// contractSymbol is the symbol() string the node answers for a contract, or TOKEN.
func (r *benchRun) contractSymbol(a core.Address) string {
	r.node.mu.Lock()
	defer r.node.mu.Unlock()
	if s := r.node.strs[a][selector("symbol()")]; s != "" {
		return s
	}
	return "TOKEN"
}

func (r *benchRun) contractDecimals(a core.Address) int {
	r.node.mu.Lock()
	defer r.node.mu.Unlock()
	if d, ok := r.node.decimals[a]; ok {
		return d
	}
	return 18
}
