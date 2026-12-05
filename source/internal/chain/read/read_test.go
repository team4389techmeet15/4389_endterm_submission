package read

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/forkid"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

type recordedCall struct {
	method string
	args   []any
}

type mockCaller struct {
	calls     []recordedCall
	chainHex  string
	blockJSON []json.RawMessage // popped sequentially; last repeats
	balResp   []struct {
		raw json.RawMessage
		err error
	}
	blockIdx int
	balIdx   int
}

func (m *mockCaller) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	m.calls = append(m.calls, recordedCall{method: method, args: args})
	switch method {
	case "eth_chainId":
		return json.RawMessage(`"` + m.chainHex + `"`), nil
	case "eth_getBlockByNumber":
		if len(m.blockJSON) == 0 {
			return json.RawMessage(`null`), nil
		}
		idx := m.blockIdx
		if idx >= len(m.blockJSON) {
			idx = len(m.blockJSON) - 1
		}
		m.blockIdx++
		return m.blockJSON[idx], nil
	case "eth_getBalance":
		if len(m.balResp) == 0 {
			return json.RawMessage(`"0x0"`), nil
		}
		idx := m.balIdx
		if idx >= len(m.balResp) {
			idx = len(m.balResp) - 1
		}
		m.balIdx++
		return m.balResp[idx].raw, m.balResp[idx].err
	default:
		return nil, rpc.ErrMethod
	}
}

func loadFixtureBlockResult(t *testing.T, filename string) (json.RawMessage, map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", filename))
	if err != nil {
		t.Fatalf("read fixture %s: %v", filename, err)
	}
	var env struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || len(env.Result) == 0 {
		t.Fatalf("decode fixture %s: %v", filename, err)
	}
	var obj map[string]any
	if err := json.Unmarshal(env.Result, &obj); err != nil {
		t.Fatalf("decode fixture object %s: %v", filename, err)
	}
	return env.Result, obj
}

type countingJournal struct {
	starts   atomic.Int32
	finishes atomic.Int32
}

