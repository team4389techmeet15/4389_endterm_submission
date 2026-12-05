package read

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
)

// Batched balance reads (Proposal: DA-82). A balance read of several assets is one
// JSON-RPC batch request over the existing callBatch, instead of one request per call:
// eth_getBalance for the native asset, and for each ERC-20 token the same three reads as
// VerifyToken and TokenBalance (eth_getCode, decimals() and balanceOf). Every entry is
// pinned to this pass's block, so the read stays one consistent snapshot. No contract is
// trusted and no new address is called. Any entry that fails, or a caller that cannot
// batch, makes the caller use the per-call path, which reports the exact error.

// strictBatchCaller sends a batch only as a batch (rpc.Client.CallBatchStrict).
type strictBatchCaller interface {
	CallBatchStrict(ctx context.Context, calls []rpc.BatchCall) ([]rpc.BatchResult, error)
}

// ErrBatchUnavailable means the batched read was not used; read call by call.
var ErrBatchUnavailable = errors.New("read: batched balance read unavailable")

// maxBalanceBatch bounds one batch; a registry holds far fewer tokens.
const maxBalanceBatch = 64

// AssetBalance is one balance of BatchBalances; Units is wei for the native asset.
type AssetBalance struct {
	Token registry.Token
	Units core.Units
}

// BatchBalances reads owner's balance of every token (the native asset included) in one
// JSON-RPC batch pinned to this pass, after checking that each ERC-20 is listed in reg,
// has code and reports the registry's decimals(). It returns ErrBatchUnavailable, or the
// batch request's error, when the batch cannot answer; the caller then reads call by call.
func (p *ReadPass) BatchBalances(ctx context.Context, reg registry.Registry, tokens []registry.Token, owner core.Address) ([]AssetBalance, error) {
	// A strict batch never turns into single calls, so an RPC without batch support costs
	// one refused request, and then none, before the per-call path.
	var batch func(context.Context, []rpc.BatchCall) ([]rpc.BatchResult, error)
	if sc, ok := p.caller.(strictBatchCaller); ok {
		batch = sc.CallBatchStrict
	} else if bc, ok := p.caller.(BatchCaller); ok {
		batch = bc.CallBatch
	}
	if batch == nil || len(tokens) == 0 || 3*len(tokens) > maxBalanceBatch {
		return nil, ErrBatchUnavailable
	}
	block := p.blockParam()
	call := func(to core.Address, data []byte) rpc.BatchCall {
		return rpc.BatchCall{Method: "eth_call", Args: []any{map[string]any{"to": to.LowerHex(), "data": "0x" + hex.EncodeToString(data)}, block}}
	}
	var calls []rpc.BatchCall
	for _, tok := range tokens {
		if tok.IsNative() {
			calls = append(calls, rpc.BatchCall{Method: "eth_getBalance", Args: []any{owner.LowerHex(), block}})
			continue
		}
		if listed, ok := reg.BySymbol(tok.Symbol); !ok || listed != tok {
			return nil, ErrToken
		}
		calls = append(calls,
			rpc.BatchCall{Method: "eth_getCode", Args: []any{tok.Address.LowerHex(), block}},
			call(tok.Address, selDecimals[:]),
			call(tok.Address, addressCall(selBalanceOf, owner)))
	}
	results, err := batch(ctx, calls)
	if errors.Is(err, rpc.ErrBatchRefused) {
		return nil, ErrBatchUnavailable
	}
	if err != nil {
		return nil, err
	}
	if len(results) != len(calls) {
		return nil, fmt.Errorf("%w: %d results for %d calls", ErrBatchUnavailable, len(results), len(calls))
	}
	for _, r := range results {
		if r.Err != nil {
			return nil, ErrBatchUnavailable
		}
	}
	balances := make([]AssetBalance, 0, len(tokens))
	i := 0
	for _, tok := range tokens {
		if tok.IsNative() {
			wei, err := parseQuantity(results[i].Result, 256)
			i++
			if err != nil {
				return nil, ErrBatchUnavailable
			}
			units, err := core.UnitsFromBigInt(wei)
			if err != nil {
				return nil, ErrBadResponse
			}
			balances = append(balances, AssetBalance{Token: tok, Units: units})
			continue
		}
		code, cErr := parseHexBytes(results[i].Result)
		dec, dErr := hexWord(results[i+1].Result)
		bal, bErr := hexWord(results[i+2].Result)
		i += 3
		// A token without code, or with other decimals, is the per-call path's error to name.
		if cErr != nil || len(code) == 0 || dErr != nil || !dec.IsUint64() || dec.Uint64() != uint64(tok.Decimals) || bErr != nil {
			return nil, ErrBatchUnavailable
		}
		units, err := core.UnitsFromBigInt(bal)
		if err != nil {
			return nil, ErrBadResponse
		}
		balances = append(balances, AssetBalance{Token: tok, Units: units})
	}
	return balances, nil
}

var (
	selDecimals  = [4]byte{0x31, 0x3c, 0xe5, 0x67} // decimals()
	selBalanceOf = [4]byte{0x70, 0xa0, 0x82, 0x31} // balanceOf(address)
)

func addressCall(sel [4]byte, a core.Address) []byte {
	out := make([]byte, 36)
	copy(out, sel[:])
	copy(out[16:], a[:])
	return out
}

// hexWord parses an eth_call result as one uint256 word, as CallContract and
// parseUint256Word do for a single call.
func hexWord(raw json.RawMessage) (*big.Int, error) {
	out, err := parseHexBytes(raw)
	if err != nil {
		return nil, err
	}
	return parseUint256Word(out)
}
