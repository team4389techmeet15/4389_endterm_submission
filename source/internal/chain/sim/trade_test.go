package sim

import (
	"context"
	"errors"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/trade/venue"
)

func TestCheckTrade(t *testing.T) {
	usdc := core.Address{19: 0xc1}
	other := core.Address{19: 0xd2}
	req := TradeRequest{TokenIn: core.Address{}, TokenOut: usdc, AmountIn: big.NewInt(100), MinOut: big.NewInt(450)}
	before := map[core.Address]*big.Int{usdc: big.NewInt(10), other: big.NewInt(7)}
	good := map[core.Address]*big.Int{usdc: big.NewInt(470), other: big.NewInt(7)}

	in, out, diffs := checkTrade(req, big.NewInt(1000), big.NewInt(900), before, good, nil)
	if len(diffs) != 0 || in.Int64() != 100 || out.Int64() != 460 {
		t.Fatalf("good fill: in %s out %s diffs %+v", in, out, diffs)
	}
	cases := map[string]struct {
		ethAfter int64
		after    map[core.Address]*big.Int
		allow    *big.Int
		kind     DifferenceKind
	}{
		"ETH forwarded away (spent more)": {800, good, nil, KindSenderAsset},
		"partial fill (spent less)":       {950, good, nil, KindSenderAsset},
		"output below minimum":            {900, map[core.Address]*big.Int{usdc: big.NewInt(400), other: big.NewInt(7)}, nil, KindRecipient},
		"another token moved":             {900, map[core.Address]*big.Int{usdc: big.NewInt(470), other: big.NewInt(6)}, nil, KindSenderTokens},
	}
	for name, c := range cases {
		_, _, d := checkTrade(req, big.NewInt(1000), big.NewInt(c.ethAfter), before, c.after, c.allow)
		if len(d) == 0 || d[0].Kind != c.kind {
			t.Errorf("%s: diffs %+v, want %s", name, d, c.kind)
		}
	}
	// Selling a token: the router allowance must end at zero, and ETH that never arrives is caught.
	sell := TradeRequest{TokenIn: usdc, TokenOut: core.Address{}, AmountIn: big.NewInt(100), MinOut: big.NewInt(5)}
	afterSell := map[core.Address]*big.Int{usdc: big.NewInt(-90), other: big.NewInt(7)}
	if _, _, d := checkTrade(sell, big.NewInt(1000), big.NewInt(1006), before, afterSell, big.NewInt(1)); len(d) != 1 || !strings.Contains(d[0].Text, "allowance") {
		t.Errorf("leftover allowance: %+v", d)
	}
	if _, _, d := checkTrade(sell, big.NewInt(1000), big.NewInt(1000), before, afterSell, new(big.Int)); len(d) != 1 || d[0].Kind != KindRecipient {
		t.Errorf("ETH that never arrived: %+v", d)
	}
}

