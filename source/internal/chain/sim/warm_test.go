package sim

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"accesslayer/internal/chain/rpc"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

// batchSource serves eth_getStorageAt in batches and records each batch.
type batchSource struct {
	mu      sync.Mutex
	batches [][]rpc.BatchCall
	values  map[string]string // "addr/key" -> result; missing keys answer with an item error
	fail    bool
}

func (b *batchSource) Call(context.Context, string, ...any) (json.RawMessage, error) {
	return nil, errors.New("unexpected single call")
}

func (b *batchSource) CallBatch(_ context.Context, calls []rpc.BatchCall) ([]rpc.BatchResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.batches = append(b.batches, calls)
	if b.fail {
		return nil, errors.New("batch refused")
	}
	out := make([]rpc.BatchResult, len(calls))
	for i, c := range calls {
		v, ok := b.values[c.Args[0].(string)+"/"+c.Args[1].(string)]
		if !ok {
			out[i] = rpc.BatchResult{Err: &rpc.RemoteError{Code: -32000}}
			continue
		}
		out[i] = rpc.BatchResult{Result: json.RawMessage(`"` + v + `"`)}
	}
	return out, nil
}

// setStorageAnvil records anvil_setStorageAt calls and refuses one slot.
type setStorageAnvil struct {
	mu     sync.Mutex
	set    map[string]string
	refuse string
}

func (a *setStorageAnvil) serveHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	w.Header().Set("Content-Type", "application/json")
	if req.Method != "anvil_setStorageAt" || len(req.Params) != 3 {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"error":{"code":-32601,"message":"method not found"}}`))
		return
	}
	var addr, key, val string
	_ = json.Unmarshal(req.Params[0], &addr)
	_ = json.Unmarshal(req.Params[1], &key)
	_ = json.Unmarshal(req.Params[2], &val)
	a.mu.Lock()
	defer a.mu.Unlock()
	if addr+"/"+key == a.refuse {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"error":{"code":-32603,"message":"refused"}}`))
		return
	}
	a.set[addr+"/"+key] = val
	_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":true}`))
}

func TestPreloadStorageBatchesAndLoadsSlots(t *testing.T) {
	token := common.HexToAddress("0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238")
	k1, k2, k3, k4 := common.HexToHash("0x01"), common.HexToHash("0x02"), common.HexToHash("0x03"), common.HexToHash("0x04")
	id := func(k common.Hash) string { return token.Hex() + "/" + k.Hex() }

	fa := &setStorageAnvil{set: map[string]string{}, refuse: id(k3)}
	srv := httptest.NewServer(http.HandlerFunc(fa.serveHTTP))
	defer srv.Close()
	client, err := newAnvilRPCClient(newLoopbackSimEndpoint(t, srv))
	if err != nil {
		t.Fatal(err)
	}
	src := &batchSource{values: map[string]string{
		id(k1): "0x" + "00000000000000000000000000000000000000000000000000000000000f4240",
		id(k2): "0x5", // short values are left-padded
		id(k3): "0x" + "0000000000000000000000000000000000000000000000000000000000000007",
		// k4 missing: the item errors
	}}
	s := &AnvilSimulator{cfg: AnvilConfig{Source: src}, anvil: client}
	slots := []storageSlot{{token, k1}, {token, k2}, {token, k3}, {token, k4}}
	headHash := [32]byte{29: 0xba, 30: 0x6f, 31: 0x84}
	wantBlockHash := hexutil.Encode(headHash[:])

	missed := s.preloadStorage(context.Background(), headHash, slots, 4)

	if len(src.batches) != 1 || len(src.batches[0]) != 4 {
		t.Fatalf("batches = %+v, want one batch of 4", src.batches)
	}
	for _, c := range src.batches[0] {
		ref, ok := c.Args[2].(map[string]string)
		if c.Method != "eth_getStorageAt" || !ok || ref["blockHash"] != wantBlockHash {
			t.Fatalf("batch call = %+v, want eth_getStorageAt with EIP-1898 blockHash %s", c, wantBlockHash)
		}
	}
	if got := fa.set[id(k1)]; got != common.HexToHash("0xf4240").Hex() {
		t.Errorf("slot 1 = %q", got)
	}
	if got := fa.set[id(k2)]; got != common.HexToHash("0x5").Hex() {
		t.Errorf("slot 2 = %q, want left-padded 0x5", got)
	}
	if len(fa.set) != 2 {
		t.Errorf("loaded %d slots, want 2: %v", len(fa.set), fa.set)
	}
	// k3 (Anvil refused the write) and k4 (no batch value) fall back to Anvil's own reads.
	want := map[common.Hash]bool{k3: true, k4: true}
	if len(missed) != 2 || !want[missed[0].key] || !want[missed[1].key] {
		t.Fatalf("missed = %+v, want slots 3 and 4", missed)
	}
}

func TestPreloadStorageFallsBackWithoutBatch(t *testing.T) {
	slots := []storageSlot{{common.HexToAddress("0x01"), common.HexToHash("0x01")}}
	headHash := [32]byte{31: 0x01}

	// A failed batch preloads nothing.
	src := &batchSource{fail: true}
	s := &AnvilSimulator{cfg: AnvilConfig{Source: src}}
	if missed := s.preloadStorage(context.Background(), headHash, slots, 4); len(missed) != 1 {
		t.Fatalf("failed batch: missed = %+v, want all slots", missed)
	}

	// A zero block hash skips preloading without making upstream calls.
	srcZero := &batchSource{}
	s = &AnvilSimulator{cfg: AnvilConfig{Source: srcZero}}
	if missed := s.preloadStorage(context.Background(), [32]byte{}, slots, 4); len(missed) != 1 || len(srcZero.batches) != 0 {
		t.Fatalf("zero hash: missed = %+v batches = %d, want all slots and zero calls", missed, len(srcZero.batches))
	}

	// A source without CallBatch preloads nothing and makes no Anvil calls.
	s = &AnvilSimulator{cfg: AnvilConfig{Source: &fakeSourceCaller{}}}
	if missed := s.preloadStorage(context.Background(), headHash, slots, 4); len(missed) != 1 {
		t.Fatalf("no batch support: missed = %+v, want all slots", missed)
	}
}

func TestParseStorageWord(t *testing.T) {
	cases := []struct {
		raw string
		ok  bool
	}{
		{`"0x0000000000000000000000000000000000000000000000000000000000000001"`, true},
		{`"0x1"`, true},
		{`"0x"`, false},
		{`"1"`, false},
		{`"0xzz"`, false},
		{`12`, false},
		{`"0x10000000000000000000000000000000000000000000000000000000000000000"`, false}, // 65 digits
	}
	for _, c := range cases {
		if _, got := parseStorageWord(json.RawMessage(c.raw)); got != c.ok {
			t.Errorf("parseStorageWord(%s) ok = %v, want %v", c.raw, got, c.ok)
		}
	}
}
