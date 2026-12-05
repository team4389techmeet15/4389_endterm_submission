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
	"sync"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/preflight"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

type fakeSimV1RPC struct {
	mu sync.Mutex

	chainID     core.ChainID
	headerJSON  json.RawMessage
	amsterdam   bool
	baseFee     *big.Int
	priorityFee *big.Int

	eth    map[core.Address]*big.Int
	nonces map[core.Address]uint64
	codes  map[core.Address][]byte
	tokens map[core.Address]map[core.Address]*big.Int

	// Post-tx token balances returned by eth_simulateV1 calls[1..K].
	postTokens map[core.Address]map[core.Address]*big.Int
	// Logs returned by eth_simulateV1 call 0.
	call0Logs []types.Log

	// Fault injection
	simV1ErrCode          int
	estimateGasOverride   uint64
	call0StatusOverride   *uint64
	call0GasUsedOverride  *uint64
	call0RevertData       []byte
	estimateRevertData    []byte
	simBlockBaseFee       *big.Int
	reorgAfterSimV1Header json.RawMessage
	emptyCallTokens       map[core.Address]bool

	// Captured wire inspection
	simV1Calls        int
	lastValidation    *bool
	lastTraceTransfer *bool
	lastBlockTag      string
	lastPackedCount   int
	lastHadOverrides  bool
}

func newFakeSimV1RPC(chainID core.ChainID, head read.Head, headerJSON json.RawMessage, amsterdam bool) *fakeSimV1RPC {
	return &fakeSimV1RPC{
		chainID:     chainID,
		headerJSON:  headerJSON,
		amsterdam:   amsterdam,
		baseFee:     head.BaseFeeWei.BigInt(),
		priorityFee: big.NewInt(1),
		eth:         make(map[core.Address]*big.Int),
		nonces:      make(map[core.Address]uint64),
		codes:       make(map[core.Address][]byte),
		tokens:      make(map[core.Address]map[core.Address]*big.Int),
		postTokens:  make(map[core.Address]map[core.Address]*big.Int),
	}
}

func (f *fakeSimV1RPC) setBeforeAndPostToken(tok, owner core.Address, before, after *big.Int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tokens[tok] == nil {
		f.tokens[tok] = make(map[core.Address]*big.Int)
	}
	if f.postTokens[tok] == nil {
		f.postTokens[tok] = make(map[core.Address]*big.Int)
	}
	f.tokens[tok][owner] = new(big.Int).Set(before)
	f.postTokens[tok][owner] = new(big.Int).Set(after)
}

func encodeWordBig(v *big.Int) string {
	if v == nil {
		v = big.NewInt(0)
	}
	w := make([]byte, 32)
	v.FillBytes(w)
	return "0x" + hex.EncodeToString(w)
}

