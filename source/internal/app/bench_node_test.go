//go:build bench

package app

// benchNode is the benchmark's chain: a loopback JSON-RPC node that serves the reads, the
// payment preflight and the approval recheck of one case's world. The simulator is the
// in-process fakeSimulator, so the node never executes a transaction.

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

type benchNode struct {
	t       *testing.T
	srv     *httptest.Server
	chainID core.ChainID
	clock   func() int64 // unix seconds of the harness clock
	reg     registry.Registry
	ensW    *accountWorld

	mu         sync.Mutex
	eth        map[core.Address]*big.Int
	tokens     map[core.Address]map[core.Address]*big.Int // token -> holder -> balance
	allowances map[[3]core.Address]*big.Int               // token, owner, spender
	code       map[core.Address]string
	decimals   map[core.Address]int
	strs       map[core.Address]map[string]string // token -> selector -> string answer
	nonce      uint64
	quoteNum   int64 // quote = in*quoteNum/quoteDen + 1
	quoteDen   int64
	feed       *testFeed
	failMethod map[string]bool
	methods    []string
	defi       benchDefi
	// simFault, when set, is the error every typed-call simulation returns.
	simFault error
	// extra answers RPC methods this file does not, such as eth_simulateV1; ok false
	// leaves the method unanswered.
	extra map[string]func(params []json.RawMessage) (out any, rpcErr map[string]any)
	// ext holds the state of features that hook into the node, by feature name.
	ext map[string]any
	// nonces holds the nonce of an account that has sent transactions, such as the app's
	// session key; any other account reads nonce.
	nonces map[core.Address]uint64
	// wallet is the run's wallet.
	wallet core.Address
}

var benchWord = func(v *big.Int) string { return fmt.Sprintf("%064x", v) }

func selector(sig string) string { return "0x" + hex.EncodeToString(crypto.Keccak256([]byte(sig))[:4]) }

func newBenchNode(t *testing.T, chainID core.ChainID, clock func() int64) *benchNode {
	t.Helper()
	reg, err := registry.Load(chainID)
	if err != nil {
		t.Fatal(err)
	}
	n := &benchNode{t: t, chainID: chainID, clock: clock, reg: reg, ensW: &accountWorld{chainID: chainID, ens: map[string]ensRecord{}},
		eth: map[core.Address]*big.Int{}, tokens: map[core.Address]map[core.Address]*big.Int{}, allowances: map[[3]core.Address]*big.Int{},
		code: map[core.Address]string{}, decimals: map[core.Address]int{}, strs: map[core.Address]map[string]string{},
		quoteNum: 1, quoteDen: 1000, failMethod: map[string]bool{}}
	for _, tok := range reg.Tokens() {
		if !tok.Address.IsZero() {
			n.code[tok.Address] = "0x6000"
			n.decimals[tok.Address] = int(tok.Decimals)
		}
	}
	if p, err := registry.LoadProtocols(chainID); err == nil {
		n.code[p.ENSUniversalResolver] = "0x6000"
		if p.ETHUSD != nil {
			n.code[p.ETHUSD.Address] = "0x6000"
		}
	}
	if v, ok := reg.V2Venue(); ok {
		n.code[v.Router] = "0x6000"
		n.code[v.WETH] = "0x6000"
	}
	n.extra = map[string]func([]json.RawMessage) (any, map[string]any){}
	n.ext = map[string]any{}
	n.nonces = map[core.Address]uint64{}
	n.wallet = core.Address{0x12, 0x34}
	n.initDefi()
	n.srv = httptest.NewServer(http.HandlerFunc(n.serve))
	t.Cleanup(n.srv.Close)
	return n
}

func (n *benchNode) URL() string { return n.srv.URL }

func (n *benchNode) setETH(a core.Address, wei *big.Int) {
	n.mu.Lock()
	n.eth[a] = wei
	n.mu.Unlock()
}

func (n *benchNode) setToken(token, holder core.Address, units *big.Int) {
	n.mu.Lock()
	if n.tokens[token] == nil {
		n.tokens[token] = map[core.Address]*big.Int{}
	}
	n.tokens[token][holder] = units
	n.mu.Unlock()
}

func (n *benchNode) setAllowance(token, owner, spender core.Address, units *big.Int) {
	n.mu.Lock()
	n.allowances[[3]core.Address{token, owner, spender}] = units
	n.mu.Unlock()
}

func (n *benchNode) setContract(a core.Address, decimals int, strs map[string]string) {
	n.mu.Lock()
	n.code[a] = "0x6000"
	if decimals > 0 {
		n.decimals[a] = decimals
	}
	if n.strs[a] == nil {
		n.strs[a] = map[string]string{}
	}
	for k, v := range strs {
		if _, set := n.strs[a][k]; !set {
			n.strs[a][k] = v
		}
	}
	n.mu.Unlock()
}

func (n *benchNode) setENS(name string, addr core.Address, ok bool) {
	n.mu.Lock()
	if ok {
		n.ensW.ens[name] = ensRecord{addr: addr}
	} else {
		delete(n.ensW.ens, name)
	}
	n.mu.Unlock()
}

func (n *benchNode) calls() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.methods...)
}