func (j *countingJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error {
	j.starts.Add(1)
	return nil
}

func (j *countingJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	j.finishes.Add(1)
	return nil
}

func TestPostAmsterdamSepoliaFixtureAndTamperRejection(t *testing.T) {
	blockRaw, blockObj := loadFixtureBlockResult(t, "sepolia-block-12055580.json")
	if _, ok := blockObj["blockAccessListHash"]; !ok {
		t.Fatal("Sepolia fixture missing blockAccessListHash")
	}
	if _, ok := blockObj["slotNumber"]; !ok {
		t.Fatal("Sepolia fixture missing slotNumber")
	}

	head, err := VerifyHeaderJSON(blockRaw)
	if err != nil {
		t.Fatalf("VerifyHeaderJSON(Sepolia Amsterdam): %v", err)
	}
	wantHash := common.HexToHash(blockObj["hash"].(string))
	if head.Number != 12055580 || head.Hash != wantHash {
		t.Fatalf("head = %+v, want number=12055580 hash=%s", head, wantHash.Hex())
	}

	// Probe and ReadBalance over EIP-1898 {blockHash, requireCanonical: true}.
	mc := &mockCaller{
		chainHex:  "0xaa36a7",
		blockJSON: []json.RawMessage{blockRaw},
		balResp: []struct {
			raw json.RawMessage
			err error
		}{{raw: json.RawMessage(`"0x1bc16d674ec80000"`)}}, // 2 ETH
	}
	probe, err := ProbeWithCaller(context.Background(), mc, core.Sepolia)
	if err != nil {
		t.Fatalf("ProbeWithCaller(Sepolia): %v", err)
	}
	if !probe.EIP1898OK || probe.BlockNumber != 12055580 || probe.BlockHash != wantHash.Hex() {
		t.Fatalf("unexpected probe: %+v", probe)
	}
	// Verify probe sent EIP-1898 canonical object with synthetic dead address.
	last := mc.calls[len(mc.calls)-1]
	if last.method != "eth_getBalance" || last.args[0] != probeDeadAddress {
		t.Fatalf("probe call = %+v", last)
	}
	bp, ok := last.args[1].(BlockHashParam)
	if !ok || bp.BlockHash != wantHash.Hex() || !bp.RequireCanonical {
		t.Fatalf("probe EIP-1898 param = %#v", last.args[1])
	}

	// Tampering or omitting Amsterdam header fields must fail local types.Header.Hash() check.
	edits := map[string]func(map[string]any){
		"blockAccessListHash_changed": func(m map[string]any) { m["blockAccessListHash"] = "0x" + strings.Repeat("11", 32) },
		"blockAccessListHash_omitted": func(m map[string]any) { delete(m, "blockAccessListHash") },
		"slotNumber_changed": func(m map[string]any) {
			slot, _ := hexutil.DecodeUint64(m["slotNumber"].(string))
			m["slotNumber"] = hexutil.EncodeUint64(slot + 1)
		},
		"slotNumber_omitted": func(m map[string]any) { delete(m, "slotNumber") },
		"both_omitted": func(m map[string]any) {
			delete(m, "blockAccessListHash")
			delete(m, "slotNumber")
		},
	}
	for name, edit := range edits {
		_, cloned := loadFixtureBlockResult(t, "sepolia-block-12055580.json")
		edit(cloned)
		tampered, _ := json.Marshal(cloned)
		if _, err := VerifyHeaderJSON(tampered); !errors.Is(err, ErrHeaderHash) {
			t.Errorf("%s: VerifyHeaderJSON err = %v, want ErrHeaderHash", name, err)
		}
	}
}

func TestAnvilAmsterdamFixtureEndToEndOverEgress(t *testing.T) {
	blockRaw, blockObj := loadFixtureBlockResult(t, "anvil-amsterdam-block.json")
	wantHash := common.HexToHash(blockObj["hash"].(string))
	blockTS, _ := hexutil.DecodeUint64(blockObj["timestamp"].(string))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     uint64            `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		switch req.Method {
		case "eth_chainId":
			resp["result"] = "0x7a69"
		case "eth_getBlockByNumber":
			resp["result"] = json.RawMessage(blockRaw)
		case "eth_getBalance":
			var param BlockHashParam
			if len(req.Params) != 2 || json.Unmarshal(req.Params[1], &param) != nil ||
				param.BlockHash != wantHash.Hex() || !param.RequireCanonical {
				resp["error"] = map[string]any{"code": -32602, "message": "expected EIP-1898 param"}
			} else {
				resp["result"] = "0x21e19e0c9bab2400000" // 10000 ETH (Anvil default)
			}
		default:
			resp["error"] = map[string]any{"code": -32601, "message": "unsupported"}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	j := &countingJournal{}
	ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{
		RawURL:           srv.URL,
		DestinationLabel: srv.URL,
		Journal:          j,
	})
	if err != nil {
		t.Fatalf("NewRPCEndpoint: %v", err)
	}
	defer ep.Close()

	fixedNow := time.Unix(int64(blockTS)+42, 0)
	svc := NewServiceWithClock(func() time.Time { return fixedNow })

	probe, err := svc.ProbeRPC(context.Background(), ep, core.Anvil)
	if err != nil {
		t.Fatalf("ProbeRPC(Anvil): %v", err)
	}
	if !probe.EIP1898OK || probe.BlockNumber != 1 || probe.BlockHash != wantHash.Hex() {
		t.Fatalf("unexpected Anvil probe: %+v", probe)
	}

	addr, _ := core.ParseAddress("0x52908400098527886E0F7030069857D2E4169EE7")
	bal, err := svc.ReadBalance(context.Background(), ep, core.Anvil, addr)
	if err != nil {
		t.Fatalf("ReadBalance(Anvil): %v", err)
	}
	if bal.FormattedETH != "10000" || bal.Wei.String() != "10000000000000000000000" ||
		bal.HeaderAgeSec != 42 || bal.SourceLabel != "RPC-reported" || bal.BlockHash != wantHash.Hex() {
		t.Fatalf("unexpected balance observation: %+v", bal)
	}
	// Probe (3 calls) + ReadBalance (3 calls) = 6 distinct journaled egress attempts.
	if j.starts.Load() != 6 || j.finishes.Load() != 6 {
		t.Fatalf("journal starts=%d finishes=%d, want 6/6", j.starts.Load(), j.finishes.Load())
	}
}

func TestMainnetRefusedAndWrongChainRefused(t *testing.T) {
	mc := &mockCaller{chainHex: "0x1"}
	addr, _ := core.ParseAddress("0x52908400098527886E0F7030069857D2E4169EE7")

	// Mainnet profile hard-refused BEFORE any RPC call.
	if _, err := ProbeWithCaller(context.Background(), mc, core.Mainnet); !errors.Is(err, core.ErrMainnetRefused) {
		t.Fatalf("ProbeWithCaller(Mainnet) = %v, want ErrMainnetRefused", err)
	}
	if _, err := ReadBalanceWithCaller(context.Background(), mc, core.Mainnet, addr, time.Now); !errors.Is(err, core.ErrMainnetRefused) {
		t.Fatalf("ReadBalanceWithCaller(Mainnet) = %v, want ErrMainnetRefused", err)
	}
	if _, err := ProbeWithCaller(context.Background(), mc, core.ChainID(137)); !errors.Is(err, core.ErrUnsupportedChain) {
		t.Fatalf("ProbeWithCaller(137) = %v, want ErrUnsupportedChain", err)
	}
	if len(mc.calls) != 0 {
		t.Fatalf("refused chain profiles made %d calls, want 0", len(mc.calls))
	}

	// Sepolia profile talking to an RPC that reports Mainnet (0x1) fails with both ErrWrongChain and ErrMainnetRefused.
	_, err := ProbeWithCaller(context.Background(), mc, core.Sepolia)
	if !errors.Is(err, ErrWrongChain) || !errors.Is(err, core.ErrMainnetRefused) {
		t.Fatalf("Sepolia on Mainnet RPC = %v, want ErrWrongChain+ErrMainnetRefused", err)
	}

	// Sepolia profile talking to Anvil RPC (0x7a69) fails with ErrWrongChain.
	mcAnvil := &mockCaller{chainHex: "0x7a69"}
	if _, err := ReadBalanceWithCaller(context.Background(), mcAnvil, core.Sepolia, addr, time.Now); !errors.Is(err, ErrWrongChain) {
		t.Fatalf("Sepolia on Anvil RPC = %v, want ErrWrongChain", err)
	}
}

func TestMalformedHeadersRefused(t *testing.T) {
	badHeaders := []string{
		`null`,
		`[]`,
		`{}`,
		`{"number":"0x1"}`,
		`{"hash":"0x0000000000000000000000000000000000000000000000000000000000000001"}`,
		`{"number":"not-hex","hash":"0x0000000000000000000000000000000000000000000000000000000000000001"}`,
	}
	for _, raw := range badHeaders {
		if _, err := VerifyHeaderJSON(json.RawMessage(raw)); !errors.Is(err, ErrBadResponse) {
			t.Errorf("VerifyHeaderJSON(%s) = %v, want ErrBadResponse", raw, err)
		}
	}
}

func TestEIP1898UnsupportedAndReorgRetry(t *testing.T) {
	sepoliaRaw, _ := loadFixtureBlockResult(t, "sepolia-block-12055580.json")
	anvilRaw, _ := loadFixtureBlockResult(t, "anvil-amsterdam-block.json")
	addr, _ := core.ParseAddress("0x52908400098527886E0F7030069857D2E4169EE7")

	// 1. EIP-1898 unsupported (-32601, -32004, -32602) fails immediately without retry.
	for _, code := range []int{-32601, -32004, -32602} {
		mc := &mockCaller{
			chainHex:  "0xaa36a7",
			blockJSON: []json.RawMessage{sepoliaRaw},
			balResp: []struct {
				raw json.RawMessage
				err error
			}{{err: &rpc.RemoteError{Code: code}}},
		}
		if _, err := ProbeWithCaller(context.Background(), mc, core.Sepolia); !errors.Is(err, ErrEIP1898Unsupported) {
			t.Errorf("code %d probe err = %v, want ErrEIP1898Unsupported", code, err)
		}
		if len(mc.calls) != 3 { // eth_chainId, eth_getBlockByNumber, eth_getBalance (zero retry)
			t.Errorf("code %d made %d calls, want 3 (no retry)", code, len(mc.calls))
		}
	}

	// 2. Non-canonical reorg (-32000 or -32001) retries ONCE with a fresh header fetch and succeeds.
	for _, code := range []int{-32000, -32001} {
		mc := &mockCaller{
			chainHex:  "0x7a69",
			blockJSON: []json.RawMessage{anvilRaw, anvilRaw},
			balResp: []struct {
				raw json.RawMessage
				err error
			}{
				{err: &rpc.RemoteError{Code: code}},
				{raw: json.RawMessage(`"0xde0b6b3a7640000"`)}, // 1 ETH
			},
		}
		bal, err := ReadBalanceWithCaller(context.Background(), mc, core.Anvil, addr, time.Now)
		if err != nil || bal.FormattedETH != "1" {
			t.Fatalf("code %d single reorg retry failed: bal=%+v err=%v", code, bal, err)
		}
		if len(mc.calls) != 5 { // chainId + (head + bal fail) + (head + bal ok)
			t.Fatalf("code %d single reorg retry calls = %d, want 5", code, len(mc.calls))
		}
	}

	// 3. Persistent reorg across both attempts returns ErrReorg (at most 1 retry).
	mcFail := &mockCaller{
		chainHex:  "0x7a69",
		blockJSON: []json.RawMessage{anvilRaw, anvilRaw},
		balResp: []struct {
			raw json.RawMessage
			err error
		}{
			{err: &rpc.RemoteError{Code: -32000}},
			{err: &rpc.RemoteError{Code: -32001}},
		},
	}
	if _, err := ReadBalanceWithCaller(context.Background(), mcFail, core.Anvil, addr, time.Now); !errors.Is(err, ErrReorg) {
		t.Fatalf("persistent reorg err = %v, want ErrReorg", err)
	}
	if len(mcFail.calls) != 5 {
		t.Fatalf("persistent reorg calls = %d, want 5", len(mcFail.calls))
	}
}

func TestBigIntWeiFormattingAndQuantityEdgeCases(t *testing.T) {
	anvilRaw, _ := loadFixtureBlockResult(t, "anvil-amsterdam-block.json")
	addr, _ := core.ParseAddress("0x52908400098527886E0F7030069857D2E4169EE7")

	// Max uint256 = 2^256 - 1 = 115792089237316195423570985008687907853269984665640564039457.584007913129639935 ETH
	maxU256Hex := "0x" + strings.Repeat("f", 64)
	cases := []struct {
		hex     string
		wantWei string
		wantETH string
	}{
		{"0x0", "0", "0"},
		{"0x1", "1", "0.000000000000000001"},
		{"0xde0b6b3a7640000", "1000000000000000000", "1"},
		{"0x14d1120d7b160000", "1500000000000000000", "1.5"},
		{"0x1a13b86000000000000000", "1234567890123456789012345678"[:0] + "", ""}, // replaced below with exact literal
		{maxU256Hex, "115792089237316195423570985008687907853269984665640564039457584007913129639935", "115792089237316195423570985008687907853269984665640564039457.584007913129639935"},
	}
	// Replace test vector 4 with exact >2^53 precision value: 123456.789012345678901234 ETH
	bigVal, _ := new(big.Int).SetString("123456789012345678901234", 10)
	cases[4] = struct {
		hex     string
		wantWei string
		wantETH string
	}{
		hex:     "0x" + bigVal.Text(16),
		wantWei: "123456789012345678901234",
		wantETH: "123456.789012345678901234",
	}

	for _, tc := range cases {
		mc := &mockCaller{
			chainHex:  "0x7a69",
			blockJSON: []json.RawMessage{anvilRaw},
			balResp: []struct {
				raw json.RawMessage
				err error
			}{{raw: json.RawMessage(`"` + tc.hex + `"`)}},
		}
		// Test clock slightly behind block timestamp -> HeaderAgeSec clamps to 0.
		bal, err := ReadBalanceWithCaller(context.Background(), mc, core.Anvil, addr, func() time.Time {
			return time.Unix(1000, 0)
		})
		if err != nil {
			t.Fatalf("hex %s: err = %v", tc.hex, err)
		}
		if bal.Wei.String() != tc.wantWei || bal.FormattedETH != tc.wantETH || bal.HeaderAgeSec != 0 {
			t.Errorf("hex %s: got wei=%s eth=%s age=%d, want wei=%s eth=%s age=0",
				tc.hex, bal.Wei.String(), bal.FormattedETH, bal.HeaderAgeSec, tc.wantWei, tc.wantETH)
		}
	}

	// Malformed or overflowing (>256-bit) hex quantities rejected.
	badQuantities := []string{
		`""`,
		`"0x"`,
		`"0x00"`,
		`"0x01"`,
		`"0x1_0"`,
		`"-0x1"`,
		`"1234"`,
		`"` + "0x1" + strings.Repeat("0", 64) + `"`, // 257 bits
		`123`,
		`null`,
	}
	for _, raw := range badQuantities {
		if _, err := parseQuantity(json.RawMessage(raw), 256); !errors.Is(err, ErrBadResponse) {
			t.Errorf("parseQuantity(%s) = %v, want ErrBadResponse", raw, err)
		}
	}
}

type dispatchCaller struct {
	calls []recordedCall
	fn    func(method string, args ...any) (json.RawMessage, error)
}

func (d *dispatchCaller) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	d.calls = append(d.calls, recordedCall{method: method, args: args})
	return d.fn(method, args...)
}

func TestReadPassVerifyTokenBalanceCodeAndLatestNonce(t *testing.T) {
	anvilRaw, blockObj := loadFixtureBlockResult(t, "anvil-amsterdam-block.json")
	wantHash := common.HexToHash(blockObj["hash"].(string))
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	usdc, _ := reg.BySymbol("USDC")
	owner, _ := core.ParseAddress("0x52908400098527886E0F7030069857D2E4169EE7")

	var badDecimals bool
	var emptyCode bool
	dc := &dispatchCaller{}
	dc.fn = func(method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getBlockByNumber":
			return anvilRaw, nil
		case "eth_getCode":
			if emptyCode && args[0] == usdc.Address.LowerHex() {
				return json.RawMessage(`"0x"`), nil
			}
			return json.RawMessage(`"0x6000"`), nil
		case "eth_getTransactionCount":
			if len(args) != 2 || args[1] != "latest" {
				t.Errorf("eth_getTransactionCount block arg = %#v, want strictly \"latest\"", args)
			}
			return json.RawMessage(`"0x9"`), nil
		case "eth_getBalance":
			bp, ok := args[1].(BlockHashParam)
			if !ok || bp.BlockHash != wantHash.Hex() || !bp.RequireCanonical {
				return nil, &rpc.RemoteError{Code: -32602}
			}
			return json.RawMessage(`"0x64"`), nil
		case "eth_call":
			callObj := args[0].(map[string]any)
			data := callObj["data"].(string)
			if strings.HasPrefix(data, "0x313ce567") {
				to, err := core.ParseAddress(callObj["to"].(string))
				tok, ok := reg.ByAddress(to)
				if err != nil || !ok {
					return nil, &rpc.RemoteError{Code: 3}
				}
				decimals := tok.Decimals
				if badDecimals && tok == usdc {
					decimals++
				}
				return json.RawMessage(fmt.Sprintf(`"0x%064x"`, decimals)), nil
			}
			if strings.HasPrefix(data, "0x70a08231") {
				if !strings.HasSuffix(strings.ToLower(data), strings.ToLower(owner.LowerHex()[2:])) {
					t.Errorf("balanceOf arg mismatch: %s", data)
				}
				return json.RawMessage(`"0x` + strings.Repeat("0", 62) + `ff"`), nil
			}
			return nil, &rpc.RemoteError{Code: 3}
		default:
			return nil, rpc.ErrMethod
		}
	}

	reader, err := NewReader(dc, core.Anvil, ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if reader.LogChunk() != DefaultLogChunk || reader.LightClient() {
		t.Fatalf("unexpected default reader config: chunk=%d light=%v", reader.LogChunk(), reader.LightClient())
	}

	head, err := reader.StartCheck(context.Background(), reg)
	if err != nil || head.Hash != wantHash {
		t.Fatalf("StartCheck: head=%+v err=%v", head, err)
	}

	var nonce uint64
	var tokBal core.Units
	_, err = reader.RunPass(context.Background(), func(ctx context.Context, pass *ReadPass) error {
		var err error
		if nonce, err = pass.Nonce(ctx, owner); err != nil {
			return err
		}
		if tokBal, err = pass.TokenBalance(ctx, reg, usdc, owner); err != nil {
			return err
		}
		// Unlisted token must be refused.
		if err := pass.VerifyToken(ctx, reg, registry.Token{Symbol: "FAKE", Decimals: 6, Address: owner}); !errors.Is(err, ErrToken) {
			t.Errorf("unlisted token err = %v, want ErrToken", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunPass: %v", err)
	}
	if nonce != 9 || tokBal.String() != "255" {
		t.Fatalf("nonce=%d tokBal=%s", nonce, tokBal)
	}

	// Wrong decimals refused.
	badDecimals = true
	if _, err := reader.StartCheck(context.Background(), reg); !errors.Is(err, ErrToken) {
		t.Fatalf("changed decimals err = %v, want ErrToken", err)
	}
	// Empty token code refused.
	badDecimals, emptyCode = false, true
	if _, err := reader.StartCheck(context.Background(), reg); !errors.Is(err, ErrToken) {
		t.Fatalf("empty token code err = %v, want ErrToken", err)
	}
}

func TestMaxHeadLagStalenessCheck(t *testing.T) {
	sepoliaRaw, blockObj := loadFixtureBlockResult(t, "sepolia-block-12055580.json")
	blockTS, _ := hexutil.DecodeUint64(blockObj["timestamp"].(string))

	dc := &dispatchCaller{fn: func(method string, _ ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0xaa36a7"`), nil
		case "eth_getBlockByNumber":
			return sepoliaRaw, nil
		default:
			return nil, rpc.ErrMethod
		}
	}}

	// Exactly 120s old -> allowed.
	rFresh, err := NewReader(dc, core.Sepolia, ProfileOptions{
		MaxHeadLag: MaxHeadLag,
		Clock:      func() time.Time { return time.Unix(int64(blockTS)+120, 0) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rFresh.BeginPass(context.Background()); err != nil {
		t.Fatalf("120s head rejected: %v", err)
	}

	// 121s old -> ErrStale.
	rStale, err := NewReader(dc, core.Sepolia, ProfileOptions{
		MaxHeadLag: MaxHeadLag,
		Clock:      func() time.Time { return time.Unix(int64(blockTS)+121, 0) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rStale.BeginPass(context.Background()); !errors.Is(err, ErrStale) {
		t.Fatalf("121s head err = %v, want ErrStale", err)
	}
}

func TestSepoliaForkIDParityAndCheckForkConfig(t *testing.T) {
	genRaw, _ := loadFixtureBlockResult(t, "sepolia-block-0.json")
	headRaw, _ := loadFixtureBlockResult(t, "sepolia-block-12055580.json")
	genHeader, _, err := decodeFullHeader(genRaw)
	if err != nil {
		t.Fatal(err)
	}
	headHeader, headSummary, err := decodeFullHeader(headRaw)
	if err != nil {
		t.Fatal(err)
	}
	genBlock := types.NewBlockWithHeader(genHeader)

	// Cross-verify pure-Go SepoliaForkID against go-ethereum core/forkid across every Sepolia fork boundary.
	checkPoints := []struct {
		num  uint64
		time uint64
	}{
		{0, genHeader.Time},
		{1735370, 1655733600},
		{1735371, 1655733600},
		{3000000, 1677557088},
		{5000000, 1706655072},
		{7000000, 1741159776},
		{9000000, 1760427360},
		{9500000, 1761017184},
		{10000000, 1761607008},
		{headSummary.Number, headHeader.Time},
	}
	for _, pt := range checkPoints {
		got := SepoliaForkID(genHeader.Time, pt.num, pt.time)
		want := forkid.NewID(params.SepoliaChainConfig, genBlock, pt.num, pt.time)
		if got != want.Hash {
			t.Errorf("SepoliaForkID(num=%d, time=%d) = %x, want %x", pt.num, pt.time, got, want.Hash)
		}
	}

	wantFork := SepoliaForkID(genHeader.Time, headSummary.Number, headSummary.TimeUnix)
	wantForkHex := hexutil.Encode(wantFork[:])
	var configResp json.RawMessage
	var configErr error
	dc := &dispatchCaller{fn: func(method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0xaa36a7"`), nil
		case "eth_getBlockByNumber":
			if len(args) > 0 && args[0] == "0x0" {
				return genRaw, nil
			}
			return headRaw, nil
		case "eth_config":
			return configResp, configErr
		default:
			return nil, rpc.ErrMethod
		}
	}}

	reader, err := NewReader(dc, core.Sepolia, ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Matching EIP-7910 forkId succeeds.
	configResp = json.RawMessage(`{"current":{"forkId":"` + wantForkHex + `"}}`)
	pass, err := reader.BeginPass(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := pass.CheckForkConfig(context.Background()); err != nil {
		t.Fatalf("matching CheckForkConfig: %v", err)
	}

	// 2. Wrong forkId fails with ErrWrongFork.
	configResp = json.RawMessage(`{"current":{"forkId":"0xdeadbeef"}}`)
	if err := pass.CheckForkConfig(context.Background()); !errors.Is(err, ErrWrongFork) {
		t.Fatalf("wrong forkId err = %v, want ErrWrongFork", err)
	}

	// 3. -32601 (eth_config unsupported) passes gracefully.
	configResp, configErr = nil, &rpc.RemoteError{Code: -32601}
	if err := pass.CheckForkConfig(context.Background()); err != nil {
		t.Fatalf("unsupported eth_config err = %v, want nil", err)
	}
}

func TestHeliosLightClientFallbackVsNormalStrictEIP1898(t *testing.T) {
	sepoliaRaw, blockObj := loadFixtureBlockResult(t, "sepolia-block-12055580.json")
	wantHash := common.HexToHash(blockObj["hash"].(string))
	wantNumHex := hexutil.EncodeUint64(12055580)
	addr, _ := core.ParseAddress("0x52908400098527886E0F7030069857D2E4169EE7")

	// Mock Helios node that returns -32602 on EIP-1898 object params, accepts hex block numbers,
	// and requires "latest" on eth_getTransactionCount.
	makeHeliosMock := func(reorgOnEnd bool) *dispatchCaller {
		endCount := 0
		return &dispatchCaller{fn: func(method string, args ...any) (json.RawMessage, error) {
			switch method {
			case "eth_chainId":
				return json.RawMessage(`"0xaa36a7"`), nil
			case "eth_getBlockByNumber":
				if len(args) > 0 && args[0] == wantNumHex && reorgOnEnd {
					endCount++
					// Return another valid header at the same height with a different hash.
					alt := types.Header{Number: big.NewInt(12055580), Difficulty: big.NewInt(0), Time: uint64(endCount + 1)}
					return json.Marshal(&alt)
				}
				return sepoliaRaw, nil
			case "eth_getBalance":
				if _, isEIP1898 := args[1].(BlockHashParam); isEIP1898 {
					return nil, &rpc.RemoteError{Code: -32602}
				}
				if args[1] != wantNumHex {
					t.Errorf("fallback eth_getBalance pin = %#v, want %q", args[1], wantNumHex)
				}
				return json.RawMessage(`"0xde0b6b3a7640000"`), nil
			case "eth_getTransactionCount":
				if args[1] != "latest" {
					t.Errorf("Helios nonce block param = %#v, want \"latest\"", args[1])
				}
				return json.RawMessage(`"0x4"`), nil
			default:
				return nil, rpc.ErrMethod
			}
		}}
	}

	// 1. Normal RPC (LightClient == false) MUST hard-fail on -32602 (DA-13).
	normalMock := makeHeliosMock(false)
	normalReader, err := NewReader(normalMock, core.Sepolia, ProfileOptions{LightClient: false})
	if err != nil {
		t.Fatal(err)
	}
	if normalReader.LogChunk() != DefaultLogChunk {
		t.Fatalf("normal LogChunk = %d, want %d", normalReader.LogChunk(), DefaultLogChunk)
	}
	if _, err := normalReader.Probe(context.Background()); !errors.Is(err, ErrEIP1898Unsupported) {
		t.Fatalf("normal RPC on -32602 = %v, want ErrEIP1898Unsupported", err)
	}

	// 2. Opt-in Helios LightClient (LightClient == true): defaults LogChunk=500, probes EIP-1898 first,
	// falls back ONLY on -32602 to hex block number + end-of-pass Header.Hash() verification.
	heliosMock := makeHeliosMock(false)
	heliosReader, err := NewReader(heliosMock, core.Sepolia, ProfileOptions{LightClient: true})
	if err != nil {
		t.Fatal(err)
	}
	if heliosReader.LogChunk() != LightClientLogChunk {
		t.Fatalf("Helios LogChunk = %d, want %d", heliosReader.LogChunk(), LightClientLogChunk)
	}
	probe, err := heliosReader.Probe(context.Background())
	if err != nil {
		t.Fatalf("Helios Probe: %v", err)
	}
	if probe.EIP1898OK || !probe.LightClientFallback || probe.BlockHash != wantHash.Hex() || !heliosReader.UseNumberPin() {
		t.Fatalf("unexpected Helios probe: %+v useNumberPin=%v", probe, heliosReader.UseNumberPin())
	}

	// Subsequent pass uses hex block number directly and verifies end-of-pass header hash + latest nonce.
	var bal core.Wei
	var nonce uint64
	_, err = heliosReader.RunPass(context.Background(), func(ctx context.Context, pass *ReadPass) error {
		var err error
		if bal, err = pass.Balance(ctx, addr); err != nil {
			return err
		}
		nonce, err = pass.Nonce(ctx, addr)
		return err
	})
	if err != nil || core.FormatETH(bal) != "1" || nonce != 4 {
		t.Fatalf("Helios pass: bal=%s nonce=%d err=%v", core.FormatETH(bal), nonce, err)
	}

	// 3. Helios fallback catches reorg at end-of-pass eth_getBlockByNumber verification.
	reorgMock := makeHeliosMock(true)
	reorgReader, err := NewReader(reorgMock, core.Sepolia, ProfileOptions{LightClient: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reorgReader.Probe(context.Background()); !errors.Is(err, ErrReorg) {
		t.Fatalf("Helios reorg on end check = %v, want ErrReorg", err)
	}
}

func makeSignedTestTx(t *testing.T, chainID uint64, nonce uint64) *types.Transaction {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	to := common.HexToAddress("0x2222222222222222222222222222222222222222")
	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   new(big.Int).SetUint64(chainID),
		Nonce:     nonce,
		GasTipCap: big.NewInt(1_000_000_000),
		GasFeeCap: big.NewInt(2_000_000_000),
		Gas:       21000,
		To:        &to,
		Value:     big.NewInt(1000),
	})
	signed, err := types.SignTx(tx, types.LatestSignerForChainID(new(big.Int).SetUint64(chainID)), key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func marshalTxWithBlock(t *testing.T, tx *types.Transaction, blockHash *common.Hash) json.RawMessage {
	t.Helper()
	raw, err := tx.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	if blockHash != nil {
		obj["blockHash"] = blockHash.Hex()
	}
	out, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func makeMinedBlockFixture(t *testing.T, num uint64, txs types.Transactions, receipts types.Receipts) (common.Hash, json.RawMessage, json.RawMessage) {
	t.Helper()
	var gasUsed uint64
	if len(receipts) > 0 {
		gasUsed = receipts[len(receipts)-1].CumulativeGasUsed
	}
	h := &types.Header{
		Number:      new(big.Int).SetUint64(num),
		Difficulty:  big.NewInt(0),
		Time:        100,
		GasLimit:    30_000_000,
		GasUsed:     gasUsed,
		BaseFee:     big.NewInt(1_000_000_000),
		TxHash:      TransactionsRoot(txs),
		ReceiptHash: ReceiptsRoot(receipts),
	}
	hash := h.Hash()
	rawHeader, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(rawHeader, &obj); err != nil {
		t.Fatal(err)
	}
	obj["hash"] = hash.Hex()
	rawTxs := make([]json.RawMessage, len(txs))
	for i, tx := range txs {
		b, err := tx.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		var txObj map[string]any
		if err := json.Unmarshal(b, &txObj); err != nil {
			t.Fatal(err)
		}
		txObj["blockHash"] = hash.Hex()
		txObj["blockNumber"] = hexutil.EncodeUint64(num)
		txObj["transactionIndex"] = hexutil.EncodeUint64(uint64(i))
		rawTxs[i], _ = json.Marshal(txObj)
	}
	obj["transactions"] = rawTxs
	blockRaw, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	rawRecs := make([]json.RawMessage, len(receipts))
	for i, r := range receipts {
		cp := *r
		cp.BlockHash = hash
		cp.BlockNumber = new(big.Int).SetUint64(num)
		cp.TransactionIndex = uint(i)
		b, err := cp.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		rawRecs[i] = b
	}
	recsRaw, err := json.Marshal(rawRecs)
	if err != nil {
		t.Fatal(err)
	}
	return hash, blockRaw, recsRaw
}

func TestMinedAndMinedWithHeadsVerification(t *testing.T) {
	tx := makeSignedTestTx(t, 31337, 0)
	txHash := tx.Hash()
	baseReceipt := &types.Receipt{
		Type:              tx.Type(),
		Status:            types.ReceiptStatusSuccessful,
		CumulativeGasUsed: 21000,
		GasUsed:           21000,
		TxHash:            txHash,
		BlockNumber:       big.NewInt(1),
		TransactionIndex:  0,
		EffectiveGasPrice: big.NewInt(1_000_000_000),
		Logs:              []*types.Log{},
	}
	blockHash, blockRaw, blockRecsRaw := makeMinedBlockFixture(t, 1, types.Transactions{tx}, types.Receipts{baseReceipt})

	goodReceipt := func() json.RawMessage {
		cp := *baseReceipt
		cp.BlockHash = blockHash
		b, err := cp.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	// 1. Unknown tx returns empty MinedTx.
	dcNull := &dispatchCaller{fn: func(method string, _ ...any) (json.RawMessage, error) {
		return json.RawMessage(`null`), nil
	}}
	if m, err := Mined(context.Background(), dcNull, txHash); err != nil || m.Tx != nil {
		t.Fatalf("unknown tx: m=%+v err=%v", m, err)
	}

	// 2. Pending tx (no blockHash, null receipt).
	dcPending := &dispatchCaller{fn: func(method string, _ ...any) (json.RawMessage, error) {
		if method == "eth_getTransactionByHash" {
			return marshalTxWithBlock(t, tx, nil), nil
		}
		return json.RawMessage(`null`), nil
	}}
	if m, err := Mined(context.Background(), dcPending, txHash); err != nil || m.Tx == nil || m.Receipt != nil {
		t.Fatalf("pending tx: m=%+v err=%v", m, err)
	}

	// 3. Boundary lag retry: attempt 1 has mined tx + null receipt; attempt 2 has both mined.
	latestHeader := types.Header{Number: big.NewInt(5), Difficulty: big.NewInt(0), Time: 100}
	latestRaw, _ := json.Marshal(&latestHeader)
	receiptCalls := 0
	dcLag := &dispatchCaller{fn: func(method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_getTransactionByHash":
			return marshalTxWithBlock(t, tx, &blockHash), nil
		case "eth_getTransactionReceipt":
			receiptCalls++
			if receiptCalls == 1 {
				return json.RawMessage(`null`), nil
			}
			return goodReceipt(), nil
		case "eth_getBlockReceipts":
			return blockRecsRaw, nil
		case "eth_getBlockByNumber":
			switch args[0] {
			case "0x1":
				return blockRaw, nil
			case "latest":
				return latestRaw, nil
			case "finalized":
				return json.RawMessage(`null`), nil
			}
		}
		return nil, rpc.ErrMethod
	}}
	m, err := MinedWithHeads(context.Background(), dcLag, txHash)
	if err != nil {
		t.Fatalf("MinedWithHeads with 1 boundary retry: %v", err)
	}
	if receiptCalls != 2 || m.Tx.Hash() != txHash || m.Header.Hash() != blockHash || m.Latest != 5 || m.Finalized != 0 {
		t.Fatalf("unexpected MinedTx: calls=%d tx=%s header=%s latest=%d fin=%d", receiptCalls, m.Tx.Hash(), m.Header.Hash(), m.Latest, m.Finalized)
	}

	// 4. Forged tx hash mismatch rejected with ErrInconsistent.
	otherTx := makeSignedTestTx(t, 31337, 99)
	dcWrongTx := &dispatchCaller{fn: func(method string, _ ...any) (json.RawMessage, error) {
		if method == "eth_getTransactionByHash" {
			return marshalTxWithBlock(t, otherTx, &blockHash), nil
		}
		return goodReceipt(), nil
	}}
	if _, err := Mined(context.Background(), dcWrongTx, txHash); !errors.Is(err, ErrInconsistent) {
		t.Fatalf("wrong tx hash = %v, want ErrInconsistent", err)
	}

	// 5. Receipt blockHash mismatch with verified header at height rejected with ErrInconsistent.
	otherHeader := types.Header{Number: big.NewInt(1), Difficulty: big.NewInt(0), Time: 999}
	otherBlockRaw, _ := json.Marshal(&otherHeader)
	dcBadHeader := &dispatchCaller{fn: func(method string, _ ...any) (json.RawMessage, error) {
		switch method {
		case "eth_getTransactionByHash":
			return marshalTxWithBlock(t, tx, &blockHash), nil
		case "eth_getTransactionReceipt":
			return goodReceipt(), nil
		case "eth_getBlockByNumber":
			return otherBlockRaw, nil
		}
		return nil, rpc.ErrMethod
	}}
	if _, err := Mined(context.Background(), dcBadHeader, txHash); !errors.Is(err, ErrInconsistent) {
		t.Fatalf("header/receipt block hash mismatch = %v, want ErrInconsistent", err)
	}

	// 6. H-SURV-03: Forged receipt status (claiming reverted tx succeeded) rejected via receiptsRoot.
	revertedReceipt := *baseReceipt
	revertedReceipt.Status = types.ReceiptStatusFailed
	revHash, revBlockRaw, revRecsRaw := makeMinedBlockFixture(t, 1, types.Transactions{tx}, types.Receipts{&revertedReceipt})
	forgedSuccess := *baseReceipt
	forgedSuccess.Status = types.ReceiptStatusSuccessful
	forgedSuccess.BlockHash = revHash
	forgedSuccessRaw, _ := forgedSuccess.MarshalJSON()
	forgedBlockRecs, _ := json.Marshal([]json.RawMessage{forgedSuccessRaw})

	// 6a. Malicious RPC lies in BOTH eth_getTransactionReceipt AND eth_getBlockReceipts.
	dcForgedBoth := &dispatchCaller{fn: func(method string, _ ...any) (json.RawMessage, error) {
		switch method {
		case "eth_getTransactionByHash":
			return marshalTxWithBlock(t, tx, &revHash), nil
		case "eth_getTransactionReceipt":
			return forgedSuccessRaw, nil
		case "eth_getBlockByNumber":
			return revBlockRaw, nil
		case "eth_getBlockReceipts":
			return forgedBlockRecs, nil
		}
		return nil, rpc.ErrMethod
	}}
	if _, err := Mined(context.Background(), dcForgedBoth, txHash); !errors.Is(err, ErrInconsistent) {
		t.Fatalf("forged receipt status (both) = %v, want ErrInconsistent", err)
	}

	// 6b. Malicious RPC lies in eth_getTransactionReceipt while eth_getBlockReceipts returns real reverted receipt.
	dcForgedSingle := &dispatchCaller{fn: func(method string, _ ...any) (json.RawMessage, error) {
		switch method {
		case "eth_getTransactionByHash":
			return marshalTxWithBlock(t, tx, &revHash), nil
		case "eth_getTransactionReceipt":
			return forgedSuccessRaw, nil
		case "eth_getBlockByNumber":
			return revBlockRaw, nil
		case "eth_getBlockReceipts":
			return revRecsRaw, nil
		}
		return nil, rpc.ErrMethod
	}}
	if _, err := Mined(context.Background(), dcForgedSingle, txHash); !errors.Is(err, ErrInconsistent) {
		t.Fatalf("forged single receipt vs block receipts = %v, want ErrInconsistent", err)
	}

	// 6c. Malicious RPC returns -32601 on eth_getBlockReceipts to try to bypass receiptsRoot check.
	dcForgedFallback := &dispatchCaller{fn: func(method string, _ ...any) (json.RawMessage, error) {
		switch method {
		case "eth_getTransactionByHash":
			return marshalTxWithBlock(t, tx, &revHash), nil
		case "eth_getTransactionReceipt":
			return forgedSuccessRaw, nil
		case "eth_getBlockByNumber":
			return revBlockRaw, nil
		case "eth_getBlockReceipts":
			return nil, &rpc.RemoteError{Code: -32601}
		}
		return nil, rpc.ErrMethod
	}}
	if _, err := Mined(context.Background(), dcForgedFallback, txHash); !errors.Is(err, ErrInconsistent) {
		t.Fatalf("forged receipt with -32601 eth_getBlockReceipts = %v, want ErrInconsistent", err)
	}

	// 6d. Forged block omitting the transaction (mismatched transactionsRoot) rejected.
	anvilRaw, blockObj := loadFixtureBlockResult(t, "anvil-amsterdam-block.json")
	emptyBlockHash := common.HexToHash(blockObj["hash"].(string))
	emptyRec := *baseReceipt
	emptyRec.BlockHash = emptyBlockHash
	emptyRecRaw, _ := emptyRec.MarshalJSON()
	dcEmptyBlock := &dispatchCaller{fn: func(method string, _ ...any) (json.RawMessage, error) {
		switch method {
		case "eth_getTransactionByHash":
			return marshalTxWithBlock(t, tx, &emptyBlockHash), nil
		case "eth_getTransactionReceipt":
			return emptyRecRaw, nil
		case "eth_getBlockByNumber":
			return anvilRaw, nil
		case "eth_getBlockReceipts":
			return json.RawMessage(`[]`), nil
		}
		return nil, rpc.ErrMethod
	}}
	if _, err := Mined(context.Background(), dcEmptyBlock, txHash); !errors.Is(err, ErrInconsistent) {
		t.Fatalf("receipt claimed in empty block = %v, want ErrInconsistent", err)
	}

	// 6e. Forged per-tx GasUsed (disagreeing with CumulativeGasUsed delta even though ReceiptsRoot matches) rejected.
	forgedGasRec := *baseReceipt
	forgedGasRec.BlockHash = blockHash
	forgedGasRec.GasUsed = 999_999
	forgedGasRecRaw, _ := forgedGasRec.MarshalJSON()
	forgedGasBlockRecs, _ := json.Marshal([]json.RawMessage{forgedGasRecRaw})
	dcForgedGas := &dispatchCaller{fn: func(method string, _ ...any) (json.RawMessage, error) {
		switch method {
		case "eth_getTransactionByHash":
			return marshalTxWithBlock(t, tx, &blockHash), nil
		case "eth_getTransactionReceipt":
			return forgedGasRecRaw, nil
		case "eth_getBlockByNumber":
			return blockRaw, nil
		case "eth_getBlockReceipts":
			return forgedGasBlockRecs, nil
		}
		return nil, rpc.ErrMethod
	}}
	if _, err := Mined(context.Background(), dcForgedGas, txHash); !errors.Is(err, ErrInconsistent) {
		t.Fatalf("forged receipt GasUsed = %v, want ErrInconsistent", err)
	}

	// 6f. Fallback per-tx receipt verification chunks large blocks (> receiptFallbackBatchSize = 32) cleanly.
	const bigCount = receiptFallbackBatchSize + 3
	bigTxs := make(types.Transactions, bigCount)
	bigRecs := make(types.Receipts, bigCount)
	var cum uint64
	for i := range bigCount {
		btx := makeSignedTestTx(t, 31337, uint64(i))
		cum += 21000
		bigTxs[i] = btx
		bigRecs[i] = &types.Receipt{
			Type:              btx.Type(),
			Status:            types.ReceiptStatusSuccessful,
			CumulativeGasUsed: cum,
			GasUsed:           21000,
			TxHash:            btx.Hash(),
			BlockNumber:       big.NewInt(2),
			TransactionIndex:  uint(i),
			EffectiveGasPrice: big.NewInt(1_000_000_000),
			Logs:              []*types.Log{},
		}
	}
	bigHash, bigBlockRaw, _ := makeMinedBlockFixture(t, 2, bigTxs, bigRecs)
	bigRecByHash := make(map[string]json.RawMessage, bigCount)
	for i, r := range bigRecs {
		cp := *r
		cp.BlockHash = bigHash
		cp.BlockNumber = big.NewInt(2)
		cp.TransactionIndex = uint(i)
		b, err := cp.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		bigRecByHash[strings.ToLower(cp.TxHash.Hex())] = b
	}
	targetTx := bigTxs[bigCount-1]
	targetTxRaw := marshalTxWithBlock(t, targetTx, &bigHash)
	var targetObj map[string]any
	_ = json.Unmarshal(targetTxRaw, &targetObj)
	targetObj["transactionIndex"] = hexutil.EncodeUint64(uint64(bigCount - 1))
	targetTxRaw, _ = json.Marshal(targetObj)
	dcBigFallback := &dispatchCaller{fn: func(method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_getTransactionByHash":
			return targetTxRaw, nil
		case "eth_getTransactionReceipt":
			return bigRecByHash[strings.ToLower(args[0].(string))], nil
		case "eth_getBlockByNumber":
			return bigBlockRaw, nil
		case "eth_getBlockReceipts":
			return nil, &rpc.RemoteError{Code: -32601}
		}
		return nil, rpc.ErrMethod
	}}
	bigMined, err := Mined(context.Background(), dcBigFallback, targetTx.Hash())
	if err != nil || bigMined.Receipt == nil || bigMined.Receipt.TxHash != targetTx.Hash() {
		t.Fatalf("chunked receipt fallback (%d txs) = %+v, err=%v", bigCount, bigMined, err)
	}
}

func TestServiceLightClientOptionEnforcesLoopbackSepoliaOnly(t *testing.T) {
	hdr := &types.Header{
		ParentHash:  common.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111"),
		UncleHash:   types.EmptyUncleHash,
		Root:        types.EmptyRootHash,
		TxHash:      types.EmptyTxsHash,
		ReceiptHash: types.EmptyReceiptsHash,
		Difficulty:  big.NewInt(0),
		Number:      big.NewInt(10),
		GasLimit:    30_000_000,
		Time:        uint64(time.Now().Unix()) - 5,
		BaseFee:     big.NewInt(1_000_000_000),
	}
	raw, _ := json.Marshal(hdr)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	m["hash"] = hdr.Hash().Hex()
	hdrJSON, _ := json.Marshal(m)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     uint64            `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_chainId":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": core.Anvil.Hex()})
		case "eth_getBlockByNumber":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": json.RawMessage(hdrJSON)})
		case "eth_getBalance":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32602, "message": "no eip-1898"}})
		}
	}))
	defer srv.Close()

	ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{RawURL: srv.URL, Journal: &countingJournal{}})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()

	svc := NewService()
	// Passing lightClient=true on Anvil MUST NOT activate Helios EIP-1898 downgrade.
	if _, err := svc.ProbeRPCWithOptions(context.Background(), ep, core.Anvil, true); !errors.Is(err, ErrEIP1898Unsupported) {
		t.Fatalf("ProbeRPCWithOptions(Anvil, lightClient=true) = %v, want ErrEIP1898Unsupported", err)
	}
	addr, _ := core.ParseAddress("0x1111111111111111111111111111111111111111")
	if _, err := svc.ReadBalanceWithOptions(context.Background(), ep, core.Anvil, addr, true); !errors.Is(err, ErrEIP1898Unsupported) {
		t.Fatalf("ReadBalanceWithOptions(Anvil, lightClient=true) = %v, want ErrEIP1898Unsupported", err)
	}
}

// callErrCaller answers the reads of one pass at the Anvil fixture head, and every
// eth_call with err.
type callErrCaller struct {
	head  json.RawMessage
	err   error
	calls int
}

func (c *callErrCaller) Call(_ context.Context, method string, _ ...any) (json.RawMessage, error) {
	switch method {
	case "eth_chainId":
		return json.RawMessage(`"0x7a69"`), nil
	case "eth_getBlockByNumber", "eth_getBlockByHash":
		return c.head, nil
	case "eth_call":
		c.calls++
		return nil, c.err
	}
	return nil, rpc.ErrMethod
}

// A node that answers a reverted eth_call with -32000 and its revert data gets the same
// ErrReverted as code 3, with the data kept. A -32000 without revert data stays a reorg.
func TestCallContractTreatsRevertDataUnderMinus32000AsARevert(t *testing.T) {
	head, _ := loadFixtureBlockResult(t, "anvil-amsterdam-block.json")
	to := core.Address{0x77}
	data := []byte{0x55, 0x6f, 0x18, 0x30}
	for _, tc := range []struct {
		name     string
		err      *rpc.RemoteError
		reverted bool
	}{
		{"code 3", &rpc.RemoteError{Code: 3, Data: data}, true},
		{"code -32000 with revert data", &rpc.RemoteError{Code: -32000, Data: data}, true},
		{"code -32000 without revert data", &rpc.RemoteError{Code: -32000}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &callErrCaller{head: head, err: tc.err}
			r, err := NewReader(c, core.Anvil, ProfileOptions{})
			if err != nil {
				t.Fatal(err)
			}
			_, err = r.RunPass(t.Context(), func(ctx context.Context, pass *ReadPass) error {
				_, err := pass.CallContract(ctx, to, []byte{0x01})
				return err
			})
			if errors.Is(err, ErrReverted) != tc.reverted {
				t.Fatalf("err = %v, want reverted %v", err, tc.reverted)
			}
			var rem *rpc.RemoteError
			if tc.reverted && (!errors.As(err, &rem) || !bytes.Equal(rem.RevertData(), data) || c.calls != 1) {
				t.Fatalf("revert data = %x after %d calls", rem.RevertData(), c.calls)
			}
			if !tc.reverted && !errors.Is(err, ErrReorg) {
				t.Fatalf("a -32000 without revert data = %v, want ErrReorg", err)
			}
		})
	}
}
