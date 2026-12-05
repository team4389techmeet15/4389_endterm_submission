//go:build railgunbrowser

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/railgun"
	"accesslayer/internal/walletbridge"
)

// TestRailgunSyncInHeadlessChromium runs a real Railgun sync: the bundled engine in the
// wallet bridge page, Go keys, the Go proxy and a scripted Sepolia RPC with no Railgun
// events. It needs Chromium with Python Playwright and the fixed bridge port 42871.
//
//	go test -tags railgunbrowser -run RailgunSyncInHeadlessChromium -v ./internal/app
func TestRailgunSyncInHeadlessChromium(t *testing.T) {
	f := newRailgunFixture(t)
	ctx := context.Background()
	rpcURL, methods, mu := fakeSepolia(t)
	f.h.useRPC(t, core.Sepolia, rpcURL)
	f.h.now = time.Now()

	opened := make(chan string, 1)
	results := make(chan walletbridge.Result, 1)
	bridge := walletbridge.Start(walletbridge.Config{
		OpenURL: func(_ context.Context, _, u string) error { opened <- u; return nil },
		OnResult: func(ctx context.Context, res walletbridge.Result) error {
			_, err := RecordWalletAction(ctx, f.h.api, res)
			results <- res
			return err
		},
		TTL: 10 * time.Minute,
	})
	defer bridge.Close(context.Background())
	if !bridge.Available() {
		t.Skip("bridge port 42871 is busy")
	}
	f.h.api.actionBridge = bridge
	f.h.api.walletBridge = testBridgeAdapter{bridge}

	if _, err := f.h.api.CreateRailgunWallet(ctx, RailgunWalletRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.api.RailgunSync(ctx, RailgunWalletRequest{}); err != nil {
		t.Fatal(err)
	}
	runPage := func(wallet string) walletbridge.Result {
		t.Helper()
		url := <-opened
		args := []string{filepath.Join("testdata", "railgun_browser.py"), url, "300"}
		if wallet != "" {
			args = append(args, wallet)
		}
		cmd := exec.Command("python3", args...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Skip("python3 playwright unavailable")
		}
		defer cmd.Process.Kill()
		select {
		case res := <-results:
			t.Logf("result: status=%s code=%s railgun=%+v", res.Status, res.ErrorCode, res.Railgun)
			return res
		case <-time.After(6 * time.Minute):
			t.Fatal("no result")
		}
		return walletbridge.Result{}
	}
	res := runPage("")
	if res.Status != walletbridge.StatusOK || res.Railgun == nil || !res.Railgun.ScanComplete {
		t.Fatalf("sync did not complete")
	}
	view, err := f.h.api.GetRailgunWallet(ctx, RailgunWalletRequest{})
	if err != nil || !view.Synced || view.ZkAddress == "" || len(view.Balances) == 0 {
		t.Fatalf("wallet after sync: %+v, %v", view, err)
	}

	// Shield 1.5 USDC: the engine builds approve + shield, Go decodes both, the user
	// confirms, and the scripted wallet receives one atomic batch.
	if _, err := f.h.api.RailgunShield(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "1.5"}); err != nil {
		t.Fatal(err)
	}
	res = runPage(f.owner.Checksum())
	// The page waited for the batch, then synced: the result carries its transaction
	// and fresh balances.
	if res.Status != walletbridge.StatusOK || res.Railgun == nil || res.Railgun.BatchCallID != "batch-test-1" ||
		res.Railgun.TxHash != "0x"+strings.Repeat("cd", 32) || !res.Railgun.ScanComplete || len(res.Railgun.Balances) == 0 {
		t.Fatalf("shield result: %+v", res)
	}
	if c := f.h.prompter.lastConfirm(); c.Title != "Shield into your private balance?" || !strings.Contains(c.Message, "1.5 USDC") {
		t.Fatalf("review dialog: %+v", c)
	}

	// Shield 0.01 ETH: one relay-adapt multicall with the amount as value.
	if _, err := f.h.api.RailgunShield(ctx, RailgunAmountRequest{Asset: "ETH", Amount: "0.01"}); err != nil {
		t.Fatal(err)
	}
	res = runPage(f.owner.Checksum())
	if res.Status != walletbridge.StatusOK || res.Railgun == nil || res.Railgun.TxHash != "0x"+strings.Repeat("ab", 32) || !res.Railgun.ScanComplete {
		t.Fatalf("base shield result: %+v", res)
	}

	// A declined review never reaches the wallet.
	f.h.prompter.confirmAllow = false
	if _, err := f.h.api.RailgunShield(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "2"}); err != nil {
		t.Fatal(err)
	}
	res = runPage(f.owner.Checksum())
	if res.Status != walletbridge.StatusRejected {
		t.Fatalf("declined shield result: %+v", res)
	}
	mu.Lock()
	t.Logf("RPC methods: %v", methods)
	mu.Unlock()
}

