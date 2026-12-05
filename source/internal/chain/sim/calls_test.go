package sim

import (
	"bytes"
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
	"accesslayer/internal/chain/relay"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// sentTx is one type-2 transaction that reached the fake node.
type sentTx struct {
	from, to, value string
	data            []byte
}

// txEffect is what the fake node does when it mines one transaction.
type txEffect func(st *fakeAnvilState, logs *[]types.Log, tx sentTx)

// callsFake puts what a call sequence needs in front of fakeAnvil: call traces, allowance
// and view reads, a gas estimate that can revert, and one scripted effect per transaction.
// Every other request goes to fakeAnvil unchanged.
type callsFake struct {
	*fakeAnvil
	mu         sync.Mutex
	seen       []string // every method requested, in order
	sent       []sentTx
	lastIsCall bool // the last eth_sendTransaction was a call and not the impersonation probe
	mined      int
	estimates  int
	effects    []txEffect
	revertAt   int                       // the gas estimate with this index reverts; -1 for none
	revertData string                    // hex revert data of that estimate
	noTrace    bool                      // the node has no debug_traceTransaction
	traces     map[int]string            // transaction index -> raw trace that replaces the default
	children   map[int]string            // transaction index -> JSON array of frames under the root
	allowances map[[3]core.Address]int64 // token, owner, spender
	allowance  string                    // when set, the raw answer to every allowance read
	views      map[core.Address]string   // target -> hex result, or "revert"
	viewFrom   core.Address              // the only accepted sender of a view call
	clock      []string                  // every timestamp given to evm_setNextBlockTimestamp
	noClock    bool                      // the node has no evm_setNextBlockTimestamp
}

func (f *callsFake) serveHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		ID     uint64            `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	_ = json.Unmarshal(body, &req)
	var obj struct{ From, To, Value, Data, Type string }
	var text string // the first parameter when it is a string: a hash or a quantity
	if len(req.Params) > 0 {
		_ = json.Unmarshal(req.Params[0], &obj)
		_ = json.Unmarshal(req.Params[0], &text)
	}
	reply := func(field, value string) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,%q:%s}`, req.ID, field, value)
	}
	answer, field := f.intercept(req.Method, obj.From, obj.To, obj.Value, obj.Data, obj.Type, text)
	if field != "" {
		reply(field, answer)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	f.fakeAnvil.serveHTTP(w, r)
}

// intercept answers the requests that fakeAnvil cannot. An empty field passes the request on.
func (f *callsFake) intercept(method, from, to, value, dataHex, txType, text string) (answer, field string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, method)
	data, _ := parseHexBytes(dataHex)
	target, _ := core.ParseAddress(to)
	switch method {
	case "eth_estimateGas":
		f.estimates++
		if f.estimates-1 == f.revertAt {
			return fmt.Sprintf(`{"code":3,"message":"execution reverted: secret reason","data":%q}`, f.revertData), "error"
		}
	case "eth_sendTransaction":
		f.lastIsCall = txType == "0x2"
		if f.lastIsCall {
			f.sent = append(f.sent, sentTx{from: from, to: to, value: value, data: data})
		}
	case "evm_setNextBlockTimestamp":
		if !f.noClock {
			f.clock = append(f.clock, text)
			return "null", "result"
		}
	case "debug_traceTransaction":
		n := int(common.HexToHash(text).Big().Int64()) - 0x1001 // fakeAnvil numbers its hashes from 0x1001
		if f.noTrace || n < 0 || n >= len(f.sent) {
			return "", ""
		}
		if raw, ok := f.traces[n]; ok {
			return raw, "result"
		}
		children := f.children[n]
		if children == "" {
			children = "[]"
		}
		tx := f.sent[n]
		return fmt.Sprintf(`{"type":"CALL","from":%q,"to":%q,"value":%q,"gas":"0x6270","gasUsed":"0x5208","input":"0x","calls":%s}`,
			tx.from, tx.to, tx.value, children), "result"
	case "eth_call":
		if len(data) == 68 && bytes.Equal(data[:4], []byte{0xdd, 0x62, 0xed, 0x3e}) {
			if f.allowance != "" {
				return fmt.Sprintf("%q", f.allowance), "result"
			}
			var owner, spender core.Address
			copy(owner[:], data[16:36])
			copy(spender[:], data[48:68])
			return fmt.Sprintf(`"0x%064x"`, f.allowances[[3]core.Address{target, owner, spender}]), "result"
		}
		if view, ok := f.views[target]; ok {
			if from != f.viewFrom.LowerHex() {
				return `{"code":-32000,"message":"view was not called from the sender"}`, "error"
			}
			if view == "revert" {
				return `{"code":3,"message":"execution reverted","data":"0x"}`, "error"
			}
			return fmt.Sprintf("%q", view), "result"
		}
	}
	return "", ""
}

// applyEffect runs as fakeAnvil.mutateAfter, once for each mined transaction. The probe of
// a stuck impersonation is mined too, and it has no effect.
func (f *callsFake) applyEffect(st *fakeAnvilState, logs *[]types.Log) {
	f.mu.Lock()
	if !f.lastIsCall {
		f.mu.Unlock()
		return
	}
	n := f.mined
	f.mined++
	var effect txEffect
	if n < len(f.effects) {
		effect = f.effects[n]
	}
	tx := f.sent[n]
	f.mu.Unlock()
	if effect != nil {
		effect(st, logs, tx)
	}
}

func (f *callsFake) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *callsFake) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, m := range f.seen {
		if m == method {
			n++
		}
	}
	return n
}

// callsSource is the source chain of a fixture. It can stop answering in the middle of a run.
type callsSource struct {
	*fakeSourceCaller
	down atomic.Bool
}

func (s *callsSource) Call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	if s.down.Load() {
		return nil, errors.New("source is down")
	}
	return s.fakeSourceCaller.Call(ctx, method, args...)
}

type callsFixture struct {
	*callsFake
	sim    *AnvilSimulator
	source *callsSource
	head   read.Head

	sender, weth, token, recipient, spender core.Address
}

const (
	callsSenderNonce = 7
	callsSenderETH   = 1_000_000_000
	// With a base fee of 1 and a priority fee of 1, fakeAnvil charges 21000 gas at 2 wei.
	callsGasPerCall    = 42_000
	callsMaxFeePerCall = 75_600 // gas limit 25200 at a max fee of 3 wei
)

func newCallsFixture(t *testing.T) *callsFixture {
	t.Helper()
	_, head, hdrJSON := makeVerifiedHeader(42, 1_770_000_000, big.NewInt(1))
	fx := &callsFixture{
		callsFake: &callsFake{
			fakeAnvil:  newFakeAnvil(core.Anvil, head, hdrJSON, false),
			revertAt:   -1,
			traces:     map[int]string{},
			children:   map[int]string{},
			allowances: map[[3]core.Address]int64{},
			views:      map[core.Address]string{},
		},
		source:    &callsSource{fakeSourceCaller: &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}},
		head:      head,
		sender:    core.Address{0x51},
		weth:      core.Address{0xee},
		token:     core.Address{0x70},
		recipient: core.Address{0x4e},
		spender:   core.Address{0x59},
	}
	fx.viewFrom = fx.sender
	fx.setETH(fx.sender, big.NewInt(callsSenderETH))
	fx.setNonce(fx.sender, callsSenderNonce)
	fx.setCode(fx.weth, []byte{0x60})
	fx.setCode(fx.token, []byte{0x60})
	fx.setToken(fx.token, fx.sender, big.NewInt(100))
	fx.mutateAfter = fx.applyEffect

	srv := httptest.NewServer(http.HandlerFunc(fx.serveHTTP))
	t.Cleanup(srv.Close)
	sim, err := NewAnvilSimulator(AnvilConfig{
		ChainID:       core.Anvil,
		AnvilEndpoint: newLoopbackSimEndpoint(t, srv),
		Source:        fx.source,
	})
	if err != nil {
		t.Fatal(err)
	}
	fx.sim = sim
	return fx
}

func (fx *callsFixture) call(to core.Address, value uint64, data []byte) chain.Payload {
	return chain.Payload{ChainID: core.Anvil, From: fx.sender, To: to, Value: core.UnitsFromUint64(value), Data: data}
}

func (fx *callsFixture) request(calls ...chain.Payload) CallsRequest {
	return CallsRequest{
		Calls:  calls,
		Head:   fx.head,
		Nonce:  callsSenderNonce,
		Tokens: []core.Address{fx.weth, fx.token},
		Watch:  []core.Address{fx.recipient},
	}
}

// requireCleanExit checks what every exit path owes: the snapshot is reverted, so the node
// is back at the pinned block with the sender untouched, and nothing is impersonated.
func (fx *callsFixture) requireCleanExit(t *testing.T) {
	t.Helper()
	fx.fakeAnvil.mu.Lock()
	defer fx.fakeAnvil.mu.Unlock()
	st := fx.state
	if fx.snapshotCalls != 1 || fx.revertCalls != 1 {
		t.Errorf("evm_snapshot/evm_revert calls = %d/%d, want 1/1", fx.snapshotCalls, fx.revertCalls)
	}
	if st.blockNum != fx.head.Number || st.nonces[fx.sender] != callsSenderNonce || st.eth[fx.sender].Int64() != callsSenderETH {
		t.Errorf("node state after the run: block %d, nonce %d, balance %v", st.blockNum, st.nonces[fx.sender], st.eth[fx.sender])
	}
	if len(fx.impersonated) != 0 {
		t.Errorf("node still impersonates %v", fx.impersonated)
	}
}

func credit(m map[core.Address]*big.Int, account core.Address, delta int64) {
	if m[account] == nil {
		m[account] = new(big.Int)
	}
	m[account].Add(m[account], big.NewInt(delta))
}

func moveETH(st *fakeAnvilState, from, to core.Address, wei int64) {
	credit(st.eth, from, -wei)
	credit(st.eth, to, wei)
}

