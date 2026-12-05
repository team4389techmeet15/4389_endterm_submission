package sim

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/preflight"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/relay"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

type noopJournal struct{}

func (noopJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (noopJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

func makeVerifiedHeader(num uint64, timestamp uint64, baseFee *big.Int) (*types.Header, read.Head, json.RawMessage) {
	hdr := &types.Header{
		ParentHash: common.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111"),
		Number:     new(big.Int).SetUint64(num),
		GasLimit:   30_000_000,
		Time:       timestamp,
		Difficulty: big.NewInt(0),
		BaseFee:    new(big.Int).Set(baseFee),
	}
	raw, err := json.Marshal(hdr)
	if err != nil {
		panic(err)
	}
	// Attach "hash" field matching hdr.Hash() as Ethereum JSON-RPC nodes do.
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		panic(err)
	}
	h := hdr.Hash()
	m["hash"] = h.Hex()
	fullRaw, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	bf, _ := core.WeiFromBigInt(baseFee)
	head := read.Head{
		Number:     num,
		Hash:       h,
		TimeUnix:   timestamp,
		BaseFeeWei: bf,
	}
	return hdr, head, fullRaw
}

type fakeRelay struct {
	mu           sync.Mutex
	available    bool
	openCount    int
	closeCount   int
	lastURL      string
	lastCorrID   string
	lastScope    string
	lastEndpoint *egress.RPCEndpoint
	sessionTok   string
}

func (r *fakeRelay) Available() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.available
}

func (r *fakeRelay) OpenSession(ep *egress.RPCEndpoint, corrID, scope string) (string, func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.available || ep == nil || ep.Purpose() != egress.PurposeSim {
		return "", func() {}
	}
	tok := r.sessionTok
	if tok == "" {
		tok = "0123456789abcdef0123456789abcdef"
	}
	url := "http://" + relay.ListenAddr + "/s/" + tok
	r.openCount++
	r.lastURL = url
	r.lastCorrID = corrID
	r.lastScope = scope
	r.lastEndpoint = ep
	closed := false
	return url, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if !closed {
			closed = true
			r.closeCount++
		}
	}
}

type fakeSourceCaller struct {
	mu           sync.Mutex
	chainID      core.ChainID
	blockNum     uint64
	headerJSON   json.RawMessage
	blockMissing bool
	accessLists  []types.AccessList
	alCalls      int
	alCallObjs   []map[string]any
	alBlockRefs  []any
	alFail       bool
	// priorityFee is the network's tip suggestion (1 wei when nil); priorityFeeFail makes
	// the simulator fall back to the network's eth_feeHistory median (3 wei).
	priorityFee     *big.Int
	priorityFeeFail bool
}

func (f *fakeSourceCaller) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch method {
	case "eth_chainId":
		return json.RawMessage(fmt.Sprintf(`"%s"`, f.chainID.Hex())), nil
	case "eth_maxPriorityFeePerGas":
		if f.priorityFeeFail {
			return nil, errors.New("method not found")
		}
		tip := f.priorityFee
		if tip == nil {
			tip = big.NewInt(1)
		}
		return json.Marshal(hexutil.EncodeBig(tip))
	case "eth_feeHistory":
		return json.RawMessage(`{"reward":[["0x3"],["0x1"],["0x5"]]}`), nil
	case "eth_getBlockByNumber":
		if f.blockMissing {
			return json.RawMessage(`null`), nil
		}
		return append(json.RawMessage(nil), f.headerJSON...), nil
	case "eth_createAccessList":
		f.alCalls++
		if len(args) >= 1 {
			if m, ok := args[0].(map[string]any); ok {
				f.alCallObjs = append(f.alCallObjs, m)
			}
		}
		if len(args) >= 2 {
			f.alBlockRefs = append(f.alBlockRefs, args[1])
		}
		if f.alFail {
			return nil, errors.New("access list unavailable")
		}
		al := types.AccessList{}
		if len(f.accessLists) > 0 {
			al = f.accessLists[0]
		}
		return json.Marshal(map[string]any{"accessList": al, "gasUsed": "0x5208"})
	default:
		return nil, fmt.Errorf("unexpected source call: %s", method)
	}
}

type fakeAnvilState struct {
	blockNum uint64
	eth      map[core.Address]*big.Int
	nonces   map[core.Address]uint64
	codes    map[core.Address][]byte
	tokens   map[core.Address]map[core.Address]*big.Int
}

func (st *fakeAnvilState) clone() fakeAnvilState {
	cp := fakeAnvilState{
		blockNum: st.blockNum,
		eth:      make(map[core.Address]*big.Int, len(st.eth)),
		nonces:   make(map[core.Address]uint64, len(st.nonces)),
		codes:    make(map[core.Address][]byte, len(st.codes)),
		tokens:   make(map[core.Address]map[core.Address]*big.Int, len(st.tokens)),
	}
	for k, v := range st.eth {
		cp.eth[k] = new(big.Int).Set(v)
	}
	for k, v := range st.nonces {
		cp.nonces[k] = v
	}
	for k, v := range st.codes {
		cp.codes[k] = slices.Clone(v)
	}
	for tok, m := range st.tokens {
		cp.tokens[tok] = make(map[core.Address]*big.Int, len(m))
		for owner, bal := range m {
			cp.tokens[tok][owner] = new(big.Int).Set(bal)
		}
	}
	return cp
}

type fakeAnvil struct {
	mu sync.Mutex

	chainID     core.ChainID
	headerJSON  json.RawMessage
	amsterdam   bool
	baseFee     *big.Int
	priorityFee *big.Int

	state     fakeAnvilState
	snapshots map[string]fakeAnvilState
	nextSnap  int

	impersonated map[core.Address]bool
	receipts     map[common.Hash]anvilReceipt
	nextTxIdx    uint64

	// Test hooks / fault injection
	forkBlockNumOverride    *uint64
	forkHeaderOverride      json.RawMessage
	estimateGasOverride     uint64
	estimateErrCode         int
	estimateErrMsg          string
	estimateErrData         string
	priorityFeeFail         bool
	keepImpersonating       bool
	failRevert              bool
	delayMine               time.Duration
	receiptStatusOverride   *uint64
	receiptGasUsedOverride  *uint64
	receiptEffPriceOverride *big.Int
	mutateAfter             func(st *fakeAnvilState, logs *[]types.Log)
	onSend                  func()
	extraLogs               []types.Log
	funderForRedeem         core.Address
	paymentsForTx           []chain.Payment
	emptyCallTokens         map[core.Address]bool
	unlockedDevAccounts     []core.Address
	impersonateCalls        int
	// batchRevertAt, when set, is the call of an ERC-7821 batch that reverts: an eth_call of a
	// batch prefix that holds it reverts with estimateErrData. batchPrefixes records the
	// length of each prefix asked.
	batchRevertAt *int
	batchPrefixes []int

	// Telemetry
	methods            []string
	lastResetURL       string
	lastResetBlock     uint64
	setCodeCalls       int
	lastSetCodeTarget  core.Address
	lastSetCodeBytes   []byte
	sawEmptyAccessList bool
	warmStorageReads   int
	snapshotCalls      int
	revertCalls        int
}

func newFakeAnvil(chainID core.ChainID, head read.Head, headerJSON json.RawMessage, amsterdam bool) *fakeAnvil {
	return &fakeAnvil{
		chainID:     chainID,
		headerJSON:  headerJSON,
		amsterdam:   amsterdam,
		baseFee:     head.BaseFeeWei.BigInt(),
		priorityFee: big.NewInt(1),
		state: fakeAnvilState{
			blockNum: head.Number,
			eth:      make(map[core.Address]*big.Int),
			nonces:   make(map[core.Address]uint64),
			codes:    make(map[core.Address][]byte),
			tokens:   make(map[core.Address]map[core.Address]*big.Int),
		},
		snapshots:    make(map[string]fakeAnvilState),
		impersonated: make(map[core.Address]bool),
		receipts:     make(map[common.Hash]anvilReceipt),
	}
}

func (a *fakeAnvil) setETH(addr core.Address, wei *big.Int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.state.eth[addr] = new(big.Int).Set(wei)
}

func (a *fakeAnvil) setNonce(addr core.Address, n uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.state.nonces[addr] = n
}

func (a *fakeAnvil) setCode(addr core.Address, code []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.state.codes[addr] = slices.Clone(code)
}

func (a *fakeAnvil) setToken(tok, owner core.Address, bal *big.Int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.tokens[tok] == nil {
		a.state.tokens[tok] = make(map[core.Address]*big.Int)
	}
	a.state.tokens[tok][owner] = new(big.Int).Set(bal)
}

