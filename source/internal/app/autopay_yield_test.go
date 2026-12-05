package app

import (
	"context"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

// useRPC saves an active RPC profile for chainID at url, with url as its stored secret.
func (h *testHarness) useRPC(t *testing.T, chainID core.ChainID, url string) {
	t.Helper()
	ctx := context.Background()
	p := store.RPCProfile{ID: "rpc-" + chainID.Hex(), Label: "test", ChainID: chainID, SafeOrigin: url,
		SecretRef: "000000000000000000000000000000e5", CreatedAtMs: 100, UpdatedAtMs: 100}
	sec := secrets.New([]byte(url))
	defer sec.Zero()
	if err := h.secrets.Put(ctx, p.SecretRef, sec); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertRPCProfile(ctx, p, true); err != nil {
		t.Fatal(err)
	}
}

// Autopay defers to the user only while a user action waits for the chain or a payment
// review is open. The app's own chain reads, like receipt tracking, never hold it back.
func TestAutopayDefersToUserChainActions(t *testing.T) {
	h := newTestHarness(t)
	a := h.api
	if a.userChainActive() {
		t.Fatal("active with no user action")
	}
	a.chainWaiters.Add(1)
	if !a.userChainActive() {
		t.Fatal("a waiting user action was not seen")
	}
	a.chainWaiters.Add(-1)
	a.noteReviewOpen(h.now.Add(2 * time.Minute))
	if !a.userChainActive() {
		t.Fatal("an open review was not seen")
	}
	h.now = h.now.Add(2*time.Minute + time.Second)
	if a.userChainActive() {
		t.Fatal("still deferring after the review expired")
	}
	a.noteReviewOpen(h.now.Add(time.Minute))
	a.noteReviewOpen(time.Time{})
	if a.userChainActive() {
		t.Fatal("deferring after the review was used")
	}

	// A chain read, user or passive, leaves no waiter and no deferral behind.
	h.useRPC(t, 11155111, "http://127.0.0.1:1")
	for _, ctx := range []context.Context{context.Background(), context.WithValue(context.Background(), passiveChainKey{}, true)} {
		if rt, err := a.openChain(ctx, 11155111); err == nil {
			rt.close()
		}
	}
	if a.chainWaiters.Load() != 0 || a.userChainActive() {
		t.Fatalf("waiters %d, active %v", a.chainWaiters.Load(), a.userChainActive())
	}
}

// A passive read waiting for the chain does not count as a user waiting.
func TestPassiveChainReadIsNotAWaiter(t *testing.T) {
	h := newTestHarness(t)
	a := h.api
	a.chainGate <- struct{}{} // something holds the chain
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), passiveChainKey{}, true))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = a.openChain(ctx, 11155111)
	}()
	time.Sleep(50 * time.Millisecond)
	if a.chainWaiters.Load() != 0 {
		t.Fatal("a passive read counted as a waiting user")
	}
	cancel()
	<-done
	<-a.chainGate
}
