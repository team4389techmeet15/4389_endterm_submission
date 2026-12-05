package sim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

// fakeSimCalls is a node that runs WETH deposits in eth_simulateV1. It keeps no state
// between requests, as a node simulating from the pinned block does.
type fakeSimCalls struct {
	chainID    core.ChainID
	headerJSON json.RawMessage
	sender     core.Address
	weth       core.Address
	native     map[core.Address]*big.Int
	nonce      uint64
	// revert makes every deposit fail.
	revert bool
	// requests records the validation flag and the call objects of each eth_simulateV1.
	requests []simRequestSeen
}

type simRequestSeen struct {
	validation, traceTransfers bool
	calls                      []map[string]any
}

var (
	selDeposit   = []byte{0xd0, 0xe3, 0x0d, 0xb0}
	depositTopic = crypto.Keccak256Hash([]byte("Deposit(address,uint256)"))
)

const depositGas = 30_000

func (f *fakeSimCalls) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	switch method {
	case "eth_chainId":
		return json.Marshal(f.chainID.Hex())
	case "eth_getBlockByNumber":
		return f.headerJSON, nil
	case "eth_getTransactionCount":
		return json.Marshal(hexutil.Uint64(f.nonce))
	case "eth_maxPriorityFeePerGas":
		return json.Marshal(hexutil.EncodeBig(big.NewInt(1)))
	case "eth_getCode":
		if args[0] == f.weth.LowerHex() {
			return json.Marshal("0x6080")
		}
		return json.Marshal("0x")
	case "eth_simulateV1":
		return f.simulate(args[0].(map[string]any))
	}
	return nil, fmt.Errorf("unexpected method %s", method)
}

func (f *fakeSimCalls) simulate(payload map[string]any) (json.RawMessage, error) {
	validation := payload["validation"].(bool)
	trace := payload["traceTransfers"].(bool)
	native := map[core.Address]*big.Int{}
	for k, v := range f.native {
		native[k] = new(big.Int).Set(v)
	}
	wethOf := map[core.Address]*big.Int{}
	seen := simRequestSeen{validation: validation, traceTransfers: trace}
	nonce := f.nonce
	var blocks []map[string]any
	for _, b := range payload["blockStateCalls"].([]map[string]any) {
		var results []map[string]any
		for _, c := range b["calls"].([]map[string]any) {
			seen.calls = append(seen.calls, c)
			to, _ := core.ParseAddress(c["to"].(string))
			data := hexutil.MustDecode(c["data"].(string))
			res := map[string]any{"status": "0x1", "gasUsed": hexutil.Uint64(21_000), "returnData": "0x", "logs": []any{}}
			switch {
			case to == balanceReader:
				var a core.Address
				copy(a[:], data[12:32])
				res["returnData"] = hexutil.Encode(common.LeftPadBytes(bigOr0(native[a]).Bytes(), 32))
			case to == codeHashReader:
				res["returnData"] = hexutil.Encode(crypto.Keccak256(nil))
			case to == f.weth && bytes.Equal(data, selDeposit):
				value := hexutil.MustDecodeBig(c["value"].(string))
				if validation {
					if c["nonce"] != hexutil.Uint64(nonce) || c["gas"].(hexutil.Uint64) < depositGas {
						res["status"] = "0x0"
					}
					nonce++
				}
				if f.revert {
					res["status"] = "0x0"
					res["returnData"] = "0x08c379a0"
				}
				if res["status"] == "0x1" {
					native[f.sender] = new(big.Int).Sub(native[f.sender], value)
					native[f.weth] = new(big.Int).Add(bigOr0(native[f.weth]), value)
					wethOf[f.sender] = new(big.Int).Add(bigOr0(wethOf[f.sender]), value)
					logs := []any{logJSON(f.weth.LowerHex(), []common.Hash{depositTopic, addrTopic(f.sender)}, value)}
					if trace {
						logs = append(logs, logJSON(traceTransferEmitter.Hex(), []common.Hash{transferTopicHash, addrTopic(f.sender), addrTopic(f.weth)}, value))
					}
					res["logs"] = logs
				}
				res["gasUsed"] = hexutil.Uint64(depositGas)
			case to == f.weth && len(data) == 36 && bytes.Equal(data[:4], []byte{0x70, 0xa0, 0x82, 0x31}):
				var a core.Address
				copy(a[:], data[16:36])
				res["returnData"] = hexutil.Encode(common.LeftPadBytes(bigOr0(wethOf[a]).Bytes(), 32))
			}
			results = append(results, res)
		}
		if results == nil {
			results = []map[string]any{}
		}
		blocks = append(blocks, map[string]any{"baseFeePerGas": "0xa", "calls": results})
	}
	f.requests = append(f.requests, seen)
	return json.Marshal(blocks)
}

func bigOr0(v *big.Int) *big.Int {
	if v == nil {
		return new(big.Int)
	}
	return v
}

func addrTopic(a core.Address) common.Hash { return common.BytesToHash(a[:]) }

func logJSON(addr string, topics []common.Hash, value *big.Int) map[string]any {
	return map[string]any{
		"address": addr, "topics": topics, "data": hexutil.Encode(common.LeftPadBytes(value.Bytes(), 32)),
		"blockNumber": "0x65", "transactionHash": common.Hash{0x1}.Hex(), "transactionIndex": "0x0",
		"blockHash": common.Hash{0x2}.Hex(), "logIndex": "0x0", "removed": false,
	}
}

