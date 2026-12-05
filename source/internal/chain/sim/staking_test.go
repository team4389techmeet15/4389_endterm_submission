package sim

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"testing"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/staking"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// TestSimulateStakingOnSepolia simulates every staking action on live Sepolia
// through eth_simulateV1. Wrap and unwrap are seeded inside the simulated
// block (a stake, an approval, a wrap), so the account needs only ETH.
// Nothing is sent.
//
//	AL_TRADE_SEPOLIA_RPC=https://ethereum-sepolia-rpc.publicnode.com AL_TRADE_OWNER=0x... \
//	  go test -tags purego -run TestSimulateStakingOnSepolia -v ./internal/chain/sim/
func TestSimulateStakingOnSepolia(t *testing.T) {
	url, rawOwner := os.Getenv("AL_TRADE_SEPOLIA_RPC"), os.Getenv("AL_TRADE_OWNER")
	if url == "" || rawOwner == "" {
		t.Skip("set AL_TRADE_SEPOLIA_RPC and AL_TRADE_OWNER (a Sepolia account holding at least 0.05 ETH)")
	}
	owner, err := core.ParseAddress(rawOwner)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	readEP, _ := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, Journal: nopTradeJournal{}}, egress.PurposeRPC)
	simEP, _ := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, Journal: nopTradeJournal{}}, egress.PurposeSim)
	defer readEP.Close()
	defer simEP.Close()
	readClient, _ := rpc.New(readEP)
	simClient, _ := rpc.New(simEP)
	reader, err := read.NewReader(readClient, core.Sepolia, read.DefaultProfileOptions(core.Sepolia, false))
	if err != nil {
		t.Fatal(err)
	}
	head, err := reader.RunPass(ctx, func(context.Context, *read.ReadPass) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	l, _ := staking.Sepolia(core.Sepolia)
	ether := func(milli int64) core.Units { return core.UnitsFromUint64(uint64(milli) * 1_000_000_000_000_000) }
	seed := func(action string, amount core.Units) map[string]string {
		c, err := staking.Build(core.Sepolia, action, owner, amount)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{"from": owner.LowerHex(), "to": c.To.LowerHex(), "data": hexutil.Encode(c.Data)}
		if c.Value.Sign() > 0 {
			m["value"] = hexutil.EncodeBig(c.Value)
		}
		return m
	}

	stake, err := SimulateStaking(ctx, simClient, head, core.Sepolia, owner, staking.ActionStake, ether(10))
	if err != nil {
		t.Fatalf("stake: %v %+v", err, stake.Differences)
	}
	t.Logf("stake 0.01 ETH: stETH +%s, gas %v, max fee %s wei", stake.AmountOut, stake.GasUsed, stake.Fees.MaxTotalFeeWei)

	if _, err := SimulateStaking(ctx, simClient, head, core.Sepolia, owner, staking.ActionApprove, ether(10)); err != nil {
		t.Fatalf("approve: %v", err)
	}

	// Wrap 0.01 stETH after staking 0.02 and approving exactly 0.01.
	wrapFixture := lendingFixture{Caller: simClient, prefix: []map[string]string{seed(staking.ActionStake, ether(20)), seed(staking.ActionApprove, ether(10))}}
	wrap, err := SimulateStaking(ctx, wrapFixture, head, core.Sepolia, owner, staking.ActionWrap, ether(10))
	if err != nil {
		t.Fatalf("wrap: %v %+v", err, wrap.Differences)
	}
	t.Logf("wrap 0.01 stETH: wstETH +%s", wrap.AmountOut)

	// Wrap without the exact approval is refused.
	noApprove := lendingFixture{Caller: simClient, prefix: []map[string]string{seed(staking.ActionStake, ether(20)), seed(staking.ActionApprove, ether(11))}}
	if _, err := SimulateStaking(ctx, noApprove, head, core.Sepolia, owner, staking.ActionWrap, ether(10)); !errors.Is(err, ErrEffects) {
		t.Errorf("wrap with a larger approval: %v, want ErrEffects", err)
	}

	// Unwrap half of what the seeded wrap produced.
	unwrapFixture := lendingFixture{Caller: simClient, prefix: []map[string]string{seed(staking.ActionStake, ether(20)), seed(staking.ActionApprove, ether(10)), seed(staking.ActionWrap, ether(10))}}
	half := core.UnitsFromUint64(new(big.Int).Div(wrap.AmountOut, big.NewInt(2)).Uint64())
	unwrap, err := SimulateStaking(ctx, unwrapFixture, head, core.Sepolia, owner, staking.ActionUnwrap, half)
	if err != nil {
		t.Fatalf("unwrap: %v %+v", err, unwrap.Differences)
	}
	t.Logf("unwrap %s wstETH: stETH +%s", half, unwrap.AmountOut)

	// Unwrapping more than the account holds reverts.
	if _, err := SimulateStaking(ctx, unwrapFixture, head, core.Sepolia, owner, staking.ActionUnwrap, ether(1000)); !errors.Is(err, ErrReverted) {
		t.Errorf("over-unwrap: %v, want ErrReverted", err)
	}
	if _, err := SimulateStaking(ctx, simClient, head, core.Anvil, owner, staking.ActionStake, ether(10)); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("Anvil stake: %v, want ErrInvalidRequest", err)
	}
	_ = l
}

