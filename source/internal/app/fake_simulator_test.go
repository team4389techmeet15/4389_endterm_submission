package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/store"
)

// fakeSimulator is the simulator of a payment review in internal/app tests, set through
// API.simOverride. It passes every simulation at the pinned head with a fixed fee quote,
// or fails with err, and counts every simulation it ran, a grant redemption included, and
// keeps the payments of each. With moves, a single ETH transfer reports that the sender's
// 100 ETH went down by the amount and the recipient's 0 went up by it. With nextBlock, it
// answers at the block after the pinned head. after, when set, runs after each simulation.
type fakeSimulator struct {
	mu        sync.Mutex
	runs      int
	paid      []chain.Payment
	err       error
	moves     bool
	nextBlock bool
	after     func()
}

func (f *fakeSimulator) result(head read.Head, payment *chain.Payment, batch []chain.Payment) (sim.Result, error) {
	f.mu.Lock()
	after := f.after
	defer func() {
		f.mu.Unlock()
		if after != nil {
			after()
		}
	}()
	f.runs++
	if payment != nil {
		f.paid = append(f.paid, *payment)
	}
	f.paid = append(f.paid, batch...)
	if f.err != nil {
		return sim.Result{}, f.err
	}
	if f.nextBlock {
		head.Number++
	}
	res := sim.Result{Mode: sim.ModeAnvilFork, BlockNumber: head.Number, BlockHash: head.Hash, Fees: sim.FeeQuote{
		GasLimit: 21_000, MaxFee: big.NewInt(2_000_000_000), PriorityFee: big.NewInt(1_000_000_000),
		MaxTotalFeeWei: big.NewInt(21_000 * 2_000_000_000),
	}}
	if f.moves && payment != nil && payment.IsNative() {
		start, amount := new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil), payment.Amount.BigInt()
		res.Effects = sim.Effects{
			SenderBefore:    sim.AccountState{Address: payment.From, ETH: start},
			SenderAfter:     sim.AccountState{Address: payment.From, ETH: new(big.Int).Sub(start, amount)},
			RecipientBefore: &sim.AccountState{Address: payment.To, ETH: new(big.Int)},
			RecipientAfter:  &sim.AccountState{Address: payment.To, ETH: amount},
		}
	}
	return res, nil
}

func (f *fakeSimulator) Simulate(_ context.Context, req sim.Request) (sim.Result, error) {
	return f.result(req.Prepared.Head, &req.Payment, nil)
}

func (f *fakeSimulator) SimulateBatch(_ context.Context, req sim.BatchRequest) (sim.Result, error) {
	return f.result(req.Prepared.Head, nil, req.Payments)
}

func (f *fakeSimulator) SimulateRedemption(context.Context, sim.RedemptionRequest) (sim.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs++
	return sim.Result{}, errors.New("fake simulator: no redemption")
}

func (f *fakeSimulator) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs
}

// payments are the payments of every simulation so far, in order.
func (f *fakeSimulator) payments() []chain.Payment {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.paid)
}

// paymentNode is a loopback RPC node for payment reviews of plain ETH transfers on Anvil:
// every account is an EOA with 100 ETH, the head is fresh for the harness clock, and nonce
// is the latest nonce of every sender. forward, when set, is a loopback node that answers
// eth_call. Any other method gets an RPC error, so a background tracker reads nothing. It
// never reaches a public host.
type paymentNode struct {
	srv     *httptest.Server
	nonce   atomic.Uint64
	forward string
	// feed, when set, is the ETH/USD feed at its pinned address.
	feed atomic.Pointer[testFeed]
}

func newPaymentNode(t *testing.T, h *testHarness) *paymentNode {
	t.Helper()
	n := &paymentNode{}
	head := makeFreshTestHeaderJSON(t, 9_000, uint64(h.clock().Unix())-5)
	n.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		var req struct {
			ID     json.RawMessage
			Method string
			Params []json.RawMessage
		}
		if err := json.Unmarshal(body, &req); err != nil {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		feed := n.feed.Load()
		var out any
		switch req.Method {
		case "eth_chainId":
			out = core.Anvil.Hex()
		case "eth_getBlockByNumber", "eth_getBlockByHash":
			out = head
		case "eth_getCode":
			out = "0x"
			var target string
			if feed != nil && len(req.Params) > 0 && json.Unmarshal(req.Params[0], &target) == nil && strings.EqualFold(target, feed.addr.LowerHex()) {
				out = "0x6000"
			}
		case "eth_getTransactionCount":
			out = fmt.Sprintf("0x%x", n.nonce.Load())
		case "eth_getBalance":
			out = "0x56bc75e2d63100000" // 100 ETH
		case "eth_call":
			var call struct{ To, Data string }
			if feed != nil && len(req.Params) > 0 && json.Unmarshal(req.Params[0], &call) == nil && strings.EqualFold(call.To, feed.addr.LowerHex()) {
				if res, ok := feed.answer(call.Data); ok {
					_ = json.NewEncoder(rw).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
					return
				}
			}
			if !strings.HasPrefix(n.forward, "http://127.0.0.1:") {
				_ = json.NewEncoder(rw).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "no eth_call here"}})
				return
			}
			resp, err := http.Post(n.forward, "application/json", strings.NewReader(string(body)))
			if err != nil {
				rw.WriteHeader(http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			_, _ = io.Copy(rw, resp.Body)
			return
		default:
			_ = json.NewEncoder(rw).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
			return
		}
		_ = json.NewEncoder(rw).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": out})
	}))
	t.Cleanup(n.srv.Close)
	return n
}

