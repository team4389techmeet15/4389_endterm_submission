package xchain

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

// testdata/op_sepolia_deposits.json holds two TransactionDeposited logs of the OP Sepolia
// OptimismPortal on Ethereum Sepolia, read from a public RPC on 2026-11-30, with the hash of
// the L2 deposit transaction that OP Sepolia's public RPC returned for each and the
// L2CrossDomainMessenger event of its receipt: the first relayed, the second failed to relay.
type depositVector struct {
	BlockHash string   `json:"l1_block_hash"`
	LogIndex  uint64   `json:"log_index"`
	Topics    []string `json:"topics"`
	Data      string   `json:"data"`
	L2Hash    string   `json:"l2_hash"`
	Messenger string   `json:"l2_messenger_topic"`
}

func depositVectors(t *testing.T) []depositVector {
	raw, err := os.ReadFile("testdata/op_sepolia_deposits.json")
	if err != nil {
		t.Fatal(err)
	}
	var v []depositVector
	if err := json.Unmarshal(raw, &v); err != nil || len(v) != 2 {
		t.Fatalf("vectors: %v", err)
	}
	return v
}

func vectorTopics(v depositVector) [][32]byte {
	var topics [][32]byte
	for _, x := range v.Topics {
		topics = append(topics, common.HexToHash(x))
	}
	return topics
}

func TestDepositTxHashMatchesOPSepolia(t *testing.T) {
	for _, v := range depositVectors(t) {
		got, err := DepositTxHash(common.HexToHash(v.BlockHash), v.LogIndex, vectorTopics(v), hexutil.MustDecode(v.Data))
		if err != nil || common.Hash(got) != common.HexToHash(v.L2Hash) {
			t.Fatalf("hash %x, %v; want %s", got, err, v.L2Hash)
		}
		// Another log index of the same block is another deposit.
		if other, _ := DepositTxHash(common.HexToHash(v.BlockHash), v.LogIndex+1, vectorTopics(v), hexutil.MustDecode(v.Data)); other == got {
			t.Fatal("log index does not change the hash")
		}
	}
}

func TestDepositTxHashRefusesMalformedLogs(t *testing.T) {
	v := depositVectors(t)[0]
	data := hexutil.MustDecode(v.Data)
	topics := vectorTopics(v)
	wrongTopic := append([][32]byte{{1}}, topics[1:]...)
	if _, err := DepositTxHash(common.HexToHash(v.BlockHash), v.LogIndex, wrongTopic, data); err == nil {
		t.Fatal("accepted another event")
	}
	if _, err := DepositTxHash(common.HexToHash(v.BlockHash), v.LogIndex, topics, data[:100]); err == nil {
		t.Fatal("accepted truncated data")
	}
	if _, err := DepositTxHash(common.HexToHash(v.BlockHash), v.LogIndex, topics[:3], data); err == nil {
		t.Fatal("accepted three topics")
	}
}

func TestRelayOutcome(t *testing.T) {
	want := []string{"arrived", "relay_failed"}
	for i, v := range depositVectors(t) {
		logs := []Log{{Address: must("0x4200000000000000000000000000000000000016"), Topics: [][32]byte{{9}}},
			{Address: L2Messenger, Topics: [][32]byte{common.HexToHash(v.Messenger)}}}
		if got := RelayOutcome(logs); got != want[i] {
			t.Fatalf("vector %d: %q, want %q", i, got, want[i])
		}
	}
	if got := RelayOutcome(nil); got != "" {
		t.Fatalf("no logs: %q", got)
	}
}
