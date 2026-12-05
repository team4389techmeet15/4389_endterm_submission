package watch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/core"
)

// fakeSource is an in-memory chain: scripted blocks, code, storage, call results and logs.
type fakeSource struct {
	chain   uint64
	head    uint64
	hashes  map[uint64]string
	code    map[string]string // address -> 0x code
	storage map[string]string // address|slot -> 0x word
	calls   map[string]string // to|data -> 0x result
	logs    []Log             // returned for any eth_getLogs, filtered by range
	errs    map[string]error  // method -> error
	extra   func(method string, args []any) (json.RawMessage, error, bool)
	seen    []string
}

func newFake() *fakeSource {
	return &fakeSource{chain: 11155111, head: 100, hashes: map[uint64]string{}, code: map[string]string{}, storage: map[string]string{}, calls: map[string]string{}, errs: map[string]error{}}
}

func (f *fakeSource) ChainID() uint64 { return f.chain }

func (f *fakeSource) hash(n uint64) string {
	if h, ok := f.hashes[n]; ok {
		return h
	}
	return fmt.Sprintf("0x%064x", n)
}

func (f *fakeSource) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	f.seen = append(f.seen, method)
	if err := f.errs[method]; err != nil {
		return nil, err
	}
	if f.extra != nil {
		if raw, err, ok := f.extra(method, args); ok {
			return raw, err
		}
	}
	str := func(s string) (json.RawMessage, error) { return json.Marshal(s) }
	switch method {
	case "eth_getBlockByNumber":
		n := f.head
		if tag := args[0].(string); tag != "latest" {
			v, _ := strconv.ParseUint(strings.TrimPrefix(tag, "0x"), 16, 64)
			n = v
		}
		return json.Marshal(map[string]string{"number": "0x" + strconv.FormatUint(n, 16), "hash": f.hash(n)})
	case "eth_getCode":
		c, ok := f.code[args[0].(string)]
		if !ok {
			c = "0x"
		}
		return str(c)
	case "eth_getStorageAt":
		w, ok := f.storage[args[0].(string)+"|"+args[1].(string)]
		if !ok {
			w = "0x" + strings.Repeat("0", 64)
		}
		return str(w)
	case "eth_call":
		m := args[0].(map[string]string)
		return str(f.calls[m["to"]+"|"+m["data"]])
	case "eth_getLogs":
		q := args[0].(map[string]any)
		from, _ := strconv.ParseUint(strings.TrimPrefix(q["fromBlock"].(string), "0x"), 16, 64)
		to, _ := strconv.ParseUint(strings.TrimPrefix(q["toBlock"].(string), "0x"), 16, 64)
		var out []Log
		for _, l := range f.logs {
			n, _ := strconv.ParseUint(strings.TrimPrefix(l.BlockNumber, "0x"), 16, 64)
			if n >= from && n <= to {
				out = append(out, l)
			}
		}
		if out == nil {
			out = []Log{}
		}
		return json.Marshal(out)
	}
	return nil, fmt.Errorf("unexpected method %s", method)
}

