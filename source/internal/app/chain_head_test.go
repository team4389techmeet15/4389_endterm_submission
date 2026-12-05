package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
)

// headChainReader is a ChainReader that also reads the latest verified header.
type headChainReader struct {
	mockChainReader
	head ChainHead
	hits int
}

func (r *headChainReader) ReadHead(_ context.Context, ep *egress.RPCEndpoint, expected core.ChainID) (ChainHead, error) {
	r.hits++
	h := r.head
	h.ChainID = expected
	return h, nil
}

func TestGetChainHeadReadsLatestVerifiedHeader(t *testing.T) {
	h := newTestHarness(t)
	reader := &headChainReader{head: ChainHead{BlockNumber: 6021488, BlockTimeUnix: 1760000000, BaseFeeWei: "1500000000"}}
	h.api.chainReader = reader
	activateRPCAt(t, h, "http://127.0.0.1:8545")

	got, err := h.api.GetChainHead(t.Context(), GetChainHeadRequest{})
	if err != nil {
		t.Fatalf("GetChainHead: %v", err)
	}
	want := GetChainHeadResponse{ChainID: uint64(core.Anvil), BlockNumber: 6021488, BlockTimeUnix: 1760000000, BaseFeeWei: "1500000000"}
	if got != want || reader.hits != 1 {
		t.Fatalf("GetChainHead = %+v (hits %d), want %+v", got, reader.hits, want)
	}
}

func TestGetChainHeadWithoutRPC(t *testing.T) {
	h := newTestHarness(t)
	h.api.chainReader = &headChainReader{}
	if _, err := h.api.GetChainHead(t.Context(), GetChainHeadRequest{}); err == nil || !strings.Contains(err.Error(), "rpc_not_configured") {
		t.Fatalf("GetChainHead without RPC err = %v, want rpc_not_configured", err)
	}
}

func TestGetChainHeadWithoutHeadReader(t *testing.T) {
	h := newTestHarness(t)
	activateRPCAt(t, h, "http://127.0.0.1:8545")
	if _, err := h.api.GetChainHead(t.Context(), GetChainHeadRequest{}); err == nil || !strings.Contains(err.Error(), "chain_reader_unavailable") {
		t.Fatalf("GetChainHead without a head reader err = %v, want chain_reader_unavailable", err)
	}
}

func TestGetChainHeadDoesNotWaitForTheChainGate(t *testing.T) {
	h := newTestHarness(t)
	reader := &headChainReader{}
	h.api.chainReader = reader
	activateRPCAt(t, h, "http://127.0.0.1:8545")
	h.api.chainGate <- struct{}{}
	defer func() { <-h.api.chainGate }()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := h.api.GetChainHead(ctx, GetChainHeadRequest{}); err == nil || !strings.Contains(err.Error(), "chain_busy") {
		t.Fatalf("GetChainHead with the gate taken err = %v, want chain_busy", err)
	}
	if reader.hits != 0 {
		t.Fatalf("the header was read %d times while the gate was taken", reader.hits)
	}
}