func creditToken(st *fakeAnvilState, token, account core.Address, delta int64) {
	if st.tokens[token] == nil {
		st.tokens[token] = make(map[core.Address]*big.Int)
	}
	credit(st.tokens[token], account, delta)
}

func transferData(to core.Address, amount *big.Int) []byte {
	data := make([]byte, 68)
	copy(data, []byte{0xa9, 0x05, 0x9c, 0xbb})
	copy(data[16:36], to[:])
	amount.FillBytes(data[36:])
	return data
}

// transferEffect executes the ERC-20 transfer that the transaction's calldata encodes.
func transferEffect(token core.Address) txEffect {
	return func(st *fakeAnvilState, logs *[]types.Log, tx sentTx) {
		from, _ := core.ParseAddress(tx.from)
		var to core.Address
		copy(to[:], tx.data[16:36])
		amount := new(big.Int).SetBytes(tx.data[36:68])
		creditToken(st, token, from, -amount.Int64())
		creditToken(st, token, to, amount.Int64())
		*logs = append(*logs, makeTransferLog(token, from, to, amount))
	}
}

// depositEffect wraps the transaction's value like WETH9: the balance moves, the wrapped
// balance grows, and the only log is Deposit(dst indexed, wad).
func depositEffect(weth core.Address) txEffect {
	return func(st *fakeAnvilState, logs *[]types.Log, tx sentTx) {
		from, _ := core.ParseAddress(tx.from)
		wad, _ := parseHexQuantity(tx.value, 256)
		moveETH(st, from, weth, wad.Int64())
		creditToken(st, weth, from, wad.Int64())
		*logs = append(*logs, types.Log{
			Address: common.Address(weth),
			Topics: []common.Hash{
				common.HexToHash("0xe1fffcc4923d04b559f4d29a8bfc6cda04eb5b0d3c460751c2402c5c5cc9109c"),
				common.BytesToHash(from[:]),
			},
			Data: common.LeftPadBytes(wad.Bytes(), 32),
		})
	}
}

func wantBig(t *testing.T, what string, got *big.Int, want int64) {
	t.Helper()
	if got == nil || got.Cmp(big.NewInt(want)) != 0 {
		t.Errorf("%s = %v, want %d", what, got, want)
	}
}

func TestSimulateCallsReportsEveryEffectOfTwoCalls(t *testing.T) {
	fx := newCallsFixture(t)
	fx.effects = []txEffect{depositEffect(fx.weth), transferEffect(fx.token)}

	res, err := fx.sim.SimulateCalls(context.Background(), fx.request(
		fx.call(fx.weth, 1000, []byte{0xd0, 0xe3, 0x0d, 0xb0}),
		fx.call(fx.token, 0, transferData(fx.recipient, big.NewInt(7))),
	))
	if err != nil {
		t.Fatalf("SimulateCalls: %v", err)
	}
	if res.Mode != ModeAnvilFork || res.BlockNumber != fx.head.Number || res.BlockHash != fx.head.Hash {
		t.Errorf("result names %s at block %d %s", res.Mode, res.BlockNumber, res.BlockHash)
	}
	if !slices.Equal(res.Batches, []int{2}) || len(res.Outcomes) != 2 || len(res.Fees) != 2 {
		t.Fatalf("batches %v, %d outcomes, %d fee quotes", res.Batches, len(res.Outcomes), len(res.Fees))
	}
	for i, fee := range res.Fees {
		wantBig(t, fmt.Sprintf("call %d max total fee", i), fee.MaxTotalFeeWei, callsMaxFeePerCall)
		if res.Outcomes[i].GasUsed != 21_000 || fee.GasUsed != 21_000 || len(res.Outcomes[i].Logs) != 1 {
			t.Errorf("call %d: gas used %d, %d logs", i, res.Outcomes[i].GasUsed, len(res.Outcomes[i].Logs))
		}
		wantBig(t, fmt.Sprintf("call %d effective gas price", i), res.Outcomes[i].EffectiveGasPrice, 2)
	}
	wantBig(t, "gas paid", res.GasPaidWei, 2*callsGasPerCall)

	// The sender paid 1000 wei of value and 84000 wei of gas. Only the value shows.
	wantBig(t, "sender native delta", res.NativeDelta[fx.sender], -1000)
	wantBig(t, "recipient native delta", res.NativeDelta[fx.recipient], 0)
	wantBig(t, "sender WETH delta", res.TokenDelta[fx.sender][fx.weth], 1000)
	wantBig(t, "sender token delta", res.TokenDelta[fx.sender][fx.token], -7)
	wantBig(t, "recipient token delta", res.TokenDelta[fx.recipient][fx.token], 7)
	if len(res.NativeDelta) != 2 || len(res.TokenDelta) != 2 {
		t.Errorf("deltas cover %d and %d accounts, want the sender and one watched account", len(res.NativeDelta), len(res.TokenDelta))
	}

	if len(res.ValueMoves) != 1 || res.ValueMoves[0].From != fx.sender || res.ValueMoves[0].To != fx.weth || res.ValueMoves[0].Reverted {
		t.Fatalf("value moves = %+v, want one from the sender into WETH", res.ValueMoves)
	}
	wantBig(t, "value moved into WETH", res.ValueMoves[0].Wei, 1000)
	if len(res.TokenMoves) != 1 || res.TokenMoves[0].Token != fx.token || res.TokenMoves[0].From != fx.sender || res.TokenMoves[0].To != fx.recipient {
		t.Fatalf("token moves = %+v, want one transfer to the recipient", res.TokenMoves)
	}
	wantBig(t, "token move amount", res.TokenMoves[0].Amount, 7)
	// A WETH9 Deposit names the sender in a topic and is not an ERC-20 Transfer.
	if len(res.Approvals) != 0 || res.OtherSenderEvents != 1 {
		t.Errorf("%d approvals and %d other sender events, want 0 and 1", len(res.Approvals), res.OtherSenderEvents)
	}
	if res.SenderNonceDelta != 2 || res.SenderCodeChanged {
		t.Errorf("sender nonce delta %d, code changed %v", res.SenderNonceDelta, res.SenderCodeChanged)
	}

	if !fx.sawEmptyAccessList || fx.count("debug_traceTransaction") != 2 {
		t.Errorf("empty access list on estimate: %v, traces: %d", fx.sawEmptyAccessList, fx.count("debug_traceTransaction"))
	}
	// One impersonation covers the batch, and it ends with the leak probe.
	if fx.count("anvil_impersonateAccount") != 1 || fx.count("anvil_stopImpersonatingAccount") != 1 {
		t.Errorf("impersonate/stop calls = %d/%d, want 1/1", fx.count("anvil_impersonateAccount"), fx.count("anvil_stopImpersonatingAccount"))
	}
	fx.requireCleanExit(t)
}

func TestSimulateCallsDoesNotImpersonateAnUnlockedDevAccount(t *testing.T) {
	fx := newCallsFixture(t)
	fx.unlockedDevAccounts = []core.Address{fx.sender}
	fx.impersonated[fx.sender] = true // fakeAnvil signs for an account only when this is set

	res, err := fx.sim.SimulateCalls(context.Background(), fx.request(fx.call(fx.weth, 0, []byte{0x01})))
	if err != nil || len(res.Outcomes) != 1 {
		t.Fatalf("SimulateCalls: %d outcomes, %v", len(res.Outcomes), err)
	}
	// Stopping and probing would mine a transaction from an account the node signs for anyway.
	if fx.count("anvil_impersonateAccount") != 0 || fx.count("anvil_stopImpersonatingAccount") != 0 || len(fx.sent) != 1 {
		t.Errorf("impersonate/stop calls = %d/%d with %d transactions, want 0/0 and 1",
			fx.count("anvil_impersonateAccount"), fx.count("anvil_stopImpersonatingAccount"), len(fx.sent))
	}
}

func TestSimulateCallsRevertNamesTheCallAndCleansUp(t *testing.T) {
	t.Run("estimate of the second call reverts", func(t *testing.T) {
		fx := newCallsFixture(t)
		fx.effects = []txEffect{depositEffect(fx.weth)}
		fx.revertAt = 1
		fx.revertData = "0x08c379a0" + strings.Repeat("ab", 2*maxRevertData)

		res, err := fx.sim.SimulateCalls(context.Background(), fx.request(
			fx.call(fx.weth, 1000, []byte{0xd0, 0xe3, 0x0d, 0xb0}),
			fx.call(fx.token, 0, transferData(fx.recipient, big.NewInt(7))),
		))
		var revert *CallRevertError
		if !errors.Is(err, ErrReverted) || !errors.As(err, &revert) {
			t.Fatalf("got %v, want a CallRevertError that matches ErrReverted", err)
		}
		if revert.Index != 1 || len(revert.Data) != maxRevertData || !bytes.HasPrefix(revert.Data, []byte{0x08, 0xc3, 0x79, 0xa0}) {
			t.Errorf("revert index %d with %d data bytes, want index 1 and %d bytes", revert.Index, len(revert.Data), maxRevertData)
		}
		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "abab") {
			t.Errorf("error text carries revert content: %q", err)
		}
		if len(res.Outcomes) != 0 || len(fx.sent) != 1 {
			t.Errorf("result has %d outcomes and the node saw %d transactions, want 0 and 1", len(res.Outcomes), len(fx.sent))
		}
		fx.requireCleanExit(t)
	})

	t.Run("mined call fails", func(t *testing.T) {
		fx := newCallsFixture(t)
		failed := uint64(0)
		fx.receiptStatusOverride = &failed

		_, err := fx.sim.SimulateCalls(context.Background(), fx.request(fx.call(fx.weth, 0, []byte{0x01})))
		var revert *CallRevertError
		if !errors.As(err, &revert) || revert.Index != 0 || len(revert.Data) != 0 {
			t.Fatalf("got %v (%+v), want a CallRevertError for call 0 without data", err, revert)
		}
		fx.requireCleanExit(t)
	})
}