func (a *fakeAnvil) serveHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		JSONRPC string            `json:"jsonrpc"`
		ID      uint64            `json:"id"`
		Method  string            `json:"method"`
		Params  []json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	writeResult := func(res any) {
		raw, _ := json.Marshal(res)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%s}`, req.ID, raw)
	}
	writeRawResult := func(raw json.RawMessage) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%s}`, req.ID, raw)
	}
	writeErr := func(code int, msg, data string) {
		errObj := map[string]any{"code": code, "message": msg}
		if data != "" {
			errObj["data"] = data
		}
		raw, _ := json.Marshal(errObj)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"error":%s}`, req.ID, raw)
	}

	a.mu.Lock()
	a.methods = append(a.methods, req.Method)

	switch req.Method {
	case "eth_chainId":
		cid := a.chainID.Hex()
		a.mu.Unlock()
		writeResult(cid)
		return

	case "anvil_reset":
		var spec struct {
			Forking struct {
				JSONRPCURL  string `json:"jsonRpcUrl"`
				BlockNumber uint64 `json:"blockNumber"`
			} `json:"forking"`
		}
		_ = json.Unmarshal(req.Params[0], &spec)
		a.lastResetURL = spec.Forking.JSONRPCURL
		a.lastResetBlock = spec.Forking.BlockNumber
		a.state.blockNum = spec.Forking.BlockNumber
		a.mu.Unlock()
		writeResult(true)
		return

	case "evm_snapshot":
		a.snapshotCalls++
		a.nextSnap++
		id := fmt.Sprintf("0x%x", a.nextSnap)
		a.snapshots[id] = a.state.clone()
		a.mu.Unlock()
		writeResult(id)
		return

	case "evm_revert":
		a.revertCalls++
		var id string
		_ = json.Unmarshal(req.Params[0], &id)
		if a.failRevert {
			a.mu.Unlock()
			writeResult(false)
			return
		}
		if snap, ok := a.snapshots[id]; ok {
			a.state = snap.clone()
			delete(a.snapshots, id)
			a.mu.Unlock()
			writeResult(true)
			return
		}
		a.mu.Unlock()
		writeResult(false)
		return

	case "eth_blockNumber":
		num := a.state.blockNum
		if a.forkBlockNumOverride != nil {
			num = *a.forkBlockNumOverride
		}
		a.mu.Unlock()
		writeResult(hexutil.EncodeUint64(num))
		return

	case "eth_getBlockByNumber":
		hdr := a.headerJSON
		if len(a.forkHeaderOverride) > 0 {
			hdr = a.forkHeaderOverride
		}
		a.mu.Unlock()
		writeRawResult(hdr)
		return

	case "eth_getBalance":
		var addrStr string
		_ = json.Unmarshal(req.Params[0], &addrStr)
		addr, _ := core.ParseAddress(addrStr)
		bal := a.state.eth[addr]
		if bal == nil {
			bal = big.NewInt(0)
		}
		encoded := hexutil.EncodeBig(bal)
		a.mu.Unlock()
		writeResult(encoded)
		return

	case "eth_getTransactionCount":
		var addrStr string
		_ = json.Unmarshal(req.Params[0], &addrStr)
		addr, _ := core.ParseAddress(addrStr)
		n := a.state.nonces[addr]
		a.mu.Unlock()
		writeResult(hexutil.EncodeUint64(n))
		return

	case "eth_getCode":
		var addrStr string
		_ = json.Unmarshal(req.Params[0], &addrStr)
		addr, _ := core.ParseAddress(addrStr)
		code := slices.Clone(a.state.codes[addr])
		a.mu.Unlock()
		writeResult(hexutil.Encode(code))
		return

	case "eth_getStorageAt":
		a.warmStorageReads++
		a.mu.Unlock()
		writeResult("0x" + strings.Repeat("0", 64))
		return

	case "anvil_setCode":
		var addrStr, codeHex string
		_ = json.Unmarshal(req.Params[0], &addrStr)
		_ = json.Unmarshal(req.Params[1], &codeHex)
		addr, _ := core.ParseAddress(addrStr)
		code, _ := parseHexBytes(codeHex)
		a.state.codes[addr] = code
		a.setCodeCalls++
		a.lastSetCodeTarget = addr
		a.lastSetCodeBytes = slices.Clone(code)
		a.mu.Unlock()
		writeResult(true)
		return

	case "eth_call":
		var callObj struct {
			To   string `json:"to"`
			Data string `json:"data"`
		}
		_ = json.Unmarshal(req.Params[0], &callObj)
		tokAddr, _ := core.ParseAddress(callObj.To)
		if a.emptyCallTokens[tokAddr] {
			a.mu.Unlock()
			writeResult("0x")
			return
		}
		data, _ := parseHexBytes(callObj.Data)
		if a.batchRevertAt != nil && len(data) >= 0xa4 && bytes.Equal(data[:4], build.SelectorExecute[:]) {
			n := int(new(big.Int).SetBytes(data[0x84:0xa4]).Int64())
			a.batchPrefixes = append(a.batchPrefixes, n)
			revertAt, revData := *a.batchRevertAt, a.estimateErrData
			a.mu.Unlock()
			if n > revertAt {
				writeErr(3, "execution reverted", revData)
				return
			}
			writeResult("0x")
			return
		}
		var bal *big.Int
		if len(data) == 36 && bytes.Equal(data[:4], []byte{0x70, 0xa0, 0x82, 0x31}) {
			var owner core.Address
			copy(owner[:], data[16:36])
			if m := a.state.tokens[tokAddr]; m != nil && m[owner] != nil {
				bal = new(big.Int).Set(m[owner])
			}
		}
		if bal == nil {
			bal = big.NewInt(0)
		}
		word := make([]byte, 32)
		bal.FillBytes(word)
		a.mu.Unlock()
		writeResult("0x" + hex.EncodeToString(word))
		return

	case "eth_estimateGas":
		var callObj map[string]any
		_ = json.Unmarshal(req.Params[0], &callObj)
		if al, ok := callObj["accessList"]; ok {
			if slice, ok := al.([]any); ok && len(slice) == 0 {
				a.sawEmptyAccessList = true
			}
		}
		if a.estimateErrCode != 0 {
			code, msg, data := a.estimateErrCode, a.estimateErrMsg, a.estimateErrData
			a.mu.Unlock()
			writeErr(code, msg, data)
			return
		}
		est := a.estimateGasOverride
		if est == 0 {
			est = 21_000
		}
		a.mu.Unlock()
		writeResult(hexutil.EncodeUint64(est))
		return

	case "eth_maxPriorityFeePerGas":
		if a.priorityFeeFail {
			a.mu.Unlock()
			writeErr(-32601, "method not found", "")
			return
		}
		pf := hexutil.EncodeBig(a.priorityFee)
		a.mu.Unlock()
		writeResult(pf)
		return

	case "eth_feeHistory":
		a.mu.Unlock()
		writeResult(map[string]any{
			"reward": [][]string{{"0x3"}, {"0x1"}, {"0x5"}},
		})
		return

	case "eth_accounts":
		out := make([]string, 0, len(a.unlockedDevAccounts))
		for _, acct := range a.unlockedDevAccounts {
			out = append(out, acct.Checksum())
		}
		a.mu.Unlock()
		writeResult(out)
		return

	case "anvil_impersonateAccount":
		var addrStr string
		_ = json.Unmarshal(req.Params[0], &addrStr)
		addr, _ := core.ParseAddress(addrStr)
		a.impersonated[addr] = true
		a.impersonateCalls++
		a.mu.Unlock()
		writeResult(true)
		return

	case "anvil_stopImpersonatingAccount":
		var addrStr string
		_ = json.Unmarshal(req.Params[0], &addrStr)
		addr, _ := core.ParseAddress(addrStr)
		if !a.keepImpersonating {
			delete(a.impersonated, addr)
		}
		a.mu.Unlock()
		writeResult(true)
		return

	case "eth_sendTransaction":
		var txObj struct {
			From                 string `json:"from"`
			To                   string `json:"to"`
			Value                string `json:"value"`
			Data                 string `json:"data"`
			Gas                  string `json:"gas"`
			MaxFeePerGas         string `json:"maxFeePerGas"`
			MaxPriorityFeePerGas string `json:"maxPriorityFeePerGas"`
			Type                 string `json:"type"`
		}
		_ = json.Unmarshal(req.Params[0], &txObj)
		from, _ := core.ParseAddress(txObj.From)
		if !a.impersonated[from] {
			a.mu.Unlock()
			writeErr(-32000, "No Signer available", "")
			return
		}

		a.nextTxIdx++
		txHash := common.BigToHash(new(big.Int).SetUint64(a.nextTxIdx + 0x1000))

		// Execute simulated state changes.
		gasUsed := uint64(21_000)
		if a.estimateGasOverride > 0 {
			gasUsed = a.estimateGasOverride
		}
		if a.receiptGasUsedOverride != nil {
			gasUsed = *a.receiptGasUsedOverride
		}
		effPrice := new(big.Int).Add(a.baseFee, a.priorityFee)
		if a.receiptEffPriceOverride != nil {
			effPrice = new(big.Int).Set(a.receiptEffPriceOverride)
		}
		status := uint64(1)
		if a.receiptStatusOverride != nil {
			status = *a.receiptStatusOverride
		}

		var logs []types.Log
		if status == 1 {
			fee := new(big.Int).Mul(new(big.Int).SetUint64(gasUsed), effPrice)
			if a.state.eth[from] == nil {
				a.state.eth[from] = big.NewInt(0)
			}
			a.state.eth[from] = new(big.Int).Sub(a.state.eth[from], fee)
			a.state.nonces[from]++

			payer := from
			if !a.funderForRedeem.IsZero() {
				payer = a.funderForRedeem
			}
			for _, p := range a.paymentsForTx {
				if p.IsNative() {
					amt := p.Amount.BigInt()
					if a.state.eth[payer] == nil {
						a.state.eth[payer] = big.NewInt(0)
					}
					if a.state.eth[p.To] == nil {
						a.state.eth[p.To] = big.NewInt(0)
					}
					a.state.eth[payer] = new(big.Int).Sub(a.state.eth[payer], amt)
					a.state.eth[p.To] = new(big.Int).Add(a.state.eth[p.To], amt)
					if a.amsterdam && amt.Sign() > 0 {
						logs = append(logs, makeTransferLog(registry.EIP7708System, payer, p.To, amt))
					}
				} else {
					amt := p.Amount.BigInt()
					if a.state.tokens[p.Token] == nil {
						a.state.tokens[p.Token] = make(map[core.Address]*big.Int)
					}
					if a.state.tokens[p.Token][payer] == nil {
						a.state.tokens[p.Token][payer] = big.NewInt(0)
					}
					if a.state.tokens[p.Token][p.To] == nil {
						a.state.tokens[p.Token][p.To] = big.NewInt(0)
					}
					a.state.tokens[p.Token][payer] = new(big.Int).Sub(a.state.tokens[p.Token][payer], amt)
					a.state.tokens[p.Token][p.To] = new(big.Int).Add(a.state.tokens[p.Token][p.To], amt)
					logs = append(logs, makeTransferLog(p.Token, payer, p.To, amt))
				}
			}
			if len(a.extraLogs) > 0 {
				logs = append(logs, a.extraLogs...)
			}
			if a.mutateAfter != nil {
				a.mutateAfter(&a.state, &logs)
			}
		}

		a.receipts[txHash] = anvilReceipt{
			Status:            hexutil.Uint64(status),
			GasUsed:           hexutil.Uint64(gasUsed),
			EffectiveGasPrice: (*hexutil.Big)(effPrice),
			Logs:              logs,
		}
		delay := a.delayMine
		onSend := a.onSend
		if delay == 0 {
			a.state.blockNum++
		} else {
			go func() {
				time.Sleep(delay)
				a.mu.Lock()
				a.state.blockNum++
				a.mu.Unlock()
			}()
		}
		a.mu.Unlock()

		if onSend != nil {
			onSend()
		}
		writeResult(txHash.Hex())
		return

	case "eth_getTransactionReceipt":
		var hashHex string
		_ = json.Unmarshal(req.Params[0], &hashHex)
		h := common.HexToHash(hashHex)
		rec, ok := a.receipts[h]
		a.mu.Unlock()
		if !ok {
			writeRawResult(json.RawMessage(`null`))
			return
		}
		writeResult(rec)
		return

	default:
		a.mu.Unlock()
		writeErr(-32601, "method not found", "")
		return
	}
}

func newLoopbackSimEndpoint(t *testing.T, srv *httptest.Server) *egress.RPCEndpoint {
	t.Helper()
	ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL:  srv.URL,
		Journal: noopJournal{},
	}, egress.PurposeSim)
	if err != nil {
		t.Fatalf("NewRPCEndpointWithPurpose: %v", err)
	}
	t.Cleanup(ep.Close)
	return ep
}

func TestAnvilEndpointValidationRefusesRemoteAndWrongPurpose(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Public HTTPS endpoint MUST be refused for Anvil admin calls.
	remoteEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL:  "https://rpc.example.com/sepolia",
		Journal: noopJournal{},
	}, egress.PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	defer remoteEP.Close()
	if _, err := NewAnvilSimulator(AnvilConfig{
		ChainID:       core.Anvil,
		AnvilEndpoint: remoteEP,
	}); !errors.Is(err, ErrInvalidEndpoint) {
		t.Fatalf("remote HTTPS endpoint accepted for Anvil: %v", err)
	}

	// Wrong purpose (PurposeRPC / PurposeBroadcast) MUST be refused.
	for _, purpose := range []egress.Purpose{egress.PurposeRPC, egress.PurposeBroadcast} {
		ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
			RawURL:  srv.URL,
			Journal: noopJournal{},
		}, purpose)
		if err != nil {
			t.Fatal(err)
		}
		defer ep.Close()
		if _, err := NewAnvilSimulator(AnvilConfig{
			ChainID:       core.Anvil,
			AnvilEndpoint: ep,
		}); !errors.Is(err, ErrInvalidEndpoint) {
			t.Fatalf("purpose %s accepted for Anvil: %v", purpose, err)
		}
	}

	// Mainnet (chain ID 1) MUST be refused.
	loopEP := newLoopbackSimEndpoint(t, srv)
	if _, err := NewAnvilSimulator(AnvilConfig{
		ChainID:       core.Mainnet,
		AnvilEndpoint: loopEP,
	}); !errors.Is(err, core.ErrMainnetRefused) {
		t.Fatalf("Mainnet accepted for Anvil: %v", err)
	}

	// Sepolia without Relay MUST be refused.
	if _, err := NewAnvilSimulator(AnvilConfig{
		ChainID:             core.Sepolia,
		AnvilEndpoint:       loopEP,
		UpstreamSimEndpoint: loopEP,
	}); !errors.Is(err, ErrInvalidEndpoint) {
		t.Fatalf("Sepolia without relay accepted: %v", err)
	}
}

func TestAnvilDevnetSnapshotRevertZeroMutationAndSinglePayments(t *testing.T) {
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	sender, recipient, _, _, _, usdc, tst := testAddresses(t)
	_, head, hdrJSON := makeVerifiedHeader(42, 1_770_000_000, big.NewInt(1))

	for _, tc := range []struct {
		name      string
		amsterdam bool
		payment   chain.Payment
	}{
		{
			name:      "eth_pre_amsterdam",
			amsterdam: false,
			payment:   chain.Payment{ChainID: core.Anvil, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18},
		},
		{
			name:      "eth_amsterdam",
			amsterdam: true,
			payment:   chain.Payment{ChainID: core.Anvil, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18},
		},
		{
			name:      "erc20_usdc",
			amsterdam: true,
			payment:   chain.Payment{ChainID: core.Anvil, From: sender, To: recipient, Asset: "USDC", Token: usdc, Amount: mustUnits(t, "10000000"), Decimals: 6},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fa := newFakeAnvil(core.Anvil, head, hdrJSON, tc.amsterdam)
			fa.setETH(sender, big.NewInt(1_000_000))
			fa.setETH(recipient, big.NewInt(50))
			fa.setNonce(sender, 7)
			fa.setToken(usdc, sender, big.NewInt(50_000_000))
			fa.setToken(tst, sender, big.NewInt(900))
			fa.setToken(usdc, recipient, big.NewInt(100))
			fa.paymentsForTx = []chain.Payment{tc.payment}

			srv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
			defer srv.Close()

			src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
			sim, err := NewAnvilSimulator(AnvilConfig{
				ChainID:       core.Anvil,
				AnvilEndpoint: newLoopbackSimEndpoint(t, srv),
				Source:        src,
				Amsterdam:     tc.amsterdam,
			})
			if err != nil {
				t.Fatal(err)
			}

			payload, err := build.Transfer(tc.payment)
			if err != nil {
				t.Fatal(err)
			}
			res, err := sim.Simulate(context.Background(), Request{
				Payment:   tc.payment,
				Prepared:  preflight.Result{Head: head, Payload: payload},
				Registry:  reg,
				FeeCapWei: big.NewInt(110_000), // MaxTotalFeeWei = 25200 * (2*1 + 2*1) = 100800 <= 110000
			})
			if err != nil {
				t.Fatalf("Simulate failed: %v (diffs=%v)", err, res.Differences)
			}
			if res.Mode != ModeAnvilFork || res.BlockNumber != head.Number || res.BlockHash != head.Hash {
				t.Fatalf("unexpected result metadata: %+v", res)
			}
			if !fa.sawEmptyAccessList {
				t.Error("eth_estimateGas did not include EIP-8037 empty accessList")
			}
			if fa.snapshotCalls != 1 || fa.revertCalls != 1 {
				t.Errorf("expected 1 evm_snapshot and 1 evm_revert on Devnet, got %d/%d", fa.snapshotCalls, fa.revertCalls)
			}
			// Devnet warming MUST be skipped.
			if src.alCalls != 0 {
				t.Errorf("warming ran on Devnet (%d eth_createAccessList calls)", src.alCalls)
			}
			// Verify Devnet state was reverted (zero mutation!).
			if fa.state.blockNum != head.Number || fa.state.nonces[sender] != 7 || fa.state.eth[sender].Cmp(big.NewInt(1_000_000)) != 0 {
				t.Fatalf("Devnet state was mutated after sim: block=%d nonce=%d eth=%v", fa.state.blockNum, fa.state.nonces[sender], fa.state.eth[sender])
			}
			if fa.state.tokens[usdc][sender].Cmp(big.NewInt(50_000_000)) != 0 {
				t.Fatalf("Devnet USDC balance mutated: %v", fa.state.tokens[usdc][sender])
			}
		})
	}
}

func TestAnvilSepoliaRelaySessionAnvilResetAndDT41Warming(t *testing.T) {
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	sender, recipient, _, _, _, _, _ := testAddresses(t)
	usdcTok, _ := reg.BySymbol("USDC")
	_, head, hdrJSON := makeVerifiedHeader(9_000_000, 1_770_000_000, big.NewInt(2))

	pay := chain.Payment{
		ChainID:  core.Sepolia,
		From:     sender,
		To:       recipient,
		Asset:    "USDC",
		Token:    usdcTok.Address,
		Amount:   mustUnits(t, "500000"),
		Decimals: 6,
	}
	payload, err := build.Transfer(pay)
	if err != nil {
		t.Fatal(err)
	}

	fa := newFakeAnvil(core.Sepolia, head, hdrJSON, true)
	fa.setETH(sender, big.NewInt(10_000_000))
	fa.setNonce(sender, 2)
	fa.setToken(usdcTok.Address, sender, big.NewInt(2_000_000))
	fa.setToken(usdcTok.Address, recipient, big.NewInt(100))
	fa.paymentsForTx = []chain.Payment{pay}

	anvilSrv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
	defer anvilSrv.Close()

	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upSrv.Close()

	src := &fakeSourceCaller{
		chainID:     core.Sepolia,
		blockNum:    head.Number,
		headerJSON:  hdrJSON,
		priorityFee: big.NewInt(2), // the network's tip; the fake Anvil suggests 1
		accessLists: []types.AccessList{{
			{
				Address:     common.Address(usdcTok.Address),
				StorageKeys: []common.Hash{common.HexToHash("0x01"), common.HexToHash("0x02")},
			},
		}},
	}
	rel := &fakeRelay{available: true}

	sim, err := NewAnvilSimulator(AnvilConfig{
		ChainID:                core.Sepolia,
		AnvilEndpoint:          newLoopbackSimEndpoint(t, anvilSrv),
		UpstreamSimEndpoint:    newLoopbackSimEndpoint(t, upSrv),
		Relay:                  rel,
		Source:                 src,
		Amsterdam:              true,
		AllowAccessListWarming: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := sim.Simulate(core.WithScope(context.Background(), "turn_sepolia"), Request{
		Payment:       pay,
		Prepared:      preflight.Result{Head: head, Payload: payload},
		Registry:      reg,
		CorrelationID: "corr-sepolia-01",
	})
	if err != nil {
		t.Fatalf("Sepolia Simulate failed: %v", err)
	}
	// The relay files the fork's upstream reads under the scope of the simulation.
	if rel.lastScope != "turn_sepolia" || rel.lastCorrID != "corr-sepolia-01" {
		t.Fatalf("relay session scope %q, correlation %q", rel.lastScope, rel.lastCorrID)
	}
	if res.Mode != ModeAnvilFork || len(res.Warnings) != 0 {
		t.Fatalf("unexpected mode/warnings: %+v", res)
	}
	// The tip is the forked network's suggestion (2), not the local Anvil's (1).
	if res.Fees.PriorityFee.Cmp(big.NewInt(2)) != 0 {
		t.Fatalf("expected the network's priorityFee=2, got %v", res.Fees.PriorityFee)
	}
	if rel.openCount != 1 || rel.closeCount != 1 {
		t.Fatalf("expected relay session opened=1 closed=1, got %d/%d", rel.openCount, rel.closeCount)
	}
	if fa.lastResetURL != rel.lastURL || fa.lastResetBlock != head.Number {
		t.Fatalf("anvil_reset got url=%q block=%d, want url=%q block=%d", fa.lastResetURL, fa.lastResetBlock, rel.lastURL, head.Number)
	}
	if fa.snapshotCalls != 0 {
		t.Errorf("Sepolia should use anvil_reset, not evm_snapshot")
	}
	// DT-41 warming ran eth_createAccessList on upstream with EIP-1898 blockHash pinning and warmed storage slots on Anvil.
	if src.alCalls == 0 || fa.warmStorageReads != 2 {
		t.Errorf("expected DT-41 warming calls>0 and 2 deduplicated storage reads, got alCalls=%d warmSlots=%d", src.alCalls, fa.warmStorageReads)
	}
	wantHash := hexutil.Encode(head.Hash[:])
	for i, ref := range src.alBlockRefs {
		m, ok := ref.(map[string]string)
		if !ok || m["blockHash"] != wantHash {
			t.Errorf("eth_createAccessList[%d] block ref = %#v, want EIP-1898 blockHash %s", i, ref, wantHash)
		}
	}

	// VHA-023: default AnvilConfig (AllowAccessListWarming=false) never sends unsigned
	// payload calldata in eth_createAccessList, while still warming accounts and read-only
	// balanceOf slots.
	srcDefault := &fakeSourceCaller{
		chainID:     core.Sepolia,
		blockNum:    head.Number,
		headerJSON:  hdrJSON,
		accessLists: src.accessLists,
	}
	simDefault, err := NewAnvilSimulator(AnvilConfig{
		ChainID:             core.Sepolia,
		AnvilEndpoint:       newLoopbackSimEndpoint(t, anvilSrv),
		UpstreamSimEndpoint: newLoopbackSimEndpoint(t, upSrv),
		Relay:               rel,
		Source:              srcDefault,
		Amsterdam:           true,
	})
	if err != nil {
		t.Fatal(err)
	}
	beforeSlots := fa.warmStorageReads
	if _, err := simDefault.Simulate(context.Background(), Request{
		Payment:  pay,
		Prepared: preflight.Result{Head: head, Payload: payload},
		Registry: reg,
	}); err != nil {
		t.Fatalf("default Sepolia Simulate failed: %v", err)
	}
	payloadHex := hexutil.Encode(payload.Data)
	sawPayloadInOptIn := false
	for _, obj := range src.alCallObjs {
		if d, _ := obj["data"].(string); d == payloadHex {
			sawPayloadInOptIn = true
		}
	}
	if !sawPayloadInOptIn {
		t.Fatalf("expected AllowAccessListWarming=true to include payload calldata %s in eth_createAccessList", payloadHex)
	}
	if srcDefault.alCalls == 0 || fa.warmStorageReads <= beforeSlots {
		t.Fatalf("expected default DT-41 read-only warming to run, got alCalls=%d warmSlotsDelta=%d", srcDefault.alCalls, fa.warmStorageReads-beforeSlots)
	}
	for i, obj := range srcDefault.alCallObjs {
		data, _ := obj["data"].(string)
		if _, hasFrom := obj["from"]; hasFrom || data == payloadHex || !strings.HasPrefix(data, "0x70a08231") {
			t.Fatalf("AllowAccessListWarming=false sent non-balanceOf call[%d] to eth_createAccessList: %#v", i, obj)
		}
	}

	// Warming errors from eth_createAccessList must be ignored cleanly without failing simulation.
	src.alFail = true
	if _, err := sim.Simulate(context.Background(), Request{
		Payment:  pay,
		Prepared: preflight.Result{Head: head, Payload: payload},
		Registry: reg,
	}); err != nil {
		t.Fatalf("Sepolia Simulate failed when warming eth_createAccessList errored: %v", err)
	}
}

func TestAnvilForkHeadMismatchRevertGasFeeCapAndImpersonationProbe(t *testing.T) {
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	sender, recipient, _, _, _, _, _ := testAddresses(t)
	_, head, hdrJSON := makeVerifiedHeader(10, 1_770_000_000, big.NewInt(10))
	pay := chain.Payment{ChainID: core.Anvil, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18}
	payload, err := build.Transfer(pay)
	if err != nil {
		t.Fatal(err)
	}

	makeSim := func(t *testing.T, fa *fakeAnvil, src read.Caller) *AnvilSimulator {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
		t.Cleanup(srv.Close)
		sim, err := NewAnvilSimulator(AnvilConfig{
			ChainID:       core.Anvil,
			AnvilEndpoint: newLoopbackSimEndpoint(t, srv),
			Source:        src,
		})
		if err != nil {
			t.Fatal(err)
		}
		return sim
	}

	// 1. Fork head mismatch (wrong block number).
	t.Run("fork_head_number_mismatch", func(t *testing.T) {
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, false)
		wrong := uint64(11)
		fa.forkBlockNumOverride = &wrong
		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		sim := makeSim(t, fa, src)
		_, err := sim.Simulate(context.Background(), Request{Payment: pay, Prepared: preflight.Result{Head: head, Payload: payload}, Registry: reg})
		if !errors.Is(err, ErrBlockChanged) {
			t.Fatalf("got %v, want ErrBlockChanged", err)
		}
	})

	// 2. Fork head mismatch (different block hash at same block number).
	t.Run("fork_head_hash_mismatch", func(t *testing.T) {
		_, _, otherHdr := makeVerifiedHeader(10, 1_770_000_999, big.NewInt(10))
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, false)
		fa.forkHeaderOverride = otherHdr
		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		sim := makeSim(t, fa, src)
		_, err := sim.Simulate(context.Background(), Request{Payment: pay, Prepared: preflight.Result{Head: head, Payload: payload}, Registry: reg})
		if !errors.Is(err, ErrBlockChanged) {
			t.Fatalf("got %v, want ErrBlockChanged", err)
		}
	})

	// 3. Revert during eth_estimateGas preserves revert data and never impersonates.
	t.Run("revert_during_estimate", func(t *testing.T) {
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, false)
		fa.setETH(sender, big.NewInt(10_000_000))
		fa.estimateErrCode = 3
		fa.estimateErrMsg = "execution reverted"
		fa.estimateErrData = "0x08c379a0deadbeef"
		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		sim := makeSim(t, fa, src)
		res, err := sim.Simulate(context.Background(), Request{Payment: pay, Prepared: preflight.Result{Head: head, Payload: payload}, Registry: reg})
		if !errors.Is(err, ErrReverted) {
			t.Fatalf("got %v, want ErrReverted", err)
		}
		if hexutil.Encode(res.RevertData) != "0x08c379a0deadbeef" {
			t.Fatalf("unexpected revertData: %x", res.RevertData)
		}
		if slices.Contains(fa.methods, "anvil_impersonateAccount") {
			t.Error("impersonation should not run when eth_estimateGas reverts")
		}
	})

	// 4. Revert during execution (receipt.Status == 0).
	t.Run("revert_in_receipt", func(t *testing.T) {
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, false)
		fa.setETH(sender, big.NewInt(10_000_000))
		zero := uint64(0)
		fa.receiptStatusOverride = &zero
		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		sim := makeSim(t, fa, src)
		_, err := sim.Simulate(context.Background(), Request{Payment: pay, Prepared: preflight.Result{Head: head, Payload: payload}, Registry: reg})
		if !errors.Is(err, ErrReverted) {
			t.Fatalf("got %v, want ErrReverted", err)
		}
	})

	// 5. GasCap exceeded.
	t.Run("gas_cap_exceeded", func(t *testing.T) {
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, false)
		fa.setETH(sender, big.NewInt(10_000_000_000))
		fa.estimateGasOverride = GasCap
		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		sim := makeSim(t, fa, src)
		_, err := sim.Simulate(context.Background(), Request{Payment: pay, Prepared: preflight.Result{Head: head, Payload: payload}, Registry: reg})
		if !errors.Is(err, ErrGasCap) {
			t.Fatalf("got %v, want ErrGasCap", err)
		}
	})

	// 6. RNS-22 FeeCapWei exceeded (never impersonates or sends).
	t.Run("fee_cap_exceeded_rns22", func(t *testing.T) {
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, false)
		fa.setETH(sender, big.NewInt(10_000_000))
		// baseFee=10, priority=1 -> maxFee=2*10+2*1=22; estimate=21000 -> limit=25200 -> maxTotalFee=554400
		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		sim := makeSim(t, fa, src)
		res, err := sim.Simulate(context.Background(), Request{
			Payment:   pay,
			Prepared:  preflight.Result{Head: head, Payload: payload},
			Registry:  reg,
			FeeCapWei: big.NewInt(554_399),
		})
		if !errors.Is(err, ErrFeeCapExceeded) {
			t.Fatalf("got %v, want ErrFeeCapExceeded", err)
		}
		if res.Fees.MaxTotalFeeWei == nil || res.Fees.MaxTotalFeeWei.Cmp(big.NewInt(554_400)) != 0 {
			t.Fatalf("expected MaxTotalFeeWei=554400 in Result, got %v", res.Fees.MaxTotalFeeWei)
		}
		if slices.Contains(fa.methods, "anvil_impersonateAccount") || slices.Contains(fa.methods, "eth_sendTransaction") {
			t.Error("tx should not be impersonated or sent when FeeCapWei is exceeded")
		}
	})

	// 7. Insufficient ETH for gas + value.
	t.Run("insufficient_gas_funds", func(t *testing.T) {
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, false)
		fa.setETH(sender, big.NewInt(500_000)) // needs 529200 + 1000
		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		sim := makeSim(t, fa, src)
		_, err := sim.Simulate(context.Background(), Request{Payment: pay, Prepared: preflight.Result{Head: head, Payload: payload}, Registry: reg})
		if !errors.Is(err, ErrGasFunds) {
			t.Fatalf("got %v, want ErrGasFunds", err)
		}
	})

	// 8. Receipt gas bounds violated (GasUsed > GasLimit & EffectiveGasPrice > MaxFee).
	t.Run("receipt_gas_bounds_violated", func(t *testing.T) {
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, false)
		fa.setETH(sender, big.NewInt(10_000_000))
		fa.paymentsForTx = []chain.Payment{pay}
		overLimit := uint64(30_000)
		fa.receiptGasUsedOverride = &overLimit
		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		sim := makeSim(t, fa, src)
		_, err := sim.Simulate(context.Background(), Request{Payment: pay, Prepared: preflight.Result{Head: head, Payload: payload}, Registry: reg})
		if !errors.Is(err, ErrEffects) {
			t.Fatalf("got %v, want ErrEffects", err)
		}
	})

	// 9. Impersonation left active after anvil_stopImpersonatingAccount -> caught by probe!
	t.Run("impersonation_probe_catches_stuck_account", func(t *testing.T) {
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, false)
		fa.setETH(sender, big.NewInt(10_000_000))
		fa.paymentsForTx = []chain.Payment{pay}
		fa.keepImpersonating = true
		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		sim := makeSim(t, fa, src)
		_, err := sim.Simulate(context.Background(), Request{Payment: pay, Prepared: preflight.Result{Head: head, Payload: payload}, Registry: reg})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("stuck impersonation got %v, want ErrUnavailable", err)
		}
	})

	// 10. Devnet evm_revert returning false fails closed.
	t.Run("devnet_evm_revert_failure_fails_closed", func(t *testing.T) {
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, false)
		fa.setETH(sender, big.NewInt(10_000_000))
		fa.paymentsForTx = []chain.Payment{pay}
		fa.failRevert = true
		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		sim := makeSim(t, fa, src)
		_, err := sim.Simulate(context.Background(), Request{Payment: pay, Prepared: preflight.Result{Head: head, Payload: payload}, Registry: reg})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("failed evm_revert got %v, want ErrUnavailable", err)
		}
	})

	// 11. Disallowed Anvil admin methods (e.g. anvil_setBalance, personal_sign) are refused.
	t.Run("anvil_client_refuses_disallowed_methods", func(t *testing.T) {
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, false)
		srv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
		defer srv.Close()
		client, err := newAnvilRPCClient(newLoopbackSimEndpoint(t, srv))
		if err != nil {
			t.Fatal(err)
		}
		for _, method := range []string{"anvil_setBalance", "personal_sign", "eth_sendRawTransaction", "debug_traceCall"} {
			if _, err := client.call(context.Background(), method); !errors.Is(err, ErrInvalidEndpoint) {
				t.Fatalf("method %q got %v, want ErrInvalidEndpoint", method, err)
			}
		}
		if len(fa.methods) != 0 {
			t.Errorf("disallowed methods made %d network requests, want 0", len(fa.methods))
		}
	})
}

func TestAnvilStallCheckReorgFastFailAndDeferredCheckSource(t *testing.T) {
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	sender, recipient, _, _, _, _, _ := testAddresses(t)
	_, head, hdrJSON := makeVerifiedHeader(50, 1_770_000_000, big.NewInt(1))
	_, _, reorgedHdrJSON := makeVerifiedHeader(50, 1_770_000_123, big.NewInt(1))

	pay := chain.Payment{ChainID: core.Anvil, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18}
	payload, err := build.Transfer(pay)
	if err != nil {
		t.Fatal(err)
	}

	// 1. stallCheck fast-fail during stalled receipt wait.
	t.Run("stall_check_reorg_fast_fail", func(t *testing.T) {
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, false)
		fa.setETH(sender, big.NewInt(10_000_000))
		fa.paymentsForTx = []chain.Payment{pay}
		fa.delayMine = 10 * time.Second // stalls long past stallCheck

		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		fa.onSend = func() {
			src.mu.Lock()
			src.headerJSON = reorgedHdrJSON
			src.mu.Unlock()
		}

		srv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
		defer srv.Close()

		sim, err := NewAnvilSimulator(AnvilConfig{
			ChainID:             core.Anvil,
			AnvilEndpoint:       newLoopbackSimEndpoint(t, srv),
			Source:              src,
			RunTimeout:          10 * time.Second,
			StallCheckInterval:  25 * time.Millisecond,
			ReceiptPollInterval: 5 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}

		start := time.Now()
		res, err := sim.Simulate(context.Background(), Request{Payment: pay, Prepared: preflight.Result{Head: head, Payload: payload}, Registry: reg})
		elapsed := time.Since(start)
		if !errors.Is(err, ErrBlockReplaced) {
			t.Fatalf("stallCheck reorg got %v, want ErrBlockReplaced", err)
		}
		if res.BlockHash != (common.Hash{}) {
			t.Fatalf("expected empty Result on ErrBlockReplaced, got %+v", res)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("stallCheck did not fail fast: took %s", elapsed)
		}
	})

	// 2. Deferred end-of-sim checkSource catches block hash reorg after clean execution.
	t.Run("deferred_check_source_block_reorg", func(t *testing.T) {
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, false)
		fa.setETH(sender, big.NewInt(10_000_000))
		fa.paymentsForTx = []chain.Payment{pay}

		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		fa.onSend = func() {
			src.mu.Lock()
			src.headerJSON = reorgedHdrJSON
			src.mu.Unlock()
		}

		srv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
		defer srv.Close()
		sim, err := NewAnvilSimulator(AnvilConfig{
			ChainID:       core.Anvil,
			AnvilEndpoint: newLoopbackSimEndpoint(t, srv),
			Source:        src,
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := sim.Simulate(context.Background(), Request{Payment: pay, Prepared: preflight.Result{Head: head, Payload: payload}, Registry: reg})
		if !errors.Is(err, ErrBlockReplaced) || res.TxHash != (common.Hash{}) {
			t.Fatalf("deferred reorg got res=%+v err=%v, want empty + ErrBlockReplaced", res, err)
		}
	})

	// 3. Deferred end-of-sim checkSource catches upstream chain ID switch.
	t.Run("deferred_check_source_chain_switch", func(t *testing.T) {
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, false)
		fa.setETH(sender, big.NewInt(10_000_000))
		fa.paymentsForTx = []chain.Payment{pay}

		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		fa.onSend = func() {
			src.mu.Lock()
			src.chainID = core.Mainnet
			src.mu.Unlock()
		}

		srv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
		defer srv.Close()
		sim, err := NewAnvilSimulator(AnvilConfig{
			ChainID:       core.Anvil,
			AnvilEndpoint: newLoopbackSimEndpoint(t, srv),
			Source:        src,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sim.Simulate(context.Background(), Request{Payment: pay, Prepared: preflight.Result{Head: head, Payload: payload}, Registry: reg}); !errors.Is(err, ErrBlockReplaced) {
			t.Fatalf("deferred chain switch got %v, want ErrBlockReplaced", err)
		}
	})
}

func TestAnvilSimulateBatchWithAnvilSetCodeAndAlreadyDelegated(t *testing.T) {
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	sender, recipient, recipient2, _, _, usdc, tst := testAddresses(t)
	_, head, hdrJSON := makeVerifiedHeader(88, 1_770_000_000, big.NewInt(1))

	payments := []chain.Payment{
		{ChainID: core.Anvil, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18},
		{ChainID: core.Anvil, From: sender, To: recipient2, Asset: "USDC", Token: usdc, Amount: mustUnits(t, "250000"), Decimals: 6},
	}
	leg0, err := build.Transfer(payments[0])
	if err != nil {
		t.Fatal(err)
	}
	leg1, err := build.Transfer(payments[1])
	if err != nil {
		t.Fatal(err)
	}
	batchPayload, err := build.Batch(core.Anvil, sender, []chain.Payload{leg0, leg1})
	if err != nil {
		t.Fatal(err)
	}
	wantDesignator := eip7702Designator(registry.FrameworkAddress(registry.EIP7702StatelessDeleGator))

	// Case 1: Undelegated EOA -> calls anvil_setCode and adds EIP7702AuthGas (25,000),
	// then evm_revert leaves Devnet sender code empty!
	t.Run("undelegated_calls_anvil_setCode_and_reverts_devnet", func(t *testing.T) {
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, true)
		fa.estimateGasOverride = 80_000
		fa.setETH(sender, big.NewInt(10_000_000))
		fa.setNonce(sender, 4)
		fa.setToken(usdc, sender, big.NewInt(1_000_000))
		fa.setToken(tst, sender, big.NewInt(500))
		fa.setToken(usdc, recipient2, big.NewInt(10))
		fa.paymentsForTx = payments

		srv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
		defer srv.Close()
		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		sim, err := NewAnvilSimulator(AnvilConfig{
			ChainID:       core.Anvil,
			AnvilEndpoint: newLoopbackSimEndpoint(t, srv),
			Source:        src,
			Amsterdam:     true,
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := sim.SimulateBatch(context.Background(), BatchRequest{
			Payments: payments,
			Prepared: preflight.BatchResult{Head: head, Payload: batchPayload, LegPayloads: []chain.Payload{leg0, leg1}},
			Registry: reg,
		})
		if err != nil {
			t.Fatalf("SimulateBatch failed: %v (diffs=%v)", err, res.Differences)
		}
		if fa.setCodeCalls != 1 || fa.lastSetCodeTarget != sender || !bytes.Equal(fa.lastSetCodeBytes, wantDesignator) {
			t.Fatalf("anvil_setCode mismatch: calls=%d target=%s bytes=%x", fa.setCodeCalls, fa.lastSetCodeTarget, fa.lastSetCodeBytes)
		}
		// Estimate must include EIP7702AuthGas (80000 + 25000 = 105000).
		if res.Fees.GasEstimate != 80_000+EIP7702AuthGas {
			t.Fatalf("expected GasEstimate=%d, got %d", 80_000+EIP7702AuthGas, res.Fees.GasEstimate)
		}
		// Devnet evm_revert restored sender's code back to empty!
		if len(fa.state.codes[sender]) != 0 {
			t.Fatalf("Devnet sender code mutated after SimulateBatch: %x", fa.state.codes[sender])
		}
	})

	// Case 2: Already delegated sender -> does NOT call anvil_setCode or add EIP7702AuthGas.
	t.Run("already_delegated_skips_anvil_setCode", func(t *testing.T) {
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, true)
		fa.estimateGasOverride = 80_000
		fa.setETH(sender, big.NewInt(10_000_000))
		fa.setCode(sender, wantDesignator)
		fa.setToken(usdc, sender, big.NewInt(1_000_000))
		fa.setToken(tst, sender, big.NewInt(500))
		fa.paymentsForTx = payments

		srv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
		defer srv.Close()
		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		sim, err := NewAnvilSimulator(AnvilConfig{
			ChainID:       core.Anvil,
			AnvilEndpoint: newLoopbackSimEndpoint(t, srv),
			Source:        src,
			Amsterdam:     true,
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := sim.SimulateBatch(context.Background(), BatchRequest{
			Payments: payments,
			Prepared: preflight.BatchResult{Head: head, Payload: batchPayload},
			Registry: reg,
		})
		if err != nil {
			t.Fatalf("SimulateBatch (already delegated) failed: %v", err)
		}
		if fa.setCodeCalls != 0 {
			t.Errorf("expected zero anvil_setCode calls when already delegated, got %d", fa.setCodeCalls)
		}
		if res.Fees.GasEstimate != 80_000 {
			t.Errorf("expected GasEstimate=80000 without authGas, got %d", res.Fees.GasEstimate)
		}
	})
}

func TestAnvilSimulateRedemptionWithFunder(t *testing.T) {
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	_, recipient, recipient2, owner, session, usdc, tst := testAddresses(t)
	_, head, hdrJSON := makeVerifiedHeader(99, 1_770_000_000, big.NewInt(1))

	nonce0 := core.ZeroUnits()
	salt1 := core.UnitsFromUint64(1)
	salt2 := core.UnitsFromUint64(2)

	grantETH := build.Grant{
		Owner:      owner,
		Session:    session,
		Recipients: []core.Address{recipient},
		Total:      mustUnits(t, "5000"),
		Start:      1_700_000_000,
		Expiry:     1_900_000_000,
		Nonce:      &nonce0,
		Salt:       &salt1,
	}
	delETH, err := grantETH.Delegation()
	if err != nil {
		t.Fatal(err)
	}
	delETH.Signature = bytes.Repeat([]byte{0xab}, 65)

	grantUSDC := build.Grant{
		Owner:      owner,
		Session:    session,
		Token:      usdc,
		Recipients: []core.Address{recipient2},
		Total:      mustUnits(t, "500000"),
		Start:      1_700_000_000,
		Expiry:     1_900_000_000,
		Nonce:      &nonce0,
		Salt:       &salt2,
	}
	delUSDC, err := grantUSDC.Delegation()
	if err != nil {
		t.Fatal(err)
	}
	delUSDC.Signature = bytes.Repeat([]byte{0xcd}, 65)

	payETH := chain.Payment{ChainID: core.Anvil, From: owner, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18}
	payUSDC := chain.Payment{ChainID: core.Anvil, From: owner, To: recipient2, Asset: "USDC", Token: usdc, Amount: mustUnits(t, "250000"), Decimals: 6}

	legETH, _ := build.Transfer(payETH)
	legUSDC, _ := build.Transfer(payUSDC)
	redPayload, err := build.RedeemBatch([]build.Redemption{
		{Grant: grantETH, Delegation: delETH, Payment: legETH},
		{Grant: grantUSDC, Delegation: delUSDC, Payment: legUSDC},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Sanity-check independent decode.
	if reds, err := decode.RedeemAll(redPayload.Data); err != nil || len(reds) != 2 {
		t.Fatalf("decode.RedeemAll failed: %v", err)
	}

	designator := eip7702Designator(registry.FrameworkAddress(registry.EIP7702StatelessDeleGator))
	dm := registry.FrameworkAddress(registry.DelegationManager)
	enforcer := registry.FrameworkAddress(registry.NativeTokenPeriodTransferEnforcer)

	setupRedeemAnvil := func() *fakeAnvil {
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, true)
		fa.estimateGasOverride = 120_000
		fa.setETH(session, big.NewInt(10_000_000))
		fa.setNonce(session, 1)
		fa.setToken(usdc, session, big.NewInt(77))
		fa.setToken(tst, session, big.NewInt(88))

		fa.setETH(owner, big.NewInt(5_000_000))
		fa.setNonce(owner, 15)
		fa.setCode(owner, designator)
		fa.setToken(usdc, owner, big.NewInt(1_000_000))
		fa.setToken(tst, owner, big.NewInt(900))

		fa.funderForRedeem = owner
		fa.paymentsForTx = []chain.Payment{payETH, payUSDC}
		fa.extraLogs = []types.Log{
			{Address: common.Address(dm), Topics: []common.Hash{}, Data: []byte{}},
			{Address: common.Address(enforcer), Topics: []common.Hash{}, Data: []byte{}},
		}
		return fa
	}

	// Clean redemption batch passes.
	t.Run("clean_redemption_batch_passes", func(t *testing.T) {
		fa := setupRedeemAnvil()
		srv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
		defer srv.Close()
		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		sim, err := NewAnvilSimulator(AnvilConfig{
			ChainID:       core.Anvil,
			AnvilEndpoint: newLoopbackSimEndpoint(t, srv),
			Source:        src,
			Amsterdam:     true,
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := sim.SimulateRedemptionBatch(context.Background(), RedemptionRequest{
			Payments: []chain.Payment{payETH, payUSDC},
			Prepared: preflight.RedemptionResult{Head: head, Payload: redPayload},
			Registry: reg,
			Funder:   owner,
		})
		if err != nil {
			t.Fatalf("SimulateRedemptionBatch failed: %v (diffs=%v)", err, res.Differences)
		}
		if res.Effects.FunderBefore == nil || res.Effects.FunderAfter == nil {
			t.Fatal("expected FunderBefore and FunderAfter in Result.Effects")
		}
		if res.Effects.FunderAfter.Nonce != 15 {
			t.Errorf("owner nonce changed: %d", res.Effects.FunderAfter.Nonce)
		}
	})

	// Hidden drain on the owner's second token (DAI) caught by SimulateRedemption.
	t.Run("hidden_owner_token_drain_rejected", func(t *testing.T) {
		fa := setupRedeemAnvil()
		fa.mutateAfter = func(st *fakeAnvilState, _ *[]types.Log) {
			st.tokens[tst][owner] = big.NewInt(899)
		}
		srv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
		defer srv.Close()
		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		sim, err := NewAnvilSimulator(AnvilConfig{
			ChainID:       core.Anvil,
			AnvilEndpoint: newLoopbackSimEndpoint(t, srv),
			Source:        src,
			Amsterdam:     true,
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := sim.SimulateRedemption(context.Background(), RedemptionRequest{
			Payments: []chain.Payment{payETH, payUSDC},
			Prepared: preflight.RedemptionResult{Head: head, Payload: redPayload},
			Registry: reg,
			Funder:   owner,
		})
		if !errors.Is(err, ErrEffects) || !slices.Contains(Kinds(res.Differences), KindSenderTokens) {
			t.Fatalf("owner hidden drain got err=%v diffs=%v, want ErrEffects+KindSenderTokens", err, res.Differences)
		}
	})
}

func TestAnvilEndToEndNegativeEffects(t *testing.T) {
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	sender, recipient, recipient2, _, _, usdc, tst := testAddresses(t)
	_, head, hdrJSON := makeVerifiedHeader(120, 1_770_000_000, big.NewInt(1))

	usdcPay := chain.Payment{ChainID: core.Anvil, From: sender, To: recipient, Asset: "USDC", Token: usdc, Amount: mustUnits(t, "10000000"), Decimals: 6}
	usdcPayload, _ := build.Transfer(usdcPay)

	for _, tc := range []struct {
		name     string
		mutate   func(st *fakeAnvilState, logs *[]types.Log)
		wantKind DifferenceKind
	}{
		{
			name: "hidden_second_token_drain",
			mutate: func(st *fakeAnvilState, _ *[]types.Log) {
				st.tokens[tst][sender] = big.NewInt(899)
			},
			wantKind: KindSenderTokens,
		},
		{
			name: "fee_on_transfer_deflation",
			mutate: func(st *fakeAnvilState, _ *[]types.Log) {
				// Credit 9,999,999 instead of 10,000,000.
				st.tokens[usdc][recipient] = big.NewInt(10_000_099)
			},
			wantKind: KindRecipient,
		},
		{
			name: "rns24_unrequested_approval_log",
			mutate: func(_ *fakeAnvilState, logs *[]types.Log) {
				*logs = append(*logs, makeApprovalLog(usdc, sender, recipient2, big.NewInt(1_000_000_000)))
			},
			wantKind: KindLogs,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fa := newFakeAnvil(core.Anvil, head, hdrJSON, true)
			fa.setETH(sender, big.NewInt(10_000_000))
			fa.setToken(usdc, sender, big.NewInt(50_000_000))
			fa.setToken(tst, sender, big.NewInt(900))
			fa.setToken(usdc, recipient, big.NewInt(100))
			fa.paymentsForTx = []chain.Payment{usdcPay}
			fa.mutateAfter = tc.mutate

			srv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
			defer srv.Close()
			src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
			sim, err := NewAnvilSimulator(AnvilConfig{
				ChainID:       core.Anvil,
				AnvilEndpoint: newLoopbackSimEndpoint(t, srv),
				Source:        src,
				Amsterdam:     true,
			})
			if err != nil {
				t.Fatal(err)
			}
			res, err := sim.Simulate(context.Background(), Request{
				Payment:  usdcPay,
				Prepared: preflight.Result{Head: head, Payload: usdcPayload},
				Registry: reg,
			})
			if !errors.Is(err, ErrEffects) || !slices.Contains(Kinds(res.Differences), tc.wantKind) {
				t.Fatalf("got err=%v diffs=%v, want ErrEffects+%s", err, res.Differences, tc.wantKind)
			}
		})
	}
}

func TestAnvilSepoliaWithRealRelayServerWhenPortAvailable(t *testing.T) {
	srv := relay.Start()
	defer srv.Close()
	if !srv.Available() {
		t.Skipf("port %s busy in environment: %s", relay.ListenAddr, srv.UnavailableReason())
	}

	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	sender, recipient, _, _, _, _, _ := testAddresses(t)
	_, head, hdrJSON := makeVerifiedHeader(7_777_777, 1_770_000_000, big.NewInt(1))

	var upstreamHits atomic.Int32
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		type jreq struct {
			ID     uint64 `json:"id"`
			Method string `json:"method"`
		}
		handleOne := func(req jreq) map[string]any {
			var res any
			switch req.Method {
			case "eth_chainId":
				res = "0xaa36a7"
			case "eth_getBlockByNumber":
				res = hdrJSON
			case "eth_createAccessList":
				res = map[string]any{"accessList": []any{}, "gasUsed": "0x5208"}
			default:
				res = "0x0"
			}
			return map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res}
		}
		var raw json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		trimmed := bytes.TrimSpace(raw)
		w.Header().Set("Content-Type", "application/json")
		if len(trimmed) > 0 && trimmed[0] == '[' {
			var batch []jreq
			_ = json.Unmarshal(trimmed, &batch)
			out := make([]map[string]any, len(batch))
			for i, item := range batch {
				out[i] = handleOne(item)
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		var single jreq
		_ = json.Unmarshal(trimmed, &single)
		_ = json.NewEncoder(w).Encode(handleOne(single))
	}))
	defer upSrv.Close()

	pay := chain.Payment{ChainID: core.Sepolia, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18}
	payload, _ := build.Transfer(pay)

	fa := newFakeAnvil(core.Sepolia, head, hdrJSON, true)
	fa.setETH(sender, big.NewInt(10_000_000))
	fa.paymentsForTx = []chain.Payment{pay}
	anvilSrv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
	defer anvilSrv.Close()

	sim, err := NewAnvilSimulator(AnvilConfig{
		ChainID:             core.Sepolia,
		AnvilEndpoint:       newLoopbackSimEndpoint(t, anvilSrv),
		UpstreamSimEndpoint: newLoopbackSimEndpoint(t, upSrv),
		Relay:               srv,
		Amsterdam:           true,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := sim.Simulate(context.Background(), Request{
		Payment:  pay,
		Prepared: preflight.Result{Head: head, Payload: payload},
		Registry: reg,
	})
	if err != nil {
		t.Fatalf("real relay Sepolia sim failed: %v", err)
	}
	if res.Mode != ModeAnvilFork || !isValidRelaySessionURL(fa.lastResetURL) {
		t.Fatalf("unexpected mode=%s resetURL=%q", res.Mode, fa.lastResetURL)
	}
	if upstreamHits.Load() == 0 {
		t.Error("expected upstream RPC hits via checkSource/warming")
	}
}

func TestAnvilSimulatorSkipsUndeployedOptionalTokensOnAnvilOnly(t *testing.T) {
	ctx := context.Background()
	regAnvil, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	usdcTok, ok := regAnvil.BySymbol("USDC")
	if !ok {
		t.Fatal("USDC missing from anvil registry")
	}

	sender := mustAddr(t, "0x1111111111111111111111111111111111111111")
	recipient := mustAddr(t, "0x2222222222222222222222222222222222222222")
	_, head, hdrJSON := makeVerifiedHeader(10, 1791294820, big.NewInt(1))

	t.Run("stock anvil ETH transfer succeeds with undeployed mock tokens", func(t *testing.T) {
		pay := chain.Payment{ChainID: core.Anvil, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18}
		payload, err := build.Transfer(pay)
		if err != nil {
			t.Fatal(err)
		}
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, true)
		fa.setETH(sender, big.NewInt(10_000_000))
		fa.emptyCallTokens = undeployedTokens(regAnvil)
		fa.paymentsForTx = []chain.Payment{pay}
		srv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
		defer srv.Close()

		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		sim, err := NewAnvilSimulator(AnvilConfig{
			ChainID:       core.Anvil,
			AnvilEndpoint: newLoopbackSimEndpoint(t, srv),
			Source:        src,
			Amsterdam:     true,
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := sim.Simulate(ctx, Request{
			Payment:  pay,
			Prepared: preflight.Result{Head: head, Payload: payload},
			Registry: regAnvil,
		})
		if err != nil {
			t.Fatalf("expected stock anvil ETH transfer to succeed, got %v", err)
		}
		if res.Mode != ModeAnvilFork || len(res.Effects.SenderBefore.Tokens) != 0 {
			t.Fatalf("unexpected result: mode=%s tokens=%v", res.Mode, res.Effects.SenderBefore.Tokens)
		}
	})

	t.Run("deployed token returning empty balanceOf still fails closed", func(t *testing.T) {
		pay := chain.Payment{ChainID: core.Anvil, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18}
		payload, err := build.Transfer(pay)
		if err != nil {
			t.Fatal(err)
		}
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, true)
		fa.setETH(sender, big.NewInt(10_000_000))
		fa.emptyCallTokens = map[core.Address]bool{usdcTok.Address: true}
		fa.state.codes[usdcTok.Address] = []byte{0x60, 0x00}
		fa.paymentsForTx = []chain.Payment{pay}
		srv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
		defer srv.Close()

		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		sim, err := NewAnvilSimulator(AnvilConfig{
			ChainID:       core.Anvil,
			AnvilEndpoint: newLoopbackSimEndpoint(t, srv),
			Source:        src,
			Amsterdam:     true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sim.Simulate(ctx, Request{
			Payment:  pay,
			Prepared: preflight.Result{Head: head, Payload: payload},
			Registry: regAnvil,
		}); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("deployed broken token must fail closed with ErrUnavailable, got %v", err)
		}
	})

	t.Run("paid undeployed token still fails closed on anvil", func(t *testing.T) {
		pay := chain.Payment{ChainID: core.Anvil, From: sender, To: recipient, Asset: "USDC", Token: usdcTok.Address, Amount: mustUnits(t, "1000"), Decimals: usdcTok.Decimals}
		payload, err := build.Transfer(pay)
		if err != nil {
			t.Fatal(err)
		}
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, true)
		fa.setETH(sender, big.NewInt(10_000_000))
		fa.emptyCallTokens = map[core.Address]bool{usdcTok.Address: true}
		fa.paymentsForTx = []chain.Payment{pay}
		srv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
		defer srv.Close()

		src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
		sim, err := NewAnvilSimulator(AnvilConfig{
			ChainID:       core.Anvil,
			AnvilEndpoint: newLoopbackSimEndpoint(t, srv),
			Source:        src,
			Amsterdam:     true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sim.Simulate(ctx, Request{
			Payment:  pay,
			Prepared: preflight.Result{Head: head, Payload: payload},
			Registry: regAnvil,
		}); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("paid undeployed token must fail closed with ErrUnavailable, got %v", err)
		}
	})

	t.Run("sepolia never skips undeployed registered tokens", func(t *testing.T) {
		regSep, err := registry.Load(core.Sepolia)
		if err != nil {
			t.Fatal(err)
		}
		sepUSDC, ok := regSep.BySymbol("USDC")
		if !ok {
			t.Fatal("USDC missing from sepolia registry")
		}
		pay := chain.Payment{ChainID: core.Sepolia, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18}
		payload, err := build.Transfer(pay)
		if err != nil {
			t.Fatal(err)
		}
		upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     uint64 `json:"id"`
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.Method {
			case "eth_chainId":
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": core.Sepolia.Hex()})
			case "eth_getBlockByNumber":
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": hdrJSON})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "unsupported"}})
			}
		}))
		defer upSrv.Close()
		relaySrv := relay.Start()
		defer func() { _ = relaySrv.Close() }()

		fa := newFakeAnvil(core.Sepolia, head, hdrJSON, true)
		fa.setETH(sender, big.NewInt(10_000_000))
		fa.emptyCallTokens = map[core.Address]bool{sepUSDC.Address: true}
		fa.paymentsForTx = []chain.Payment{pay}
		anvilSrv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
		defer anvilSrv.Close()

		sim, err := NewAnvilSimulator(AnvilConfig{
			ChainID:             core.Sepolia,
			AnvilEndpoint:       newLoopbackSimEndpoint(t, anvilSrv),
			UpstreamSimEndpoint: newLoopbackSimEndpoint(t, upSrv),
			Relay:               relaySrv,
			Amsterdam:           true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sim.Simulate(ctx, Request{
			Payment:  pay,
			Prepared: preflight.Result{Head: head, Payload: payload},
			Registry: regSep,
		}); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("sepolia must never skip missing registered tokens, got %v", err)
		}
	})
}

func TestAnvilSimulatorHandlesUnlockedLocalDevAccount(t *testing.T) {
	ctx := context.Background()
	regAnvil, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	sender := mustAddr(t, "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266")
	recipient := mustAddr(t, "0x70997970C51812dc3A010C7d01b50e0d17dc79C8")
	_, head, hdrJSON := makeVerifiedHeader(10, 1791294820, big.NewInt(1))

	pay := chain.Payment{ChainID: core.Anvil, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18}
	payload, err := build.Transfer(pay)
	if err != nil {
		t.Fatal(err)
	}

	fa := newFakeAnvil(core.Anvil, head, hdrJSON, true)
	fa.setETH(sender, big.NewInt(10_000_000))
	fa.unlockedDevAccounts = []core.Address{sender}
	// Unlocked local dev accounts accept eth_sendTransaction even without impersonation.
	fa.impersonated[sender] = true
	fa.keepImpersonating = true
	fa.paymentsForTx = []chain.Payment{pay}
	srv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
	defer srv.Close()

	src := &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}
	sim, err := NewAnvilSimulator(AnvilConfig{
		ChainID:       core.Anvil,
		AnvilEndpoint: newLoopbackSimEndpoint(t, srv),
		Source:        src,
		Amsterdam:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := sim.Simulate(ctx, Request{
		Payment:  pay,
		Prepared: preflight.Result{Head: head, Payload: payload},
		Registry: regAnvil,
	})
	if err != nil {
		t.Fatalf("expected unlocked Anvil dev account simulation to succeed, got %v", err)
	}
	if res.Mode != ModeAnvilFork || fa.impersonateCalls != 0 {
		t.Fatalf("unexpected mode=%s impersonateCalls=%d (want 0)", res.Mode, fa.impersonateCalls)
	}
}

func TestProbeAnvil(t *testing.T) {
	ctx := t.Context()
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ ID uint64 }
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": "0x7a69"})
	}))
	defer healthy.Close()
	if err := ProbeAnvil(ctx, newLoopbackSimEndpoint(t, healthy)); err != nil {
		t.Fatalf("healthy simulator: %v", err)
	}

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ ID uint64 }
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "no"}})
	}))
	defer failing.Close()
	if err := ProbeAnvil(ctx, newLoopbackSimEndpoint(t, failing)); !errors.Is(err, ErrUnavailable) || !errors.Is(err, ErrAnvilUnreachable) {
		t.Fatalf("simulator answering an error: %v", err)
	}

	closed := httptest.NewServer(http.NotFoundHandler())
	closedEP := newLoopbackSimEndpoint(t, closed)
	closed.Close()
	if err := ProbeAnvil(ctx, closedEP); !errors.Is(err, ErrUnavailable) || !errors.Is(err, ErrAnvilUnreachable) {
		t.Fatalf("closed simulator port: %v", err)
	}

	if err := ProbeAnvil(ctx, nil); !errors.Is(err, ErrInvalidEndpoint) {
		t.Fatalf("missing endpoint: %v", err)
	}
}

// A revert names the call that reverted. In an atomic batch it is the call that ends the
// shortest reverting prefix of the batch, found with eth_call on the same fork; a plain
// transfer is call 0 without any prefix call; a batch with no reverting prefix, or one that
// reverts only once mined, names no call. The revert data reaches the error for the decoder.
func TestAnvilRevertNamesTheFailingCall(t *testing.T) {
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	sender, recipient, recipient2, _, _, usdc, _ := testAddresses(t)
	_, head, hdrJSON := makeVerifiedHeader(88, 1_770_000_000, big.NewInt(1))
	payments := []chain.Payment{
		{ChainID: core.Anvil, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18},
		{ChainID: core.Anvil, From: sender, To: recipient2, Asset: "USDC", Token: usdc, Amount: mustUnits(t, "250000"), Decimals: 6},
		{ChainID: core.Anvil, From: sender, To: recipient2, Asset: "ETH", Amount: mustUnits(t, "2000"), Decimals: 18},
	}
	legs := make([]chain.Payload, len(payments))
	for i, p := range payments {
		if legs[i], err = build.Transfer(p); err != nil {
			t.Fatal(err)
		}
	}
	batchPayload, err := build.Batch(core.Anvil, sender, legs)
	if err != nil {
		t.Fatal(err)
	}
	revData := hexutil.Encode(errorData("ERC20: transfer amount exceeds balance"))
	newSim := func(t *testing.T, fa *fakeAnvil) *AnvilSimulator {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
		t.Cleanup(srv.Close)
		s, err := NewAnvilSimulator(AnvilConfig{ChainID: core.Anvil, AnvilEndpoint: newLoopbackSimEndpoint(t, srv),
			Source: &fakeSourceCaller{chainID: core.Anvil, blockNum: head.Number, headerJSON: hdrJSON}})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	newAnvil := func(revertAt *int, estimateReverts bool) *fakeAnvil {
		fa := newFakeAnvil(core.Anvil, head, hdrJSON, false)
		fa.setETH(sender, big.NewInt(10_000_000))
		fa.setToken(usdc, sender, big.NewInt(1_000_000))
		fa.batchRevertAt = revertAt
		fa.estimateErrData = revData
		if estimateReverts {
			fa.estimateErrCode, fa.estimateErrMsg = 3, "execution reverted"
		}
		return fa
	}
	batch := func(t *testing.T, fa *fakeAnvil) (Result, *CallRevertError) {
		t.Helper()
		res, err := newSim(t, fa).SimulateBatch(context.Background(), BatchRequest{
			Payments: payments, Registry: reg,
			Prepared: preflight.BatchResult{Head: head, Payload: batchPayload, LegPayloads: legs},
		})
		var revert *CallRevertError
		if !errors.As(err, &revert) || !errors.Is(err, ErrReverted) {
			t.Fatalf("batch got %v, want a CallRevertError", err)
		}
		return res, revert
	}

	t.Run("batch_second_call", func(t *testing.T) {
		second := 1
		fa := newAnvil(&second, true)
		res, revert := batch(t, fa)
		if revert.Index != 1 || hexutil.Encode(revert.Data) != revData || DecodeRevert(revert.Data) != RevertInsufficientBalance ||
			hexutil.Encode(res.RevertData) != revData {
			t.Fatalf("revert %+v, result data %x", revert, res.RevertData)
		}
		if !slices.Equal(fa.batchPrefixes, []int{1, 2}) || slices.Contains(fa.methods, "anvil_impersonateAccount") {
			t.Fatalf("prefixes %v, methods %v", fa.batchPrefixes, fa.methods)
		}
		if strings.Contains(revert.Error(), "ERC20") || strings.Contains(revert.Error(), revData[2:]) {
			t.Fatalf("the error text holds the revert: %q", revert.Error())
		}
	})
	t.Run("batch_without_a_reverting_prefix", func(t *testing.T) {
		none := 99
		fa := newAnvil(&none, true)
		if _, revert := batch(t, fa); revert.Index != -1 || !slices.Equal(fa.batchPrefixes, []int{1, 2, 3}) {
			t.Fatalf("revert %+v, prefixes %v", revert, fa.batchPrefixes)
		}
	})
	t.Run("batch_reverts_once_mined", func(t *testing.T) {
		first := 0
		fa := newAnvil(&first, false)
		zero := uint64(0)
		fa.receiptStatusOverride = &zero
		if _, revert := batch(t, fa); revert.Index != -1 || len(revert.Data) != 0 || len(fa.batchPrefixes) != 0 {
			t.Fatalf("revert %+v, prefixes %v", revert, fa.batchPrefixes)
		}
	})
	single := func(t *testing.T, fa *fakeAnvil) *CallRevertError {
		t.Helper()
		payload, err := build.Transfer(payments[1])
		if err != nil {
			t.Fatal(err)
		}
		_, err = newSim(t, fa).Simulate(context.Background(), Request{Payment: payments[1], Registry: reg,
			Prepared: preflight.Result{Head: head, Payload: payload}})
		var revert *CallRevertError
		if !errors.As(err, &revert) {
			t.Fatalf("single got %v, want a CallRevertError", err)
		}
		return revert
	}
	t.Run("single_in_estimate", func(t *testing.T) {
		fa := newAnvil(nil, true)
		if revert := single(t, fa); revert.Index != 0 || DecodeRevert(revert.Data) != RevertInsufficientBalance || len(fa.batchPrefixes) != 0 {
			t.Fatalf("revert %+v, prefixes %v", revert, fa.batchPrefixes)
		}
	})
	t.Run("single_once_mined", func(t *testing.T) {
		fa := newAnvil(nil, false)
		zero := uint64(0)
		fa.receiptStatusOverride = &zero
		if revert := single(t, fa); revert.Index != 0 || len(revert.Data) != 0 {
			t.Fatalf("revert %+v", revert)
		}
	})
	// Anvil puts a contract's revert text in the message, so a contract can write "insufficient
	// funds" there. Code 3 or revert data make it a revert whose data reaches the decoder, and
	// only an error with neither is the sender's shortage of ETH.
	contractText := hexutil.Encode(errorData("insufficient funds"))
	for name, change := range map[string]func(*fakeAnvil){
		"contract_text_with_code_3": func(fa *fakeAnvil) {
			fa.estimateErrMsg, fa.estimateErrData = "execution reverted: insufficient funds", contractText
		},
		"contract_data_without_code_3": func(fa *fakeAnvil) {
			fa.estimateErrCode, fa.estimateErrMsg, fa.estimateErrData = -32603, "insufficient funds", contractText
		},
	} {
		t.Run(name, func(t *testing.T) {
			fa := newAnvil(nil, true)
			change(fa)
			if revert := single(t, fa); revert.Index != 0 || hexutil.Encode(revert.Data) != contractText || DecodeRevert(revert.Data) != RevertOther {
				t.Fatalf("revert %+v", revert)
			}
		})
	}
	t.Run("sender_without_eth", func(t *testing.T) {
		fa := newAnvil(nil, true)
		fa.estimateErrCode, fa.estimateErrMsg, fa.estimateErrData = -32003, "insufficient funds for gas * price + value: have 0 want 1", ""
		payload, err := build.Transfer(payments[1])
		if err != nil {
			t.Fatal(err)
		}
		_, err = newSim(t, fa).Simulate(context.Background(), Request{Payment: payments[1], Registry: reg,
			Prepared: preflight.Result{Head: head, Payload: payload}})
		if !errors.Is(err, ErrGasFunds) || errors.Is(err, ErrReverted) {
			t.Fatalf("got %v, want ErrGasFunds", err)
		}
	})
}

// Without eth_maxPriorityFeePerGas the tip is the median of the network's recent rewards.
func TestFeeHistoryMedianIsTheMiddleReward(t *testing.T) {
	tip, err := feeHistoryMedian(context.Background(), (&fakeSourceCaller{}).Call, 7)
	if err != nil || tip.Cmp(big.NewInt(3)) != 0 {
		t.Fatalf("median of [3, 1, 5] = %v, %v; want 3", tip, err)
	}
}