func (f *fakeSimV1RPC) handleOne(method string, params []json.RawMessage) (any, *struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data,omitempty"`
}) {
	errObj := func(code int, msg string) *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    string `json:"data,omitempty"`
	} {
		return &struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Data    string `json:"data,omitempty"`
		}{Code: code, Message: msg}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	switch method {
	case "eth_chainId":
		return f.chainID.Hex(), nil
	case "eth_getBlockByNumber":
		return json.RawMessage(append([]byte(nil), f.headerJSON...)), nil
	case "eth_getBalance":
		var addrStr string
		_ = json.Unmarshal(params[0], &addrStr)
		addr, _ := core.ParseAddress(addrStr)
		bal := f.eth[addr]
		if bal == nil {
			bal = big.NewInt(0)
		}
		return hexutil.EncodeBig(bal), nil
	case "eth_getTransactionCount":
		var addrStr string
		_ = json.Unmarshal(params[0], &addrStr)
		addr, _ := core.ParseAddress(addrStr)
		return hexutil.EncodeUint64(f.nonces[addr]), nil
	case "eth_getCode":
		var addrStr string
		_ = json.Unmarshal(params[0], &addrStr)
		addr, _ := core.ParseAddress(addrStr)
		return hexutil.Encode(f.codes[addr]), nil
	case "eth_call":
		var c struct {
			To   string `json:"to"`
			Data string `json:"data"`
		}
		_ = json.Unmarshal(params[0], &c)
		tok, _ := core.ParseAddress(c.To)
		if f.emptyCallTokens[tok] {
			return "0x", nil
		}
		data, _ := parseHexBytes(c.Data)
		var owner core.Address
		if len(data) == 36 {
			copy(owner[:], data[16:36])
		}
		var bal *big.Int
		if m := f.tokens[tok]; m != nil {
			bal = m[owner]
		}
		return encodeWordBig(bal), nil
	case "eth_estimateGas":
		if f.estimateRevertData != nil {
			e := errObj(3, "execution reverted")
			e.Data = hexutil.Encode(f.estimateRevertData)
			return nil, e
		}
		est := f.estimateGasOverride
		if est == 0 {
			est = 50_000
		}
		return hexutil.EncodeUint64(est), nil
	case "eth_maxPriorityFeePerGas":
		return hexutil.EncodeBig(f.priorityFee), nil
	case "eth_simulateV1":
		f.simV1Calls++
		var payload struct {
			BlockStateCalls []struct {
				BlockOverrides map[string]any `json:"blockOverrides"`
				StateOverrides map[string]any `json:"stateOverrides"`
				Calls          []struct {
					From         string `json:"from"`
					To           string `json:"to"`
					Data         string `json:"data"`
					MaxFeePerGas string `json:"maxFeePerGas"`
				} `json:"calls"`
			} `json:"blockStateCalls"`
			Validation     bool `json:"validation"`
			TraceTransfers bool `json:"traceTransfers"`
		}
		_ = json.Unmarshal(params[0], &payload)
		var blockTag string
		_ = json.Unmarshal(params[1], &blockTag)

		val := payload.Validation
		tt := payload.TraceTransfers
		f.lastValidation = &val
		f.lastTraceTransfer = &tt
		f.lastBlockTag = blockTag
		if len(payload.BlockStateCalls) > 0 {
			totalCalls := 0
			for _, b := range payload.BlockStateCalls {
				totalCalls += len(b.Calls)
			}
			f.lastPackedCount = totalCalls
			f.lastHadOverrides = len(payload.BlockStateCalls[0].StateOverrides) > 0
		}

		if f.simV1ErrCode != 0 {
			return nil, errObj(f.simV1ErrCode, "eth_simulateV1 unsupported")
		}

		if len(f.reorgAfterSimV1Header) > 0 {
			f.headerJSON = f.reorgAfterSimV1Header
		}

		status := uint64(1)
		if f.call0StatusOverride != nil {
			status = *f.call0StatusOverride
		}
		gasUsed := uint64(45_000)
		if f.call0GasUsedOverride != nil {
			gasUsed = *f.call0GasUsedOverride
		}

		bf := f.baseFee
		if f.simBlockBaseFee != nil {
			bf = f.simBlockBaseFee
		}

		// Mirror real Geth/Reth validation:true behavior: any call in a block with
		// baseFee > 0 whose maxFeePerGas is empty/zero fails with -38012.
		if payload.Validation && bf != nil && bf.Sign() > 0 {
			for bi, b := range payload.BlockStateCalls {
				blockBF := bf
				if ov, ok := b.BlockOverrides["baseFeePerGas"].(string); ok && ov == "0x0" {
					blockBF = big.NewInt(0)
				}
				if blockBF.Sign() > 0 {
					for ci, c := range b.Calls {
						if c.MaxFeePerGas == "" || c.MaxFeePerGas == "0x0" {
							return nil, errObj(-38012, fmt.Sprintf("block %d call %d: max fee per gas less than block base fee", bi, ci))
						}
					}
				}
			}
		}

		results := []simV1BlockResult{{
			BaseFeePerGas: (*hexutil.Big)(bf),
			Calls: []simV1CallResult{{
				ReturnData: hexutil.Bytes(f.call0RevertData),
				Logs:       slices.Clone(f.call0Logs),
				GasUsed:    hexutil.Uint64(gasUsed),
				Status:     hexutil.Uint64(status),
			}},
		}}
		if len(payload.BlockStateCalls) > 1 {
			balCalls := payload.BlockStateCalls[1].Calls
			balResults := make([]simV1CallResult, len(balCalls))
			for i, c := range balCalls {
				tok, _ := core.ParseAddress(c.To)
				data, _ := parseHexBytes(c.Data)
				var owner core.Address
				if len(data) == 36 {
					copy(owner[:], data[16:36])
				}
				var bal *big.Int
				if m := f.postTokens[tok]; m != nil && m[owner] != nil {
					bal = m[owner]
				} else if m := f.tokens[tok]; m != nil {
					bal = m[owner]
				}
				word := make([]byte, 32)
				if bal != nil {
					bal.FillBytes(word)
				}
				balResults[i] = simV1CallResult{
					ReturnData: hexutil.Bytes(word),
					Logs:       []types.Log{},
					GasUsed:    hexutil.Uint64(25_000),
					Status:     hexutil.Uint64(1),
				}
			}
			results = append(results, simV1BlockResult{
				BaseFeePerGas: (*hexutil.Big)(big.NewInt(0)),
				Calls:         balResults,
			})
		}
		return results, nil
	default:
		return nil, errObj(-32601, "method not found")
	}
}

