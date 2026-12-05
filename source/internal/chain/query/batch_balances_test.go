package query

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
)

// batchRPC is mockRPC that also takes JSON-RPC batches, and records each batch's methods.
type batchRPC struct {
	*mockRPC
	batches [][]string
}

func (b *batchRPC) CallBatch(_ context.Context, calls []rpc.BatchCall) ([]rpc.BatchResult, error) {
	var methods []string
	out := make([]rpc.BatchResult, len(calls))
	for i, c := range calls {
		methods = append(methods, c.Method)
		raw, err := b.fn(c.Method, c.Args...)
		var rem *rpc.RemoteError
		switch {
		case errors.As(err, &rem):
			out[i] = rpc.BatchResult{Err: rem}
		case err != nil:
			return nil, err
		default:
			out[i] = rpc.BatchResult{Result: raw}
		}
	}
	b.mu.Lock()
	b.batches = append(b.batches, methods)
	b.mu.Unlock()
	return out, nil
}

// balanceNode answers a balance read on the Anvil registry: ETH 2000 wei, and for each
// token decimals and a balance of decimals*7. noCode names a token without code, and
// badDecimals one that reports other decimals.
func balanceNode(t *testing.T, reg registry.Registry, noCode, badDecimals string) func(string, ...any) (json.RawMessage, error) {
	blockJSON, _ := makeBlockJSON(t, 10, nil)
	word := func(v uint64) json.RawMessage {
		return json.RawMessage(`"0x` + hex.EncodeToString(common.LeftPadBytes(new(big.Int).SetUint64(v).Bytes(), 32)) + `"`)
	}
	return func(method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getBlockByNumber":
			return blockJSON, nil
		case "eth_getBalance":
			return json.RawMessage(`"0x7d0"`), nil
		case "eth_getCode":
			if tok, ok := reg.ByAddress(core.Address(common.HexToAddress(args[0].(string)))); ok && tok.Symbol == noCode {
				return json.RawMessage(`"0x"`), nil
			}
			return json.RawMessage(`"0x6000"`), nil
		case "eth_call":
			obj := args[0].(map[string]any)
			tok, ok := reg.ByAddress(core.Address(common.HexToAddress(obj["to"].(string))))
			if !ok {
				return nil, &rpc.RemoteError{Code: 3}
			}
			switch strings.TrimPrefix(obj["data"].(string), "0x")[:8] {
			case "313ce567":
				if tok.Symbol == badDecimals {
					return word(uint64(tok.Decimals) + 1), nil
				}
				return word(uint64(tok.Decimals)), nil
			case "70a08231":
				return word(uint64(tok.Decimals) * 7), nil
			}
		}
		return nil, rpc.ErrMethod
	}
}

func readBalances(t *testing.T, reg registry.Registry, caller read.Caller, m *mockRPC) (string, error) {
	t.Helper()
	reader, err := read.NewReader(caller, core.Anvil, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Reader: reader, RPC: m, Registry: reg}
	res, err := svc.Execute(context.Background(), Request{Kind: KindBalance, Account: core.Address{0x52}, Assets: []string{}})
	return fmt.Sprint(res.Balances, res.NotDeployed), err
}

// A balance read of several assets is one JSON-RPC batch with the same result as the
// call-by-call read, and it sends no eth_call or eth_getBalance of its own.
func TestBalanceReadIsOneJSONRPCBatch(t *testing.T) {
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	perCallRPC := &mockRPC{fn: balanceNode(t, reg, "", "")}
	perCall, err := readBalances(t, reg, perCallRPC, perCallRPC)
	if err != nil {
		t.Fatal(err)
	}
	b := &batchRPC{mockRPC: &mockRPC{fn: balanceNode(t, reg, "", "")}}
	batched, err := readBalances(t, reg, b, b.mockRPC)
	if err != nil {
		t.Fatal(err)
	}
	if batched != perCall {
		t.Fatalf("batched read %s differs from the per-call read %s", batched, perCall)
	}
	tokens := len(reg.Tokens()) - 1 // ERC-20 tokens
	var balanceBatch []string
	for _, m := range b.batches {
		if strings.Join(m, ",") != "" && m[0] == "eth_getBalance" {
			balanceBatch = m
		}
	}
	if len(balanceBatch) != 1+3*tokens {
		t.Fatalf("balance batch = %v, want eth_getBalance and 3 reads for each of %d tokens", balanceBatch, tokens)
	}
	for _, c := range b.calls {
		if c == "eth_call" || c == "eth_getBalance" || c == "eth_getCode" {
			t.Fatalf("direct %s outside the batch: %v", c, b.calls)
		}
	}
	t.Logf("requests for %d assets: one batch of %d, against %d single requests per call", len(reg.Tokens()), len(balanceBatch), len(perCallRPC.calls))
}

// When the batch cannot answer, the per-call path runs and its result or exact error
// stands: a token without code on Anvil is "not deployed", other decimals are refused.
func TestBalanceBatchFallsBackToThePerCallPath(t *testing.T) {
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	var tokSym string
	for _, tok := range reg.Tokens() {
		if !tok.IsNative() {
			tokSym = tok.Symbol
			break
		}
	}
	for name, tc := range map[string]struct{ noCode, badDecimals string }{
		"token without code": {tokSym, ""},
		"other decimals":     {"", tokSym},
	} {
		t.Run(name, func(t *testing.T) {
			perCallRPC := &mockRPC{fn: balanceNode(t, reg, tc.noCode, tc.badDecimals)}
			want, wantErr := readBalances(t, reg, perCallRPC, perCallRPC)
			b := &batchRPC{mockRPC: &mockRPC{fn: balanceNode(t, reg, tc.noCode, tc.badDecimals)}}
			got, gotErr := readBalances(t, reg, b, b.mockRPC)
			if got != want || fmt.Sprint(gotErr) != fmt.Sprint(wantErr) {
				t.Fatalf("batched %s, %v; per call %s, %v", got, gotErr, want, wantErr)
			}
			if len(b.batches) == 0 {
				t.Fatal("no batch was tried")
			}
		})
	}
}
