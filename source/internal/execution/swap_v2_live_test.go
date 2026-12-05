package execution

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
)

// httpCaller is a bare JSON-RPC client for the live tests below.
type httpCaller struct{ url string }

func (c httpCaller) Call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	if args == nil {
		args = []any{}
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": args})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Result json.RawMessage
		Error  *struct {
			Code    int
			Message string
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if out.Error != nil {
		if os.Getenv("AL_RPC_DEBUG") != "" {
			fmt.Fprintf(os.Stderr, "rpc %s: %d %s\n", method, out.Error.Code, out.Error.Message)
		}
		return nil, fmt.Errorf("%s: %w", out.Error.Message, &rpc.RemoteError{Code: out.Error.Code})
	}
	return out.Result, nil
}

func liveCoordinator(t *testing.T, url string, maxLag time.Duration) *Coordinator {
	t.Helper()
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	opts := read.DefaultProfileOptions(core.Sepolia, false)
	opts.MaxHeadLag = maxLag
	reader, err := read.NewReader(httpCaller{url}, core.Sepolia, opts)
	if err != nil {
		t.Fatal(err)
	}
	return &Coordinator{Reader: reader, Registry: reg}
}

// quoteAndRead runs QuoteV2 for 0.001 ETH of USDC and reads the call back
// as Prepare does.
func quoteAndRead(t *testing.T, c *Coordinator, from core.Address) (chain.Payload, Swap) {
	t.Helper()
	v, _ := c.Registry.V2Venue()
	usdc, _ := c.Registry.BySymbol("USDC")
	p := chain.Payment{ChainID: core.Sepolia, From: from, To: v.Router, Asset: "ETH", Amount: core.UnitsFromUint64(1e15), Decimals: 18}
	sw, err := c.QuoteV2(t.Context(), p, usdc.Address)
	if err != nil {
		t.Fatalf("QuoteV2: %v", err)
	}
	floor := new(big.Int).Mul(sw.Quote.BigInt(), big.NewInt(9950))
	floor.Quo(floor, big.NewInt(10_000))
	if sw.Quote.IsZero() || sw.MinOut.BigInt().Cmp(floor) != 0 || sw.Deadline == 0 || sw.Block == 0 {
		t.Fatalf("QuoteV2 = %+v", sw)
	}
	read := sw
	read.MinOut, read.Deadline = core.Units{}, 0
	payload, err := c.readSwap(p, &read)
	if err != nil || read.MinOut != sw.MinOut || read.Deadline != sw.Deadline || payload.To != v.Router || payload.Value != p.Amount {
		t.Fatalf("readSwap = %+v, %+v, %v", payload, read, err)
	}
	t.Logf("block %d: 0.001 ETH quotes %s USDC, minimum %s, deadline %d",
		sw.Block, sw.Quote.FormatDecimals(usdc.Decimals), sw.MinOut.FormatDecimals(usdc.Decimals), sw.Deadline)
	return payload, sw
}

// AL_SEPOLIA_RPC=<url> quotes on Sepolia's Router02 and reads the built
// call back strictly.
func TestQuoteV2Sepolia(t *testing.T) {
	url := os.Getenv("AL_SEPOLIA_RPC")
	if url == "" {
		t.Skip("set AL_SEPOLIA_RPC to a Sepolia RPC URL")
	}
	quoteAndRead(t, liveCoordinator(t, url, read.MaxHeadLag), core.Address{0x12, 0x34})
}

// AL_SEPOLIA_FORK_RPC=<anvil --fork-url sepolia> also sends the swap from
// Anvil's first funded account and checks that at least the minimum of
// USDC arrives.
func TestSwapV2SepoliaFork(t *testing.T) {
	url := os.Getenv("AL_SEPOLIA_FORK_RPC")
	if url == "" {
		t.Skip("set AL_SEPOLIA_FORK_RPC to an Anvil fork of Sepolia")
	}
	ctx := t.Context()
	from, err := core.ParseAddress("0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266")
	if err != nil {
		t.Fatal(err)
	}
	c := liveCoordinator(t, url, 0) // a fork's head does not advance
	payload, sw := quoteAndRead(t, c, from)
	usdc, _ := c.Registry.BySymbol("USDC")
	rpcCall := httpCaller{url}
	balance := func() *big.Int {
		data := "0x70a08231" + strings.Repeat("0", 24) + hex.EncodeToString(from[:])
		raw, err := rpcCall.Call(ctx, "eth_call", map[string]string{"to": usdc.Address.LowerHex(), "data": data}, "latest")
		var s string
		if err != nil || json.Unmarshal(raw, &s) != nil {
			t.Fatalf("balanceOf: %s, %v", raw, err)
		}
		n, _ := new(big.Int).SetString(strings.TrimPrefix(s, "0x"), 16)
		return n
	}
	before := balance()
	raw, err := rpcCall.Call(ctx, "eth_sendTransaction", map[string]string{
		// An explicit limit: a fork's estimate can fall short (OutOfGas, 2026-11-24).
		"from": from.LowerHex(), "to": payload.To.LowerHex(), "gas": "0x7a120",
		"value": fmt.Sprintf("0x%x", payload.Value.BigInt()), "data": "0x" + hex.EncodeToString(payload.Data),
	})
	var hash string
	if err != nil || json.Unmarshal(raw, &hash) != nil {
		t.Fatalf("eth_sendTransaction: %s, %v", raw, err)
	}
	// A fork mines on its own schedule: wait up to 30 s for the receipt.
	var receipt struct{ Status string }
	for i := 0; i < 60 && receipt.Status == ""; i++ {
		if raw, err = rpcCall.Call(ctx, "eth_getTransactionReceipt", hash); err != nil {
			t.Fatalf("receipt: %v", err)
		}
		if string(raw) == "null" {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		if err := json.Unmarshal(raw, &receipt); err != nil {
			t.Fatalf("receipt %s: %v", raw, err)
		}
	}
	if receipt.Status != "0x1" {
		t.Fatalf("receipt status %q of %s, want 0x1", receipt.Status, hash)
	}
	got := new(big.Int).Sub(balance(), before)
	if got.Cmp(sw.MinOut.BigInt()) < 0 {
		t.Fatalf("received %v USDC base units, want at least %s", got, sw.MinOut)
	}
	t.Logf("swap %s mined; received %v USDC base units (minimum %s)", hash, got, sw.MinOut)
}

// AL_SEPOLIA_FORK_RPC=<anvil --fork-url sepolia> and AL_SEPOLIA_SELLER=<an
// account that holds Sepolia USDC and is EIP-7702 delegated> also sell 5 USDC
// for ETH: the quote, the approve + sell batch as the wallet signs it, and its
// effects (exactly 5 USDC out, at least the minimum ETH in, no allowance left).
func TestSellV2SepoliaFork(t *testing.T) {
	url, seller := os.Getenv("AL_SEPOLIA_FORK_RPC"), os.Getenv("AL_SEPOLIA_SELLER")
	if url == "" || seller == "" {
		t.Skip("set AL_SEPOLIA_FORK_RPC and AL_SEPOLIA_SELLER")
	}
	ctx := t.Context()
	from, err := core.ParseAddress(seller)
	if err != nil {
		t.Fatal(err)
	}
	c := liveCoordinator(t, url, 0)
	v, _ := c.Registry.V2Venue()
	usdc, _ := c.Registry.BySymbol("USDC")
	amount := core.UnitsFromUint64(5_000_000)
	p := chain.Payment{ChainID: core.Sepolia, From: from, To: v.Router, Asset: "USDC", Token: usdc.Address, Amount: amount, Decimals: 6}
	sw, err := c.QuoteV2(ctx, p, usdc.Address)
	if err != nil || !sw.Sell {
		t.Fatalf("QuoteV2 = %+v, %v", sw, err)
	}
	read := sw
	read.MinOut, read.Deadline = core.Units{}, 0
	payload, err := c.readSwap(p, &read)
	if err != nil || payload.To != from || !payload.Value.IsZero() || read.MinOut != sw.MinOut {
		t.Fatalf("readSwap = %+v, %v", payload, err)
	}
	t.Logf("5 USDC quotes %s ETH, minimum %s", sw.Quote.FormatDecimals(18), sw.MinOut.FormatDecimals(18))

	rpcCall := httpCaller{url}
	word := func(a core.Address) string { return strings.Repeat("0", 24) + hex.EncodeToString(a[:]) }
	num := func(raw json.RawMessage, err error) *big.Int {
		var s string
		if err != nil || json.Unmarshal(raw, &s) != nil {
			t.Fatalf("read: %s, %v", raw, err)
		}
		n, _ := new(big.Int).SetString(strings.TrimPrefix(s, "0x"), 16)
		return n
	}
	usdcOf := func() *big.Int {
		return num(rpcCall.Call(ctx, "eth_call", map[string]string{"to": usdc.Address.LowerHex(), "data": "0x70a08231" + word(from)}, "latest"))
	}
	ethOf := func() *big.Int { return num(rpcCall.Call(ctx, "eth_getBalance", from.LowerHex(), "latest")) }
	allowance := func() *big.Int {
		return num(rpcCall.Call(ctx, "eth_call", map[string]string{"to": usdc.Address.LowerHex(), "data": "0xdd62ed3e" + word(from) + word(v.Router)}, "latest"))
	}
	if _, err := rpcCall.Call(ctx, "anvil_impersonateAccount", from.LowerHex()); err != nil {
		t.Fatal(err)
	}
	usdcBefore, ethBefore := usdcOf(), ethOf()
	raw, err := rpcCall.Call(ctx, "eth_sendTransaction", map[string]string{
		"from": from.LowerHex(), "to": payload.To.LowerHex(), "gas": "0x7a120", "value": "0x0",
		"data": "0x" + hex.EncodeToString(payload.Data),
	})
	var hash string
	if err != nil || json.Unmarshal(raw, &hash) != nil {
		t.Fatalf("eth_sendTransaction: %s, %v", raw, err)
	}
	var receipt struct{ Status, GasUsed, EffectiveGasPrice string }
	for i := 0; i < 60 && receipt.Status == ""; i++ {
		if raw, err = rpcCall.Call(ctx, "eth_getTransactionReceipt", hash); err != nil {
			t.Fatal(err)
		}
		if string(raw) == "null" {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		if err := json.Unmarshal(raw, &receipt); err != nil {
			t.Fatal(err)
		}
	}
	if receipt.Status != "0x1" {
		t.Fatalf("receipt status %q of %s, want 0x1", receipt.Status, hash)
	}
	gas, _ := new(big.Int).SetString(strings.TrimPrefix(receipt.GasUsed, "0x"), 16)
	price, _ := new(big.Int).SetString(strings.TrimPrefix(receipt.EffectiveGasPrice, "0x"), 16)
	fee := new(big.Int).Mul(gas, price)
	if sold := new(big.Int).Sub(usdcBefore, usdcOf()); sold.Cmp(amount.BigInt()) != 0 {
		t.Fatalf("sold %v USDC base units, want exactly %s", sold, amount)
	}
	gotETH := new(big.Int).Sub(ethOf(), ethBefore)
	gotETH.Add(gotETH, fee)
	if gotETH.Cmp(sw.MinOut.BigInt()) < 0 {
		t.Fatalf("received %v wei, want at least %s", gotETH, sw.MinOut)
	}
	if a := allowance(); a.Sign() != 0 {
		t.Fatalf("router allowance left: %v", a)
	}
	t.Logf("sale %s mined: 5 USDC sold for %s wei (minimum %s), gas %v, no allowance left", hash, gotETH, sw.MinOut, gas)
}