func TestSimulateCallsFailsClosedWhenTheTraceIsMissingOrWrong(t *testing.T) {
	other := core.Address{0x0b}
	root := func(from, to core.Address, value string) string {
		return fmt.Sprintf(`{"type":"CALL","from":%q,"to":%q,"value":%q}`, from.LowerHex(), to.LowerHex(), value)
	}
	for name, tc := range map[string]struct {
		value      uint64
		breakTrace func(fx *callsFixture)
	}{
		// These calls carry no value, so the balances cannot expose a bad trace. Only the
		// checks on the trace itself stand between it and an empty list of value moves.
		"node has no debug_traceTransaction": {0, func(fx *callsFixture) { fx.noTrace = true }},
		"trace is an empty object":           {0, func(fx *callsFixture) { fx.traces[0] = `{}` }},
		"trace is null":                      {0, func(fx *callsFixture) { fx.traces[0] = `null` }},
		"trace is of another transaction":    {0, func(fx *callsFixture) { fx.traces[0] = root(fx.sender, other, "0x0") }},
		"trace has a frame without a type":   {0, func(fx *callsFixture) { fx.children[0] = `[{"from":"0x01"}]` }},
		"trace says the call failed": {0, func(fx *callsFixture) {
			fx.traces[0] = strings.Replace(root(fx.sender, fx.weth, "0x0"), "}", `,"error":"execution reverted"}`, 1)
		}},
		"trace hides the value": {1000, func(fx *callsFixture) { fx.traces[0] = root(fx.sender, fx.weth, "0x0") }},
		// The node moved 5 wei more out of the sender than any frame shows.
		"trace does not explain a balance change": {1000, func(fx *callsFixture) {
			deposit := depositEffect(fx.weth)
			fx.effects[0] = func(st *fakeAnvilState, logs *[]types.Log, tx sentTx) {
				deposit(st, logs, tx)
				moveETH(st, fx.sender, other, 5)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newCallsFixture(t)
			fx.effects = []txEffect{depositEffect(fx.weth)}
			tc.breakTrace(fx)

			res, err := fx.sim.SimulateCalls(context.Background(), fx.request(fx.call(fx.weth, tc.value, []byte{0xd0, 0xe3, 0x0d, 0xb0})))
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("got %v, want ErrUnavailable", err)
			}
			if len(res.Outcomes) != 0 || res.ValueMoves != nil {
				t.Errorf("a failed run returned outcomes: %+v", res)
			}
			fx.requireCleanExit(t)
		})
	}
}

func TestSimulateCallsRefusesCalldataToTargetWithoutCode(t *testing.T) {
	delegated := core.Address{0xd7}

	t.Run("plain account", func(t *testing.T) {
		fx := newCallsFixture(t)
		_, err := fx.sim.SimulateCalls(context.Background(), fx.request(fx.call(fx.recipient, 0, []byte{0x01, 0x02, 0x03, 0x04})))
		if !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("got %v, want ErrInvalidRequest", err)
		}
		if len(fx.sent) != 0 || fx.count("eth_estimateGas") != 0 {
			t.Errorf("the refused call was still estimated or sent")
		}
		fx.requireCleanExit(t)
	})

	t.Run("EIP-7702 account whose delegate has no code", func(t *testing.T) {
		fx := newCallsFixture(t)
		fx.setCode(delegated, eip7702Designator(fx.recipient))
		_, err := fx.sim.SimulateCalls(context.Background(), fx.request(fx.call(delegated, 0, []byte{0x01})))
		if !errors.Is(err, ErrInvalidRequest) || len(fx.sent) != 0 {
			t.Fatalf("got %v with %d transactions sent, want ErrInvalidRequest and none", err, len(fx.sent))
		}
	})

	t.Run("EIP-7702 account whose delegate has code", func(t *testing.T) {
		fx := newCallsFixture(t)
		fx.setCode(delegated, eip7702Designator(fx.weth))
		if _, err := fx.sim.SimulateCalls(context.Background(), fx.request(fx.call(delegated, 0, []byte{0x01}))); err != nil {
			t.Fatalf("SimulateCalls: %v", err)
		}
	})

	// A plain value transfer has no calldata, so it does not need code at the target.
	t.Run("value transfer without calldata", func(t *testing.T) {
		fx := newCallsFixture(t)
		fx.effects = []txEffect{func(st *fakeAnvilState, _ *[]types.Log, _ sentTx) { moveETH(st, fx.sender, fx.recipient, 9) }}
		res, err := fx.sim.SimulateCalls(context.Background(), fx.request(fx.call(fx.recipient, 9, nil)))
		if err != nil {
			t.Fatalf("SimulateCalls: %v", err)
		}
		wantBig(t, "recipient native delta", res.NativeDelta[fx.recipient], 9)
		wantBig(t, "sender native delta", res.NativeDelta[fx.sender], -9)
	})
}

func TestSimulateCallsReadsAllowancesAndViewsBeforeAndAfter(t *testing.T) {
	fx := newCallsFixture(t)
	health, position := core.Address{0xaa}, core.Address{0xbb}
	approval := [3]core.Address{fx.weth, fx.sender, fx.spender}
	fx.views[health] = "0x01"
	fx.views[position] = "revert"
	fx.effects = []txEffect{func(_ *fakeAnvilState, logs *[]types.Log, _ sentTx) {
		fx.set(func() {
			fx.allowances[approval] = 5
			fx.views[health] = "0x02"
			fx.views[position] = "0x"
		})
		*logs = append(*logs, makeApprovalLog(fx.weth, fx.sender, fx.spender, big.NewInt(5)))
	}}

	req := fx.request(fx.call(fx.weth, 0, []byte{0x09, 0x5e, 0xa7, 0xb3}))
	req.Allowances = []AllowanceQuery{{Token: fx.weth, Spender: fx.spender}, {Token: fx.token, Spender: fx.spender}}
	req.Views = []ViewCall{{To: health, Data: []byte{0x01}}, {To: position, Data: []byte{0x02}}}
	res, err := fx.sim.SimulateCalls(context.Background(), req)
	if err != nil {
		t.Fatalf("SimulateCalls: %v", err)
	}

	if len(res.AllowancesBefore) != 2 || len(res.AllowancesAfter) != 2 {
		t.Fatalf("allowances before %v, after %v", res.AllowancesBefore, res.AllowancesAfter)
	}
	wantBig(t, "WETH allowance before", res.AllowancesBefore[0], 0)
	wantBig(t, "WETH allowance after", res.AllowancesAfter[0], 5)
	wantBig(t, "token allowance before", res.AllowancesBefore[1], 0)
	wantBig(t, "token allowance after", res.AllowancesAfter[1], 0)
	if len(res.Approvals) != 1 || res.Approvals[0].Token != fx.weth || res.Approvals[0].Owner != fx.sender || res.Approvals[0].Spender != fx.spender {
		t.Fatalf("approvals = %+v, want one for the spender on WETH", res.Approvals)
	}
	wantBig(t, "approval amount", res.Approvals[0].Amount, 5)
	if res.OtherSenderEvents != 0 || len(res.TokenMoves) != 0 {
		t.Errorf("an Approval log was also counted elsewhere: %d other, %d moves", res.OtherSenderEvents, len(res.TokenMoves))
	}

	if !bytes.Equal(res.ViewsBefore[0], []byte{0x01}) || !bytes.Equal(res.ViewsAfter[0], []byte{0x02}) {
		t.Errorf("first view before %x, after %x", res.ViewsBefore[0], res.ViewsAfter[0])
	}
	// A reverted view is nil. A view that returns nothing is empty and not nil.
	if res.ViewsBefore[1] != nil || res.ViewsAfter[1] == nil || len(res.ViewsAfter[1]) != 0 {
		t.Errorf("second view before %#v, after %#v", res.ViewsBefore[1], res.ViewsAfter[1])
	}
}

func TestSimulateCallsCountsOtherEventsThatNameTheSender(t *testing.T) {
	fx := newCallsFixture(t)
	nft := core.Address{0x72}
	erc721Transfer := func(from, to core.Address) types.Log {
		return types.Log{
			Address: common.Address(nft),
			Topics: []common.Hash{
				common.Hash(registry.TopicTransfer),
				common.BytesToHash(from[:]),
				common.BytesToHash(to[:]),
				common.BigToHash(big.NewInt(1234)),
			},
		}
	}
	fx.effects = []txEffect{func(_ *fakeAnvilState, logs *[]types.Log, _ sentTx) {
		*logs = append(*logs,
			erc721Transfer(fx.sender, fx.recipient),  // the sender's NFT leaves
			erc721Transfer(fx.spender, fx.recipient), // somebody else's NFT moves
		)
	}}

	res, err := fx.sim.SimulateCalls(context.Background(), fx.request(fx.call(fx.weth, 0, []byte{0x01})))
	if err != nil {
		t.Fatalf("SimulateCalls: %v", err)
	}
	if res.OtherSenderEvents != 1 || len(res.TokenMoves) != 0 {
		t.Fatalf("%d other sender events and %d token moves, want 1 and 0", res.OtherSenderEvents, len(res.TokenMoves))
	}
	if len(res.Outcomes[0].Logs) != 2 {
		t.Errorf("outcome keeps %d raw logs, want 2", len(res.Outcomes[0].Logs))
	}
}

