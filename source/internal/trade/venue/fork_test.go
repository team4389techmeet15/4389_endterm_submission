package venue_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"testing"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/trade/venue"
)

// TestSepoliaForkFills runs a buy and a sell through the Uniswap V3 adapter on a
// loopback Anvil fork of Sepolia. Reads go through the production egress, RPC,
// and verified read-pass stack. Sends use eth_sendTransaction from an unlocked
// Anvil account over plain HTTP, which only this test does.
//
//	anvil --fork-url <sepolia rpc> --fork-block-number <block> --port 8599
//	AL_TRADE_SEPOLIA_FORK_RPC=http://127.0.0.1:8599 go test -tags purego -run TestSepoliaForkFills ./internal/trade/venue/
func TestSepoliaForkFills(t *testing.T) {
	url := os.Getenv("AL_TRADE_SEPOLIA_FORK_RPC")
	if url == "" {
		t.Skip("set AL_TRADE_SEPOLIA_FORK_RPC to a loopback Anvil fork of Sepolia")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	// The reader refuses a head older than two minutes; a fork sits at its
	// fork block's time until something mines. Mine one block now.
	var mined json.RawMessage
	rawCall(ctx, t, url, "evm_mine", []any{time.Now().Unix()}, &mined)

	ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, Journal: nopJournal{}}, egress.PurposeRPC)
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	if ep.Class() != egress.ClassLoopbackHTTP {
		t.Fatal("the fork must be a loopback endpoint")
	}
	client, err := rpc.New(ep)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := read.NewReader(client, core.Sepolia, read.DefaultProfileOptions(core.Sepolia, false))
	if err != nil {
		t.Fatal(err)
	}
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := reg.V3TradeVenue()
	usdcTok, _ := reg.BySymbol("USDC")
	usdc := usdcTok.Address

	// Anvil dev account 3: no EIP-7702 code on Sepolia at the spike block.
	// The test checks again below.
	user, _ := core.ParseAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	// Its key is public, so anyone can attach an EIP-7702 delegation to it on Sepolia, and
	// one was there on 2026-11-29. Clear it on this fork only, so the fills run from a plain
	// account; the check below still refuses an account with code.
	var cleared json.RawMessage
	rawCall(ctx, t, url, "anvil_setCode", []any{user.LowerHex(), "0x"}, &cleared)
	amountIn := big.NewInt(10_000_000_000_000_000) // 0.01 ETH

	// --- Buy USDC with ETH ---
	var quote venue.Quote
	var head read.Head
	head, err = reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		code, err := p.Code(ctx, user)
		if err != nil {
			return err
		}
		if len(code) != 0 {
			return fmt.Errorf("test account has code on this fork; pick an account without code")
		}
		for _, pool := range v.PoolsFor(v.WETH9, usdc) {
			s, err := venue.ReadSlot0(ctx, p, pool)
			if err != nil {
				return fmt.Errorf("slot0 fee %d: %w", pool.Fee, err)
			}
			if _, err := venue.ReadMeanTick(ctx, p, pool, 600); err != nil && s.ObservationCardinality > 1 {
				return fmt.Errorf("observe fee %d: %w", pool.Fee, err)
			}
		}
		quote, err = venue.BestQuote(ctx, p, v, v.WETH9, usdc, amountIn)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("best quote: %s USDC base units on fee %d at block %d", quote.AmountOut, quote.Pool.Fee, head.Number)

	minOut := new(big.Int).Div(new(big.Int).Mul(quote.AmountOut, big.NewInt(99)), big.NewInt(100))
	buy := venue.Fill{
		Shape: venue.ShapeETHIn, Pool: quote.Pool, TokenIn: v.WETH9, TokenOut: usdc,
		AmountIn: amountIn, MinOut: minOut, SqrtLimit: new(big.Int),
		Recipient: user, Deadline: head.TimeUnix + 1200,
	}
	approve, call, err := venue.BuildFill(v, buy)
	if err != nil || approve != nil {
		t.Fatalf("BuildFill(buy) = %v, %v", approve, err)
	}
	if back, err := venue.DecodeFill(v, nil, call); err != nil || back.MinOut.Cmp(minOut) != 0 {
		t.Fatalf("DecodeFill(buy) = %+v, %v", back, err)
	}
	usdcBefore := tokenBalance(ctx, t, reader, reg, usdcTok, user)
	send(ctx, t, url, user, call)
	gotUSDC := new(big.Int).Sub(tokenBalance(ctx, t, reader, reg, usdcTok, user).BigInt(), usdcBefore.BigInt())
	if gotUSDC.Cmp(quote.AmountOut) != 0 {
		t.Errorf("buy delivered %s USDC base units, quote was %s", gotUSDC, quote.AmountOut)
	}

	// --- Sell that USDC for ETH ---
	var sellQuote venue.Quote
	head, err = reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		var err error
		sellQuote, err = venue.ReadQuote(ctx, p, v, quote.Pool, usdc, v.WETH9, gotUSDC)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	sell := venue.Fill{
		Shape: venue.ShapeETHOut, Pool: quote.Pool, TokenIn: usdc, TokenOut: v.WETH9,
		AmountIn: gotUSDC, MinOut: new(big.Int).Div(new(big.Int).Mul(sellQuote.AmountOut, big.NewInt(99)), big.NewInt(100)),
		SqrtLimit: new(big.Int), Recipient: user, Deadline: head.TimeUnix + 1200,
	}
	approve, call, err = venue.BuildFill(v, sell)
	if err != nil || approve == nil {
		t.Fatalf("BuildFill(sell) = %v, %v", approve, err)
	}
	if _, err := venue.DecodeFill(v, approve, call); err != nil {
		t.Fatalf("DecodeFill(sell): %v", err)
	}
	ethBefore := ethBalance(ctx, t, reader, user)
	gasApprove := send(ctx, t, url, user, *approve)
	gasSell := send(ctx, t, url, user, call)
	ethAfter := ethBalance(ctx, t, reader, user)
	received := new(big.Int).Sub(ethAfter, ethBefore)
	received.Add(received, gasApprove).Add(received, gasSell)
	if received.Cmp(sellQuote.AmountOut) != 0 {
		t.Errorf("sell delivered %s wei, quote was %s", received, sellQuote.AmountOut)
	}
	if left := tokenBalance(ctx, t, reader, reg, usdcTok, user).BigInt(); new(big.Int).Sub(left, usdcBefore.BigInt()).Sign() != 0 {
		t.Errorf("USDC left over after selling everything bought: %s", new(big.Int).Sub(left, usdcBefore.BigInt()))
	}
	if a := allowance(ctx, t, reader, usdc, user, v.Router); a.Sign() != 0 {
		t.Errorf("router allowance after sell = %s, want 0", a)
	}
}

