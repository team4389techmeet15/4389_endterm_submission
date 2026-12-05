//go:build live

package sim_test

import (
	"context"
	"errors"
	"math/big"
	"os"
	"testing"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
)

type liveJournal struct{}

func (liveJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (liveJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

// liveSender is Anvil's default account 0, which a local Anvil unlocks and funds.
var liveSender = core.Address{0xf3, 0x9f, 0xd6, 0xe5, 0x1a, 0xad, 0x88, 0xf6, 0xf4, 0xce, 0x6a, 0xb8, 0x82, 0x72, 0x79, 0xcf, 0xff, 0xb9, 0x22, 0x66}

// TestSimulateCallsLive runs on the local Anvil in AL_LIVE_COPY_ANVIL_URL, a loopback node
// on chain 31337 that copies mainnet at the pinned block, and talks to that node only. A
// wrap, an exact approval and a SwapRouter02 exact-input swap succeed in one session, and a
// lone swap without the approval reverts at call 0.
func TestSimulateCallsLive(t *testing.T) {
	url := os.Getenv("AL_LIVE_COPY_ANVIL_URL")
	if url == "" {
		t.Skip("AL_LIVE_COPY_ANVIL_URL names no local mainnet copy")
	}
	ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, DestinationLabel: "live copy", Journal: liveJournal{}}, egress.PurposeSim)
	if err != nil || ep.Class() != egress.ClassLoopbackHTTP {
		t.Fatalf("AL_LIVE_COPY_ANVIL_URL must be a loopback URL: %v", err)
	}
	t.Cleanup(ep.Close)
	source, err := rpc.New(ep)
	if err != nil {
		t.Fatal(err)
	}
	protocols, err := registry.LoadProtocols(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	usdc, _ := tokens.BySymbol("USDC")
	simulator, err := sim.NewAnvilSimulator(sim.AnvilConfig{ChainID: core.Anvil, AnvilEndpoint: ep, Source: source, RunTimeout: 2 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := read.NewReader(source, core.Anvil, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	headAndNonce := func() (read.Head, uint64) {
		var nonce uint64
		head, err := reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
			if code, err := pass.Code(ctx, protocols.UniswapV3.Router02); err != nil || len(code) == 0 {
				t.Fatalf("SwapRouter02 has no code on the local node, so it is not a mainnet copy: %v", err)
			}
			var err error
			nonce, err = pass.Nonce(ctx, liveSender)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return head, nonce
	}

	oneEther := core.UnitsFromUint64(1_000_000_000_000_000_000)
	deadline := uint64(time.Now().Add(20 * time.Minute).Unix())
	wrap, err := build.WETHDeposit(core.Anvil, liveSender, protocols.WETH, oneEther)
	if err != nil {
		t.Fatal(err)
	}
	approve, err := build.Approve(core.Anvil, liveSender, protocols.WETH, protocols.UniswapV3.Router02, oneEther)
	if err != nil {
		t.Fatal(err)
	}
	swap, err := build.UniswapExactInputSingle(core.Anvil, liveSender, protocols.UniswapV3.Router02, protocols.WETH, usdc.Address,
		500, deadline, oneEther, core.UnitsFromUint64(1))
	if err != nil {
		t.Fatal(err)
	}

	head, nonce := headAndNonce()
	res, err := simulator.SimulateCalls(ctx, sim.CallsRequest{
		Calls: []chain.Payload{wrap, approve, swap}, Head: head, Nonce: nonce,
		Tokens:  []core.Address{protocols.WETH, usdc.Address},
		Credits: []sim.ExpectedCredit{{Token: usdc.Address, Amount: big.NewInt(1)}},
		NowUnix: uint64(time.Now().Unix()),
	})
	if err != nil {
		t.Fatalf("wrap, approve and swap: %v", err)
	}
	if len(res.Outcomes) != 3 || len(res.GasLimits) != 3 || res.TokenDelta[liveSender][usdc.Address].Sign() <= 0 {
		t.Fatalf("result: %d outcomes, gas limits %v, USDC delta %v", len(res.Outcomes), res.GasLimits, res.TokenDelta[liveSender][usdc.Address])
	}
	t.Logf("the swap credited %s USDC base units; gas limits %v", res.TokenDelta[liveSender][usdc.Address], res.GasLimits)

	head, nonce = headAndNonce()
	_, err = simulator.SimulateCalls(ctx, sim.CallsRequest{Calls: []chain.Payload{swap}, Head: head, Nonce: nonce, Tokens: []core.Address{protocols.WETH, usdc.Address}})
	var revert *sim.CallRevertError
	if !errors.As(err, &revert) || revert.Index != 0 {
		t.Fatalf("lone swap without approval: %v, want CallRevertError at call 0", err)
	}
}