func TestSimulateCallsNextSizesSecondBatchFromLastDelta(t *testing.T) {
	fx := newCallsFixture(t)
	pool := core.Address{0x90}
	fx.effects = []txEffect{
		// A swap pays the sender 40 tokens. The request cannot know that amount in advance.
		func(st *fakeAnvilState, logs *[]types.Log, _ sentTx) {
			creditToken(st, fx.token, fx.sender, 40)
			*logs = append(*logs, makeTransferLog(fx.token, pool, fx.sender, big.NewInt(40)))
		},
		transferEffect(fx.token),
	}
	fx.views[pool] = "0x2a"

	var seen []CallsProgress
	req := fx.request(fx.call(fx.weth, 0, []byte{0x01}))
	req.Allowances = []AllowanceQuery{{Token: fx.token, Spender: fx.spender}}
	req.Views = []ViewCall{{To: pool}}
	req.Next = func(done CallsProgress) ([]chain.Payload, error) {
		seen = append(seen, done)
		if len(seen) > 1 {
			return nil, nil
		}
		return []chain.Payload{fx.call(fx.token, 0, transferData(fx.recipient, done.LastTokenDelta[fx.token]))}, nil
	}
	res, err := fx.sim.SimulateCalls(context.Background(), req)
	if err != nil {
		t.Fatalf("SimulateCalls: %v", err)
	}

	if len(seen) != 2 || seen[0].Executed != 1 || seen[1].Executed != 2 {
		t.Fatalf("Next saw %+v", seen)
	}
	wantBig(t, "token delta after batch 1", seen[0].TokenDelta[fx.token], 40)
	wantBig(t, "last token delta after batch 1", seen[0].LastTokenDelta[fx.token], 40)
	wantBig(t, "token delta after batch 2", seen[1].TokenDelta[fx.token], 0)
	wantBig(t, "last token delta after batch 2", seen[1].LastTokenDelta[fx.token], -40)
	// Gas was paid in both batches, and no value moved.
	wantBig(t, "native delta after batch 2", seen[1].NativeDelta, 0)
	wantBig(t, "last native delta after batch 2", seen[1].LastNativeDelta, 0)
	if len(seen[1].Allowances) != 1 || seen[1].Allowances[0].Sign() != 0 || !bytes.Equal(seen[1].Views[0], []byte{0x2a}) {
		t.Errorf("progress allowances %v, views %x", seen[1].Allowances, seen[1].Views)
	}

	if !slices.Equal(res.Batches, []int{1, 1}) || len(res.Outcomes) != 2 || res.SenderNonceDelta != 2 {
		t.Fatalf("batches %v, %d outcomes, nonce delta %d", res.Batches, len(res.Outcomes), res.SenderNonceDelta)
	}
	wantBig(t, "sender token delta", res.TokenDelta[fx.sender][fx.token], 0)
	wantBig(t, "recipient token delta", res.TokenDelta[fx.recipient][fx.token], 40)
	wantBig(t, "gas paid", res.GasPaidWei, 2*callsGasPerCall)
	if len(res.TokenMoves) != 2 || res.TokenMoves[1].To != fx.recipient || res.TokenMoves[1].Amount.Int64() != 40 {
		t.Errorf("token moves = %+v, want the swap payout and the sized transfer", res.TokenMoves)
	}
	// Each batch has its own impersonation window, closed before Next runs.
	if fx.count("anvil_impersonateAccount") != 2 || fx.count("anvil_stopImpersonatingAccount") != 2 {
		t.Errorf("impersonate/stop calls = %d/%d, want 2/2", fx.count("anvil_impersonateAccount"), fx.count("anvil_stopImpersonatingAccount"))
	}
	fx.requireCleanExit(t)
}

func TestSimulateCallsNextControlsTheSession(t *testing.T) {
	errAbort := errors.New("plan step failed")

	t.Run("an error from Next is returned as it is after cleanup", func(t *testing.T) {
		fx := newCallsFixture(t)
		fx.effects = []txEffect{depositEffect(fx.weth)}
		req := fx.request(fx.call(fx.weth, 1000, []byte{0xd0, 0xe3, 0x0d, 0xb0}))
		req.Next = func(CallsProgress) ([]chain.Payload, error) {
			// Next runs after the batch, with the node no longer impersonating.
			fx.fakeAnvil.mu.Lock()
			defer fx.fakeAnvil.mu.Unlock()
			if len(fx.impersonated) != 0 {
				t.Errorf("node impersonates %v while Next runs", fx.impersonated)
			}
			return nil, errAbort
		}
		res, err := fx.sim.SimulateCalls(context.Background(), req)
		if err != errAbort {
			t.Fatalf("got %v, want the error from Next unchanged", err)
		}
		if len(res.Outcomes) != 0 || len(fx.sent) != 1 {
			t.Errorf("result has %d outcomes and the node saw %d transactions, want 0 and 1", len(res.Outcomes), len(fx.sent))
		}
		fx.requireCleanExit(t)
	})

	t.Run("a replaced source block overrides an error from Next", func(t *testing.T) {
		fx := newCallsFixture(t)
		req := fx.request(fx.call(fx.weth, 0, []byte{0x01}))
		req.Next = func(CallsProgress) ([]chain.Payload, error) {
			fx.source.mu.Lock()
			fx.source.blockMissing = true
			fx.source.mu.Unlock()
			return nil, errAbort
		}
		if _, err := fx.sim.SimulateCalls(context.Background(), req); !errors.Is(err, ErrBlockReplaced) {
			t.Fatalf("got %v, want ErrBlockReplaced", err)
		}
		fx.requireCleanExit(t)
	})

	t.Run("Next can supply every call", func(t *testing.T) {
		fx := newCallsFixture(t)
		fx.allowances[[3]core.Address{fx.token, fx.sender, fx.spender}] = 3
		req := fx.request()
		req.From = fx.sender
		req.Allowances = []AllowanceQuery{{Token: fx.token, Spender: fx.spender}}
		var first CallsProgress
		req.Next = func(done CallsProgress) ([]chain.Payload, error) {
			if done.Executed > 0 {
				return nil, nil
			}
			first = done
			return []chain.Payload{fx.call(fx.weth, 0, []byte{0x01})}, nil
		}
		res, err := fx.sim.SimulateCalls(context.Background(), req)
		if err != nil {
			t.Fatalf("SimulateCalls: %v", err)
		}
		wantBig(t, "first progress native delta", first.NativeDelta, 0)
		wantBig(t, "first progress last native delta", first.LastNativeDelta, 0)
		wantBig(t, "first progress allowance", first.Allowances[0], 3)
		if !slices.Equal(res.Batches, []int{1}) {
			t.Errorf("batches = %v, want [1]", res.Batches)
		}
	})

	for name, tc := range map[string]struct {
		next func(fx *callsFixture) []chain.Payload
	}{
		"Next returns a call from another sender": {func(fx *callsFixture) []chain.Payload {
			call := fx.call(fx.weth, 0, []byte{0x01})
			call.From = fx.spender
			return []chain.Payload{call}
		}},
		"Next goes past the cap": {func(fx *callsFixture) []chain.Payload {
			return slices.Repeat([]chain.Payload{fx.call(fx.weth, 0, []byte{0x01})}, MaxCalls)
		}},
		"Next supplies no call at all": {func(*callsFixture) []chain.Payload { return nil }},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newCallsFixture(t)
			req := fx.request(fx.call(fx.weth, 0, []byte{0x01}))
			if name == "Next supplies no call at all" {
				req.Calls, req.From = nil, fx.sender
			}
			req.Next = func(CallsProgress) ([]chain.Payload, error) { return tc.next(fx), nil }
			if _, err := fx.sim.SimulateCalls(context.Background(), req); !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("got %v, want ErrInvalidRequest", err)
			}
			fx.requireCleanExit(t)
		})
	}
}

func TestSimulateCallsValidatesBeforeTouchingTheNode(t *testing.T) {
	fx := newCallsFixture(t)
	ok := fx.call(fx.weth, 0, []byte{0x01})
	for name, change := range map[string]func(req *CallsRequest){
		"no calls and no Next": func(req *CallsRequest) { req.Calls = nil },
		"no sender": func(req *CallsRequest) {
			req.Calls, req.Next = nil, func(CallsProgress) ([]chain.Payload, error) { return nil, nil }
		},
		"too many calls": func(req *CallsRequest) { req.Calls = slices.Repeat(req.Calls, MaxCalls+1) },
		"two senders": func(req *CallsRequest) {
			req.Calls = append(req.Calls, chain.Payload{ChainID: core.Anvil, From: fx.spender, To: fx.weth})
		},
		"From disagrees":       func(req *CallsRequest) { req.From = fx.spender },
		"another chain":        func(req *CallsRequest) { req.Calls[0].ChainID = core.Sepolia },
		"no target":            func(req *CallsRequest) { req.Calls[0].To = core.Address{} },
		"no pinned head":       func(req *CallsRequest) { req.Head = read.Head{} },
		"negative fee cap":     func(req *CallsRequest) { req.FeeCapWei = big.NewInt(-1) },
		"zero token":           func(req *CallsRequest) { req.Tokens = append(req.Tokens, core.Address{}) },
		"zero watched account": func(req *CallsRequest) { req.Watch = append(req.Watch, core.Address{}) },
	} {
		t.Run(name, func(t *testing.T) {
			req := fx.request(ok)
			change(&req)
			if _, err := fx.sim.SimulateCalls(context.Background(), req); !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("got %v, want ErrInvalidRequest", err)
			}
		})
	}
	if len(fx.seen) != 0 {
		t.Errorf("invalid requests reached the node: %v", fx.seen)
	}
}