func newSimCallsFixture(t *testing.T) (*fakeSimCalls, *RPCV1Simulator, CallsRequest) {
	t.Helper()
	_, head, hdrJSON := makeVerifiedHeader(100, 1_770_000_000, big.NewInt(10))
	sender, weth := core.Address{0x51}, core.Address{0xee}
	f := &fakeSimCalls{chainID: core.Anvil, headerJSON: hdrJSON, sender: sender, weth: weth, nonce: 7,
		native: map[core.Address]*big.Int{sender: big.NewInt(1_000_000_000_000_000)}}
	s, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Anvil, Caller: f})
	if err != nil {
		t.Fatal(err)
	}
	value, err := core.UnitsFromBigInt(big.NewInt(1000))
	if err != nil {
		t.Fatal(err)
	}
	req := CallsRequest{
		Calls: []chain.Payload{{ChainID: core.Anvil, From: sender, To: weth, Value: value, Data: selDeposit}},
		From:  sender, Head: head, Nonce: 7, Tokens: []core.Address{weth}, NowUnix: 1_770_000_100,
	}
	return f, s, req
}

// A WETH deposit over eth_simulateV1: the read run gives the effects with no gas paid, and
// the checked run sends the call as a real transaction with its nonce and quoted gas.
func TestRPCV1SimulateCallsReportsEffects(t *testing.T) {
	f, s, req := newSimCallsFixture(t)
	res, err := s.SimulateCalls(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Mode != ModeRPCSimulateV1 || len(res.Warnings) != 1 || res.Warnings[0].Code != WarningCodeRPCTrusted {
		t.Fatalf("mode %s, warnings %v", res.Mode, res.Warnings)
	}
	if len(res.Outcomes) != 1 || res.Outcomes[0].GasUsed != depositGas || len(res.Batches) != 1 || res.SenderNonceDelta != 1 {
		t.Fatalf("outcomes %+v, batches %v, nonce delta %d", res.Outcomes, res.Batches, res.SenderNonceDelta)
	}
	if got := res.NativeDelta[f.sender]; got.Cmp(big.NewInt(-1000)) != 0 {
		t.Fatalf("native delta %s, want -1000 with no gas", got)
	}
	if got := res.TokenDelta[f.sender][f.weth]; got.Cmp(big.NewInt(1000)) != 0 {
		t.Fatalf("WETH delta %s", got)
	}
	if len(res.ValueMoves) != 1 || res.ValueMoves[0].To != f.weth || res.OtherSenderEvents != 1 || len(res.TokenMoves) != 0 {
		t.Fatalf("value moves %+v, other events %d, token moves %+v", res.ValueMoves, res.OtherSenderEvents, res.TokenMoves)
	}
	if res.Fees[0].GasLimit != (depositGas*6+4)/5 || res.GasLimits[0] != res.Fees[0].GasLimit || res.GasPaidWei.Sign() <= 0 {
		t.Fatalf("fees %+v", res.Fees[0])
	}

	if len(f.requests) != 2 {
		t.Fatalf("%d eth_simulateV1 requests, want the read run and the checked run", len(f.requests))
	}
	read, checked := f.requests[0], f.requests[1]
	if read.validation || !read.traceTransfers || !checked.validation || checked.traceTransfers {
		t.Fatalf("read run %+v, checked run %+v", read, checked)
	}
	for _, c := range read.calls {
		if c["to"] == f.weth.LowerHex() && bytes.Equal(hexutil.MustDecode(c["data"].(string)), selDeposit) && c["gasPrice"] != "0x0" {
			t.Fatalf("the read run paid gas: %v", c)
		}
	}
	if len(checked.calls) != 1 || checked.calls[0]["nonce"] != hexutil.Uint64(7) || checked.calls[0]["type"] != "0x2" {
		t.Fatalf("checked run calls %v", checked.calls)
	}
}

func TestRPCV1SimulateCallsRefusesARevertAndAWrongNonce(t *testing.T) {
	f, s, req := newSimCallsFixture(t)
	f.revert = true
	var revert *CallRevertError
	if _, err := s.SimulateCalls(context.Background(), req); !errors.As(err, &revert) || revert.Index != 0 {
		t.Fatalf("revert: %v", err)
	}

	f, s, req = newSimCallsFixture(t)
	req.Nonce = 8
	if _, err := s.SimulateCalls(context.Background(), req); !errors.Is(err, ErrInvalidRequest) || len(f.requests) != 0 {
		t.Fatalf("wrong nonce: %v after %d simulations", err, len(f.requests))
	}

	f, s, req = newSimCallsFixture(t)
	f.native[f.sender] = big.NewInt(1500) // the value, but not the gas
	if _, err := s.SimulateCalls(context.Background(), req); !errors.Is(err, ErrGasFunds) || len(f.requests) != 1 {
		t.Fatalf("no gas funds: %v after %d simulations", err, len(f.requests))
	}
}

// Only the mobile setting sends call sequences to the provider.
func TestRouterSendsCallSequencesToRPCOnlyWhenAllowed(t *testing.T) {
	f, s, req := newSimCallsFixture(t)
	if _, err := NewRouter(RouterConfig{RPCV1: s, AllowRPCFallback: true}).SimulateCalls(context.Background(), req); !errors.Is(err, ErrUnavailable) || len(f.requests) != 0 {
		t.Fatalf("desktop router used the provider: %v", err)
	}
	res, err := NewRouter(RouterConfig{RPCV1: s, AllowRPCFallback: true, AllowRPCCalls: true}).SimulateCalls(context.Background(), req)
	if err != nil || res.Mode != ModeRPCSimulateV1 {
		t.Fatalf("mobile router: %v", err)
	}
	if _, err := NewRouter(RouterConfig{RPCV1: s, AllowRPCCalls: true}).SimulateCalls(context.Background(), req); !errors.Is(err, ErrRPCFallbackDisabled) {
		t.Fatalf("fallback off: %v", err)
	}
}
