package query

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// rangeChain is a fake chain whose block n has time base+12n, with some token logs.
type rangeChain struct {
	base  uint64
	logs  []map[string]any
	calls int
}

func (c *rangeChain) header(n uint64) json.RawMessage {
	hdr := &types.Header{ParentHash: common.Hash{1}, UncleHash: types.EmptyUncleHash, Root: types.EmptyRootHash, TxHash: types.EmptyTxsHash,
		ReceiptHash: types.EmptyReceiptsHash, Difficulty: big.NewInt(0), Number: new(big.Int).SetUint64(n), GasLimit: 30_000_000,
		Time: c.base + 12*n, Extra: []byte{}, BaseFee: big.NewInt(1)}
	raw, _ := json.Marshal(hdr)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	m["hash"], m["transactions"] = hdr.Hash().Hex(), []string{}
	out, _ := json.Marshal(m)
	return out
}

func (c *rangeChain) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	c.calls++
	switch method {
	case "eth_getBlockByNumber":
		n, _ := hexutil.DecodeUint64(args[0].(string))
		return c.header(n), nil
	case "eth_getLogs":
		q := args[0].(map[string]any)
		from, _ := hexutil.DecodeUint64(q["fromBlock"].(string))
		to, _ := hexutil.DecodeUint64(q["toBlock"].(string))
		topics := q["topics"].([]any)
		out := []map[string]any{}
		for _, l := range c.logs {
			n, _ := hexutil.DecodeUint64(l["blockNumber"].(string))
			ts := l["topics"].([]string)
			match := true
			for i, want := range topics {
				if w, ok := want.(string); ok && !strings.EqualFold(ts[i], w) {
					match = false
				}
			}
			if n >= from && n <= to && match {
				out = append(out, l)
			}
		}
		return json.Marshal(out)
	}
	return nil, fmt.Errorf("unexpected %s", method)
}

func topicOf(a core.Address) string {
	return "0x000000000000000000000000" + strings.TrimPrefix(a.LowerHex(), "0x")
}

func TestRangeBlocksFindsBlocksByTimestamp(t *testing.T) {
	c := &rangeChain{base: 1_700_000_000}
	head, err := HeaderAt(context.Background(), c, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	at := func(n uint64) time.Time { return time.Unix(int64(c.base+12*n), 0) }
	// [time of block 100, time of block 200) is blocks 100..199; a time between blocks
	// rounds up to the next block.
	from, to, ok, clipped, err := RangeBlocks(context.Background(), c, head, at(100), at(200))
	if err != nil || !ok || clipped || from != 100 || to != 199 {
		t.Fatalf("range: %d..%d ok=%v clipped=%v err=%v", from, to, ok, clipped, err)
	}
	if n, _ := BlockAtTime(context.Background(), c, head, at(100).Add(5*time.Second)); n != 101 {
		t.Fatalf("between blocks: %d", n)
	}
	if c.calls > 60 {
		t.Fatalf("%d header reads; a binary search needs about 30", c.calls)
	}
	// Entirely after the head: no block.
	if _, _, ok, _, _ := RangeBlocks(context.Background(), c, head, at(20_000), time.Time{}); ok {
		t.Fatal("a future range held blocks")
	}
}

func TestTokenTransfersReadsTheAccountsLogsOnce(t *testing.T) {
	usdc := registry.Token{Symbol: "USDC", Decimals: 6, Address: core.Address{19: 0xc1}}
	other := core.Address{19: 0xee}
	acct, peer := core.Address{19: 0xa1}, core.Address{19: 0xb2}
	log := func(token core.Address, from, to core.Address, n uint64, idx int, value int64) map[string]any {
		return map[string]any{"address": token.LowerHex(), "blockNumber": hexutil.EncodeUint64(n), "transactionHash": fmt.Sprintf("0x%064x", n),
			"logIndex": hexutil.EncodeUint64(uint64(idx)), "data": fmt.Sprintf("0x%064x", value), "topics": []string{transferTopic, topicOf(from), topicOf(to)}}
	}
	c := &rangeChain{base: 1_700_000_000, logs: []map[string]any{
		log(usdc.Address, peer, acct, 150, 0, 2_000_000), // received
		log(usdc.Address, acct, peer, 160, 1, 500_000),   // sent
		log(other, peer, acct, 170, 0, 9),                // a token outside the list
		log(usdc.Address, peer, other, 175, 0, 7),        // not the account
		log(usdc.Address, peer, acct, 400, 0, 1),         // outside the range
	}}
	got, incomplete, err := TokenTransfers(context.Background(), c, []registry.Token{usdc}, acct, 100, 300, 50)
	if err != nil || incomplete {
		t.Fatalf("%v incomplete=%v", err, incomplete)
	}
	if len(got) != 2 || got[0].Block != 160 || got[0].From != acct || got[1].To != acct || got[1].Units.String() != "2000000" || got[1].Time.IsZero() {
		t.Fatalf("transfers: %+v", got)
	}
}

func TestTokenTransfersSkipsShortTopics(t *testing.T) {
	usdc := registry.Token{Symbol: "USDC", Decimals: 6, Address: core.Address{19: 0xc1}}
	acct := core.Address{19: 0xa1}
	// A bad RPC returns Transfer logs with a short topic or non-zero upper address padding.
	dirtyTopic := "0x000000000000000000000001" + acct.LowerHex()[2:]
	c := &rangeChain{base: 1_700_000_000, logs: []map[string]any{
		{"address": usdc.Address.LowerHex(), "blockNumber": hexutil.EncodeUint64(150),
			"transactionHash": fmt.Sprintf("0x%064x", 150), "logIndex": "0x0", "data": fmt.Sprintf("0x%064x", 5), "topics": []string{transferTopic, "0x1234", topicOf(acct)}},
		{"address": usdc.Address.LowerHex(), "blockNumber": hexutil.EncodeUint64(151),
			"transactionHash": fmt.Sprintf("0x%064x", 151), "logIndex": "0x0", "data": fmt.Sprintf("0x%064x", 5), "topics": []string{transferTopic, dirtyTopic, topicOf(acct)}},
	}}
	got, _, err := TokenTransfers(context.Background(), c, []registry.Token{usdc}, acct, 100, 300, 50)
	if err != nil || len(got) != 0 {
		t.Fatalf("invalid topics: %+v %v", got, err)
	}
}
