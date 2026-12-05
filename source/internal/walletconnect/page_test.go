package walletconnect

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/walletbridge"
)

// startBridge starts the real wallet bridge with Page as its browser, against a fake wallet.
func startBridge(t *testing.T, w *fakeWallet) (*walletbridge.Bridge, chan walletbridge.Result, *[]string) {
	t.Helper()
	ctx := context.Background()
	c, err := New(ctx, Config{Dial: w.relay.dial, Store: &memStore{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	results := make(chan walletbridge.Result, 4)
	var page *Page
	b := walletbridge.Start(walletbridge.Config{
		OpenURL: func(ctx context.Context, id, u string) error { return page.OpenBridgeURL(ctx, id, u) },
		OnResult: func(_ context.Context, r walletbridge.Result) error {
			results <- r
			return nil
		},
	})
	t.Cleanup(func() { _ = b.Close(context.Background()) })
	if !b.Available() {
		t.Skip("the wallet bridge port is in use on this computer")
	}
	var mu sync.Mutex
	var opened []string
	page = NewPage(PageConfig{
		Client: c, Bridge: b.Handler(), Chains: []core.ChainID{core.Sepolia},
		Open: func(link string) bool {
			mu.Lock()
			opened = append(opened, link)
			mu.Unlock()
			if strings.Contains(link, "wc?uri=") || strings.HasPrefix(link, "wc:") {
				return w.pair(link)
			}
			return true
		},
	})
	return b, results, &opened
}

func waitResult(t *testing.T, ch chan walletbridge.Result) walletbridge.Result {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("no wallet result")
	}
	return walletbridge.Result{}
}

const (
	testFrom = "0x5B38Da6a701c568545dCfcB03FcB875f56beddC4"
	testTo   = "0xAb8483F64d9C6d1EcF9b849Ae677dD3315835cb2"
)

// Connect, then a reviewed Sepolia payment: the wallet's answers reach the app only
// through the bridge's own result checks.
func TestPageConnectsAndSignsThroughTheBridge(t *testing.T) {
	from, _ := core.ParseAddress(testFrom)
	w := &fakeWallet{t: t, relay: newFakeRelay(), account: from, methods: []string{"eth_sendTransaction"}, txHash: "0x" + strings.Repeat("cd", 32)}
	b, results, opened := startBridge(t, w)
	ctx := context.Background()

	if _, err := b.StartConnect(ctx, "io.metamask"); err != nil {
		t.Fatal(err)
	}
	r := waitResult(t, results)
	if r.Kind != walletbridge.KindConnect || r.Status != walletbridge.StatusOK || r.Address != from || r.ChainID != core.Sepolia || r.ProviderName != "Fake Wallet" {
		t.Fatalf("connect result %+v", r)
	}
	if !strings.HasPrefix((*opened)[0], "metamask://wc?uri=wc%3A") {
		t.Fatalf("pairing link %s", (*opened)[0])
	}

	value := core.UnitsFromUint64(250000000000000000)
	_, err := b.StartSignTx(ctx, "io.metamask", walletbridge.SignTxRequest{
		From: testFrom, To: testTo, ChainID: core.Sepolia, ValueWei: value,
		Summary: walletbridge.CallSummary{Kind: "eth", Asset: "ETH", Recipient: testTo, Amount: value.String(), Decimals: 18},
	})
	if err != nil {
		t.Fatal(err)
	}
	r = waitResult(t, results)
	if r.Kind != walletbridge.KindSignTx || r.Status != walletbridge.StatusOK || r.SignTx == nil || r.SignTx.From != from || r.SignTx.ChainID != core.Sepolia {
		t.Fatalf("sign result %+v", r)
	}
	w.mu.Lock()
	tx := w.requests[0]
	w.mu.Unlock()
	if tx["from"] != testFrom || tx["to"] != testTo || tx["value"] != "0x3782dace9d90000" || tx["chainId"] != "0xaa36a7" || tx["_chain"] != "eip155:11155111" {
		t.Fatalf("wallet got %v", tx)
	}
	if (*opened)[len(*opened)-1] != "metamask://" {
		t.Fatalf("the wallet was not brought forward: %v", *opened)
	}
}

// A sender the wallet did not connect is refused before the wallet sees anything, and a
// rejection in the wallet comes back as rejected.
func TestPageRefusesAnotherSenderAndReportsARejection(t *testing.T) {
	from, _ := core.ParseAddress(testFrom)
	w := &fakeWallet{t: t, relay: newFakeRelay(), account: core.Address{0x42}, methods: []string{"eth_sendTransaction"}}
	b, results, _ := startBridge(t, w)
	ctx := context.Background()
	value := core.UnitsFromUint64(1000)
	req := walletbridge.SignTxRequest{
		From: testFrom, To: testTo, ChainID: core.Sepolia, ValueWei: value,
		Summary: walletbridge.CallSummary{Kind: "eth", Asset: "ETH", Recipient: testTo, Amount: value.String(), Decimals: 18},
	}
	if _, err := b.StartSignTx(ctx, "io.metamask", req); err != nil {
		t.Fatal(err)
	}
	if r := waitResult(t, results); r.Status != walletbridge.StatusError || r.ErrorCode != "signer_mismatch" {
		t.Fatalf("other sender: %+v", r)
	}
	w.mu.Lock()
	n := len(w.requests)
	w.mu.Unlock()
	if n != 0 {
		t.Fatal("the wallet saw a request for another sender")
	}

	w2 := &fakeWallet{t: t, relay: newFakeRelay(), account: from, methods: []string{"eth_sendTransaction"}}
	b2, results2, _ := startBridgeAfter(t, b, w2)
	if _, err := b2.StartConnect(ctx, "io.metamask"); err != nil {
		t.Fatal(err)
	}
	waitResult(t, results2)
	w2.mu.Lock()
	w2.reject = true
	w2.mu.Unlock()
	if _, err := b2.StartSignTx(ctx, "io.metamask", req); err != nil {
		t.Fatal(err)
	}
	if r := waitResult(t, results2); r.Status != walletbridge.StatusRejected {
		t.Fatalf("rejection: %+v", r)
	}
}

// startBridgeAfter closes b, which holds the fixed port, and starts a bridge for w.
func startBridgeAfter(t *testing.T, b *walletbridge.Bridge, w *fakeWallet) (*walletbridge.Bridge, chan walletbridge.Result, *[]string) {
	_ = b.Close(context.Background())
	return startBridge(t, w)
}

// A missing grant payload is refused before reaching the wallet.
func TestPageRefusesWhatMobileCannotDo(t *testing.T) {
	if r := (&Page{}).perform(context.Background(), Wallets[0], session{Kind: "request_grant"}); r.Status != "error" || r.ErrorCode != "bad_session" {
		t.Fatalf("request_grant: %+v", r)
	}
}

func TestPageRequestsBoundGrantThroughBridge(t *testing.T) {
	owner, _ := core.ParseAddress(testFrom)
	w := &fakeWallet{t: t, relay: newFakeRelay(), account: owner, methods: []string{"wallet_requestExecutionPermissions"}, grantReply: json.RawMessage(`[{"permission":{"type":"native-token-periodic"}}]`)}
	b, results, _ := startBridge(t, w)
	start := uint64(time.Now().Unix())
	_, err := b.StartRequestGrant(context.Background(), "io.metamask", walletbridge.RequestGrantRequest{
		From: testFrom, SessionSigner: testTo, ChainID: core.Sepolia, PermissionType: walletbridge.GrantNativePeriodic,
		Asset: "ETH", Decimals: 18, Recipients: []string{"0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC"}, PeriodAmount: core.UnitsFromUint64(100),
		PeriodSeconds: 86400, StartTime: start, Expiry: start + 7*86400,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := waitResult(t, results)
	if r.Status != walletbridge.StatusOK || r.RequestGrant == nil || r.RequestGrant.From != owner || string(r.RequestGrant.RawGrantJSON) != string(w.grantReply) {
		t.Fatalf("grant result: %+v", r)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	req := w.requests[len(w.requests)-1]
	permission := req["permission"].(map[string]any)
	if req["from"] != owner.Hex() || req["to"] != testTo || req["chainId"] != core.Sepolia.Hex() || permission["isAdjustmentAllowed"] != false {
		t.Fatalf("permission scope: %+v", req)
	}
	data := permission["data"].(map[string]any)
	if data["periodAmount"] != "0x64" || data["periodDuration"] != float64(86400) {
		t.Fatalf("period: %+v", data)
	}
	rules := req["rules"].([]any)
	if len(rules) != 2 {
		t.Fatalf("missing expiry/payee rules: %+v", rules)
	}
}

func TestPageGrantRequiresWalletCapabilityAndSigner(t *testing.T) {
	owner, _ := core.ParseAddress(testFrom)
	for _, mismatch := range []bool{false, true} {
		t.Run(map[bool]string{false: "unsupported", true: "wrong-signer"}[mismatch], func(t *testing.T) {
			w := &fakeWallet{t: t, relay: newFakeRelay(), account: owner, methods: []string{"eth_sendTransaction"}}
			c, err := New(context.Background(), Config{Dial: w.relay.dial, Store: &memStore{}})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			p := NewPage(PageConfig{Client: c, Chains: []core.ChainID{core.Sepolia}, Open: w.pair})
			from := testFrom
			if mismatch {
				from = testTo
			}
			r := p.requestGrant(context.Background(), Wallets[0], core.Sepolia, grantSpec{From: from})
			want := "permissions_unsupported"
			if mismatch {
				want = "signer_mismatch"
			}
			if r.Status != "error" || r.ErrorCode != want {
				t.Fatalf("result: %+v", r)
			}
			w.mu.Lock()
			defer w.mu.Unlock()
			if len(w.requests) != 0 {
				t.Fatal("unapproved permission request sent")
			}
		})
	}
}