func TestSimulateCallsChecksNonceAndFeeCap(t *testing.T) {
	t.Run("nonce differs from the fork", func(t *testing.T) {
		fx := newCallsFixture(t)
		req := fx.request(fx.call(fx.weth, 0, []byte{0x01}))
		req.Nonce = callsSenderNonce + 1
		if _, err := fx.sim.SimulateCalls(context.Background(), req); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("got %v, want ErrInvalidRequest", err)
		}
		if len(fx.sent) != 0 {
			t.Errorf("a call was sent with the wrong nonce")
		}
		fx.requireCleanExit(t)
	})

	t.Run("fee cap is on the sum over calls", func(t *testing.T) {
		fx := newCallsFixture(t)
		req := fx.request(fx.call(fx.weth, 0, []byte{0x01}), fx.call(fx.weth, 0, []byte{0x01}))
		req.FeeCapWei = big.NewInt(2*callsMaxFeePerCall - 1)
		if _, err := fx.sim.SimulateCalls(context.Background(), req); !errors.Is(err, ErrFeeCapExceeded) {
			t.Fatalf("got %v, want ErrFeeCapExceeded", err)
		}
		if len(fx.sent) != 1 {
			t.Errorf("the node saw %d transactions, want only the first", len(fx.sent))
		}
		fx.requireCleanExit(t)

		fx = newCallsFixture(t)
		req = fx.request(fx.call(fx.weth, 0, []byte{0x01}), fx.call(fx.weth, 0, []byte{0x01}))
		req.FeeCapWei = big.NewInt(2 * callsMaxFeePerCall)
		if _, err := fx.sim.SimulateCalls(context.Background(), req); err != nil {
			t.Fatalf("a cap equal to the sum was refused: %v", err)
		}
	})

	t.Run("sender cannot cover fee and value", func(t *testing.T) {
		fx := newCallsFixture(t)
		_, err := fx.sim.SimulateCalls(context.Background(), fx.request(fx.call(fx.weth, callsSenderETH, []byte{0x01})))
		if !errors.Is(err, ErrGasFunds) || len(fx.sent) != 0 {
			t.Fatalf("got %v with %d transactions sent, want ErrGasFunds and none", err, len(fx.sent))
		}
		fx.requireCleanExit(t)
	})
}

func TestSimulateCallsSetsTheForkClock(t *testing.T) {
	const headTime = 1_770_000_000 // the block time of the fixture head
	swap := []byte{0x01}

	t.Run("no wall clock, no change", func(t *testing.T) {
		fx := newCallsFixture(t)
		if _, err := fx.sim.SimulateCalls(context.Background(), fx.request(fx.call(fx.weth, 0, swap))); err != nil {
			t.Fatalf("SimulateCalls: %v", err)
		}
		if len(fx.clock) != 0 {
			t.Errorf("the clock was set to %v without NowUnix", fx.clock)
		}
	})

	for name, tc := range map[string]struct{ now, want uint64 }{
		"wall clock is later than the head":   {headTime + 700, headTime + 700},
		"wall clock equals the head time":     {headTime, headTime + 1},
		"wall clock is behind the head":       {headTime - 30, headTime + 1},
		"wall clock is one second after head": {headTime + 1, headTime + 1},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newCallsFixture(t)
			req := fx.request(fx.call(fx.weth, 0, swap))
			req.NowUnix = tc.now
			batches := 0
			req.Next = func(CallsProgress) ([]chain.Payload, error) {
				if batches++; batches > 1 {
					return nil, nil
				}
				return []chain.Payload{fx.call(fx.weth, 0, swap)}, nil
			}
			if _, err := fx.sim.SimulateCalls(context.Background(), req); err != nil {
				t.Fatalf("SimulateCalls: %v", err)
			}
			// Once for the session, and before the first call is sent.
			if want := []string{fmt.Sprintf("%#x", tc.want)}; !slices.Equal(fx.clock, want) {
				t.Fatalf("clock set to %v, want %v", fx.clock, want)
			}
			if slices.Index(fx.seen, "evm_setNextBlockTimestamp") > slices.Index(fx.seen, "eth_sendTransaction") || len(fx.sent) != 2 {
				t.Errorf("the clock was set after the first of %d calls: %v", len(fx.sent), fx.seen)
			}
		})
	}

	t.Run("node cannot set the clock", func(t *testing.T) {
		fx := newCallsFixture(t)
		fx.noClock = true
		req := fx.request(fx.call(fx.weth, 0, swap))
		req.NowUnix = headTime + 700
		if _, err := fx.sim.SimulateCalls(context.Background(), req); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("got %v, want ErrUnavailable", err)
		}
		if len(fx.sent) != 0 {
			t.Errorf("a call ran on a fork with the old clock")
		}
		fx.requireCleanExit(t)
	})
}

// A node that the session could not restore is ErrUnavailable, whatever else happened. The
// earlier error stays in the text only, so no caller takes the run for a plain revert.
func TestSimulateCallsReportsEveryCleanupFailure(t *testing.T) {
	errAbort := errors.New("plan step failed")
	revertFails := func(fx *callsFixture) { fx.failRevert = true }
	stopFails := func(fx *callsFixture) { fx.keepImpersonating = true }
	secondCallReverts := func(fx *callsFixture, _ *CallsRequest) { fx.revertAt = 1 }
	nextAborts := func(_ *callsFixture, req *CallsRequest) {
		req.Next = func(CallsProgress) ([]chain.Payload, error) { return nil, errAbort }
	}
	blockReplaced := func(fx *callsFixture, req *CallsRequest) {
		req.Next = func(CallsProgress) ([]chain.Payload, error) {
			fx.source.mu.Lock()
			defer fx.source.mu.Unlock()
			fx.source.blockMissing = true
			return nil, nil
		}
	}

	for name, tc := range map[string]struct {
		cleanup func(*callsFixture)
		run     func(*callsFixture, *CallsRequest) // nil for a clean run
		text    []string                           // what the error text must still say
	}{
		"clean run, snapshot revert fails":      {revertFails, nil, []string{"evm_revert failed"}},
		"clean run, impersonation stays":        {stopFails, nil, []string{"remained impersonated"}},
		"call reverts, snapshot revert fails":   {revertFails, secondCallReverts, []string{"evm_revert failed", "call 1 reverted"}},
		"call reverts, impersonation stays":     {stopFails, secondCallReverts, []string{"remained impersonated", "call 1 reverted"}},
		"Next aborts, snapshot revert fails":    {revertFails, nextAborts, []string{"evm_revert failed", errAbort.Error()}},
		"block replaced, snapshot revert fails": {revertFails, blockReplaced, []string{"evm_revert failed", "disappeared on source"}},
		"both cleanup steps fail": {func(fx *callsFixture) { revertFails(fx); stopFails(fx) }, nil,
			[]string{"evm_revert failed", "remained impersonated"}},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newCallsFixture(t)
			fx.effects = []txEffect{depositEffect(fx.weth)}
			req := fx.request(fx.call(fx.weth, 1000, []byte{0xd0, 0xe3, 0x0d, 0xb0}), fx.call(fx.weth, 0, []byte{0x01}))
			tc.cleanup(fx)
			if tc.run != nil {
				tc.run(fx, &req)
			}

			res, err := fx.sim.SimulateCalls(context.Background(), req)
			var revert *CallRevertError
			if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrReverted) || errors.As(err, &revert) ||
				errors.Is(err, errAbort) || errors.Is(err, ErrBlockReplaced) {
				t.Fatalf("got %v, want an error that matches ErrUnavailable and nothing else", err)
			}
			for _, want := range tc.text {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not say %q", err, want)
				}
			}
			if len(res.Outcomes) != 0 || res.GasPaidWei != nil {
				t.Errorf("a failed run returned a result: %+v", res)
			}
			// The session still tried both cleanup steps.
			if fx.revertCalls != 1 || fx.count("anvil_stopImpersonatingAccount") != 1 {
				t.Errorf("%d evm_revert and %d stop calls, want 1 and 1", fx.revertCalls, fx.count("anvil_stopImpersonatingAccount"))
			}
		})
	}

	// A stuck impersonation ends the session at once: no state read, no Next, no second batch.
	t.Run("impersonation stays, the session stops", func(t *testing.T) {
		fx := newCallsFixture(t)
		stopFails(fx)
		req := fx.request(fx.call(fx.weth, 0, []byte{0x01}))
		req.Next = func(CallsProgress) ([]chain.Payload, error) {
			t.Error("Next ran on a node that still signs for the sender")
			return []chain.Payload{fx.call(fx.weth, 0, []byte{0x01})}, nil
		}
		if _, err := fx.sim.SimulateCalls(context.Background(), req); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("got %v, want ErrUnavailable", err)
		}
		if len(fx.sent) != 1 {
			t.Errorf("%d calls were sent, want 1", len(fx.sent))
		}
	})
}

func TestSimulateCallsFailsWhenTheSourceCheckFailsAfterACleanRun(t *testing.T) {
	fx := newCallsFixture(t)
	// The source stops answering while the call is mined. It is not a replaced block.
	fx.effects = []txEffect{func(*fakeAnvilState, *[]types.Log, sentTx) { fx.source.down.Store(true) }}
	res, err := fx.sim.SimulateCalls(context.Background(), fx.request(fx.call(fx.weth, 0, []byte{0x01})))
	if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrBlockReplaced) {
		t.Fatalf("got %v, want ErrUnavailable", err)
	}
	if len(res.Outcomes) != 0 || len(fx.sent) != 1 {
		t.Errorf("result has %d outcomes after %d calls, want 0 after 1", len(res.Outcomes), len(fx.sent))
	}
	fx.requireCleanExit(t)
}

func TestSimulateCallsRefusesAReceiptOutsideTheQuote(t *testing.T) {
	// The quote of the fixture is a gas limit of 25200 and a maximum fee of 3 wei.
	gas := func(n uint64) func(*callsFixture) { return func(fx *callsFixture) { fx.receiptGasUsedOverride = &n } }
	price := func(wei int64) func(*callsFixture) {
		return func(fx *callsFixture) { fx.receiptEffPriceOverride = big.NewInt(wei) }
	}
	for name, tc := range map[string]struct {
		receipt func(*callsFixture)
		ok      bool
	}{
		"gas used at the limit":       {gas(25_200), true},
		"gas used above the limit":    {gas(25_201), false},
		"no gas used":                 {gas(0), false},
		"price at the maximum fee":    {price(3), true},
		"price above the maximum fee": {price(4), false},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newCallsFixture(t)
			tc.receipt(fx)
			res, err := fx.sim.SimulateCalls(context.Background(), fx.request(fx.call(fx.weth, 0, []byte{0x01})))
			if tc.ok {
				if err != nil {
					t.Fatalf("a receipt inside the quote was refused: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrUnavailable) || len(res.Outcomes) != 0 {
				t.Fatalf("got %v with %d outcomes, want ErrUnavailable and none", err, len(res.Outcomes))
			}
			fx.requireCleanExit(t)
		})
	}
}

