package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"
	"testing"

	"accesslayer/internal/egress"
)

// recordingPoster answers each post with reply and records its body.
type recordingPoster struct {
	bodies [][]byte
	reply  func(id uint64) *egress.Response
}

func (p *recordingPoster) PostJSON(_ context.Context, body []byte) (*egress.Response, error) {
	p.bodies = append(p.bodies, append([]byte(nil), body...))
	var req struct {
		ID uint64 `json:"id"`
	}
	_ = json.Unmarshal(body, &req)
	return p.reply(req.ID), nil
}

func okReply(id uint64) *egress.Response {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": nil})
	return &egress.Response{StatusCode: 200, Body: body}
}

func TestLocalnetAdminSetBalance(t *testing.T) {
	ctx := context.Background()
	if NewLocalnetAdmin(nil).SetBalance(ctx, [20]byte{1}, big.NewInt(1)) == nil {
		t.Fatal("a LocalnetAdmin with no endpoint must refuse")
	}

	p := &recordingPoster{reply: okReply}
	admin := NewLocalnetAdmin(p)
	addr := [20]byte{0xab, 0xcd, 19: 0xef}
	wei, _ := new(big.Int).SetString("10000000000000000001", 10)
	if err := admin.SetBalance(ctx, addr, wei); err != nil {
		t.Fatalf("SetBalance: %v", err)
	}
	if len(p.bodies) != 1 {
		t.Fatalf("posts = %d, want 1", len(p.bodies))
	}
	var req struct {
		JSONRPC string   `json:"jsonrpc"`
		ID      uint64   `json:"id"`
		Method  string   `json:"method"`
		Params  []string `json:"params"`
	}
	dec := json.NewDecoder(bytes.NewReader(p.bodies[0]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		t.Fatalf("request %s: %v", p.bodies[0], err)
	}
	want := []string{"0xabcd0000000000000000000000000000000000ef", "0x8ac7230489e80001"}
	if req.JSONRPC != "2.0" || req.Method != "anvil_setBalance" || !reflect.DeepEqual(req.Params, want) {
		t.Fatalf("request = %+v, want anvil_setBalance %v", req, want)
	}

	// A refused or impossible balance never reaches the network.
	for _, bad := range []*big.Int{nil, big.NewInt(-1), new(big.Int).Lsh(big.NewInt(1), 256)} {
		if err := admin.SetBalance(ctx, addr, bad); err == nil {
			t.Errorf("SetBalance(%v) succeeded", bad)
		}
	}
	if len(p.bodies) != 1 {
		t.Fatalf("posts after refused balances = %d, want 1", len(p.bodies))
	}

	// The network's errors come back without their text.
	p.reply = func(id uint64) *egress.Response {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32601, "message": "Method not found"}})
		return &egress.Response{StatusCode: 200, Body: body}
	}
	var rem *RemoteError
	if err := admin.SetBalance(ctx, addr, wei); !errors.As(err, &rem) || rem.Code != -32601 {
		t.Fatalf("SetBalance against a refusing node = %v, want a remote error", err)
	}
	p.reply = func(uint64) *egress.Response { return &egress.Response{StatusCode: 500} }
	if err := admin.SetBalance(ctx, addr, wei); !errors.Is(err, ErrHTTPStatus) {
		t.Fatalf("SetBalance against HTTP 500 = %v", err)
	}
}

func TestLocalnetAdminForkMethods(t *testing.T) {
	ctx := t.Context()
	p := &recordingPoster{reply: func(id uint64) *egress.Response {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": true})
		return &egress.Response{StatusCode: 200, Body: body}
	}}
	admin := NewLocalnetAdmin(p)
	if err := admin.ResetToFork(ctx, "https://example.com/archive", 10); err == nil {
		t.Fatal("reset accepted a public URL")
	}
	if err := admin.ClearCode(ctx, [20]byte{1}); err == nil {
		t.Fatal("clear accepted a non-default account")
	}
	if len(p.bodies) != 0 {
		t.Fatal("refused operations reached the node")
	}
	if err := admin.ResetToFork(ctx, "http://127.0.0.1:42872/f/0123456789abcdef0123456789abcdef", 10); err != nil {
		t.Fatal(err)
	}
	if err := admin.ClearDefaultAccountCode(ctx); err != nil {
		t.Fatal(err)
	}
	if err := admin.SetTokenBalance(ctx, [20]byte{1}, [20]byte{}, 0, big.NewInt(1)); err != nil {
		t.Fatal(err)
	}
	if got, want := len(p.bodies), 12; got != want {
		t.Fatalf("posts = %d, want %d", got, want)
	}
	if !bytes.Contains(p.bodies[11], []byte("0xad3228b676f7d3cd4284a5443f17f1962b36e491b30a40b2405849e597ba5fb5")) {
		t.Fatalf("storage key: %s", p.bodies[11])
	}
}