type nopJournal struct{}

func (nopJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (nopJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

func tokenBalance(ctx context.Context, t *testing.T, r *read.Reader, reg registry.Registry, tok registry.Token, owner core.Address) core.Units {
	t.Helper()
	var out core.Units
	if _, err := r.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		var err error
		out, err = p.TokenBalance(ctx, reg, tok, owner)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func ethBalance(ctx context.Context, t *testing.T, r *read.Reader, owner core.Address) *big.Int {
	t.Helper()
	var out core.Wei
	if _, err := r.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		var err error
		out, err = p.Balance(ctx, owner)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out.BigInt()
}

func allowance(ctx context.Context, t *testing.T, r *read.Reader, token, owner, spender core.Address) *big.Int {
	t.Helper()
	data := append([]byte{0xdd, 0x62, 0xed, 0x3e}, make([]byte, 64)...) // allowance(address,address)
	copy(data[4+12:4+32], owner[:])
	copy(data[4+44:4+64], spender[:])
	var out []byte
	if _, err := r.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		var err error
		out, err = p.CallContract(ctx, token, data)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return new(big.Int).SetBytes(out)
}

// send submits a transaction from an unlocked Anvil account, waits for a
// successful receipt, and returns the fee paid in wei.
func send(ctx context.Context, t *testing.T, url string, from core.Address, c venue.Call) *big.Int {
	t.Helper()
	value := c.Value
	if value == nil {
		value = new(big.Int)
	}
	tx := map[string]string{
		"from": from.LowerHex(), "to": c.To.LowerHex(),
		"value": "0x" + value.Text(16), "data": fmt.Sprintf("0x%x", c.Data),
	}
	var hash string
	rawCall(ctx, t, url, "eth_sendTransaction", []any{tx}, &hash)
	for i := 0; i < 100; i++ {
		var rcpt *struct {
			Status            string `json:"status"`
			GasUsed           string `json:"gasUsed"`
			EffectiveGasPrice string `json:"effectiveGasPrice"`
		}
		rawCall(ctx, t, url, "eth_getTransactionReceipt", []any{hash}, &rcpt)
		if rcpt != nil {
			if rcpt.Status != "0x1" {
				t.Fatalf("transaction %s reverted", hash)
			}
			gas, _ := new(big.Int).SetString(rcpt.GasUsed[2:], 16)
			price, _ := new(big.Int).SetString(rcpt.EffectiveGasPrice[2:], 16)
			return gas.Mul(gas, price)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no receipt for %s", hash)
	return nil
}

func rawCall(ctx context.Context, t *testing.T, url, method string, params []any, out any) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var r struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		t.Fatal(err)
	}
	if r.Error != nil {
		t.Fatalf("%s: %s", method, r.Error.Message)
	}
	if err := json.Unmarshal(r.Result, out); err != nil {
		t.Fatal(err)
	}
}

// TestSepoliaForkFillsWithStandingAllowance is DA-104 on a fork: one approval of the
// router for a two-fill budget, then two sells that each send only the swap.
//
//	AL_TRADE_SEPOLIA_FORK_RPC=http://127.0.0.1:8599 go test -tags purego -run TestSepoliaForkFillsWithStandingAllowance ./internal/trade/venue/
func TestSepoliaForkFillsWithStandingAllowance(t *testing.T) {
	url := os.Getenv("AL_TRADE_SEPOLIA_FORK_RPC")
	if url == "" {
		t.Skip("set AL_TRADE_SEPOLIA_FORK_RPC to a loopback Anvil fork of Sepolia")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	var mined json.RawMessage
	rawCall(ctx, t, url, "evm_mine", []any{time.Now().Unix()}, &mined)
	ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: url, Journal: nopJournal{}}, egress.PurposeRPC)
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	client, err := rpc.New(ep)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := read.NewReader(client, core.Sepolia, read.DefaultProfileOptions(core.Sepolia, false))
	if err != nil {
		t.Fatal(err)
	}
	reg, _ := registry.Load(core.Sepolia)
	v, _ := reg.V3TradeVenue()
	usdcTok, _ := reg.BySymbol("USDC")
	usdc := usdcTok.Address
	user, _ := core.ParseAddress("0x15d34AAf54267DB7D7c367839AAf71A00a2C6A65") // Anvil dev account 4
	var cleared json.RawMessage
	rawCall(ctx, t, url, "anvil_setCode", []any{user.LowerHex(), "0x"}, &cleared)

	// Get some USDC: one ETH-in buy.
	var quote venue.Quote
	head, err := reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		var err error
		quote, err = venue.BestQuote(ctx, p, v, v.WETH9, usdc, big.NewInt(20_000_000_000_000_000))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	_, buy, err := venue.BuildFill(v, venue.Fill{Shape: venue.ShapeETHIn, Pool: quote.Pool, TokenIn: v.WETH9, TokenOut: usdc,
		AmountIn: big.NewInt(20_000_000_000_000_000), MinOut: big.NewInt(1), SqrtLimit: new(big.Int), Recipient: user, Deadline: head.TimeUnix + 1200})
	if err != nil {
		t.Fatal(err)
	}
	send(ctx, t, url, user, buy)
	bought := tokenBalance(ctx, t, reader, reg, usdcTok, user).BigInt()
	per := new(big.Int).Div(bought, big.NewInt(4)) // each fill sells a quarter
	budget := new(big.Int).Mul(per, big.NewInt(2))

	// One approval for the two-fill budget.
	send(ctx, t, url, user, venue.Call{To: usdc, Value: new(big.Int), Data: venue.EncodeApprove(v.Router, budget)})
	for i := 0; i < 2; i++ {
		before := allowance(ctx, t, reader, usdc, user, v.Router)
		head, err = reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
			var err error
			quote, err = venue.ReadQuote(ctx, p, v, quote.Pool, usdc, v.WETH9, per)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		f := venue.Fill{Shape: venue.ShapeETHOut, Pool: quote.Pool, TokenIn: usdc, TokenOut: v.WETH9, AmountIn: per,
			MinOut: new(big.Int).Div(new(big.Int).Mul(quote.AmountOut, big.NewInt(99)), big.NewInt(100)), SqrtLimit: new(big.Int), Recipient: user, Deadline: head.TimeUnix + 1200}
		_, call, err := venue.BuildFill(v, f)
		if err != nil {
			t.Fatal(err)
		}
		if back, err := venue.DecodeFillWithAllowance(v, call); err != nil || back.AmountIn.Cmp(per) != 0 || back.Recipient != user {
			t.Fatalf("fill %d decodes to %+v, %v", i+1, back, err)
		}
		ethBefore := ethBalance(ctx, t, reader, user)
		gas := send(ctx, t, url, user, call) // the swap alone
		got := new(big.Int).Add(new(big.Int).Sub(ethBalance(ctx, t, reader, user), ethBefore), gas)
		if got.Cmp(quote.AmountOut) != 0 {
			t.Errorf("fill %d delivered %s wei, quote %s", i+1, got, quote.AmountOut)
		}
		if after := allowance(ctx, t, reader, usdc, user, v.Router); new(big.Int).Sub(before, after).Cmp(per) != 0 {
			t.Errorf("fill %d spent %s of the allowance, want %s", i+1, new(big.Int).Sub(before, after), per)
		}
	}
	if left := allowance(ctx, t, reader, usdc, user, v.Router); left.Sign() != 0 {
		t.Errorf("allowance left after the budget = %s, want 0", left)
	}
}