func TestSimulateCallsRefusesAnAllowanceAnswerOfTheWrongLength(t *testing.T) {
	// An empty answer is what a contract without an allowance function gives. Read as a
	// number it is zero, which is the value "no allowance is left" looks for.
	for name, answer := range map[string]string{
		"empty":     "0x",
		"31 bytes":  "0x" + strings.Repeat("00", 31),
		"two words": "0x" + strings.Repeat("00", 64),
	} {
		t.Run(name, func(t *testing.T) {
			fx := newCallsFixture(t)
			fx.allowance = answer
			req := fx.request(fx.call(fx.weth, 0, []byte{0x01}))
			req.Allowances = []AllowanceQuery{{Token: fx.token, Spender: fx.spender}}
			if _, err := fx.sim.SimulateCalls(context.Background(), req); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("got %v, want ErrUnavailable", err)
			}
			if len(fx.sent) != 0 {
				t.Errorf("a call ran after a malformed allowance read")
			}
			fx.requireCleanExit(t)
		})
	}
}

func TestSimulateCallsAcceptsAFailedCreateInsideASuccessfulCall(t *testing.T) {
	fx := newCallsFixture(t)
	// The frame Anvil 1.8.7 records for a CREATE with value whose init code halts.
	fx.children[0] = fmt.Sprintf(`[{"from":%q,"input":"0xfe","error":"invalid opcode: INVALID","value":"0x7","type":"CREATE"}]`, fx.weth.LowerHex())
	res, err := fx.sim.SimulateCalls(context.Background(), fx.request(fx.call(fx.weth, 0, []byte{0x01})))
	if err != nil {
		t.Fatalf("SimulateCalls: %v", err)
	}
	if len(res.ValueMoves) != 1 || res.ValueMoves[0].From != fx.weth || !res.ValueMoves[0].To.IsZero() || !res.ValueMoves[0].Reverted {
		t.Fatalf("value moves = %+v, want one reverted move from the creator with no receiver", res.ValueMoves)
	}
	wantBig(t, "value of the failed create", res.ValueMoves[0].Wei, 7)
}

func TestSimulateCallsGivesNextCopies(t *testing.T) {
	fx := newCallsFixture(t)
	pair := [3]core.Address{fx.token, fx.sender, fx.spender}
	view := core.Address{0xaa}
	fx.allowances[pair] = 5
	fx.views[view] = "0x1111"
	fx.effects = []txEffect{func(*fakeAnvilState, *[]types.Log, sentTx) {
		fx.set(func() { fx.allowances[pair], fx.views[view] = 9, "0x2222" })
	}}

	req := fx.request()
	req.From = fx.sender
	req.Allowances = []AllowanceQuery{{Token: fx.token, Spender: fx.spender}}
	req.Views = []ViewCall{{To: view}}
	calls := 0
	// Next works on its values in place, the first time on the start state and the second
	// time on the end state.
	req.Next = func(done CallsProgress) ([]chain.Payload, error) {
		done.Allowances[0].SetInt64(0)
		done.Views[0][0] = 0xff
		done.TokenDelta[fx.token].SetInt64(77)
		done.NativeDelta.SetInt64(77)
		if calls++; calls > 1 {
			return nil, nil
		}
		return []chain.Payload{fx.call(fx.weth, 0, []byte{0x01})}, nil
	}
	res, err := fx.sim.SimulateCalls(context.Background(), req)
	if err != nil {
		t.Fatalf("SimulateCalls: %v", err)
	}
	wantBig(t, "allowance before", res.AllowancesBefore[0], 5)
	wantBig(t, "allowance after", res.AllowancesAfter[0], 9)
	if !bytes.Equal(res.ViewsBefore[0], []byte{0x11, 0x11}) || !bytes.Equal(res.ViewsAfter[0], []byte{0x22, 0x22}) {
		t.Errorf("views before %x, after %x, want 1111 and 2222", res.ViewsBefore[0], res.ViewsAfter[0])
	}
	wantBig(t, "sender token delta", res.TokenDelta[fx.sender][fx.token], 0)
	wantBig(t, "sender native delta", res.NativeDelta[fx.sender], 0)
	if res.Outcomes[0].EffectiveGasPrice == res.Fees[0].EffectiveGasPrice {
		t.Error("the outcome and the fee quote share one price value")
	}
}

// newRelayCallsFixture builds a simulator in relay mode, as on Sepolia, with one call to run.
func newRelayCallsFixture(t *testing.T, fork RelayOpener) (*callsFake, *AnvilSimulator, CallsRequest) {
	t.Helper()
	_, head, hdrJSON := makeVerifiedHeader(9_000_000, 1_770_000_000, big.NewInt(2))
	fake := &callsFake{fakeAnvil: newFakeAnvil(core.Sepolia, head, hdrJSON, false), revertAt: -1}
	sender, target := core.Address{0x51}, core.Address{0xee}
	fake.setETH(sender, big.NewInt(callsSenderETH))
	fake.setCode(target, []byte{0x60})
	fake.mutateAfter = fake.applyEffect
	srv := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	t.Cleanup(srv.Close)
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(upstream.Close)

	sim, err := NewAnvilSimulator(AnvilConfig{
		ChainID:             core.Sepolia,
		AnvilEndpoint:       newLoopbackSimEndpoint(t, srv),
		UpstreamSimEndpoint: newLoopbackSimEndpoint(t, upstream),
		Relay:               fork,
		Source:              &fakeSourceCaller{chainID: core.Sepolia, blockNum: head.Number, headerJSON: hdrJSON},
		DisableWarming:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return fake, sim, CallsRequest{
		Calls: []chain.Payload{{ChainID: core.Sepolia, From: sender, To: target, Data: []byte{0x01}}},
		Head:  head,
	}
}

func TestSimulateCallsOnRelayResetsToThePinnedBlock(t *testing.T) {
	fork := &fakeRelay{available: true}
	fake, sim, req := newRelayCallsFixture(t, fork)
	res, err := sim.SimulateCalls(context.Background(), req)
	if err != nil {
		t.Fatalf("SimulateCalls: %v", err)
	}
	if len(res.Outcomes) != 1 || fake.lastResetBlock != req.Head.Number || !isValidRelaySessionURL(fake.lastResetURL) {
		t.Errorf("%d outcomes, reset to block %d through %q", len(res.Outcomes), fake.lastResetBlock, fake.lastResetURL)
	}
	if fork.openCount != 1 || fork.closeCount != 1 || fake.snapshotCalls != 0 || len(fake.impersonated) != 0 {
		t.Errorf("relay sessions opened/closed %d/%d, %d snapshots, impersonating %v", fork.openCount, fork.closeCount, fake.snapshotCalls, fake.impersonated)
	}

	// A failed run closes the relay session too.
	fork.available = false
	if _, err := sim.SimulateCalls(context.Background(), req); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("got %v with the relay down, want ErrUnavailable", err)
	}
	fork.available = true
	req.Head.Number++
	if _, err := sim.SimulateCalls(context.Background(), req); err == nil || fork.openCount != fork.closeCount {
		t.Fatalf("a run on the wrong head gave %v with %d sessions opened and %d closed", err, fork.openCount, fork.closeCount)
	}
}

// The relay files the fork's upstream reads of a call sequence under the scope of the
// simulation, as it does for a payment simulation, so the record shows them under the
// unit of work that asked for them.
func TestSimulateCallsFilesRelayReadsUnderTheScope(t *testing.T) {
	fork := &fakeRelay{available: true}
	_, sim, req := newRelayCallsFixture(t, fork)
	req.CorrelationID = "corr-calls-01"
	if _, err := sim.SimulateCalls(core.WithScope(context.Background(), "call_revoke"), req); err != nil {
		t.Fatalf("SimulateCalls: %v", err)
	}
	if fork.lastScope != "call_revoke" || fork.lastCorrID != "corr-calls-01" {
		t.Fatalf("relay session scope %q, correlation %q", fork.lastScope, fork.lastCorrID)
	}
}

// The head check is the only step that binds the fork to the pinned hash. In these cases
// the source chain is fine and only the sim node is on another block.
func TestSimulateCallsRequiresTheForkToBeAtThePinnedHead(t *testing.T) {
	otherHeader := func(head read.Head) json.RawMessage {
		_, other, raw := makeVerifiedHeader(head.Number, head.TimeUnix+1, head.BaseFeeWei.BigInt())
		if other.Hash == head.Hash {
			t.Fatal("the second header has the pinned hash")
		}
		return raw
	}
	wrongBlock := func(fake *callsFake, head read.Head) {
		fake.forkBlockNumOverride = new(uint64)
		*fake.forkBlockNumOverride = head.Number + 1
	}
	wrongHash := func(fake *callsFake, head read.Head) { fake.forkHeaderOverride = otherHeader(head) }

	for name, wrong := range map[string]func(*callsFake, read.Head){"another block number": wrongBlock, "another block hash": wrongHash} {
		t.Run("snapshot, "+name, func(t *testing.T) {
			fx := newCallsFixture(t)
			wrong(fx.callsFake, fx.head)
			_, err := fx.sim.SimulateCalls(context.Background(), fx.request(fx.call(fx.weth, 0, []byte{0x01})))
			if !errors.Is(err, ErrBlockChanged) {
				t.Fatalf("got %v, want ErrBlockChanged", err)
			}
			// The check comes before the snapshot, so the node was never touched.
			if fx.snapshotCalls != 0 || len(fx.sent) != 0 || fx.count("anvil_impersonateAccount") != 0 {
				t.Errorf("%d snapshots, %d transactions, %d impersonations after a wrong head",
					fx.snapshotCalls, len(fx.sent), fx.count("anvil_impersonateAccount"))
			}
		})
		t.Run("relay, "+name, func(t *testing.T) {
			fork := &fakeRelay{available: true}
			fake, sim, req := newRelayCallsFixture(t, fork)
			wrong(fake, req.Head)
			_, err := sim.SimulateCalls(context.Background(), req)
			if !errors.Is(err, ErrBlockChanged) {
				t.Fatalf("got %v, want ErrBlockChanged", err)
			}
			if fake.lastResetBlock != req.Head.Number || len(fake.sent) != 0 || fake.count("anvil_impersonateAccount") != 0 {
				t.Errorf("reset to block %d, %d transactions, %d impersonations after a wrong head",
					fake.lastResetBlock, len(fake.sent), fake.count("anvil_impersonateAccount"))
			}
			if fork.openCount != 1 || fork.closeCount != 1 {
				t.Errorf("relay sessions opened/closed %d/%d, want 1/1", fork.openCount, fork.closeCount)
			}
		})
	}
}

// strayRelay hands out a session URL that the relay of this app never makes.
type strayRelay struct {
	url    string
	closed int
}

func (r *strayRelay) Available() bool { return true }
func (r *strayRelay) OpenSession(*egress.RPCEndpoint, string, string) (string, func()) {
	return r.url, func() { r.closed++ }
}

func TestSimulateCallsRefusesARelaySessionOutsideTheRelay(t *testing.T) {
	token := strings.Repeat("ab", 16)
	for name, url := range map[string]string{
		"another host":     "http://203.0.113.5:42872/s/" + token,
		"another port":     "http://127.0.0.1:42873/s/" + token,
		"https":            "https://" + relay.ListenAddr + "/s/" + token,
		"short token":      "http://" + relay.ListenAddr + "/s/abcd",
		"token not in hex": "http://" + relay.ListenAddr + "/s/" + strings.Repeat("zz", 16),
		"no session":       "",
	} {
		t.Run(name, func(t *testing.T) {
			fork := &strayRelay{url: url}
			fake, sim, req := newRelayCallsFixture(t, fork)
			if _, err := sim.SimulateCalls(context.Background(), req); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("got %v, want ErrUnavailable", err)
			}
			// The node must never be told to fork from that URL.
			if len(fake.seen) != 0 || fork.closed != 1 {
				t.Errorf("node saw %v and the session was closed %d times, want no request and 1", fake.seen, fork.closed)
			}
		})
	}
}

