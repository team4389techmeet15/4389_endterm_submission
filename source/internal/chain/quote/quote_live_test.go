//go:build live

package quote_test

import (
	"context"
	"os"
	"testing"
	"time"

	"accesslayer/internal/chain/quote"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
)

type liveJournal struct{}

func (liveJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (liveJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

// liveCopyReader connects to the local Anvil in AL_LIVE_COPY_ANVIL_URL, a loopback node on
// chain 31337 that copies mainnet at the pinned block. The test talks to that node only.
func liveCopyReader(t *testing.T) *read.Reader {
	t.Helper()
	url := os.Getenv("AL_LIVE_COPY_ANVIL_URL")
	if url == "" {
		t.Skip("AL_LIVE_COPY_ANVIL_URL names no local mainnet copy")
	}
	ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{RawURL: url, DestinationLabel: "live copy", Journal: liveJournal{}})
	if err != nil || ep.Class() != egress.ClassLoopbackHTTP {
		t.Fatalf("AL_LIVE_COPY_ANVIL_URL must be a loopback URL: %v", err)
	}
	t.Cleanup(ep.Close)
	client, err := rpc.New(ep)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := read.NewReader(client, core.Anvil, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return reader
}

// TestQuoteLive quotes WETH to USDC on the local mainnet copy through QuoterV2 and, where
// the list pins it, the V2 router.
func TestQuoteLive(t *testing.T) {
	reader := liveCopyReader(t)
	protocols, err := registry.LoadProtocols(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	usdc, _ := tokens.BySymbol("USDC")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	oneEther := core.UnitsFromUint64(1_000_000_000_000_000_000)
	_, err = reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		if code, err := pass.Code(ctx, protocols.UniswapV3.QuoterV2); err != nil || len(code) == 0 {
			t.Fatalf("QuoterV2 has no code on the local node, so it is not a mainnet copy: %v", err)
		}
		q, err := quote.UniswapExactIn(ctx, pass, *protocols.UniswapV3, protocols.WETH, usdc.Address, oneEther)
		if err != nil {
			return err
		}
		if q.AmountOut.IsZero() || q.Fee == 0 {
			t.Fatalf("WETH to USDC quote = %+v", q)
		}
		t.Logf("1 WETH quotes %s USDC base units at fee %d", q.AmountOut, q.Fee)
		if protocols.UniswapV2 != nil {
			out, err := quote.V2AmountsOut(ctx, pass, *protocols.UniswapV2, oneEther, [2]core.Address{protocols.WETH, usdc.Address})
			if err != nil {
				return err
			}
			t.Logf("1 WETH quotes %s USDC base units on V2", out)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
