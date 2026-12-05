package read

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"testing"

	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestReadHeadUsesFetchVerifiedHeader(t *testing.T) {
	blockRaw, blockObj := loadFixtureBlockResult(t, "sepolia-block-12055580.json")
	mc := &mockCaller{chainHex: "0xaa36a7", blockJSON: []json.RawMessage{blockRaw}}
	head, err := ReadHeadWithCaller(context.Background(), mc, core.Sepolia)
	if err != nil {
		t.Fatalf("ReadHeadWithCaller: %v", err)
	}
	want, err := VerifyHeaderJSON(blockRaw)
	if err != nil {
		t.Fatal(err)
	}
	if head != want || head.Hash != common.HexToHash(blockObj["hash"].(string)) {
		t.Fatalf("head = %+v, want %+v", head, want)
	}
	if len(mc.calls) != 2 || mc.calls[0].method != "eth_chainId" || mc.calls[1].method != "eth_getBlockByNumber" || mc.calls[1].args[0] != "latest" {
		t.Fatalf("calls = %+v, want eth_chainId then eth_getBlockByNumber(latest)", mc.calls)
	}

	wrong := &mockCaller{chainHex: "0x7a69", blockJSON: []json.RawMessage{blockRaw}}
	if _, err := ReadHeadWithCaller(context.Background(), wrong, core.Sepolia); !errors.Is(err, ErrWrongChain) {
		t.Fatalf("wrong chain err = %v, want ErrWrongChain", err)
	}
	if len(wrong.calls) != 1 {
		t.Fatalf("a header was read after the chain check failed: %+v", wrong.calls)
	}
}

func TestHeadWithoutBaseFeeReportsNone(t *testing.T) {
	blockRaw, _ := loadFixtureBlockResult(t, "sepolia-block-12055580.json")
	london, err := VerifyHeaderJSON(blockRaw)
	if err != nil {
		t.Fatal(err)
	}
	if !london.HasBaseFee || london.BaseFeeString() != london.BaseFeeWei.String() {
		t.Fatalf("London header = %+v, base fee %q", london, london.BaseFeeString())
	}

	pre := &types.Header{Number: big.NewInt(7), Time: 1438269988, Difficulty: big.NewInt(1)}
	raw, err := json.Marshal(pre)
	if err != nil {
		t.Fatal(err)
	}
	head, err := VerifyHeaderJSON(raw)
	if err != nil {
		t.Fatalf("pre-London header: %v", err)
	}
	if head.HasBaseFee || head.BaseFeeString() != "" {
		t.Fatalf("pre-London head = %+v, base fee %q, want none", head, head.BaseFeeString())
	}
}