func addr(t *testing.T, s string) core.Address {
	t.Helper()
	a, err := core.ParseAddress(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestERC1967SlotsMatchTheStandard(t *testing.T) {
	// ERC-1967 (https://ercs.ethereum.org/ERCS/erc-1967), checked 2026-11-28.
	for got, want := range map[string]string{
		SlotImplementation: "0x360894a13ba1a3210667c828492db98dca3e2076cc3735a920a3ca505d382bbc",
		SlotAdmin:          "0xb53127684a568b3173ae13b9f8a6016e243e63b6e8ee1178d6a717850b5d6103",
		SlotBeacon:         "0xa3f0ad74e5423aebfd80d3ef4346578335a9a72aeaee59ff6cb3582b35133d50",
	} {
		if got != want {
			t.Errorf("slot %s, want %s", got, want)
		}
	}
	if ApprovalTopic != "0x8c5be1e5ebec7d5bd14f71427d1e84f3dd0314c0f7b2291e5b200ac8c7c3b925" {
		t.Errorf("Approval topic %s", ApprovalTopic)
	}
}

func TestNextRange(t *testing.T) {
	for _, c := range []struct {
		next, head, chunk uint64
		from, to          uint64
		ok                bool
	}{
		{10, 100, 50, 10, 59, true},
		{60, 100, 50, 60, 98, true}, // never past head - 2
		{99, 100, 50, 0, 0, false},  // caught up
		{98, 100, 50, 98, 98, true},
		{0, 1, 50, 0, 0, false}, // head below the confirm depth
		{5, 100, 0, 0, 0, false},
	} {
		from, to, ok := NextRange(c.next, c.head, ConfirmDepth, c.chunk)
		if from != c.from || to != c.to || ok != c.ok {
			t.Errorf("NextRange(%d, %d, chunk %d) = %d..%d %t, want %d..%d %t", c.next, c.head, c.chunk, from, to, ok, c.from, c.to, c.ok)
		}
	}
}

func TestReorgAndRewind(t *testing.T) {
	if CheckReorg("", "0xab") || CheckReorg("0xAB", "0xab") || !CheckReorg("0xab", "0xcd") {
		t.Fatal("CheckReorg")
	}
	if got := Rewind(1000, ReorgRewind, 900); got != 936 {
		t.Errorf("Rewind = %d", got)
	}
	if got := Rewind(950, ReorgRewind, 900); got != 900 {
		t.Errorf("Rewind below the floor = %d", got)
	}
}

func TestDedupeKey(t *testing.T) {
	a := DedupeKey(1, "approvals", "0xblock", "0xtx", "3")
	if a != DedupeKey(1, "approvals", "0xBLOCK", "0xTX", "3") {
		t.Error("the key depends on letter case")
	}
	for _, other := range []string{DedupeKey(1, "approvals", "0xother", "0xtx", "3"), DedupeKey(2, "approvals", "0xblock", "0xtx", "3"), DedupeKey(1, "code", "0xblock", "0xtx", "3")} {
		if other == a {
			t.Error("different alerts share a key")
		}
	}
}

func approvalLog(token, owner, spender core.Address, value int64, block uint64) Log {
	return Log{
		Address:     token.LowerHex(),
		Topics:      []string{ApprovalTopic, AddressTopic(owner), AddressTopic(spender)},
		Data:        fmt.Sprintf("0x%064x", value),
		BlockNumber: "0x" + strconv.FormatUint(block, 16),
		BlockHash:   fmt.Sprintf("0x%064x", block),
		TxHash:      fmt.Sprintf("0x%064x", block*7),
		LogIndex:    "0x0",
	}
}

func TestLogsValidateAndDecodeApprovals(t *testing.T) {
	ctx := context.Background()
	token := addr(t, "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238")
	owner := addr(t, "0x70997970C51812dc3A010C7d01b50e0d17dc79C8")
	spender := addr(t, "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC")
	f := newFake()
	f.logs = []Log{approvalLog(token, owner, spender, 5_000_000, 50)}
	logs, err := Logs(ctx, f, []core.Address{token}, []any{ApprovalTopic, AddressTopic(owner)}, 40, 60)
	if err != nil || len(logs) != 1 || logs[0].Block() != 50 {
		t.Fatalf("logs = %+v, %v", logs, err)
	}
	ap, ok := DecodeApproval(logs[0])
	if !ok || ap.Token != token || ap.Owner != owner || ap.Spender != spender || ap.Value.Int64() != 5_000_000 {
		t.Fatalf("approval = %+v %t", ap, ok)
	}

	bad := map[string]Log{}
	removed := approvalLog(token, owner, spender, 1, 50)
	removed.Removed = true
	bad["removed"] = removed
	other := approvalLog(spender, owner, spender, 1, 50)
	bad["other address"] = other
	for name, l := range bad {
		f.logs = []Log{l}
		if _, err := Logs(ctx, f, []core.Address{token}, nil, 40, 60); !errors.Is(err, ErrInconsistent) {
			t.Errorf("%s: err = %v, want ErrInconsistent", name, err)
		}
	}
	// A provider that ignores the range is caught too.
	f.extra = func(method string, _ []any) (json.RawMessage, error, bool) {
		if method != "eth_getLogs" {
			return nil, nil, false
		}
		raw, _ := json.Marshal([]Log{approvalLog(token, owner, spender, 1, 70)})
		return raw, nil, true
	}
	if _, err := Logs(ctx, f, []core.Address{token}, nil, 40, 60); !errors.Is(err, ErrInconsistent) {
		t.Errorf("out of range: err = %v", err)
	}
	f.extra = nil
	f.errs["eth_getLogs"] = errors.New("rpc error -32005: query returned more than 10000 results")
	if _, err := Logs(ctx, f, []core.Address{token}, nil, 0, 99); !errors.Is(err, ErrRangeTooLarge) {
		t.Errorf("range refusal: err = %v", err)
	}

	if _, ok := DecodeApproval(Log{Address: token.LowerHex(), Topics: []string{"0x01"}}); ok {
		t.Error("decoded a non-approval log")
	}
	if !IsRateLimit(errors.New("HTTP 429 Too Many Requests")) || IsRateLimit(errors.New("execution reverted")) {
		t.Error("IsRateLimit")
	}
}

func TestBaselineDetectsCodeAndProxyChanges(t *testing.T) {
	ctx := context.Background()
	proxy := addr(t, "0x1238536071E1c677A632429e3655c799b22cDA52")
	f := newFake()
	f.code[proxy.LowerHex()] = "0x6080604052"
	f.storage[proxy.LowerHex()+"|"+SlotImplementation] = "0x000000000000000000000000" + strings.Repeat("ab", 20)
	first, err := ReadBaseline(ctx, f, proxy, 100)
	if err != nil || first.CodeHash == "" || first.Impl != "0x"+strings.Repeat("ab", 20) || first.Admin != "" || first.Block != 100 {
		t.Fatalf("baseline = %+v, %v", first, err)
	}
	same, _ := ReadBaseline(ctx, f, proxy, 101)
	if c := first.Changes(same); len(c) != 0 {
		t.Fatalf("unchanged contract reports %v", c)
	}
	f.storage[proxy.LowerHex()+"|"+SlotImplementation] = "0x000000000000000000000000" + strings.Repeat("cd", 20)
	f.storage[proxy.LowerHex()+"|"+SlotAdmin] = "0x000000000000000000000000" + strings.Repeat("01", 20)
	upgraded, _ := ReadBaseline(ctx, f, proxy, 102)
	if c := first.Changes(upgraded); strings.Join(c, ",") != "proxy implementation,proxy admin" {
		t.Fatalf("upgrade reports %v", c)
	}
	delete(f.code, proxy.LowerHex())
	gone, _ := ReadBaseline(ctx, f, proxy, 103)
	if c := first.Changes(gone); len(c) == 0 || c[0] != "code removed" {
		t.Fatalf("self-destruct reports %v", c)
	}
}

func TestCallUint(t *testing.T) {
	ctx := context.Background()
	token := addr(t, "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238")
	f := newFake()
	f.calls[token.LowerHex()+"|0xdd62ed3e"] = fmt.Sprintf("0x%064x", 42)
	v, err := CallUint(ctx, f, token, []byte{0xdd, 0x62, 0xed, 0x3e}, 100)
	if err != nil || v.Cmp(big.NewInt(42)) != 0 {
		t.Fatalf("CallUint = %v, %v", v, err)
	}
	if _, err := CallUint(ctx, f, token, []byte{0x01}, 100); err == nil {
		t.Fatal("an empty call result was accepted")
	}
}
