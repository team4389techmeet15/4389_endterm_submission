package rpc

import (
	"context"
	"os"
	"testing"
	"time"

	"accesslayer/internal/egress"
)

// TestLiveWebSocketNewHeads opens the watcher's newHeads subscription on a real RPC, such as
// https://ethereum-sepolia-rpc.publicnode.com, and waits for one block. Set AL_WS_LIVE_RPC.
func TestLiveWebSocketNewHeads(t *testing.T) {
	url := os.Getenv("AL_WS_LIVE_RPC")
	if url == "" {
		t.Skip("set AL_WS_LIVE_RPC to an HTTPS RPC that also serves WebSocket")
	}
	ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{RawURL: url, Journal: nopJournal{}})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	wake := make(chan struct{}, 1)
	connected := make(chan struct{}, 1)
	go WatchHeads(ctx, ep.DialWebSocket, wake, func(s SocketState) {
		if s.Connected {
			select {
			case connected <- struct{}{}:
			default:
			}
		} else if s.Err != nil {
			t.Logf("socket: %v", s.Err)
		}
	})
	select {
	case <-connected:
	case <-ctx.Done():
		t.Fatal("no subscription")
	}
	select {
	case <-wake:
		t.Log("received a newHeads notification")
	case <-ctx.Done():
		t.Fatal("no new head within 60 s")
	}
}
