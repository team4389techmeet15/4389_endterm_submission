//go:build live

package abi_test

import (
	"context"
	"errors"
	"os"
	"testing"

	"accesslayer/internal/chain/abi"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
)

type liveJournal struct{}

func (liveJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (liveJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

type liveSourcify struct{ ep *egress.SourcifyEndpoint }

func (s liveSourcify) Get(ctx context.Context, p string) (int, []byte, error) {
	r, err := s.ep.Get(ctx, p)
	if err != nil {
		return 0, nil, err
	}
	return r.StatusCode, r.Body, nil
}

func mustAddr(t *testing.T, s string) core.Address {
	t.Helper()
	a, err := core.ParseAddress(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// TestCheckLiveSepolia looks up Sepolia contracts of each kind on the Sepolia endpoint in
// AL_LIVE_SEPOLIA_URL and on sourcify.dev, without Tor. Every lookup of one run reads at one
// verified block.
func TestCheckLiveSepolia(t *testing.T) {
	url := os.Getenv("AL_LIVE_SEPOLIA_URL")
	if url == "" {
		t.Skip("AL_LIVE_SEPOLIA_URL names no Sepolia endpoint")
	}
	ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{RawURL: url, DestinationLabel: "live sepolia", Journal: liveJournal{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ep.Close)
	client, err := rpc.New(ep)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := read.NewReader(client, core.Sepolia, read.DefaultProfileOptions(core.Sepolia, false))
	if err != nil {
		t.Fatal(err)
	}
	src, err := egress.NewSourcifyEndpoint(egress.SourcifyEndpointConfig{Journal: liveJournal{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(src.Close)

	cases := []struct {
		name, addr string
		proxy      abi.ProxyKind
		function   string
		err        error
	}{
		{"WETH9 (pinned, plain)", "0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14", abi.ProxyNone, "deposit()", nil},
		{"Uniswap SwapRouter02 (pinned, plain)", "0x3bFA4769FB09eefC5a80d6E87c3B9C650f7Ae48E", abi.ProxyNone, "", nil},
		{"Circle USDC (FiatTokenProxy)", "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238", "", "transfer(address,uint256)", nil},
		{"Aave V3 Pool (EIP-1967)", "0x6Ae43d3271ff6888e7Fc43Fd7321a503ff738951", abi.ProxyEIP1967, "supply(address,uint256,address,uint16)", nil},
		{"burn address (no code)", "0x000000000000000000000000000000000000dEaD", "", "", abi.ErrNoCode},
	}
	head, err := reader.RunPass(t.Context(), func(ctx context.Context, pass *read.ReadPass) error {
		for _, tc := range cases {
			c, err := abi.Check(ctx, pass, liveSourcify{src}, core.Sepolia, mustAddr(t, tc.addr))
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Errorf("%s: err = %v, want %v", tc.name, err, tc.err)
				} else {
					t.Logf("%s: refused: %v", tc.name, err)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
				continue
			}
			t.Logf("%s: verified=%v match=%q name=%q proxy=%q impl=%s logic=%q functions=%d",
				tc.name, c.Verified, c.Source.Match, c.Source.Name, c.Contract.Proxy,
				c.Contract.Implementation.Checksum(), c.Logic.Name, len(c.Functions))
			if tc.proxy != "" && c.Contract.Proxy != tc.proxy {
				t.Errorf("%s: proxy %q, want %q", tc.name, c.Contract.Proxy, tc.proxy)
			}
			if tc.function != "" {
				found := false
				for _, f := range c.Functions {
					found = found || f.Signature == tc.function
				}
				if !found {
					t.Errorf("%s: %s not among %d functions", tc.name, tc.function, len(c.Functions))
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("all lookups read at block %d", head.Number)

	// The pool question: the factory names the WETH/USDC pool, then the pool's own reads.
	factory := mustAddr(t, "0x0227628f3F023bb0B980b67D528571c95c6DaC1c")
	if _, err := reader.RunPass(t.Context(), func(ctx context.Context, pass *read.ReadPass) error {
		view := func(at core.Address, name string, args ...string) []abi.Output {
			t.Helper()
			c, err := abi.Check(ctx, pass, liveSourcify{src}, core.Sepolia, at)
			if err == nil && !c.Verified {
				var ok bool
				c, ok, err = abi.CheckFactoryPool(ctx, pass, abi.Factories{UniswapV3: factory}, at)
				if !ok && err == nil {
					t.Fatalf("%s: neither Sourcify nor the factory verifies it", at.Checksum())
				}
				t.Logf("%s: verified as %s (%s)", at.Checksum(), c.Logic.Name, c.Source.Match)
			}
			if err != nil {
				t.Fatalf("%s: %v", at.Checksum(), err)
			}
			fn, err := abi.View(c.Logic.ABI, name)
			if err != nil {
				t.Fatal(err)
			}
			data, err := abi.EncodeView(c.Logic.ABI, fn, args)
			if err != nil {
				t.Fatal(err)
			}
			ret, err := pass.CallContract(ctx, at, data)
			if err != nil {
				t.Fatal(err)
			}
			outs, err := abi.DecodeView(c.Logic.ABI, fn, ret)
			if err != nil {
				t.Fatal(err)
			}
			return outs
		}
		weth, usdc := "0xfff9976782d46cc05630d1f6ebab18b2324d6b14", "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238"
		for _, fee := range []string{"500", "3000", "10000"} {
			pool := view(factory, "getPool", weth, usdc, fee)[0].Address
			if pool == nil || pool.IsZero() {
				t.Logf("fee %s: no pool", fee)
				continue
			}
			liq := view(*pool, "liquidity")[0].Int
			slot0 := view(*pool, "slot0")
			t.Logf("fee %s: pool %s liquidity %s sqrtPriceX96 %s tick %s", fee, pool.Checksum(), liq, slot0[0].Int, slot0[1].Int)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