type testBridgeAdapter struct{ b *walletbridge.Bridge }

func (a testBridgeAdapter) Available() bool           { return a.b.Available() }
func (a testBridgeAdapter) UnavailableReason() string { return a.b.UnavailableReason() }
func (a testBridgeAdapter) Cancel(ctx context.Context) error {
	return a.b.Cancel(ctx)
}
func (a testBridgeAdapter) StartConnect(context.Context, string) (WalletOperationInfo, error) {
	return WalletOperationInfo{}, nil
}
func (a testBridgeAdapter) StartSwitch(context.Context, string, core.ChainID, string) (WalletOperationInfo, error) {
	return WalletOperationInfo{}, nil
}
func (a testBridgeAdapter) ActiveOperation() *WalletOperationInfo { return nil }

// fakeSepolia is a scripted Sepolia RPC with no Railgun events. Receipts of the scripted
// wallet's transactions (hashes ab..ab and cd..cd) are mined; any other hash reverted.
func fakeSepolia(t *testing.T) (string, map[string]int, *sync.Mutex) {
	t.Helper()
	head := uint64(railgun.SepoliaDeploymentBlock + 700)
	fixture, err := os.ReadFile(filepath.Join("..", "chain", "read", "testdata", "sepolia-block-12055580.json"))
	if err != nil {
		t.Fatal(err)
	}
	var wrapped struct{ Result map[string]any }
	if err := json.Unmarshal(fixture, &wrapped); err != nil {
		t.Fatal(err)
	}
	block := wrapped.Result
	block["number"] = fmt.Sprintf("0x%x", head)
	var mu sync.Mutex
	methods := map[string]int{}
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		answer := func(q map[string]any) map[string]any {
			m, _ := q["method"].(string)
			mu.Lock()
			methods[m]++
			mu.Unlock()
			out := map[string]any{"jsonrpc": "2.0", "id": q["id"]}
			switch m {
			case "eth_chainId":
				out["result"] = "0xaa36a7"
			case "net_version":
				out["result"] = "11155111"
			case "eth_blockNumber":
				out["result"] = fmt.Sprintf("0x%x", head)
			case "eth_getBlockByNumber", "eth_getBlockByHash":
				out["result"] = block
			case "eth_getLogs":
				// Slow enough that the page's status line, refreshed every second, shows the scan.
				time.Sleep(700 * time.Millisecond)
				out["result"] = []any{}
			case "eth_call":
				out["result"] = "0x" + strings.Repeat("0", 64)
			case "eth_gasPrice", "eth_maxPriorityFeePerGas":
				out["result"] = "0x3b9aca00"
			case "eth_getTransactionReceipt":
				params, _ := q["params"].([]any)
				status := "0x0"
				if len(params) == 1 && (params[0] == "0x"+strings.Repeat("ab", 32) || params[0] == "0x"+strings.Repeat("cd", 32)) {
					status = "0x1"
				}
				out["result"] = map[string]any{"status": status, "blockNumber": fmt.Sprintf("0x%x", head)}
			default:
				out["error"] = map[string]any{"code": -32601, "message": "not supported"}
			}
			return out
		}
		w.Header().Set("Content-Type", "application/json")
		if len(raw) > 0 && raw[0] == '[' {
			var qs []map[string]any
			_ = json.Unmarshal(raw, &qs)
			outs := make([]map[string]any, len(qs))
			for i, q := range qs {
				outs[i] = answer(q)
			}
			_ = json.NewEncoder(w).Encode(outs)
			return
		}
		var q map[string]any
		_ = json.Unmarshal(raw, &q)
		_ = json.NewEncoder(w).Encode(answer(q))
	}))
	t.Cleanup(rpc.Close)
	return rpc.URL, methods, &mu
}

// browserEngineHost runs the background engine page (DA-54) in headless Chromium, as the
// app's hidden web view does.
type browserEngineHost struct {
	BrowserLauncher
	mu    sync.Mutex
	procs []*exec.Cmd
}

func (h *browserEngineHost) OpenEnginePage(_ context.Context, url string) error {
	cmd := exec.Command("python3", filepath.Join("testdata", "railgun_browser.py"), url, "600", "engine")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	h.mu.Lock()
	h.procs = append(h.procs, cmd)
	h.mu.Unlock()
	return nil
}

func (h *browserEngineHost) CloseEnginePage() {}

func (h *browserEngineHost) stop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.procs {
		_ = p.Process.Kill()
		_ = p.Wait()
	}
}