// The frames below have the shape Anvil 1.8.7 returns for debug_traceTransaction with
// callTracer, cut to the fields that value tracking reads.
func TestAppendValueMoves(t *testing.T) {
	const (
		a = "0x00000000000000000000000000000000000000a1"
		b = "0x00000000000000000000000000000000000000b2"
		c = "0x00000000000000000000000000000000000000c3"
	)
	addr := func(raw string) core.Address { return mustAddr(t, raw) }
	frame := func(kind, from, to, value, rest string) string {
		return fmt.Sprintf(`{"type":%q,"from":%q,"to":%q,"value":%q%s}`, kind, from, to, value, rest)
	}
	for name, tc := range map[string]struct {
		trace string
		want  []ValueMove
	}{
		"call without value": {frame("CALL", a, b, "0x0", ""), nil},
		"nested calls in order": {
			frame("CALL", a, b, "0x3e8", `,"calls":[`+frame("CALL", b, c, "0x3e8", "")+`,`+frame("CALL", b, a, "0x1", "")+`]`),
			[]ValueMove{{From: addr(a), To: addr(b), Wei: big.NewInt(1000)}, {From: addr(b), To: addr(c), Wei: big.NewInt(1000)}, {From: addr(b), To: addr(a), Wei: big.NewInt(1)}},
		},
		// callTracer repeats the caller's value on a DELEGATECALL frame. Nothing moves.
		"delegatecall repeats the value": {
			frame("CALL", a, b, "0x3e8", `,"calls":[`+frame("DELEGATECALL", b, c, "0x3e8", `,"calls":[`+frame("CALL", b, a, "0x2", "")+`]`)+`]`),
			[]ValueMove{{From: addr(a), To: addr(b), Wei: big.NewInt(1000)}, {From: addr(b), To: addr(a), Wei: big.NewInt(2)}},
		},
		"staticcall has no value field": {
			frame("CALL", a, b, "0x0", `,"calls":[{"type":"STATICCALL","from":"`+b+`","to":"`+c+`"}]`), nil,
		},
		// Only the failed frame carries the error. The frames under it were undone as well.
		"failed frame marks its subtree": {
			frame("CALL", a, b, "0x3e8", `,"calls":[`+
				frame("CALL", b, b, "0x3e8", `,"error":"execution reverted","revertReason":"undo","calls":[`+frame("CALL", b, c, "0x3e8", "")+`]`)+`,`+
				frame("CALL", b, c, "0x5", "")+`]`),
			[]ValueMove{
				{From: addr(a), To: addr(b), Wei: big.NewInt(1000)},
				{From: addr(b), To: addr(b), Wei: big.NewInt(1000), Reverted: true},
				{From: addr(b), To: addr(c), Wei: big.NewInt(1000), Reverted: true},
				{From: addr(b), To: addr(c), Wei: big.NewInt(5)},
			},
		},
		"create and selfdestruct move value": {
			frame("CALL", a, b, "0x0", `,"calls":[`+frame("CREATE", b, c, "0x7", "")+`,`+frame("SELFDESTRUCT", b, a, "0xbb8", "")+`]`),
			[]ValueMove{{From: addr(b), To: addr(c), Wei: big.NewInt(7)}, {From: addr(b), To: addr(a), Wei: big.NewInt(3000)}},
		},
		"unknown frame type is reported": {
			frame("CALL", a, b, "0x0", `,"calls":[`+frame("FUTURECALL", b, c, "0x9", "")+`]`),
			[]ValueMove{{From: addr(b), To: addr(c), Wei: big.NewInt(9)}},
		},
		// Anvil 1.8.7 gives a failed CREATE no "to". The value stays with the creator, which
		// here refunds it.
		"failed create has no address": {
			frame("CALL", a, b, "0x7", `,"calls":[{"from":"`+b+`","input":"0xfe","error":"invalid opcode: INVALID","value":"0x7","type":"CREATE"},`+
				frame("CALL", b, a, "0x7", "")+`]`),
			[]ValueMove{
				{From: addr(a), To: addr(b), Wei: big.NewInt(7)},
				{From: addr(b), Wei: big.NewInt(7), Reverted: true},
				{From: addr(b), To: addr(a), Wei: big.NewInt(7)},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var root callFrame
			if err := json.Unmarshal([]byte(tc.trace), &root); err != nil {
				t.Fatal(err)
			}
			got, err := appendValueMoves(nil, root, false)
			if err != nil {
				t.Fatalf("appendValueMoves: %v", err)
			}
			same := slices.EqualFunc(got, tc.want, func(x, y ValueMove) bool {
				return x.From == y.From && x.To == y.To && x.Reverted == y.Reverted && x.Wei.Cmp(y.Wei) == 0
			})
			if !same {
				t.Errorf("got %+v\nwant %+v", got, tc.want)
			}
		})
	}

	for name, trace := range map[string]string{
		"frame without a type":           `{"from":"` + a + `","to":"` + b + `","value":"0x1"}`,
		"value that is not a quantity":   frame("CALL", a, b, "1000", ""),
		"value frame without a receiver": `{"type":"CREATE","from":"` + a + `","value":"0x1"}`,
		// Only a frame that failed itself may lack the receiver. A frame under a failed frame may not.
		"receiver missing under a failed frame":  frame("CALL", a, b, "0x0", `,"error":"execution reverted","calls":[{"type":"CREATE","from":"`+b+`","value":"0x1"}]`),
		"failed frame without a sender":          `{"type":"CREATE","error":"invalid opcode: INVALID","value":"0x1"}`,
		"failed frame with a malformed receiver": `{"type":"CREATE","from":"` + a + `","to":"0x12","error":"invalid opcode: INVALID","value":"0x1"}`,
		"bad frame under a good one":             frame("CALL", a, b, "0x0", `,"calls":[{"value":"0x1"}]`),
	} {
		t.Run(name, func(t *testing.T) {
			var root callFrame
			if err := json.Unmarshal([]byte(trace), &root); err != nil {
				t.Fatal(err)
			}
			if got, err := appendValueMoves(nil, root, false); !errors.Is(err, ErrUnavailable) || got != nil {
				t.Errorf("got %+v, %v, want ErrUnavailable and no moves", got, err)
			}
		})
	}
}

func TestDecodeCallLogs(t *testing.T) {
	sender, other, token := core.Address{0x51}, core.Address{0x0b}, core.Address{0x70}
	topic := func(a core.Address) common.Hash { return common.BytesToHash(a[:]) }
	dirty := topic(sender)
	dirty[0] = 0xff
	approvalForAll := common.HexToHash("0x17307eab39ab6107e8899845ad3d59bd9653f200f220920489ca2b5937696c31")
	word := common.LeftPadBytes([]byte{9}, 32)

	logs := []types.Log{
		makeTransferLog(token, sender, other, big.NewInt(9)),                                                                     // 0: move
		makeTransferLog(token, other, other, big.NewInt(9)),                                                                      // 1: move between others
		makeApprovalLog(token, other, sender, big.NewInt(9)),                                                                     // 2: approval
		{Address: common.Address(token), Topics: []common.Hash{transferTopicHash, topic(sender), topic(other), {}}},              // 3: ERC-721 transfer
		{Address: common.Address(token), Topics: []common.Hash{approvalTopicHash, topic(sender), topic(other), {}}},              // 4: ERC-721 approval
		{Address: common.Address(token), Topics: []common.Hash{approvalForAll, topic(sender), topic(other)}, Data: word},         // 5: ApprovalForAll
		{Address: common.Address(token), Topics: []common.Hash{transferTopicHash, dirty, topic(other)}, Data: word},              // 6: dirty padding
		{Address: common.Address(token), Topics: []common.Hash{transferTopicHash, topic(sender), topic(other)}, Data: []byte{9}}, // 7: short data
		{Address: common.Address(token), Topics: []common.Hash{topic(sender)}},                                                   // 8: anonymous event
		{Address: common.Address(token), Topics: []common.Hash{approvalForAll, topic(other), topic(other)}, Data: word},          // 9: not about the sender
		{Address: common.Address(token), Topics: []common.Hash{transferTopicHash, topic(other), topic(other), {}}},               // 10: someone else's NFT
		{Address: common.Address(token), Data: topic(sender).Bytes()},                                                            // 11: sender only in data
	}
	got := DecodeCallLogs(sender, logs)

	if len(got.TokenMoves) != 2 || got.TokenMoves[0].From != sender || got.TokenMoves[0].To != other ||
		got.TokenMoves[0].Token != token || got.TokenMoves[0].Amount.Int64() != 9 || got.TokenMoves[1].From != other {
		t.Errorf("token moves = %+v", got.TokenMoves)
	}
	if len(got.Approvals) != 1 || got.Approvals[0].Owner != other || got.Approvals[0].Spender != sender ||
		got.Approvals[0].Token != token || got.Approvals[0].Amount.Int64() != 9 {
		t.Errorf("approvals = %+v", got.Approvals)
	}
	var kept []int
	for _, l := range got.OtherSender {
		kept = append(kept, slices.IndexFunc(logs, func(c types.Log) bool {
			return slices.Equal(c.Topics, l.Topics) && bytes.Equal(c.Data, l.Data)
		}))
	}
	if !slices.Equal(kept, []int{3, 4, 5, 6, 7, 8}) {
		t.Errorf("other sender logs are %v, want 3 to 8", kept)
	}
}