// fundedCaller gives owner 1 ETH in every simulated block, so a live simulation needs no
// funded account of its own.
type fundedCaller struct {
	read.Caller
	owner core.Address
}

func (f fundedCaller) Call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	if method == "eth_simulateV1" {
		for _, b := range args[0].(map[string]any)["blockStateCalls"].([]any) {
			b.(map[string]any)["stateOverrides"].(map[string]any)[f.owner.LowerHex()] = map[string]string{"balance": "0xde0b6b3a7640000"}
		}
	}
	return f.Caller.Call(ctx, method, args...)
}

// TestSimulateApproveAndWrapOnSepolia simulates the approve-and-wrap batch on live Sepolia
// for a made-up account that the simulation funds. Nothing is sent.
//
//	AL_TRADE_SEPOLIA_RPC=https://ethereum-sepolia-rpc.publicnode.com \
//	  go test -tags purego -run TestSimulateApproveAndWrapOnSepolia -v ./internal/chain/sim/
func TestSimulateApproveAndWrapOnSepolia(t *testing.T) {
	url := os.Getenv("AL_TRADE_SEPOLIA_RPC")
	if url == "" {
		t.Skip("set AL_TRADE_SEPOLIA_RPC")
	}
	owner, _ := core.ParseAddress("0x00000000000000000000000000000000000a11ce")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	ep, _ := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, Journal: nopTradeJournal{}}, egress.PurposeSim)
	defer ep.Close()
	client, _ := rpc.New(ep)
	reader, err := read.NewReader(client, core.Sepolia, read.DefaultProfileOptions(core.Sepolia, false))
	if err != nil {
		t.Fatal(err)
	}
	head, err := reader.RunPass(ctx, func(context.Context, *read.ReadPass) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	ether := func(milli int64) core.Units { return core.UnitsFromUint64(uint64(milli) * 1_000_000_000_000_000) }
	seed := func(action string, amount core.Units) map[string]string {
		c, err := staking.Build(core.Sepolia, action, owner, amount)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{"from": owner.LowerHex(), "to": c.To.LowerHex(), "data": hexutil.Encode(c.Data)}
		if c.Value.Sign() > 0 {
			m["value"] = hexutil.EncodeBig(c.Value)
		}
		return m
	}
	sim := func(prefix ...map[string]string) read.Caller {
		return fundedCaller{Caller: lendingFixture{Caller: client, prefix: prefix}, owner: owner}
	}

	// A plain wrap with no approval reverts: the failure seen from chat.
	if _, err := SimulateStaking(ctx, sim(seed(staking.ActionStake, ether(20))), head, core.Sepolia, owner, staking.ActionWrap, ether(10)); !errors.Is(err, ErrReverted) {
		t.Fatalf("wrap without approval: %v, want ErrReverted", err)
	}
	// The batch needs no earlier approval, and replaces a larger one.
	for name, prefix := range map[string][]map[string]string{
		"no approval":     {seed(staking.ActionStake, ether(20))},
		"larger approval": {seed(staking.ActionStake, ether(20)), seed(staking.ActionApprove, ether(11))},
	} {
		batch, err := SimulateApproveAndWrap(ctx, sim(prefix...), head, core.Sepolia, owner, ether(10))
		if err != nil || batch.AmountOut.Sign() <= 0 || len(batch.GasUsed) != 2 {
			t.Fatalf("approve and wrap with %s: %v %+v", name, err, batch)
		}
		t.Logf("approve and wrap 0.01 stETH with %s: wstETH +%s, gas %v", name, batch.AmountOut, batch.GasUsed)
	}
	// The batch still refuses more stETH than the account holds.
	if _, err := SimulateApproveAndWrap(ctx, sim(seed(staking.ActionStake, ether(5))), head, core.Sepolia, owner, ether(10)); err == nil {
		t.Error("approve and wrap above the stETH balance passed")
	}
}
