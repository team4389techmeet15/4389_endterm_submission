package abi

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"

	"accesslayer/internal/core"
)

// callChain answers eth_call by target and calldata.
type callChain struct {
	code    map[core.Address][]byte
	answers map[core.Address]map[string][]byte
}

func (c *callChain) Code(_ context.Context, a core.Address) ([]byte, error) { return c.code[a], nil }

func (c *callChain) Storage(context.Context, core.Address, [32]byte) ([32]byte, error) {
	return [32]byte{}, nil
}

func (c *callChain) CallContract(_ context.Context, to core.Address, data []byte) ([]byte, error) {
	if out, ok := c.answers[to][hex.EncodeToString(data)]; ok {
		return out, nil
	}
	return nil, errors.New("reverted")
}

func calldata(t *testing.T, abiJSON, name string, args ...string) string {
	t.Helper()
	fn, err := View(json.RawMessage(abiJSON), name)
	if err != nil {
		t.Fatal(err)
	}
	data, err := EncodeView(json.RawMessage(abiJSON), fn, args)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(data)
}

func uintWord(n byte) []byte { w := make([]byte, 32); w[31] = n; return w }

func TestCheckFactoryPoolTrustsOnlyTheFactoryRecord(t *testing.T) {
	factory, pool, fake := core.Address{0xfa}, core.Address{0x90}, core.Address{0xfe}
	tokenA, tokenB := core.Address{0x0a}, core.Address{0x0b}
	claims := func() map[string][]byte {
		return map[string][]byte{
			calldata(t, uniswapV3PoolABI, "factory"): word(factory),
			calldata(t, uniswapV3PoolABI, "token0"):  word(tokenA),
			calldata(t, uniswapV3PoolABI, "token1"):  word(tokenB),
			calldata(t, uniswapV3PoolABI, "fee"):     uintWord(0x64),
		}
	}
	chain := &callChain{
		code: map[core.Address][]byte{pool: {0x60, 0x01}, fake: {0x60, 0x02}, factory: {0x60, 0x03}},
		answers: map[core.Address]map[string][]byte{
			pool: claims(),
			// The fake claims the same factory, tokens and fee as the real pool.
			fake: claims(),
			factory: {
				calldata(t, uniswapV3FactoryABI, "getPool", tokenA.LowerHex(), tokenB.LowerHex(), "100"): word(pool),
			},
		},
	}
	f := Factories{UniswapV3: factory}

	c, ok, err := CheckFactoryPool(t.Context(), chain, f, pool)
	if err != nil || !ok || !c.Verified || c.Logic.Name != "UniswapV3Pool" || c.Source.Match != MatchFactory {
		t.Fatalf("pool = %+v, %v, %v", c, ok, err)
	}
	if _, err := View(c.Logic.ABI, "slot0"); err != nil {
		t.Fatalf("slot0: %v", err)
	}
	if _, ok, err := CheckFactoryPool(t.Context(), chain, f, fake); ok || err != nil {
		t.Fatalf("fake pool: ok=%v err=%v", ok, err)
	}
	// A contract that names another factory is not a pool of the pinned one.
	chain.answers[fake][calldata(t, uniswapV3PoolABI, "factory")] = word(core.Address{0xee})
	if _, ok, err := CheckFactoryPool(t.Context(), chain, f, fake); ok || err != nil {
		t.Fatalf("other factory: ok=%v err=%v", ok, err)
	}
	// No pinned factory, no pool.
	if _, ok, err := CheckFactoryPool(t.Context(), chain, Factories{}, pool); ok || err != nil {
		t.Fatalf("no factory: ok=%v err=%v", ok, err)
	}
}
