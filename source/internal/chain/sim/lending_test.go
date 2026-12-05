package sim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/lending"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

func TestSimulateLendingOnSepolia(t *testing.T) {
	url := os.Getenv("AL_TRADE_SEPOLIA_RPC")
	if url == "" {
		t.Skip("set AL_TRADE_SEPOLIA_RPC to a Sepolia RPC that supports eth_simulateV1")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	readEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, Journal: nopTradeJournal{}}, egress.PurposeRPC)
	if err != nil {
		t.Fatal(err)
	}
	defer readEP.Close()
	simEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, Journal: nopTradeJournal{}}, egress.PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	defer simEP.Close()
	readClient, _ := rpc.New(readEP)
	simClient, _ := rpc.New(simEP)
	reader, err := read.NewReader(readClient, core.Sepolia, read.DefaultProfileOptions(core.Sepolia, false))
	if err != nil {
		t.Fatal(err)
	}
	reg, _ := registry.Load(core.Sepolia)
	owner, _ := core.ParseAddress("0x90f79bf6eb2c4f870365e785982e1f101e93b906")
	head, err := reader.RunPass(ctx, func(context.Context, *read.ReadPass) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	market, _ := lending.Sepolia(core.Sepolia)
	_, err = SimulateLending(ctx, simClient, head, reg, market, owner, "approve", core.UnitsFromUint64(1000000))
	if err != nil {
		t.Fatal(err)
	}
	// Seed a test balance and an exact allowance inside the simulated block.
	amount := core.UnitsFromUint64(1000000)
	transfer := append([]byte{0xa9, 0x05, 0x9c, 0xbb}, addressWord(owner)...)
	transfer = append(transfer, core.UnitsFromUint64(2000000).BigInt().FillBytes(make([]byte, 32))...)
	fixture := lendingFixture{Caller: simClient, prefix: []map[string]string{{"from": market.Receipt.LowerHex(), "to": market.Underlying.LowerHex(), "data": hexutil.Encode(transfer)}}}
	to, data, err := lending.Build(market, "approve", owner, amount)
	if err != nil {
		t.Fatal(err)
	}
	fixture.prefix = append(fixture.prefix, map[string]string{"from": owner.LowerHex(), "to": to.LowerHex(), "data": hexutil.Encode(data)})
	var capped bool
	head, err = reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		room, err := market.SupplyRoom(ctx, p)
		capped = room != nil && room.Cmp(amount.BigInt()) < 0
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("supply", func(t *testing.T) {
		_, err := SimulateLending(ctx, fixture, head, reg, market, owner, "supply", amount)
		if capped && errors.Is(err, ErrReverted) {
			t.Log("supply cap enforced")
			return
		}
		if capped || err != nil {
			t.Fatalf("capped=%v, simulation=%v", capped, err)
		}
	})
	// Transfer existing aTokens inside this simulation to exercise withdrawal
	// independently of the reserve's current supply cap.
	fixture.prefix = []map[string]string{{"from": "0x604264f8017fef3b11b3dd63537cb501560380b5", "to": market.Receipt.LowerHex(), "data": hexutil.Encode(transfer)}}
	t.Run("withdraw", func(t *testing.T) {
		_, err := SimulateLending(ctx, fixture, head, reg, market, owner, "withdraw", amount)
		if err != nil {
			t.Fatal(err)
		}
	})

}

type lendingFixture struct {
	read.Caller
	prefix []map[string]string
}

func (f lendingFixture) Call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	if method != "eth_simulateV1" {
		return f.Caller.Call(ctx, method, args...)
	}
	b, err := json.Marshal(args[0])
	if err != nil {
		return nil, err
	}
	var payload struct {
		Blocks []struct {
			Calls     []map[string]string `json:"calls"`
			Overrides json.RawMessage     `json:"stateOverrides"`
		} `json:"blockStateCalls"`
		Validation bool `json:"validation"`
	}
	if err = json.Unmarshal(b, &payload); err != nil {
		return nil, err
	}
	payload.Blocks[0].Calls = append(append([]map[string]string{}, f.prefix...), payload.Blocks[0].Calls...)
	raw, err := f.Caller.Call(ctx, method, payload, args[1])
	if err != nil {
		return nil, err
	}
	var result []simV1BlockResult
	if err = json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	if len(result) != 1 || len(result[0].Calls) < len(f.prefix) {
		return nil, fmt.Errorf("missing fixture calls")
	}
	for i, r := range result[0].Calls[:len(f.prefix)] {
		if r.Status != 1 {
			return nil, fmt.Errorf("fixture setup call %d failed: %v %x", i, r.Error, r.ReturnData)
		}
	}
	result[0].Calls = result[0].Calls[len(f.prefix):]
	return json.Marshal(result)
}