func (n *benchNode) serve(rw http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage
		Method string
		Params []json.RawMessage
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		rw.WriteHeader(http.StatusBadRequest)
		return
	}
	n.mu.Lock()
	n.methods = append(n.methods, req.Method)
	fail := n.failMethod[req.Method]
	n.mu.Unlock()
	reply := func(out any, rpcErr map[string]any) {
		if rpcErr != nil {
			_ = json.NewEncoder(rw).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": rpcErr})
			return
		}
		_ = json.NewEncoder(rw).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": out})
	}
	if fail {
		reply(nil, map[string]any{"code": -32000, "message": "request timed out"})
		return
	}
	str := func(i int) string {
		var s string
		if i < len(req.Params) {
			_ = json.Unmarshal(req.Params[i], &s)
		}
		return s
	}
	switch req.Method {
	case "eth_chainId":
		reply(n.chainID.Hex(), nil)
	case "eth_blockNumber":
		reply("0x2328", nil)
	case "eth_getBlockByNumber", "eth_getBlockByHash":
		reply(n.blockJSON(req.Method, req.Params), nil) // bench_gap_chain_test.go
	case "eth_getCode":
		a, _ := core.ParseAddress(str(0))
		n.mu.Lock()
		c, ok := n.code[a]
		n.mu.Unlock()
		if !ok {
			c = "0x"
		}
		reply(c, nil)
	case "eth_getTransactionCount":
		a, _ := core.ParseAddress(str(0))
		n.mu.Lock()
		v, sent := n.nonces[a]
		if !sent {
			v = n.nonce
		}
		n.mu.Unlock()
		reply(fmt.Sprintf("0x%x", v), nil)
	case "eth_getBalance":
		a, _ := core.ParseAddress(str(0))
		n.mu.Lock()
		v := n.eth[a]
		n.mu.Unlock()
		if v == nil {
			v = new(big.Int)
		}
		reply("0x"+v.Text(16), nil)
	case "eth_gasPrice", "eth_maxPriorityFeePerGas":
		reply("0x77359400", nil) // 2 gwei
	case "eth_estimateGas":
		reply("0x5208", nil)
	case "eth_getLogs":
		reply(n.logsJSON(req.Params), nil) // bench_gap_chain_test.go
	case "eth_call":
		var call struct{ To, Data, Input string }
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params[0], &call)
		}
		if call.Data == "" {
			call.Data = call.Input
		}
		out, rpcErr := n.call(call.To, strings.ToLower(call.Data))
		reply(out, rpcErr)
	default:
		n.mu.Lock()
		h := n.extra[req.Method]
		n.mu.Unlock()
		if h != nil {
			reply(h(req.Params))
			return
		}
		reply(nil, map[string]any{"code": -32601, "message": "method not found"})
	}
}

func (n *benchNode) call(toHex, data string) (any, map[string]any) {
	revert := map[string]any{"code": 3, "message": "execution reverted"}
	to, err := core.ParseAddress(toHex)
	if err != nil || len(data) < 10 {
		return nil, revert
	}
	arg := func(i int) core.Address {
		if len(data) < 10+64*(i+1) {
			return core.Address{}
		}
		a, _ := core.ParseAddress("0x" + data[10+64*i+24:10+64*(i+1)])
		return a
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.feed != nil && to == n.feed.addr {
		if res, ok := n.feed.answer(data); ok {
			return res, nil
		}
		return nil, revert
	}
	if out, rpcErr, ok := n.defiCall(to, data); ok {
		return out, rpcErr
	}
	switch data[:10] {
	case "0x9061b923", "0x5d78a217": // ENS resolve, reverse
		return n.ensW.ensAnswer(data)
	case "0x313ce567": // decimals()
		if d, ok := n.decimals[to]; ok {
			return "0x" + benchWord(big.NewInt(int64(d))), nil
		}
		return nil, revert
	case "0x70a08231": // balanceOf(address)
		v := n.tokens[to][arg(0)]
		if v == nil {
			v = new(big.Int)
		}
		return "0x" + benchWord(v), nil
	case "0xdd62ed3e": // allowance(owner, spender)
		v := n.allowances[[3]core.Address{to, arg(0), arg(1)}]
		if v == nil {
			v = new(big.Int)
		}
		return "0x" + benchWord(v), nil
	case "0xd06ca61f": // getAmountsOut(uint256,address[])
		in, ok := new(big.Int).SetString(data[10:74], 16)
		if !ok {
			return nil, revert
		}
		out := new(big.Int).Mul(in, big.NewInt(n.quoteNum))
		out.Quo(out, big.NewInt(n.quoteDen))
		out.Add(out, big.NewInt(1))
		return "0x" + benchWord(big.NewInt(32)) + benchWord(big.NewInt(2)) + benchWord(in) + benchWord(out), nil
	}
	if s, ok := n.strs[to][data[:10]]; ok {
		pad := make([]byte, (len(s)+31)/32*32)
		copy(pad, s)
		return "0x" + benchWord(big.NewInt(32)) + benchWord(big.NewInt(int64(len(s)))) + hex.EncodeToString(pad), nil
	}
	return nil, revert
}
