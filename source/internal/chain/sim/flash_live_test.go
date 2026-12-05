package sim

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"os"
	"testing"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/flash"
	"accesslayer/internal/trade/venue"

	"golang.org/x/crypto/sha3"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// TestFlashArbOnSepolia is the P3 live gate: it simulates the receiver
// deployment and one arbitrage run in the same eth_simulateV1 block on live
// Sepolia, from the test wallet. Nothing is sent.
//
// Two scenarios run:
//
//   - the live pools as they are, which records a clean "no opportunity" when
//     the best quoted round trip is negative (P3 allows that);
//
//   - a test-only seed, mirroring the Foundry fork rows: a USDC balance
//     override funds one swap on the sell pool inside the same simulated
//     block, so the run itself is exercised end to end and pays a profit.
//
//     AL_TRADE_SEPOLIA_RPC=https://ethereum-sepolia-rpc.publicnode.com \
//     go test -tags purego -run TestFlashArbOnSepolia -v ./internal/chain/sim/
func TestFlashArbOnSepolia(t *testing.T) {
	url := os.Getenv("AL_TRADE_SEPOLIA_RPC")
	if url == "" {
		t.Skip("set AL_TRADE_SEPOLIA_RPC")
	}
	rawOwner := os.Getenv("AL_FLASH_OWNER")
	if rawOwner == "" {
		rawOwner = "0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4"
	}
	owner, err := core.ParseAddress(rawOwner)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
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

	reg, _ := registry.Load(core.Sepolia)
	v, _ := reg.V3TradeVenue()
	usdc, _ := reg.BySymbol("USDC")

	// Sizes stay below the Vault's USDC balance (4,118.5 USDC at block 12,223,639).
	sizes := []*big.Int{big.NewInt(100e6), big.NewInt(500e6), big.NewInt(1_000e6), big.NewInt(4_000e6)}
	type pair struct {
		amount    *big.Int
		buy, sell uint32
		buyOut    *big.Int
		back      *big.Int
		net       *big.Int
	}
	var best *pair
	var buy500 *big.Int // WETH out for 4,000 USDC on the 0.05% pool, used by the seeded run
	var head read.Head
	head, err = reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		for _, amount := range sizes {
			for _, b := range v.Pools {
				for _, s := range v.Pools {
					if b.Fee == s.Fee {
						continue
					}
					qb, err := venue.ReadQuote(ctx, p, v, b, usdc.Address, v.WETH9, amount)
					if err != nil {
						continue
					}
					qs, err := venue.ReadQuote(ctx, p, v, s, v.WETH9, usdc.Address, qb.AmountOut)
					if err != nil {
						continue
					}
					pair := &pair{amount: new(big.Int).Set(amount), buy: b.Fee, sell: s.Fee, buyOut: qb.AmountOut, back: qs.AmountOut, net: new(big.Int).Sub(qs.AmountOut, amount)}
					if best == nil || pair.net.Cmp(best.net) > 0 {
						best = pair
					}
					if b.Fee == 500 && amount.Cmp(big.NewInt(4_000e6)) == 0 {
						buy500 = qb.AmountOut
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if best == nil || buy500 == nil {
		t.Fatal("no quotes")
	}
	t.Logf("block %d: best live pair for %s USDC: buy %d sell %d -> %s WETH -> %s USDC, net %s base units",
		head.Number, new(big.Rat).SetFrac(best.amount, big.NewInt(1e6)).FloatString(0), best.buy, best.sell, best.buyOut, best.back, best.net)

	creation := flash.CreationCode()
	deploy, receiver, err := flash.BuildDeploy(core.Sepolia, owner, creation)
	if err != nil {
		t.Fatal(err)
	}
	existingRaw, _ := readClient.Call(ctx, "eth_getCode", receiver.LowerHex(), "latest")
	var existingHex string
	_ = json.Unmarshal(existingRaw, &existingHex)
	existing, _ := hexutil.Decode(existingHex)
	t.Logf("receiver %s: live code %d bytes", receiver.Checksum(), len(existing))

	// The deployment and the run share one simulated block, so the run sees
	// the receiver that the first call creates.
	deployCall := map[string]any{"from": owner.LowerHex(), "to": deploy.To.LowerHex(), "data": hexutil.Encode(deploy.Data), "gas": "0x1c9c380"}
	ownerCall := map[string]any{"from": owner.LowerHex(), "to": receiver.LowerHex(), "data": "0x8da5cb5b", "gas": "0x186a0"}
	if len(existing) > 0 {
		// The owner already deployed the receiver: CREATE2 to a taken address reverts, so
		// the first call becomes a plain owner() read and the scenarios run unchanged.
		if !bytes.Equal(existing, flash.ExpectedRuntime(owner)) {
			t.Fatalf("the deployed receiver's code differs from the expected runtime")
		}
		deployCall = ownerCall
	}
	simulate := func(t *testing.T, calls []any, overrides map[string]any) []simV1CallResult {
		t.Helper()
		block := map[string]any{"calls": calls}
		if overrides != nil {
			block["stateOverrides"] = overrides
		}
		payload := map[string]any{"blockStateCalls": []any{block}, "validation": false, "traceTransfers": false}
		raw, err := simClient.Call(ctx, "eth_simulateV1", payload, hexutil.EncodeUint64(head.Number))
		if err != nil {
			t.Fatalf("eth_simulateV1: %v", err)
		}
		var blocks []simV1BlockResult
		if err := json.Unmarshal(raw, &blocks); err != nil || len(blocks) != 1 || len(blocks[0].Calls) != len(calls) {
			t.Fatalf("malformed simulation: %v %s", err, string(raw))
		}
		return blocks[0].Calls
	}
	profitFrom := func(c simV1CallResult, token core.Address) *big.Int {
		transfer := [32]byte{0xdd, 0xf2, 0x52, 0xad, 0x1b, 0xe2, 0xc8, 0x9b, 0x69, 0xc2, 0xb0, 0x68, 0xfc, 0x37, 0x8d, 0xaa, 0x95, 0x2b, 0xa7, 0xf1, 0x63, 0xc4, 0xa1, 0x16, 0x28, 0xf5, 0x5a, 0x4d, 0xf5, 0x23, 0xb3, 0xef}
		total := new(big.Int)
		for _, g := range c.Logs {
			if len(g.Topics) != 3 || [32]byte(g.Topics[0]) != transfer || len(g.Data) != 32 {
				continue
			}
			var tok, from, to core.Address
			copy(tok[:], g.Address[:])
			copy(from[:], g.Topics[1][12:])
			copy(to[:], g.Topics[2][12:])
			if tok == token && from == receiver && to == owner {
				total.Add(total, new(big.Int).SetBytes(g.Data))
			}
		}
		return total
	}

	plainPlan := flash.Plan{
		Source: flash.Balancer, LoanFee: 0, BorrowToken: usdc.Address, Amount: best.amount,
		BuyFee: best.buy, SellFee: best.sell, MinProfit: big.NewInt(1), Deadline: head.TimeUnix + 900,
	}
	plainPlan.MinMid = new(big.Int).Div(new(big.Int).Mul(best.buyOut, big.NewInt(99)), big.NewInt(100))
	plainRun, err := flash.BuildRun(core.Sepolia, receiver, plainPlan, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Scenario A: live pools, no seed.
	calls := simulate(t, []any{
		deployCall,
		ownerCall,
		map[string]any{"from": owner.LowerHex(), "to": receiver.LowerHex(), "data": hexutil.Encode(plainRun.Data), "gas": "0x7a1200"},
	}, nil)
	if calls[0].Status != 1 {
		t.Fatalf("deployment reverted at block %d", head.Number)
	}
	want := append(make([]byte, 12), owner[:]...)
	if string(calls[1].ReturnData) != string(want) {
		t.Fatalf("receiver owner mismatch: %s", hexutil.Encode(calls[1].ReturnData))
	}
	t.Logf("block %d: receiver %s deployed in the same block as the run, owner() matches, deploy gas %d",
		head.Number, receiver.Checksum(), uint64(calls[0].GasUsed))
	if calls[2].Status != 1 {
		if best.net.Sign() > 0 {
			t.Fatalf("quoted net %s but the run reverted at block %d", best.net, head.Number)
		}
		t.Logf("block %d: live pools have no opportunity, the run reverted as reviewed (best net %s base units)", head.Number, best.net)
	} else {
		profit := profitFrom(calls[2], usdc.Address)
		if profit.Sign() <= 0 {
			t.Fatalf("run succeeded but no profit transfer to the owner")
		}
		t.Logf("block %d: live run succeeded, borrowed %s USDC from Balancer at fee 0, bought on %d, sold on %d, owner received %s USDC, gas %d",
			head.Number, best.amount, best.buy, best.sell, profit, uint64(calls[2].GasUsed))
	}

	// Scenario B: test-only seed. The balance override funds one USDC buy on
	// the sell pool (0.3%) in the same block, so the run that follows is
	// profitable. This mirrors the Foundry fork seed rows and proves the
	// deployment, the run, the repayment, and the profit transfer together.
	seedUSDC := new(big.Int).Mul(big.NewInt(500_000), big.NewInt(1_000_000))
	approve := append([]byte{0x09, 0x5e, 0xa7, 0xb3}, addressWord(v.Router)...)
	approve = append(approve, new(big.Int).FillBytes(make([]byte, 32))...)
	copy(approve[4+32:], seedUSDC.FillBytes(make([]byte, 32)))
	seed := []byte{0x04, 0xe4, 0x5a, 0xaf}
	seed = append(seed, addressWord(usdc.Address)...)
	seed = append(seed, addressWord(v.WETH9)...)
	seed = append(seed, new(big.Int).SetUint64(3000).FillBytes(make([]byte, 32))...)
	seed = append(seed, addressWord(owner)...)
	seed = append(seed, seedUSDC.FillBytes(make([]byte, 32))...)
	seed = append(seed, make([]byte, 64)...)
	seededPlan := flash.Plan{
		Source: flash.Balancer, LoanFee: 0, BorrowToken: usdc.Address, Amount: big.NewInt(4_000e6),
		BuyFee: 500, SellFee: 3000, MinMid: new(big.Int).Div(new(big.Int).Mul(buy500, big.NewInt(99)), big.NewInt(100)),
		MinProfit: big.NewInt(1), Deadline: head.TimeUnix + 900,
	}
	seededRun, err := flash.BuildRun(core.Sepolia, receiver, seededPlan, 0)
	if err != nil {
		t.Fatal(err)
	}
	balanceOverride := new(big.Int).Mul(big.NewInt(1_000_000), big.NewInt(1_000_000))
	override := map[string]any{usdc.Address.LowerHex(): map[string]any{"stateDiff": map[string]any{usdcBalanceKey(owner): hexutil.Encode(balanceOverride.FillBytes(make([]byte, 32)))}}}
	calls = simulate(t, []any{
		deployCall,
		ownerCall,
		map[string]any{"from": owner.LowerHex(), "to": usdc.Address.LowerHex(), "data": hexutil.Encode(approve), "gas": "0x7a120"},
		map[string]any{"from": owner.LowerHex(), "to": v.Router.LowerHex(), "data": hexutil.Encode(seed), "gas": "0x7a1200"},
		map[string]any{"from": owner.LowerHex(), "to": receiver.LowerHex(), "data": hexutil.Encode(seededRun.Data), "gas": "0x7a1200"},
	}, override)
	for i, name := range []string{"deploy", "owner()", "approve", "seed swap", "run"} {
		if calls[i].Status != 1 {
			t.Fatalf("seeded scenario: %s reverted at block %d", name, head.Number)
		}
	}
	profit := profitFrom(calls[4], usdc.Address)
	if profit.Cmp(seededPlan.MinProfit) < 0 {
		t.Fatalf("seeded run paid %s USDC, below the reviewed minimum %s", profit, seededPlan.MinProfit)
	}
	t.Logf("block %d: seeded run succeeded, borrowed %s USDC from Balancer at fee 0, bought on %d, sold on %d, owner received %s USDC, run gas %d",
		head.Number, seededPlan.Amount, seededPlan.BuyFee, seededPlan.SellFee, profit, uint64(calls[4].GasUsed))
}

// usdcBalanceKey returns the Circle USDC balance storage key for owner. The
// balance mapping sits at slot 9 on the pinned Sepolia USDC contract.
func usdcBalanceKey(owner core.Address) string {
	return hexutil.Encode(keccak256(append(addressWord(owner), new(big.Int).SetUint64(9).FillBytes(make([]byte, 32))...)))
}

func keccak256(b []byte) []byte {
	h := sha3.NewLegacyKeccak256()
	h.Write(b)
	return h.Sum(nil)
}
