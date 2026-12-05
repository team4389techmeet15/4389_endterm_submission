//go:build live

package sim_test

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
)

// anvilV1 sends eth_simulateV1 to the pinned local fork and every other read to source,
// as the app's DeFi simulations do.
type anvilV1 struct {
	s      *sim.AnvilSimulator
	head   read.Head
	source read.Caller
}

func (c anvilV1) Call(ctx context.Context, method string, params ...any) (json.RawMessage, error) {
	if method != "eth_simulateV1" {
		return c.source.Call(ctx, method, params...)
	}
	return c.s.SimulateV1(ctx, c.head, params[0])
}

// TestSimulateV1LiveOnDevnet runs a DeFi helper's eth_simulateV1 on the plain local Anvil in
// AL_LIVE_SIM_ANVIL_URL (chain 31337), so the reply shape matches what the helpers parse.
func TestSimulateV1LiveOnDevnet(t *testing.T) {
	url := os.Getenv("AL_LIVE_SIM_ANVIL_URL")
	if url == "" {
		t.Skip("AL_LIVE_SIM_ANVIL_URL names no local Anvil")
	}
	ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, DestinationLabel: "live sim", Journal: liveJournal{}}, egress.PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ep.Close)
	source, err := rpc.New(ep)
	if err != nil {
		t.Fatal(err)
	}
	s, err := sim.NewAnvilSimulator(sim.AnvilConfig{ChainID: core.Anvil, AnvilEndpoint: ep, Source: source, RunTimeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := read.NewReader(source, core.Anvil, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	head, err := reader.RunPass(ctx, func(context.Context, *read.ReadPass) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	peer := core.Address{19: 0x77}
	res, err := sim.SimulateLPBatch(ctx, anvilV1{s, head, source}, head, liveSender, []sim.LPCall{{To: peer, Data: []byte{0xde, 0xad, 0xbe, 0xef}}})
	if err != nil || len(res.GasUsed) != 1 || res.GasUsed[0] == 0 || res.BlockNumber != head.Number {
		t.Fatalf("local eth_simulateV1: %+v %v", res, err)
	}
}