func TestValidateTradeRequest(t *testing.T) {
	reg, _ := registry.Load(core.Sepolia)
	ok := TradeRequest{
		ChainID: core.Sepolia, Head: read.Head{Number: 1}, From: core.Address{19: 1}, Spender: core.Address{19: 2},
		Calls: []TradeCall{{To: core.Address{19: 2}}}, Registry: reg, TokenOut: core.Address{19: 3},
		AmountIn: big.NewInt(1), MinOut: big.NewInt(1),
	}
	if err := validateTradeRequest(ok); err != nil {
		t.Fatal(err)
	}
	bad := map[string]func(r *TradeRequest){
		"mainnet":      func(r *TradeRequest) { r.ChainID = core.ChainID(1) },
		"three calls":  func(r *TradeRequest) { r.Calls = make([]TradeCall, 3) },
		"same tokens":  func(r *TradeRequest) { r.TokenOut = r.TokenIn },
		"zero min":     func(r *TradeRequest) { r.MinOut = new(big.Int) },
		"no head":      func(r *TradeRequest) { r.Head = read.Head{} },
		"registry off": func(r *TradeRequest) { r.ChainID = core.Anvil },
	}
	for name, m := range bad {
		r := ok
		m(&r)
		if err := validateTradeRequest(r); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestSimulateTradeOnSepolia simulates a small buy and a small sell on live
// Sepolia through eth_simulateV1. Nothing is sent.
//
//	AL_TRADE_SEPOLIA_RPC=https://ethereum-sepolia-rpc.publicnode.com go test -tags purego -run TestSimulateTradeOnSepolia ./internal/chain/sim/
func TestSimulateTradeOnSepolia(t *testing.T) {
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
	v, _ := reg.V3TradeVenue()
	usdc, _ := reg.BySymbol("USDC")
	// A Sepolia account with a little ETH and USDC and no code (checked 2026-11-26).
	user, _ := core.ParseAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	// AL_TRADE_OWNER replaces it. Checked 2026-11-27: that account holds
	// 0.109934 USDC, less than the 0.5 USDC sell, so the sell needs an owner
	// with at least 0.5 USDC, as the sibling live tests already require.
	if raw := os.Getenv("AL_TRADE_OWNER"); raw != "" {
		var err error
		user, err = core.ParseAddress(raw)
		if err != nil {
			t.Fatal(err)
		}
	}

	run := func(shape venue.Shape, tokIn, tokOut core.Address, amount *big.Int) TradeResult {
		var q venue.Quote
		head, err := reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
			var err error
			q, err = venue.BestQuote(ctx, p, v, tokIn, tokOut, amount)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		minOut := new(big.Int).Div(new(big.Int).Mul(q.AmountOut, big.NewInt(99)), big.NewInt(100))
		approve, call, err := venue.BuildFill(v, venue.Fill{
			Shape: shape, Pool: q.Pool, TokenIn: tokIn, TokenOut: tokOut, AmountIn: amount, MinOut: minOut,
			SqrtLimit: new(big.Int), Recipient: user, Deadline: head.TimeUnix + 600,
		})
		if err != nil {
			t.Fatal(err)
		}
		var calls []TradeCall
		if approve != nil {
			calls = append(calls, TradeCall{To: approve.To, Value: approve.Value, Data: approve.Data})
		}
		calls = append(calls, TradeCall{To: call.To, Value: call.Value, Data: call.Data})
		req := TradeRequest{
			ChainID: core.Sepolia, Head: head, From: user, Calls: calls, Registry: reg,
			Spender: v.Router, AmountIn: amount, MinOut: minOut,
		}
		if shape != venue.ShapeETHIn {
			req.TokenIn = tokIn
		}
		if shape != venue.ShapeETHOut {
			req.TokenOut = tokOut
		}
		res, err := SimulateTrade(ctx, simClient, req)
		if err != nil {
			t.Fatalf("%s: %v (diffs %+v)", shape, err, res.Differences)
		}
		if res.AmountOut.Cmp(q.AmountOut) != 0 || res.AmountIn.Cmp(amount) != 0 {
			t.Errorf("%s: simulated in %s out %s, quote %s", shape, res.AmountIn, res.AmountOut, q.AmountOut)
		}
		if len(res.Warnings) != 1 || res.Warnings[0].Code != WarningCodeRPCTrusted {
			t.Errorf("%s: missing RPC_TRUSTED_SIMULATION warning", shape)
		}
		t.Logf("%s at block %d: in %s out %s gas %v max fee %s wei", shape, res.BlockNumber, res.AmountIn, res.AmountOut, res.GasUsed, res.Fees.MaxTotalFeeWei)
		return res
	}
	run(venue.ShapeETHIn, v.WETH9, usdc.Address, big.NewInt(100_000_000_000_000)) // 0.0001 ETH
	run(venue.ShapeETHOut, usdc.Address, v.WETH9, big.NewInt(500_000))            // 0.5 USDC
}

type nopTradeJournal struct{}

func (nopTradeJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (nopTradeJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

// With a standing allowance (DA-104) the router allowance must end at exactly what is left.
func TestTradeAllowanceLeft(t *testing.T) {
	tokIn, tokOut := core.Address{19: 0xa}, core.Address{19: 0xb}
	req := TradeRequest{TokenIn: tokIn, TokenOut: tokOut, AmountIn: big.NewInt(5), MinOut: big.NewInt(1), AllowanceLeft: big.NewInt(10)}
	before := map[core.Address]*big.Int{tokIn: big.NewInt(100), tokOut: big.NewInt(0)}
	after := map[core.Address]*big.Int{tokIn: big.NewInt(95), tokOut: big.NewInt(3)}
	eth := big.NewInt(1)
	has := func(diffs []Difference) bool {
		for _, d := range diffs {
			if d.Kind == KindSenderTokens {
				return true
			}
		}
		return false
	}
	if _, _, d := checkTrade(req, eth, eth, before, after, big.NewInt(10)); has(d) {
		t.Fatalf("the expected leftover was flagged: %+v", d)
	}
	if _, _, d := checkTrade(req, eth, eth, before, after, big.NewInt(12)); !has(d) {
		t.Fatal("a wrong leftover passed")
	}
	req.AllowanceLeft = nil
	if _, _, d := checkTrade(req, eth, eth, before, after, big.NewInt(10)); !has(d) {
		t.Fatal("without a standing allowance a leftover passed")
	}
}
