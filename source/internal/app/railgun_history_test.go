package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

func TestRailgunHistoryFromTheEngine(t *testing.T) {
	f, _ := newRailgunOpsFixture(t)
	ctx := context.Background()
	usdc := mustAppAddr(t, "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238")
	unlisted := core.Address{0x99}
	txid := "0x" + strings.Repeat("ab", 32)
	other := "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"
	eb := &fakeEngineBridge{replies: map[walletbridge.EngineCommandKind]walletbridge.EngineReply{
		walletbridge.EngineSync: {},
		walletbridge.EngineHistory: {History: []walletbridge.RailgunHistoryItem{{
			TxID: txid, BlockNumber: 42, Timestamp: 1790000000, Category: walletbridge.RailgunHistoryTransferSend,
			Amounts: []walletbridge.RailgunHistoryAmount{
				{Kind: walletbridge.RailgunAmountSend, Token: usdc, Amount: core.UnitsFromUint64(2_500_000), Counterparty: other, POIValid: true},
				{Kind: walletbridge.RailgunAmountReceive, Token: unlisted, Amount: core.UnitsFromUint64(7)},
			},
		}}},
	}}
	f.h.api.actionBridge = eb
	f.h.api.browser = &engineHost{BrowserLauncher: f.h.api.browser}

	// Before the first full sync there is no history to show.
	if _, err := f.h.api.RailgunHistory(ctx, RailgunWalletRequest{}); apiCode(err) != "railgun_sync_incomplete" {
		t.Fatalf("before sync: %v", err)
	}

	if _, err := f.h.api.RailgunSync(ctx, RailgunWalletRequest{}); err != nil {
		t.Fatal(err)
	}
	keys, err := f.h.api.railgunKeys(ctx, core.Sepolia, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	defer keys.Zero()
	zk := core.EncodeZkAddress([32]byte{1}, [32]byte(keys.ViewingPublicKey()), 0)
	eb.started[0].OnReport(ctx, walletbridge.RailgunResult{Action: walletbridge.RailgunSync, ZkAddress: zk,
		SpendingPublicKey: strings.Repeat("ab", 64), ScanComplete: true, ScanPercent: 100})

	view, err := f.h.api.RailgunHistory(ctx, RailgunWalletRequest{})
	if err != nil || len(view.Items) != 1 {
		t.Fatalf("history: %+v %v", view, err)
	}
	it := view.Items[0]
	if it.TxID != txid || it.BlockNumber != 42 || it.TimestampMs != 1790000000000 || it.Category != "transfer_send" || len(it.Amounts) != 2 {
		t.Fatalf("item: %+v", it)
	}
	if a := it.Amounts[0]; a.Asset != "USDC" || a.Amount != "2.5" || !a.Listed || a.Counterparty != other || !a.POIValid {
		t.Fatalf("listed amount: %+v", a)
	}
	if a := it.Amounts[1]; a.Asset != "unlisted token" || a.Amount != "7" || a.Listed || a.POIValid {
		t.Fatalf("unlisted amount: %+v", a)
	}
	// The history command carried no key.
	for _, c := range eb.commands(walletbridge.EngineHistory) {
		if c.SpendingKey != nil || c.ShieldKey != nil {
			t.Fatal("history command carried a key")
		}
	}

	// A busy engine is a clear, retryable answer.
	eb.mu.Lock()
	eb.busy = true
	eb.mu.Unlock()
	if _, err := f.h.api.RailgunHistory(ctx, RailgunWalletRequest{}); apiCode(err) != "railgun_history_busy" {
		t.Fatalf("busy: %v", err)
	}
	eb.mu.Lock()
	eb.busy, eb.replies[walletbridge.EngineHistory] = false, walletbridge.EngineReply{}
	delete(eb.replies, walletbridge.EngineHistory)
	eb.mu.Unlock()
	if _, err := f.h.api.RailgunHistory(ctx, RailgunWalletRequest{}); apiCode(err) != "railgun_history_failed" {
		t.Fatalf("engine error: %v", err)
	}

	// With the engine stopped, the history is unavailable rather than read some other way.
	eb.StopEngine()
	f.h.api.stopRailgunEngine()
	f.h.api.browser = f.h.api.browser.(*engineHost).BrowserLauncher
	start := time.Now()
	if _, err := f.h.api.RailgunHistory(ctx, RailgunWalletRequest{}); apiCode(err) != "railgun_history_unavailable" {
		t.Fatalf("no engine: %v", err)
	}
	if time.Since(start) > railgunEngineWait+5*time.Second {
		t.Fatal("waited too long for an engine that cannot start")
	}
}

// A proof that outlasts the app's own limit says so, instead of "the engine stopped", and
// never falls back to a second attempt in the browser tab.
func TestRailgunTransferTimeoutSaysWhatHappened(t *testing.T) {
	f, _ := newRailgunOpsFixture(t)
	ctx := context.Background()
	eb := &fakeEngineBridge{replies: map[walletbridge.EngineCommandKind]walletbridge.EngineReply{walletbridge.EngineSync: {}}}
	f.h.api.actionBridge = eb
	f.h.api.browser = &engineHost{BrowserLauncher: f.h.api.browser}
	if _, err := f.h.api.RailgunSync(ctx, RailgunWalletRequest{}); err != nil {
		t.Fatal(err)
	}
	keys, err := f.h.api.railgunKeys(ctx, core.Sepolia, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	defer keys.Zero()
	zk := core.EncodeZkAddress([32]byte{1}, [32]byte(keys.ViewingPublicKey()), 0)
	eb.started[0].OnReport(ctx, walletbridge.RailgunResult{Action: walletbridge.RailgunSync, ZkAddress: zk,
		SpendingPublicKey: strings.Repeat("ab", 64), ScanComplete: true, ScanPercent: 100})
	if err := f.h.store.SetRailgunSettings(ctx, store.RailgunSettings{POIURL: "https://ppoi.fdi.network", IndexerEnabled: true}); err != nil {
		t.Fatal(err)
	}
	other := core.EncodeZkAddress([32]byte{2}, [32]byte{3}, core.Sepolia)

	eb.mu.Lock()
	eb.runErr = context.DeadlineExceeded
	eb.mu.Unlock()
	_, err = f.h.api.RailgunTransfer(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "1", Recipient: other})
	if apiCode(err) != "railgun_proof_timeout" {
		t.Fatalf("timeout: %v", err)
	}
	eb.mu.Lock()
	tabs := len(eb.railguns)
	eb.mu.Unlock()
	if tabs != 0 {
		t.Fatal("a timed-out proof was started again in the browser tab")
	}

	// The caller's own cancellation is not reported as our timeout.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	eb.mu.Lock()
	eb.runErr = context.Canceled
	eb.mu.Unlock()
	if _, err := f.h.api.RailgunTransfer(cctx, RailgunAmountRequest{Asset: "USDC", Amount: "1", Recipient: other}); apiCode(err) == "railgun_proof_timeout" {
		t.Fatal("a cancelled request was reported as a timeout")
	}
}

// A transfer being built shows on the Private wallet panel however often the user leaves
// and reopens it, blocks a second one, and leaves its outcome when it ends.
func TestRailgunOperationProgressSurvivesThePage(t *testing.T) {
	f, _ := newRailgunOpsFixture(t)
	ctx := context.Background()
	eb := &fakeEngineBridge{replies: map[walletbridge.EngineCommandKind]walletbridge.EngineReply{walletbridge.EngineSync: {}}}
	f.h.api.actionBridge = eb
	f.h.api.browser = &engineHost{BrowserLauncher: f.h.api.browser}
	if _, err := f.h.api.RailgunSync(ctx, RailgunWalletRequest{}); err != nil {
		t.Fatal(err)
	}
	keys, err := f.h.api.railgunKeys(ctx, core.Sepolia, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	defer keys.Zero()
	eb.started[0].OnReport(ctx, walletbridge.RailgunResult{Action: walletbridge.RailgunSync,
		ZkAddress:         core.EncodeZkAddress([32]byte{1}, [32]byte(keys.ViewingPublicKey()), 0),
		SpendingPublicKey: strings.Repeat("ab", 64), ScanComplete: true, ScanPercent: 100})
	if err := f.h.store.SetRailgunSettings(ctx, store.RailgunSettings{POIURL: "https://ppoi.fdi.network", IndexerEnabled: true}); err != nil {
		t.Fatal(err)
	}
	other := core.EncodeZkAddress([32]byte{2}, [32]byte{3}, core.Sepolia)

	gate := make(chan struct{})
	eb.mu.Lock()
	eb.gate, eb.runErr = gate, context.DeadlineExceeded
	eb.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := f.h.api.RailgunTransfer(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "1", Recipient: other})
		done <- err
	}()

	// The panel, opened again while the proof is built, shows it running.
	var view RailgunWalletView
	for deadline := time.Now().Add(2 * time.Second); ; {
		view, err = f.h.api.GetRailgunWallet(ctx, RailgunWalletRequest{})
		if err == nil && view.Operation != nil && view.Operation.State == "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no running operation on the panel: %+v %v", view.Operation, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if op := view.Operation; op.Kind != "transfer" || op.Asset != "USDC" || op.Amount != "1" || op.StartedAtMs == 0 {
		t.Fatalf("operation: %+v", op)
	}
	// A second click does not start a second proof.
	if _, err := f.h.api.RailgunTransfer(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "1", Recipient: other}); apiCode(err) != "railgun_operation_running" {
		t.Fatalf("second transfer: %v", err)
	}

	close(gate)
	if err := <-done; apiCode(err) != "railgun_proof_timeout" {
		t.Fatalf("transfer: %v", err)
	}
	view, _ = f.h.api.GetRailgunWallet(ctx, RailgunWalletRequest{})
	if op := view.Operation; op == nil || op.State != "failed" || op.Code != "railgun_proof_timeout" || op.Message == "" || op.EndedAtMs == 0 {
		t.Fatalf("outcome on the panel: %+v", view.Operation)
	}
	// The outcome is kept for a while, then the panel is clear again.
	f.h.advance(railgunOutcomeKeep + time.Minute)
	if view, _ = f.h.api.GetRailgunWallet(ctx, RailgunWalletRequest{}); view.Operation != nil {
		t.Fatalf("old outcome still shown: %+v", view.Operation)
	}
}