func (f *fakeSimV1RPC) serveHTTP(w http.ResponseWriter, r *http.Request) {
	type jreq struct {
		ID     uint64            `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	var raw json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	trimmed := bytes.TrimSpace(raw)
	w.Header().Set("Content-Type", "application/json")
	buildResp := func(req jreq) map[string]any {
		res, e := f.handleOne(req.Method, req.Params)
		if e != nil {
			return map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": e}
		}
		return map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res}
	}
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var batch []jreq
		_ = json.Unmarshal(trimmed, &batch)
		out := make([]map[string]any, len(batch))
		for i, item := range batch {
			out[i] = buildResp(item)
		}
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	var single jreq
	_ = json.Unmarshal(trimmed, &single)
	_ = json.NewEncoder(w).Encode(buildResp(single))
}

func TestRPCV1SimulatorEndpointValidation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Reject PurposeRPC and PurposeBroadcast.
	for _, p := range []egress.Purpose{egress.PurposeRPC, egress.PurposeBroadcast} {
		ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: srv.URL, Journal: noopJournal{}}, p)
		if err != nil {
			t.Fatal(err)
		}
		defer ep.Close()
		if _, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Sepolia, Endpoint: ep}); !errors.Is(err, ErrInvalidEndpoint) {
			t.Fatalf("purpose %s accepted by RPCV1Simulator: %v", p, err)
		}
	}
	// Reject Mainnet.
	simEP := newLoopbackSimEndpoint(t, srv)
	if _, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Mainnet, Endpoint: simEP}); !errors.Is(err, core.ErrMainnetRefused) {
		t.Fatalf("Mainnet accepted by RPCV1Simulator: %v", err)
	}
}

func TestRPCV1SimulatorPassHiddenDrainFeeCapAndUnsupported(t *testing.T) {
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	sender, recipient, recipient2, _, _, usdc, tst := testAddresses(t)
	_, head, hdrJSON := makeVerifiedHeader(100, 1_770_000_000, big.NewInt(10))

	pay := chain.Payment{
		ChainID:  core.Anvil,
		From:     sender,
		To:       recipient,
		Asset:    "USDC",
		Token:    usdc,
		Amount:   mustUnits(t, "10000000"),
		Decimals: 6,
	}
	payload, err := build.Transfer(pay)
	if err != nil {
		t.Fatal(err)
	}

	makeCleanFixture := func() *fakeSimV1RPC {
		f := newFakeSimV1RPC(core.Anvil, head, hdrJSON, true)
		f.eth[sender] = big.NewInt(10_000_000)
		f.nonces[sender] = 3
		f.setBeforeAndPostToken(usdc, sender, big.NewInt(50_000_000), big.NewInt(40_000_000))
		f.setBeforeAndPostToken(tst, sender, big.NewInt(900), big.NewInt(900))
		f.setBeforeAndPostToken(usdc, recipient, big.NewInt(100), big.NewInt(10_000_100))
		f.call0Logs = []types.Log{makeTransferLog(usdc, sender, recipient, big.NewInt(10_000_000))}
		return f
	}

	// 1. Clean pass verifies validation:true, traceTransfers:false, packed calls 1..K, Mode & Warning.
	t.Run("clean_pass_with_rpc_trusted_warning", func(t *testing.T) {
		f := makeCleanFixture()
		srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
		defer srv.Close()

		sim, err := NewRPCV1Simulator(RPCV1Config{
			ChainID:   core.Anvil,
			Endpoint:  newLoopbackSimEndpoint(t, srv),
			Amsterdam: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := sim.Simulate(context.Background(), Request{
			Payment:   pay,
			Prepared:  preflight.Result{Head: head, Payload: payload},
			Registry:  reg,
			FeeCapWei: big.NewInt(2_000_000), // limit=60000 * maxFee=21 = 1_260_000 <= 2_000_000
		})
		if err != nil {
			t.Fatalf("RPCV1 Simulate failed: %v (diffs=%v)", err, res.Differences)
		}
		if res.Mode != ModeRPCSimulateV1 {
			t.Fatalf("Mode=%s, want %s", res.Mode, ModeRPCSimulateV1)
		}
		if len(res.Warnings) != 1 || res.Warnings[0].Code != WarningCodeRPCTrusted ||
			res.Warnings[0].Message != "Simulated by remote RPC (RPC-trusted); start local Anvil for independent local EVM verification." {
			t.Fatalf("unexpected warnings: %+v", res.Warnings)
		}
		if f.lastValidation == nil || !*f.lastValidation {
			t.Error("eth_simulateV1 must set validation: true")
		}
		if f.lastTraceTransfer == nil || *f.lastTraceTransfer {
			t.Error("eth_simulateV1 must set traceTransfers: false")
		}
		if f.lastBlockTag != hexutil.EncodeUint64(head.Number) {
			t.Errorf("blockTag=%q, want %q", f.lastBlockTag, hexutil.EncodeUint64(head.Number))
		}
		// Call 0 (tx) + one call per listed sender token + 1 recipient token (USDC).
		if want := 1 + erc20Count(reg) + 1; f.lastPackedCount != want {
			t.Errorf("packed call count=%d, want %d", f.lastPackedCount, want)
		}
	})

	// 2. Hidden other-token drain detected via packed balanceOf(sender) call.
	t.Run("hidden_other_token_drain_caught", func(t *testing.T) {
		f := makeCleanFixture()
		f.setBeforeAndPostToken(tst, sender, big.NewInt(900), big.NewInt(899))
		srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
		defer srv.Close()

		sim, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Anvil, Endpoint: newLoopbackSimEndpoint(t, srv), Amsterdam: true})
		if err != nil {
			t.Fatal(err)
		}
		res, err := sim.Simulate(context.Background(), Request{
			Payment:  pay,
			Prepared: preflight.Result{Head: head, Payload: payload},
			Registry: reg,
		})
		if !errors.Is(err, ErrEffects) || !slices.Contains(Kinds(res.Differences), KindSenderTokens) {
			t.Fatalf("hidden drain got err=%v diffs=%v, want ErrEffects+KindSenderTokens", err, res.Differences)
		}
		if res.Mode != ModeRPCSimulateV1 || len(res.Warnings) != 1 {
			t.Fatalf("expected ModeRPCSimulateV1 + warning on failed effects result: %+v", res)
		}
	})

	// 3. Fee-on-transfer deflation detected via packed balanceOf(recipient) call.
	t.Run("fee_on_transfer_deflation_caught", func(t *testing.T) {
		f := makeCleanFixture()
		f.setBeforeAndPostToken(usdc, recipient, big.NewInt(100), big.NewInt(10_000_099))
		srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
		defer srv.Close()

		sim, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Anvil, Endpoint: newLoopbackSimEndpoint(t, srv), Amsterdam: true})
		if err != nil {
			t.Fatal(err)
		}
		res, err := sim.Simulate(context.Background(), Request{
			Payment:  pay,
			Prepared: preflight.Result{Head: head, Payload: payload},
			Registry: reg,
		})
		if !errors.Is(err, ErrEffects) || !slices.Contains(Kinds(res.Differences), KindRecipient) {
			t.Fatalf("fee-on-transfer got err=%v diffs=%v, want ErrEffects+KindRecipient", err, res.Differences)
		}
	})

	// 4. RNS-24 unrequested Approval log rejected.
	t.Run("rns24_approval_log_rejected", func(t *testing.T) {
		f := makeCleanFixture()
		f.call0Logs = append(f.call0Logs, makeApprovalLog(usdc, sender, recipient2, big.NewInt(1_000_000_000)))
		srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
		defer srv.Close()

		sim, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Anvil, Endpoint: newLoopbackSimEndpoint(t, srv), Amsterdam: true})
		if err != nil {
			t.Fatal(err)
		}
		res, err := sim.Simulate(context.Background(), Request{
			Payment:  pay,
			Prepared: preflight.Result{Head: head, Payload: payload},
			Registry: reg,
		})
		if !errors.Is(err, ErrEffects) || !slices.Contains(Kinds(res.Differences), KindLogs) {
			t.Fatalf("approval log got err=%v diffs=%v, want ErrEffects+KindLogs", err, res.Differences)
		}
	})

	// 5. RNS-22 FeeCapWei exceeded before eth_simulateV1 is even called.
	t.Run("fee_cap_exceeded_rns22", func(t *testing.T) {
		f := makeCleanFixture()
		srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
		defer srv.Close()

		sim, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Anvil, Endpoint: newLoopbackSimEndpoint(t, srv), Amsterdam: true})
		if err != nil {
			t.Fatal(err)
		}
		// estimate=50000 -> limit=60000, maxFee=2*10+2*1=22 -> maxTotal=1_320_000
		res, err := sim.Simulate(context.Background(), Request{
			Payment:   pay,
			Prepared:  preflight.Result{Head: head, Payload: payload},
			Registry:  reg,
			FeeCapWei: big.NewInt(1_319_999),
		})
		if !errors.Is(err, ErrFeeCapExceeded) {
			t.Fatalf("got %v, want ErrFeeCapExceeded", err)
		}
		if res.Fees.MaxTotalFeeWei.Cmp(big.NewInt(1_320_000)) != 0 {
			t.Fatalf("unexpected MaxTotalFeeWei=%v", res.Fees.MaxTotalFeeWei)
		}
		if f.simV1Calls != 0 {
			t.Errorf("eth_simulateV1 should not be called when FeeCapWei is exceeded")
		}
	})

	// 6. -32601 and -32602 fail closed with ErrSimulateV1Unsupported.
	for _, code := range []int{-32601, -32602} {
		t.Run("unsupported_rpc_error_code", func(t *testing.T) {
			f := makeCleanFixture()
			f.simV1ErrCode = code
			srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
			defer srv.Close()

			sim, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Anvil, Endpoint: newLoopbackSimEndpoint(t, srv)})
			if err != nil {
				t.Fatal(err)
			}
			_, err = sim.Simulate(context.Background(), Request{
				Payment:  pay,
				Prepared: preflight.Result{Head: head, Payload: payload},
				Registry: reg,
			})
			if !errors.Is(err, ErrSimulateV1Unsupported) {
				t.Fatalf("code %d got %v, want ErrSimulateV1Unsupported", code, err)
			}
		})
	}

	// 7. Call 0 revert returns ErrReverted with RevertData.
	t.Run("call0_reverted", func(t *testing.T) {
		f := makeCleanFixture()
		zero := uint64(0)
		f.call0StatusOverride = &zero
		f.call0RevertData = []byte{0x08, 0xc3, 0x79, 0xa0}
		srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
		defer srv.Close()

		sim, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Anvil, Endpoint: newLoopbackSimEndpoint(t, srv)})
		if err != nil {
			t.Fatal(err)
		}
		res, err := sim.Simulate(context.Background(), Request{
			Payment:  pay,
			Prepared: preflight.Result{Head: head, Payload: payload},
			Registry: reg,
		})
		var revert *CallRevertError
		if !errors.Is(err, ErrReverted) || !bytes.Equal(res.RevertData, []byte{0x08, 0xc3, 0x79, 0xa0}) ||
			!errors.As(err, &revert) || revert.Index != 0 || !bytes.Equal(revert.Data, res.RevertData) {
			t.Fatalf("call0 revert got err=%v revertData=%x", err, res.RevertData)
		}
	})

	// 7b. A revert in eth_estimateGas keeps the revert data for the decoder, at call 0 of a
	// plain transfer.
	t.Run("estimate_reverted_keeps_data", func(t *testing.T) {
		f := makeCleanFixture()
		f.estimateRevertData = errorData("ERC20: transfer amount exceeds balance")
		srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
		defer srv.Close()

		sim, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Anvil, Endpoint: newLoopbackSimEndpoint(t, srv)})
		if err != nil {
			t.Fatal(err)
		}
		_, err = sim.Simulate(context.Background(), Request{
			Payment:  pay,
			Prepared: preflight.Result{Head: head, Payload: payload},
			Registry: reg,
		})
		var revert *CallRevertError
		if !errors.As(err, &revert) || revert.Index != 0 || DecodeRevert(revert.Data) != RevertInsufficientBalance || f.simV1Calls != 0 {
			t.Fatalf("estimate revert got err=%v (%+v), %d eth_simulateV1 calls", err, revert, f.simV1Calls)
		}
	})

	// 8. Reorg detected by end-of-sim checkSource returns ErrBlockReplaced.
	t.Run("end_of_sim_reorg_rejected", func(t *testing.T) {
		f := makeCleanFixture()
		_, _, reorgHdr := makeVerifiedHeader(100, 1_770_000_555, big.NewInt(10))
		f.reorgAfterSimV1Header = reorgHdr
		srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
		defer srv.Close()

		sim, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Anvil, Endpoint: newLoopbackSimEndpoint(t, srv), Amsterdam: true})
		if err != nil {
			t.Fatal(err)
		}
		res, err := sim.Simulate(context.Background(), Request{
			Payment:  pay,
			Prepared: preflight.Result{Head: head, Payload: payload},
			Registry: reg,
		})
		if !errors.Is(err, ErrBlockReplaced) || res.BlockHash != (common.Hash{}) {
			t.Fatalf("reorg got res=%+v err=%v, want empty + ErrBlockReplaced", res, err)
		}
	})

	// 9. Call 0 gasUsed outside 1..gasLimit fails closed with ErrEffects.
	for _, badGas := range []uint64{0, 60_001} {
		t.Run("call0_gas_bounds_violation", func(t *testing.T) {
			f := makeCleanFixture()
			g := badGas
			f.call0GasUsedOverride = &g
			srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
			defer srv.Close()

			sim, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Anvil, Endpoint: newLoopbackSimEndpoint(t, srv), Amsterdam: true})
			if err != nil {
				t.Fatal(err)
			}
			_, err = sim.Simulate(context.Background(), Request{
				Payment:  pay,
				Prepared: preflight.Result{Head: head, Payload: payload},
				Registry: reg,
			})
			if !errors.Is(err, ErrEffects) {
				t.Fatalf("gasUsed=%d got %v, want ErrEffects", badGas, err)
			}
		})
	}

	// 10. Insufficient sender ETH returns ErrGasFunds before calling eth_simulateV1.
	t.Run("insufficient_gas_funds", func(t *testing.T) {
		f := makeCleanFixture()
		f.eth[sender] = big.NewInt(100)
		srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
		defer srv.Close()

		sim, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Anvil, Endpoint: newLoopbackSimEndpoint(t, srv)})
		if err != nil {
			t.Fatal(err)
		}
		_, err = sim.Simulate(context.Background(), Request{
			Payment:  pay,
			Prepared: preflight.Result{Head: head, Payload: payload},
			Registry: reg,
		})
		if !errors.Is(err, ErrGasFunds) || f.simV1Calls != 0 {
			t.Fatalf("low funds got err=%v simV1Calls=%d, want ErrGasFunds and 0 calls", err, f.simV1Calls)
		}
	})

	// 11. Amsterdam native ETH transfer succeeds on RPCV1 and rejects synthetic 0xEeee... duplicate log.
	t.Run("amsterdam_eth_and_synthetic_duplicate_rejection", func(t *testing.T) {
		ethPay := chain.Payment{ChainID: core.Anvil, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18}
		ethPayload, _ := build.Transfer(ethPay)

		f := newFakeSimV1RPC(core.Anvil, head, hdrJSON, true)
		f.eth[sender] = big.NewInt(10_000_000)
		f.setBeforeAndPostToken(usdc, sender, big.NewInt(500), big.NewInt(500))
		f.setBeforeAndPostToken(tst, sender, big.NewInt(600), big.NewInt(600))
		f.call0Logs = []types.Log{makeTransferLog(registry.EIP7708System, sender, recipient, big.NewInt(1000))}

		srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
		defer srv.Close()

		sim, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Anvil, Endpoint: newLoopbackSimEndpoint(t, srv), Amsterdam: true})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := sim.Simulate(context.Background(), Request{
			Payment:  ethPay,
			Prepared: preflight.Result{Head: head, Payload: ethPayload},
			Registry: reg,
		}); err != nil || res.Mode != ModeRPCSimulateV1 {
			t.Fatalf("clean Amsterdam ETH on RPCV1 failed: res=%+v err=%v", res, err)
		}

		// Injecting a synthetic 0xEeee... duplicate transfer log must fail closed.
		synth := mustAddr(t, "0xEeeeeEeeeEeEeeEeEeEeeEEEeeeeEeeeeeeeEEeE")
		f.call0Logs = append(f.call0Logs, makeTransferLog(synth, sender, recipient, big.NewInt(1000)))
		if _, err := sim.Simulate(context.Background(), Request{
			Payment:  ethPay,
			Prepared: preflight.Result{Head: head, Payload: ethPayload},
			Registry: reg,
		}); !errors.Is(err, ErrEffects) {
			t.Fatalf("synthetic 0xEeee... duplicate transfer log got %v, want ErrEffects", err)
		}
	})
}

func TestRPCV1BatchWithStateOverrideAndRedemption(t *testing.T) {
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	sender, recipient, recipient2, owner, session, usdc, tst := testAddresses(t)
	_, head, hdrJSON := makeVerifiedHeader(105, 1_770_000_000, big.NewInt(1))

	// Batch for undelegated EOA sets stateOverrides and verifies packed balanceOf calls.
	t.Run("batch_undelegated_uses_state_override", func(t *testing.T) {
		payments := []chain.Payment{
			{ChainID: core.Anvil, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18},
			{ChainID: core.Anvil, From: sender, To: recipient2, Asset: "USDC", Token: usdc, Amount: mustUnits(t, "250000"), Decimals: 6},
		}
		leg0, _ := build.Transfer(payments[0])
		leg1, _ := build.Transfer(payments[1])
		batchPayload, err := build.Batch(core.Anvil, sender, []chain.Payload{leg0, leg1})
		if err != nil {
			t.Fatal(err)
		}

		f := newFakeSimV1RPC(core.Anvil, head, hdrJSON, true)
		f.eth[sender] = big.NewInt(10_000_000)
		f.setBeforeAndPostToken(usdc, sender, big.NewInt(1_000_000), big.NewInt(750_000))
		f.setBeforeAndPostToken(tst, sender, big.NewInt(500), big.NewInt(500))
		f.setBeforeAndPostToken(usdc, recipient2, big.NewInt(10), big.NewInt(250_010))
		f.call0Logs = []types.Log{
			makeTransferLog(registry.EIP7708System, sender, recipient, big.NewInt(1000)),
			makeTransferLog(usdc, sender, recipient2, big.NewInt(250_000)),
		}

		srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
		defer srv.Close()
		sim, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Anvil, Endpoint: newLoopbackSimEndpoint(t, srv), Amsterdam: true})
		if err != nil {
			t.Fatal(err)
		}
		res, err := sim.SimulateBatch(context.Background(), BatchRequest{
			Payments: payments,
			Prepared: preflight.BatchResult{Head: head, Payload: batchPayload},
			Registry: reg,
		})
		if err != nil {
			t.Fatalf("RPCV1 SimulateBatch failed: %v (diffs=%v)", err, res.Differences)
		}
		if !f.lastHadOverrides {
			t.Error("expected stateOverrides for undelegated EIP-7702 batch sender")
		}
		if res.Mode != ModeRPCSimulateV1 || len(res.Warnings) != 1 {
			t.Fatalf("unexpected mode/warnings: %+v", res)
		}
	})

	// The fallback cannot trace a batch, so a reverted batch keeps its data and names no call.
	t.Run("batch_revert_names_no_call", func(t *testing.T) {
		payments := []chain.Payment{
			{ChainID: core.Anvil, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18},
			{ChainID: core.Anvil, From: sender, To: recipient2, Asset: "USDC", Token: usdc, Amount: mustUnits(t, "250000"), Decimals: 6},
		}
		leg0, _ := build.Transfer(payments[0])
		leg1, _ := build.Transfer(payments[1])
		batchPayload, err := build.Batch(core.Anvil, sender, []chain.Payload{leg0, leg1})
		if err != nil {
			t.Fatal(err)
		}
		f := newFakeSimV1RPC(core.Anvil, head, hdrJSON, true)
		f.eth[sender] = big.NewInt(10_000_000)
		f.setBeforeAndPostToken(usdc, sender, big.NewInt(1_000_000), big.NewInt(1_000_000))
		zero := uint64(0)
		f.call0StatusOverride = &zero
		f.call0RevertData = errorData("ERC20: transfer amount exceeds balance")
		srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
		defer srv.Close()
		sim, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Anvil, Endpoint: newLoopbackSimEndpoint(t, srv), Amsterdam: true})
		if err != nil {
			t.Fatal(err)
		}
		_, err = sim.SimulateBatch(context.Background(), BatchRequest{
			Payments: payments,
			Prepared: preflight.BatchResult{Head: head, Payload: batchPayload},
			Registry: reg,
		})
		var revert *CallRevertError
		if !errors.As(err, &revert) || revert.Index != -1 || DecodeRevert(revert.Data) != RevertInsufficientBalance {
			t.Fatalf("batch revert got %v (%+v)", err, revert)
		}
	})

	// Delegated redemption checks both session key tokens AND funder tokens + framework logs.
	t.Run("redemption_with_funder", func(t *testing.T) {
		nonce0 := core.ZeroUnits()
		salt1 := core.UnitsFromUint64(9)
		grant := build.Grant{
			Owner:      owner,
			Session:    session,
			Token:      usdc,
			Recipients: []core.Address{recipient},
			Total:      mustUnits(t, "500000"),
			Start:      1_700_000_000,
			Expiry:     1_900_000_000,
			Nonce:      &nonce0,
			Salt:       &salt1,
		}
		del, err := grant.Delegation()
		if err != nil {
			t.Fatal(err)
		}
		del.Signature = bytes.Repeat([]byte{0xef}, 65)
		pay := chain.Payment{ChainID: core.Anvil, From: owner, To: recipient, Asset: "USDC", Token: usdc, Amount: mustUnits(t, "100000"), Decimals: 6}
		leg, _ := build.Transfer(pay)
		redPayload, err := build.Redeem(grant, del, leg)
		if err != nil {
			t.Fatal(err)
		}

		f := newFakeSimV1RPC(core.Anvil, head, hdrJSON, true)
		f.eth[session] = big.NewInt(10_000_000)
		f.setBeforeAndPostToken(usdc, session, big.NewInt(50), big.NewInt(50))
		f.setBeforeAndPostToken(tst, session, big.NewInt(60), big.NewInt(60))
		f.setBeforeAndPostToken(usdc, owner, big.NewInt(1_000_000), big.NewInt(900_000))
		f.setBeforeAndPostToken(tst, owner, big.NewInt(900), big.NewInt(900))
		f.setBeforeAndPostToken(usdc, recipient, big.NewInt(10), big.NewInt(100_010))
		f.call0Logs = []types.Log{
			{Address: common.Address(registry.FrameworkAddress(registry.ERC20PeriodTransferEnforcer)), Topics: []common.Hash{}, Data: []byte{}},
			makeTransferLog(usdc, owner, recipient, big.NewInt(100_000)),
			{Address: common.Address(registry.FrameworkAddress(registry.DelegationManager)), Topics: []common.Hash{}, Data: []byte{}},
		}

		srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
		defer srv.Close()
		sim, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Anvil, Endpoint: newLoopbackSimEndpoint(t, srv), Amsterdam: true})
		if err != nil {
			t.Fatal(err)
		}
		res, err := sim.SimulateRedemption(context.Background(), RedemptionRequest{
			Payments: []chain.Payment{pay},
			Prepared: preflight.RedemptionResult{Head: head, Payload: redPayload},
			Registry: reg,
			Funder:   owner,
		})
		if err != nil {
			t.Fatalf("RPCV1 SimulateRedemption failed: %v (diffs=%v)", err, res.Differences)
		}
		// Call 0 + one call per listed session token + one per listed owner token + 1 recipient token.
		if want := 1 + 2*erc20Count(reg) + 1; f.lastPackedCount != want {
			t.Errorf("packed call count=%d, want %d", f.lastPackedCount, want)
		}
	})
}

type stubSimulator struct {
	mode      Mode
	err       error
	probeErr  error
	calls     int
	warnings  []Warning
	batchHits int
	redHits   int
}

func (s *stubSimulator) Reachable(context.Context) error { return s.probeErr }
func (s *stubSimulator) Simulate(context.Context, Request) (Result, error) {
	s.calls++
	return Result{Mode: s.mode, Warnings: s.warnings}, s.err
}
func (s *stubSimulator) SimulateBatch(context.Context, BatchRequest) (Result, error) {
	s.batchHits++
	return Result{Mode: s.mode, Warnings: s.warnings}, s.err
}
func (s *stubSimulator) SimulateRedemption(context.Context, RedemptionRequest) (Result, error) {
	s.redHits++
	return Result{Mode: s.mode, Warnings: s.warnings}, s.err
}

func TestRouterDualBackendSelectionAndNeverSkipsSimulation(t *testing.T) {
	ctx := context.Background()

	// 1. Anvil reachable -> prefers Anvil, RPCV1 never called.
	t.Run("prefers_anvil_when_reachable", func(t *testing.T) {
		anvil := &stubSimulator{mode: ModeAnvilFork}
		rpcv1 := &stubSimulator{mode: ModeRPCSimulateV1, warnings: rpcTrustedWarnings()}
		r := NewRouter(RouterConfig{Anvil: anvil, RPCV1: rpcv1, AllowRPCFallback: true})

		res, err := r.Simulate(ctx, Request{})
		if err != nil || res.Mode != ModeAnvilFork || anvil.calls != 1 || rpcv1.calls != 0 {
			t.Fatalf("got res=%+v err=%v anvil=%d rpcv1=%d", res, err, anvil.calls, rpcv1.calls)
		}
	})

	// 2. Anvil reachable and rejects tx semantically -> NEVER falls back to RPCV1!
	for _, semErr := range []error{ErrReverted, ErrEffects, ErrFeeCapExceeded, ErrBlockReplaced, ErrBlockChanged, ErrGasFunds, ErrInvalidRequest} {
		t.Run("no_fallback_on_semantic_error_"+semErr.Error(), func(t *testing.T) {
			anvil := &stubSimulator{mode: ModeAnvilFork, err: semErr}
			rpcv1 := &stubSimulator{mode: ModeRPCSimulateV1, warnings: rpcTrustedWarnings()}
			r := NewRouter(RouterConfig{Anvil: anvil, RPCV1: rpcv1, AllowRPCFallback: true})

			_, err := r.Simulate(ctx, Request{})
			if !errors.Is(err, semErr) || rpcv1.calls != 0 {
				t.Fatalf("got err=%v rpcv1.calls=%d, want %v and 0 fallback calls", err, rpcv1.calls, semErr)
			}
		})
	}

	// 3. Anvil unreachable + AllowRPCFallback=false -> fails closed with actionable error, NEVER skips simulation.
	t.Run("anvil_unreachable_fallback_disabled_fails_closed", func(t *testing.T) {
		anvil := &stubSimulator{mode: ModeAnvilFork, probeErr: ErrAnvilUnreachable}
		rpcv1 := &stubSimulator{mode: ModeRPCSimulateV1, warnings: rpcTrustedWarnings()}
		r := NewRouter(RouterConfig{Anvil: anvil, RPCV1: rpcv1, AllowRPCFallback: false})

		_, err := r.Simulate(ctx, Request{})
		if !errors.Is(err, ErrUnavailable) || !errors.Is(err, ErrRPCFallbackDisabled) || rpcv1.calls != 0 {
			t.Fatalf("got err=%v rpcv1=%d, want ErrUnavailable+ErrRPCFallbackDisabled", err, rpcv1.calls)
		}
	})

	// 4. Anvil unreachable + AllowRPCFallback=true -> falls back to RPCV1 with RPC_TRUSTED_SIMULATION warning.
	t.Run("anvil_unreachable_explicit_fallback_uses_rpcv1", func(t *testing.T) {
		anvil := &stubSimulator{mode: ModeAnvilFork, probeErr: ErrAnvilUnreachable}
		rpcv1 := &stubSimulator{mode: ModeRPCSimulateV1, warnings: rpcTrustedWarnings()}
		r := NewRouter(RouterConfig{Anvil: anvil, RPCV1: rpcv1, AllowRPCFallback: true})

		res, err := r.Simulate(ctx, Request{})
		if err != nil || res.Mode != ModeRPCSimulateV1 || len(res.Warnings) != 1 || rpcv1.calls != 1 {
			t.Fatalf("got res=%+v err=%v rpcv1=%d", res, err, rpcv1.calls)
		}
		if _, err := r.SimulateBatch(ctx, BatchRequest{}); err != nil || rpcv1.batchHits != 1 {
			t.Fatalf("batch fallback failed: err=%v hits=%d", err, rpcv1.batchHits)
		}
		if _, err := r.SimulateRedemption(ctx, RedemptionRequest{}); err != nil || rpcv1.redHits != 1 {
			t.Fatalf("redemption fallback failed: err=%v hits=%d", err, rpcv1.redHits)
		}
	})

	// 5. Neither Anvil nor RPCV1 configured -> fails closed (never skips simulation).
	t.Run("no_backends_fails_closed", func(t *testing.T) {
		r := NewRouter(RouterConfig{AllowRPCFallback: true})
		if _, err := r.Simulate(ctx, Request{}); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("got %v, want ErrUnavailable", err)
		}
	})

	// 6. Real AnvilSimulator pointing at a closed loopback port falls back to real RPCV1Simulator ONLY when enabled.
	t.Run("real_closed_anvil_port_router_integration", func(t *testing.T) {
		reg, err := registry.Load(core.Anvil)
		if err != nil {
			t.Fatal(err)
		}
		sender, recipient, _, _, _, usdc, tst := testAddresses(t)
		_, head, hdrJSON := makeVerifiedHeader(111, 1_770_000_000, big.NewInt(1))
		pay := chain.Payment{ChainID: core.Anvil, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18}
		payload, _ := build.Transfer(pay)

		deadSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		deadURL := deadSrv.URL
		deadSrv.Close() // closed immediately -> guaranteed connection refused on loopback

		deadEP, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: deadURL, Journal: noopJournal{}}, egress.PurposeSim)
		if err != nil {
			t.Fatal(err)
		}
		defer deadEP.Close()

		anvilSim, err := NewAnvilSimulator(AnvilConfig{ChainID: core.Anvil, AnvilEndpoint: deadEP})
		if err != nil {
			t.Fatal(err)
		}

		f := newFakeSimV1RPC(core.Anvil, head, hdrJSON, true)
		f.eth[sender] = big.NewInt(10_000_000)
		f.setBeforeAndPostToken(usdc, sender, big.NewInt(500), big.NewInt(500))
		f.setBeforeAndPostToken(tst, sender, big.NewInt(600), big.NewInt(600))
		f.call0Logs = []types.Log{makeTransferLog(registry.EIP7708System, sender, recipient, big.NewInt(1000))}
		rpcSrv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
		defer rpcSrv.Close()

		rpcSim, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Anvil, Endpoint: newLoopbackSimEndpoint(t, rpcSrv), Amsterdam: true})
		if err != nil {
			t.Fatal(err)
		}

		req := Request{Payment: pay, Prepared: preflight.Result{Head: head, Payload: payload}, Registry: reg}

		// Disabled fallback -> refuses clearly, zero calls to RPCV1.
		routerDisabled := NewRouter(RouterConfig{Anvil: anvilSim, RPCV1: rpcSim, AllowRPCFallback: false})
		if _, err := routerDisabled.Simulate(ctx, req); !errors.Is(err, ErrRPCFallbackDisabled) || f.simV1Calls != 0 {
			t.Fatalf("disabled fallback got err=%v calls=%d", err, f.simV1Calls)
		}

		// Explicit fallback enabled -> executes via RPCV1Simulator with RPC_TRUSTED_SIMULATION warning.
		routerEnabled := NewRouter(RouterConfig{Anvil: anvilSim, RPCV1: rpcSim, AllowRPCFallback: true})
		res, err := routerEnabled.Simulate(ctx, req)
		if err != nil || res.Mode != ModeRPCSimulateV1 || len(res.Warnings) != 1 || res.Warnings[0].Code != WarningCodeRPCTrusted {
			t.Fatalf("enabled fallback got res=%+v err=%v", res, err)
		}
	})
}

func TestRPCV1SimulatorSkipsUndeployedOptionalTokensOnAnvilOnly(t *testing.T) {
	ctx := context.Background()
	regAnvil, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	sender := mustAddr(t, "0x1111111111111111111111111111111111111111")
	recipient := mustAddr(t, "0x2222222222222222222222222222222222222222")
	_, head, hdrJSON := makeVerifiedHeader(12, 1791294820, big.NewInt(1))

	pay := chain.Payment{ChainID: core.Anvil, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18}
	payload, err := build.Transfer(pay)
	if err != nil {
		t.Fatal(err)
	}

	f := newFakeSimV1RPC(core.Anvil, head, hdrJSON, true)
	f.eth[sender] = big.NewInt(10_000_000)
	f.emptyCallTokens = undeployedTokens(regAnvil)
	f.call0Logs = []types.Log{makeTransferLog(registry.EIP7708System, sender, recipient, big.NewInt(1000))}
	rpcSrv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	defer rpcSrv.Close()

	sim, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Anvil, Endpoint: newLoopbackSimEndpoint(t, rpcSrv), Amsterdam: true})
	if err != nil {
		t.Fatal(err)
	}
	res, err := sim.Simulate(ctx, Request{Payment: pay, Prepared: preflight.Result{Head: head, Payload: payload}, Registry: regAnvil})
	if err != nil {
		t.Fatalf("expected RPCV1 on stock Anvil to succeed without mock tokens, got %v", err)
	}
	if res.Mode != ModeRPCSimulateV1 || f.lastPackedCount != 1 {
		t.Fatalf("unexpected mode=%s packedCalls=%d (want 1)", res.Mode, f.lastPackedCount)
	}

	// Sepolia still fails closed when a registered token returns empty balanceOf.
	regSep, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	sepUSDC, _ := regSep.BySymbol("USDC")
	paySep := chain.Payment{ChainID: core.Sepolia, From: sender, To: recipient, Asset: "ETH", Amount: mustUnits(t, "1000"), Decimals: 18}
	payloadSep, err := build.Transfer(paySep)
	if err != nil {
		t.Fatal(err)
	}
	fSep := newFakeSimV1RPC(core.Sepolia, head, hdrJSON, true)
	fSep.eth[sender] = big.NewInt(10_000_000)
	fSep.emptyCallTokens = map[core.Address]bool{sepUSDC.Address: true}
	sepSrv := httptest.NewServer(http.HandlerFunc(fSep.serveHTTP))
	defer sepSrv.Close()

	simSep, err := NewRPCV1Simulator(RPCV1Config{ChainID: core.Sepolia, Endpoint: newLoopbackSimEndpoint(t, sepSrv), Amsterdam: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := simSep.Simulate(ctx, Request{Payment: paySep, Prepared: preflight.Result{Head: head, Payload: payloadSep}, Registry: regSep}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("sepolia RPCV1 must fail closed on missing token, got %v", err)
	}
}

// erc20Count is the number of listed ERC-20 tokens, each of which a simulation reads for
// every watched account.
func erc20Count(reg registry.Registry) int {
	n := 0
	for _, tok := range reg.Tokens() {
		if !tok.IsNative() {
			n++
		}
	}
	return n
}

// undeployedTokens marks every listed ERC-20 token as a contract without code, as on a
// plain local Anvil that is not a mainnet copy.
func undeployedTokens(reg registry.Registry) map[core.Address]bool {
	out := make(map[core.Address]bool)
	for _, tok := range reg.Tokens() {
		if !tok.IsNative() {
			out[tok.Address] = true
		}
	}
	return out
}