type noCallsBackend struct{ Simulator }

func TestRouterSimulateCallsNeedsAnvil(t *testing.T) {
	fx := newCallsFixture(t)
	req := fx.request(fx.call(fx.weth, 0, []byte{0x01}))
	down := func(context.Context) error { return ErrAnvilUnreachable }
	rpcV1 := &RPCV1Simulator{}

	for name, cfg := range map[string]RouterConfig{
		"Anvil not configured":              {RPCV1: rpcV1, AllowRPCFallback: true},
		"Anvil unreachable, fallback on":    {Anvil: fx.sim, AnvilProbe: down, RPCV1: rpcV1, AllowRPCFallback: true},
		"backend cannot run call sequences": {Anvil: noCallsBackend{}, RPCV1: rpcV1, AllowRPCFallback: true},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NewRouter(cfg).SimulateCalls(context.Background(), req); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("got %v, want ErrUnavailable", err)
			}
		})
	}
	if len(fx.seen) != 0 {
		t.Errorf("a refused route reached the node: %v", fx.seen)
	}

	res, err := NewRouter(RouterConfig{Anvil: fx.sim}).SimulateCalls(context.Background(), req)
	if err != nil || len(res.Outcomes) != 1 {
		t.Fatalf("router with a reachable Anvil: %d outcomes, %v", len(res.Outcomes), err)
	}
}

func TestRouterSimulateCallsAcceptsANilContext(t *testing.T) {
	fx := newCallsFixture(t)
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("the router panicked on a nil context: %v", r)
		}
	}()
	var none context.Context
	res, err := NewRouter(RouterConfig{Anvil: fx.sim}).SimulateCalls(none, fx.request(fx.call(fx.weth, 0, []byte{0x01})))
	if err != nil || len(res.Outcomes) != 1 {
		t.Fatalf("router with a nil context: %d outcomes, %v", len(res.Outcomes), err)
	}
}

// TestStETHShortfallTolerance: stETH moves shares, and a transfer can credit one or two wei
// less than its amount. Only a credit of the request's StETH token may fall short, and by
// at most 2 wei.
func TestStETHShortfallTolerance(t *testing.T) {
	sender, steth, weth := core.Address{0x51}, core.Address{0xae}, core.Address{0xee}
	result := func(stethDelta, wethDelta int64) CallsResult {
		return CallsResult{TokenDelta: map[core.Address]map[core.Address]*big.Int{
			sender: {steth: big.NewInt(stethDelta), weth: big.NewInt(wethDelta)},
		}}
	}
	credits := []ExpectedCredit{{Token: steth, Amount: big.NewInt(1000)}, {Token: weth, Amount: big.NewInt(500)}}
	for _, tc := range []struct {
		name        string
		res         CallsResult
		steth       core.Address
		wantShort   bool
		shortTokens []core.Address
	}{
		{"exact credits", result(1000, 500), steth, false, nil},
		{"more than asked", result(1001, 900), steth, false, nil},
		{"stETH 1 wei short", result(999, 500), steth, false, nil},
		{"stETH 2 wei short", result(998, 500), steth, false, nil},
		{"stETH 3 wei short", result(997, 500), steth, true, []core.Address{steth}},
		{"another token 1 wei short", result(1000, 499), steth, true, []core.Address{weth}},
		{"no stETH named: 1 wei short", result(999, 500), core.Address{}, true, []core.Address{steth}},
		{"both short", result(990, 1), steth, true, []core.Address{steth, weth}},
	} {
		err := CheckCredits(tc.res, sender, credits, tc.steth)
		if tc.wantShort != (err != nil) || (err != nil && !errors.Is(err, ErrEffects)) {
			t.Errorf("%s: CheckCredits = %v, want short %v", tc.name, err, tc.wantShort)
			continue
		}
		var short *CreditShortError
		if tc.wantShort && (!errors.As(err, &short) || !slices.Equal(short.Tokens, tc.shortTokens)) {
			t.Errorf("%s: short tokens = %+v, want %v", tc.name, short, tc.shortTokens)
		}
	}
	// The bound never lets a stETH credit pass with no gain or a loss.
	for _, tc := range []struct{ credit, delta int64 }{{1, 0}, {1, -1}, {2, 0}, {2, -1}} {
		res := CallsResult{TokenDelta: map[core.Address]map[core.Address]*big.Int{sender: {steth: big.NewInt(tc.delta)}}}
		if err := CheckCredits(res, sender, []ExpectedCredit{{Token: steth, Amount: big.NewInt(tc.credit)}}, steth); !errors.Is(err, ErrEffects) {
			t.Errorf("a stETH credit of %d wei with a change of %d: %v, want ErrEffects", tc.credit, tc.delta, err)
		}
	}
	res := CallsResult{TokenDelta: map[core.Address]map[core.Address]*big.Int{sender: {steth: big.NewInt(1)}}}
	if err := CheckCredits(res, sender, []ExpectedCredit{{Token: steth, Amount: big.NewInt(2)}}, steth); err != nil {
		t.Errorf("a stETH credit of 2 wei with a gain of 1: %v", err)
	}
	// A token the result does not cover cannot meet a credit.
	if err := CheckCredits(result(1000, 500), sender, []ExpectedCredit{{Token: core.Address{0x99}, Amount: big.NewInt(1)}}, steth); !errors.Is(err, ErrEffects) {
		t.Fatalf("credit of an unread token: %v, want ErrEffects", err)
	}
	if err := CheckCredits(result(1000, 500), sender, []ExpectedCredit{{Token: steth, Amount: big.NewInt(-1)}}, steth); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("negative credit: %v, want ErrInvalidRequest", err)
	}
}

// TestSimulateCallsChecksCredits runs the credit check at the end of a session: an unmet
// credit fails the run with ErrEffects, and the node is still restored.
func TestSimulateCallsChecksCredits(t *testing.T) {
	fx := newCallsFixture(t)
	fx.effects = []txEffect{depositEffect(fx.weth)}
	req := fx.request(fx.call(fx.weth, 1000, []byte{0xd0, 0xe3, 0x0d, 0xb0}))
	req.Credits = []ExpectedCredit{{Token: fx.weth, Amount: big.NewInt(1000)}}
	if _, err := fx.sim.SimulateCalls(context.Background(), req); err != nil {
		t.Fatalf("met credit: %v", err)
	}

	fx = newCallsFixture(t)
	fx.effects = []txEffect{depositEffect(fx.weth)}
	req = fx.request(fx.call(fx.weth, 1000, []byte{0xd0, 0xe3, 0x0d, 0xb0}))
	req.Credits = []ExpectedCredit{{Token: fx.weth, Amount: big.NewInt(1001)}}
	res, err := fx.sim.SimulateCalls(context.Background(), req)
	if !errors.Is(err, ErrEffects) || len(res.Outcomes) != 0 {
		t.Fatalf("unmet credit: %d outcomes, %v, want ErrEffects", len(res.Outcomes), err)
	}
	fx.requireCleanExit(t)

	fx = newCallsFixture(t)
	req = fx.request(fx.call(fx.weth, 0, []byte{0x01}))
	req.Credits = []ExpectedCredit{{Token: core.Address{0x99}, Amount: big.NewInt(1)}}
	if _, err := fx.sim.SimulateCalls(context.Background(), req); !errors.Is(err, ErrInvalidRequest) || fx.count("evm_snapshot") != 0 {
		t.Fatalf("credit of a token outside Tokens: %v, want ErrInvalidRequest before the node is touched", err)
	}
}

// TestCallsResultHasGasPerCall gives the bridge one gas limit per call, the limit that the
// fee quote of that call used.
func TestCallsResultHasGasPerCall(t *testing.T) {
	fx := newCallsFixture(t)
	fx.effects = []txEffect{depositEffect(fx.weth), transferEffect(fx.token)}
	res, err := fx.sim.SimulateCalls(context.Background(), fx.request(
		fx.call(fx.weth, 1000, []byte{0xd0, 0xe3, 0x0d, 0xb0}),
		fx.call(fx.token, 0, transferData(fx.recipient, big.NewInt(7))),
	))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.GasLimits) != 2 {
		t.Fatalf("gas limits = %v, want one per call", res.GasLimits)
	}
	for i, limit := range res.GasLimits {
		if limit == 0 || limit != res.Fees[i].GasLimit || limit < res.Outcomes[i].GasUsed {
			t.Errorf("call %d: gas limit %d, quote %d, used %d", i, limit, res.Fees[i].GasLimit, res.Outcomes[i].GasUsed)
		}
	}
}
