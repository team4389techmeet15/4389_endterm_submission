package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"time"

	"accesslayer/internal/egress"
)

// Block wake-ups over a WebSocket (DA-99, contract watcher plan section 3.4). A
// subscription is a wake-up signal only: it never carries data that is stored or shown.
// eth_subscribe and eth_unsubscribe exist only here; the HTTPS client's allowlist does not
// include them.

// Reconnect backoff bounds.
const (
	wsBackoffMin = time.Second
	wsBackoffMax = time.Minute
	// wsStable is how long a socket must stay up before its backoff resets.
	wsStable = 2 * time.Minute
)

// ErrSubscribe is a server that did not answer eth_subscribe with a subscription ID.
var ErrSubscribe = errors.New("rpc: subscription refused")

// SocketState reports the WebSocket of one chain to its owner.
type SocketState struct {
	Connected bool
	Err       error
}

// WatchHeads keeps a newHeads subscription open on ep until ctx ends. It sends on wake
// (without blocking) for every new block, and reports each connect and disconnect on
// state. After a failure it reconnects with exponential backoff and jitter, from one
// second up to one minute. dial is ep.DialWebSocket outside tests.
func WatchHeads(ctx context.Context, dial func(context.Context) (*egress.WSConn, error), wake chan<- struct{}, state func(SocketState)) {
	backoff := wsBackoffMin
	for ctx.Err() == nil {
		started := time.Now()
		err := subscribeHeads(ctx, dial, wake, state)
		state(SocketState{Err: err})
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) >= wsStable {
			backoff = wsBackoffMin
		}
		// Full jitter: wait a random time up to the current backoff, at least a second.
		wait := wsBackoffMin + time.Duration(rand.Int64N(int64(backoff)))
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		backoff = min(backoff*2, wsBackoffMax)
	}
}

func subscribeHeads(ctx context.Context, dial func(context.Context) (*egress.WSConn, error), wake chan<- struct{}, state func(SocketState)) error {
	conn, err := dial(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	req, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "eth_subscribe", "params": []any{"newHeads"}})
	if err := conn.WriteText(req); err != nil {
		return err
	}
	subID := ""
	for {
		msg, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		var m struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
			Method string `json:"method"`
			Params struct {
				Subscription string `json:"subscription"`
			} `json:"params"`
		}
		if json.Unmarshal(msg, &m) != nil {
			continue // not JSON-RPC: dropped
		}
		if subID == "" {
			if string(m.ID) != "1" {
				continue
			}
			if m.Error != nil || json.Unmarshal(m.Result, &subID) != nil || subID == "" {
				return ErrSubscribe
			}
			state(SocketState{Connected: true})
			continue
		}
		// Only notifications of our own subscription wake the watcher.
		if m.Method != "eth_subscription" || m.Params.Subscription != subID {
			continue
		}
		select {
		case wake <- struct{}{}:
		default: // a pass is already pending: wake-ups coalesce
		}
	}
}