// fakePaymentChain answers in process the reads of a payment's preflight and of a swap
// quote: every account is an EOA with eth wei and tokens base units of each listed token,
// and a V2 quote gives back a thousandth of the amount in. newTestHarness makes it the chain
// of the simulate and draft tools, with sim as the simulator, so a test about the rules of a
// call needs no node. It never opens a connection.
type fakePaymentChain struct {
	mu     sync.Mutex
	sim    *fakeSimulator
	nonce  uint64
	eth    *big.Int
	tokens *big.Int
	head   json.RawMessage
	// feed, when set, is the ETH/USD feed at its pinned address; without it the address
	// holds no code.
	feed *testFeed
}

// fakeHeadTime is the timestamp of the fake chain's head block.
const fakeHeadTime = 1_760_000_000

func newFakePaymentChain(t *testing.T) *fakePaymentChain {
	t.Helper()
	return &fakePaymentChain{sim: &fakeSimulator{}, eth: new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil),
		tokens: new(big.Int).Exp(big.NewInt(10), big.NewInt(24), nil), head: makeFreshTestHeaderJSON(t, 9_000, fakeHeadTime)}
}

func (f *fakePaymentChain) setFeed(feed *testFeed) {
	f.mu.Lock()
	f.feed = feed
	f.mu.Unlock()
}

// open is API.paymentChain over this fake.
func (f *fakePaymentChain) open(_ context.Context, profile store.RPCProfile) (*execution.Coordinator, func(), error) {
	reg, err := registry.Load(profile.ChainID)
	if err != nil {
		return nil, nil, err
	}
	reader, err := read.NewReader(&fakeChainCaller{f: f, chainID: profile.ChainID, reg: reg}, profile.ChainID, read.ProfileOptions{})
	if err != nil {
		return nil, nil, err
	}
	return &execution.Coordinator{Reader: reader, Registry: reg, Simulator: f.sim}, func() {}, nil
}

func (f *fakePaymentChain) setETH(wei *big.Int) {
	f.mu.Lock()
	f.eth = wei
	f.mu.Unlock()
}

type fakeChainCaller struct {
	f       *fakePaymentChain
	chainID core.ChainID
	reg     registry.Registry
}

func (c *fakeChainCaller) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	f := c.f
	f.mu.Lock()
	defer f.mu.Unlock()
	word := func(v *big.Int) string { return fmt.Sprintf("%064x", v) }
	switch method {
	case "eth_chainId":
		return json.Marshal(c.chainID.Hex())
	case "eth_getBlockByNumber", "eth_getBlockByHash":
		return f.head, nil
	case "eth_getCode":
		if a, err := core.ParseAddress(fmt.Sprint(args[0])); err == nil && (c.reg.IsTokenContract(a) || f.feed != nil && a == f.feed.addr) {
			return json.RawMessage(`"0x6000"`), nil
		}
		return json.RawMessage(`"0x"`), nil
	case "eth_getTransactionCount":
		return json.Marshal(fmt.Sprintf("0x%x", f.nonce))
	case "eth_getBalance":
		return json.Marshal("0x" + f.eth.Text(16))
	case "eth_call":
		call, _ := args[0].(map[string]any)
		to, err := core.ParseAddress(fmt.Sprint(call["to"]))
		data := fmt.Sprint(call["data"])
		if err != nil || len(data) < 10 {
			return nil, errors.New("fake chain: bad eth_call")
		}
		if f.feed != nil && to == f.feed.addr {
			if res, ok := f.feed.answer(data); ok {
				return json.Marshal(res)
			}
			return nil, errors.New("fake chain: unexpected feed call")
		}
		switch data[:10] {
		case "0x313ce567":
			if tok, ok := c.reg.ByAddress(to); ok {
				return json.Marshal("0x" + word(big.NewInt(int64(tok.Decimals))))
			}
		case "0x70a08231":
			return json.Marshal("0x" + word(f.tokens))
		case "0xd06ca61f":
			in, ok := new(big.Int).SetString(data[10:74], 16)
			if ok {
				out := new(big.Int).Add(new(big.Int).Quo(in, big.NewInt(1000)), big.NewInt(1))
				return json.Marshal("0x" + word(big.NewInt(32)) + word(big.NewInt(2)) + word(in) + word(out))
			}
		case "0x1f00ca74": // getAmountsIn: the inverse of getAmountsOut above
			out, ok := new(big.Int).SetString(data[10:74], 16)
			if ok && out.Cmp(big.NewInt(1)) > 0 {
				in := new(big.Int).Mul(new(big.Int).Sub(out, big.NewInt(1)), big.NewInt(1000))
				return json.Marshal("0x" + word(big.NewInt(32)) + word(big.NewInt(2)) + word(in) + word(out))
			}
		}
		return nil, errors.New("fake chain: unexpected eth_call")
	}
	return nil, errors.New("fake chain: unexpected method " + method)
}