// TestRailgunEngineInHeadlessChromium runs the background engine page in headless
// Chromium against the real bridge: it syncs on its own, builds an ERC-20 and an ETH
// shield that Go decodes and confirms, and the browser wallet page only sends them.
//
//	go test -tags railgunbrowser -run RailgunEngineInHeadlessChromium -v ./internal/app
func TestRailgunEngineInHeadlessChromium(t *testing.T) {
	f := newRailgunFixture(t)
	ctx := context.Background()
	rpcURL, methods, mu := fakeSepolia(t)
	f.h.useRPC(t, core.Sepolia, rpcURL)
	f.h.now = time.Now()

	opened := make(chan string, 2)
	results := make(chan walletbridge.Result, 2)
	bridge := walletbridge.Start(walletbridge.Config{
		OpenURL: func(_ context.Context, _, u string) error { opened <- u; return nil },
		OnResult: func(ctx context.Context, res walletbridge.Result) error {
			_, err := RecordWalletAction(ctx, f.h.api, res)
			results <- res
			return err
		},
	})
	defer bridge.Close(context.Background())
	if !bridge.Available() {
		t.Skip("bridge port 42871 is busy")
	}
	host := &browserEngineHost{BrowserLauncher: f.h.api.browser}
	defer host.stop()
	f.h.api.actionBridge = bridge
	f.h.api.walletBridge = testBridgeAdapter{bridge}
	f.h.api.browser = host

	if _, err := f.h.api.CreateRailgunWallet(ctx, RailgunWalletRequest{}); err != nil {
		t.Fatal(err)
	}
	resp, err := f.h.api.RailgunSync(ctx, RailgunWalletRequest{})
	if err != nil || !resp.Background {
		t.Fatalf("sync: %+v %v", resp, err)
	}
	waitView := func(what string, ok func(RailgunWalletView) bool) RailgunWalletView {
		t.Helper()
		deadline := time.Now().Add(3 * time.Minute)
		for {
			v, err := f.h.api.GetRailgunWallet(ctx, RailgunWalletRequest{})
			if err == nil && ok(v) {
				return v
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: last view %+v %v", what, v, err)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	v := waitView("background sync", func(v RailgunWalletView) bool {
		return v.ScanComplete && v.ZkAddress != "" && v.Engine != nil && v.Engine.Running
	})
	t.Logf("engine synced: %s, %d balances, engine %+v", v.ZkAddress[:20], len(v.Balances), *v.Engine)

	runPage := func(wallet string) walletbridge.Result {
		t.Helper()
		url := <-opened
		cmd := exec.Command("python3", filepath.Join("testdata", "railgun_browser.py"), url, "300", wallet)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Skip("python3 playwright unavailable")
		}
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
		select {
		case res := <-results:
			t.Logf("result: status=%s code=%s railgun=%+v", res.Status, res.ErrorCode, res.Railgun)
			return res
		case <-time.After(5 * time.Minute):
			t.Fatal("no result")
		}
		return walletbridge.Result{}
	}

	// ERC-20 shield: the engine builds approve + shield, Go decodes and confirms, the
	// browser page sends exactly those calls as one batch and waits for the receipt.
	lastSync := v.Engine.LastSyncMs
	if _, err := f.h.api.RailgunShield(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "1.5"}); err != nil {
		t.Fatal(err)
	}
	if c := f.h.prompter.lastConfirm(); c.Title != "Shield into your private balance?" || !strings.Contains(c.Message, "1.5 USDC") {
		t.Fatalf("review dialog: %+v", c)
	}
	res := runPage(f.owner.Checksum())
	if res.Status != walletbridge.StatusOK || res.Railgun == nil || res.Railgun.Action != walletbridge.RailgunSend ||
		res.Railgun.BatchCallID != "batch-test-1" || res.Railgun.TxHash != "0x"+strings.Repeat("cd", 32) {
		t.Fatalf("shield send result: %+v", res)
	}
	// The send asks the engine for a sync, which finishes without a tab.
	waitView("sync after the shield", func(v RailgunWalletView) bool {
		return v.Engine != nil && v.Engine.LastSyncMs > lastSync && !v.Engine.Syncing
	})

	// ETH shield: one relay-adapt multicall sent with eth_sendTransaction.
	if _, err := f.h.api.RailgunShield(ctx, RailgunAmountRequest{Asset: "ETH", Amount: "0.01"}); err != nil {
		t.Fatal(err)
	}
	res = runPage(f.owner.Checksum())
	if res.Status != walletbridge.StatusOK || res.Railgun == nil || res.Railgun.TxHash != "0x"+strings.Repeat("ab", 32) {
		t.Fatalf("ETH shield send result: %+v", res)
	}

	// A declined review never opens the wallet.
	f.h.prompter.confirmAllow = false
	if _, err := f.h.api.RailgunShield(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "2"}); err == nil {
		t.Fatal("declined shield was sent")
	}
	select {
	case u := <-opened:
		t.Fatalf("wallet opened after a declined review: %s", u)
	case <-time.After(500 * time.Millisecond):
	}
	mu.Lock()
	t.Logf("RPC methods: %v", methods)
	mu.Unlock()
}
