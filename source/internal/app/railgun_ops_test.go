package app

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/railgun"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// fakeRailgunBridge records the railgun request it is given.
type fakeRailgunBridge struct {
	stubActionBridge
	got   []walletbridge.RailgunRequest
	viewK [32]byte
	spend bool
}

func (b *fakeRailgunBridge) StartRailgun(_ context.Context, _ string, req walletbridge.RailgunRequest) (walletbridge.Operation, error) {
	// Copy the keys like the real bridge does; the caller clears its own afterwards.
	b.viewK = req.ViewingKey
	b.spend = req.SpendingKey != nil
	if req.SpendingKey != nil {
		k := *req.SpendingKey
		req.SpendingKey = &k
	}
	b.got = append(b.got, req)
	return walletbridge.Operation{OperationID: "op-1", Kind: walletbridge.KindRailgun, TargetChainID: core.Sepolia}, nil
}

func newRailgunOpsFixture(t *testing.T) (x402Fixture, *fakeRailgunBridge) {
	t.Helper()
	f := newRailgunFixture(t)
	ctx := context.Background()
	fb := &fakeRailgunBridge{}
	f.h.api.actionBridge = fb
	f.h.api.walletBridge = availableBridge{}
	if _, err := f.h.api.SetWalletBrowser(ctx, SetWalletBrowserRequest{BundleID: "com.google.Chrome"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.api.CreateRailgunWallet(ctx, RailgunWalletRequest{}); err != nil {
		t.Fatal(err)
	}
	return f, fb
}

func wantAPIError(t *testing.T, err error, code string) {
	t.Helper()
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != code {
		t.Fatalf("err = %v, want %s", err, code)
	}
}

func TestRailgunOperationPreconditions(t *testing.T) {
	f, fb := newRailgunOpsFixture(t)
	ctx := context.Background()

	// Every listed token can be shielded before any scan finished.
	if v, err := f.h.api.GetRailgunWallet(ctx, RailgunWalletRequest{}); err != nil || !slices.Contains(v.ShieldAssets, "USDC") ||
		!slices.Contains(v.ShieldAssets, "ETH") || slices.Contains(v.ShieldAssets, "WETH") || !slices.Contains(v.TransferAssets, "WETH") ||
		v.ScanComplete || v.ScanPercent != -1 {
		t.Fatalf("view before sync: %+v %v", v, err)
	}
	_, err := f.h.api.RailgunShield(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "1"})
	wantAPIError(t, err, "railgun_sync_first")
	_, err = f.h.api.RailgunTransfer(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "1", Recipient: "0zk1x"})
	wantAPIError(t, err, "railgun_settings_required")

	// The first sync sends the spending key once so the page can report its public key.
	if _, err := f.h.api.RailgunSync(ctx, RailgunWalletRequest{}); err != nil {
		t.Fatal(err)
	}
	keys, err := f.h.api.railgunKeys(ctx, core.Sepolia, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	defer keys.Zero()
	if !fb.spend || fb.viewK != keys.Viewing || fb.got[0].Review != nil || fb.got[0].Proxy == nil || len(fb.got[0].Tokens) < 2 {
		t.Fatalf("first sync request: spend=%v", fb.spend)
	}
	if *fb.got[0].SpendingKey != keys.Spending {
		t.Fatal("the bridge did not receive the spending key")
	}

	// An unfinished scan is remembered as a percentage and stores no balances.
	zk0 := core.EncodeZkAddress([32]byte{1}, [32]byte(keys.ViewingPublicKey()), 0)
	partial := walletbridge.Result{Status: walletbridge.StatusOK, Kind: walletbridge.KindRailgun, Railgun: &walletbridge.RailgunResult{
		Action: walletbridge.RailgunSync, ZkAddress: zk0, SpendingPublicKey: strings.Repeat("ab", 64), ScanPercent: 42,
	}}
	if err := f.h.api.rememberRailgunResult(ctx, partial); err != nil {
		t.Fatal(err)
	}
	if v, _ := f.h.api.GetRailgunWallet(ctx, RailgunWalletRequest{}); !v.Synced || v.ScanComplete || v.ScanPercent != 42 || len(v.Balances) != 0 {
		t.Fatalf("view after partial sync: %+v", v)
	}
	// Record a sync result, as the bridge would.
	zk := core.EncodeZkAddress([32]byte{1}, [32]byte(keys.ViewingPublicKey()), 0)
	spendPub := strings.Repeat("ab", 64)
	res := walletbridge.Result{Status: walletbridge.StatusOK, Kind: walletbridge.KindRailgun, Railgun: &walletbridge.RailgunResult{
		Action: walletbridge.RailgunSync, ZkAddress: zk, SpendingPublicKey: spendPub, ScanComplete: true, ScanPercent: 100,
		Balances: []walletbridge.RailgunBalance{{Token: railgun.SepoliaWETH, Spendable: core.UnitsFromUint64(5), Total: core.UnitsFromUint64(7)}},
	}}
	if err := f.h.api.rememberRailgunResult(ctx, res); err != nil {
		t.Fatal(err)
	}
	view, err := f.h.api.GetRailgunWallet(ctx, RailgunWalletRequest{})
	if err != nil || !view.Synced || !view.ScanComplete || view.ScanPercent != 100 || view.ZkAddress != zk || len(view.Balances) != 1 {
		t.Fatalf("view after sync: %+v %v", view, err)
	}

	// A shield that was mined and then synced updates the balances too.
	mined := walletbridge.Result{Status: walletbridge.StatusOK, Kind: walletbridge.KindRailgun, Railgun: &walletbridge.RailgunResult{
		Action: walletbridge.RailgunShield, ZkAddress: zk, SpendingPublicKey: spendPub, ScanComplete: true, ScanPercent: 100,
		Balances: []walletbridge.RailgunBalance{{Token: railgun.SepoliaWETH, Spendable: core.UnitsFromUint64(0), Total: core.UnitsFromUint64(9)}},
	}}
	if err := f.h.api.rememberRailgunResult(ctx, mined); err != nil {
		t.Fatal(err)
	}
	if v, _ := f.h.api.GetRailgunWallet(ctx, RailgunWalletRequest{}); len(v.Balances) != 1 || v.Balances[0].Total == "0" || v.LastAttemptMs == 0 {
		t.Fatalf("view after mined shield: %+v", v)
	}

	// A later sync keeps the spending key out of the page.
	if _, err := f.h.api.RailgunSync(ctx, RailgunWalletRequest{}); err != nil || fb.spend {
		t.Fatalf("second sync: spend=%v err=%v", fb.spend, err)
	}

	// Shield: no spending key, a shield key, the decoded amount and a review.
	if _, err := f.h.api.RailgunShield(ctx, RailgunAmountRequest{Asset: "usdc", Amount: "1.25"}); err != nil {
		t.Fatal(err)
	}
	sh := fb.got[len(fb.got)-1]
	if fb.spend || sh.ShieldKey == nil || sh.Amount.String() != "1250000" || sh.Review == nil || sh.BaseToken || sh.SpendingPublicKey != spendPub {
		t.Fatalf("shield request: %+v", sh)
	}
	if _, err := f.h.api.RailgunShield(ctx, RailgunAmountRequest{Asset: "ETH", Amount: "0.5"}); err != nil {
		t.Fatal(err)
	}
	if last := fb.got[len(fb.got)-1]; !last.BaseToken || last.Token != "" {
		t.Fatalf("ETH shield request: %+v", last)
	}
	for _, bad := range []RailgunAmountRequest{{Asset: "DOGE", Amount: "1"}, {Asset: "USDC", Amount: "0"}, {Asset: "USDC", Amount: "1.0000001"}} {
		if _, err := f.h.api.RailgunShield(ctx, bad); err == nil {
			t.Errorf("shield %+v accepted", bad)
		}
	}

	// Transfer needs both third parties; then it rejects bad and self recipients.
	if err := f.h.store.SetRailgunSettings(ctx, store.RailgunSettings{POIURL: "https://poi.example/", IndexerEnabled: true}); err != nil {
		t.Fatal(err)
	}
	_, err = f.h.api.RailgunTransfer(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "1", Recipient: "0zk1nope"})
	wantAPIError(t, err, "invalid_zk_address")
	_, err = f.h.api.RailgunTransfer(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "1", Recipient: zk})
	wantAPIError(t, err, "invalid_zk_address")
	other := core.EncodeZkAddress([32]byte{2}, [32]byte{3}, 0)
	if _, err := f.h.api.RailgunTransfer(ctx, RailgunAmountRequest{Asset: "ETH", Amount: "0.1", Recipient: other}); err != nil {
		t.Fatal(err)
	}
	tr := fb.got[len(fb.got)-1]
	if !fb.spend || tr.Recipient != other || tr.Token != railgun.SepoliaWETH.Checksum() || tr.ShieldKey != nil {
		t.Fatalf("transfer request: %+v", tr)
	}
}

func TestRememberRailgunResultRejectsForeignAddress(t *testing.T) {
	f, _ := newRailgunOpsFixture(t)
	ctx := context.Background()
	foreign := core.EncodeZkAddress([32]byte{1}, [32]byte{9}, 0)
	res := walletbridge.Result{Status: walletbridge.StatusOK, Railgun: &walletbridge.RailgunResult{
		Action: walletbridge.RailgunSync, ZkAddress: foreign, SpendingPublicKey: strings.Repeat("ab", 64), ScanComplete: true,
	}}
	if err := f.h.api.rememberRailgunResult(ctx, res); err == nil {
		t.Fatal("a 0zk address with another viewing key was recorded")
	}
	view, _ := f.h.api.GetRailgunWallet(ctx, RailgunWalletRequest{})
	if view.Synced || view.ZkAddress != "" {
		t.Fatalf("view changed: %+v", view)
	}
}

func TestRailgunSettingsConfirmNamesThirdParties(t *testing.T) {
	f := newRailgunFixture(t)
	ctx := context.Background()
	if _, err := f.h.api.SetRailgunSettings(ctx, RailgunSettingsView{POIURL: "http://poi.example"}); err == nil {
		t.Fatal("plain HTTP POI URL accepted")
	}
	got, err := f.h.api.SetRailgunSettings(ctx, RailgunSettingsView{POIURL: " https://poi.example/rpc ", IndexerEnabled: true})
	if err != nil || got.POIURL != "https://poi.example/rpc" || !got.IndexerEnabled {
		t.Fatalf("set: %+v %v", got, err)
	}
	c := f.h.prompter.lastConfirm()
	if !strings.Contains(c.Message, "poi.example") || !strings.Contains(c.Message, "rail-squid.squids.live") {
		t.Fatalf("confirm message: %q", c.Message)
	}
	f.h.prompter.confirmAllow = false
	if _, err := f.h.api.SetRailgunSettings(ctx, RailgunSettingsView{}); err == nil {
		t.Fatal("declined change saved")
	}
	if s, _ := f.h.api.GetRailgunSettings(ctx, RailgunWalletRequest{}); s.POIURL != "https://poi.example/rpc" || !s.IndexerEnabled {
		t.Fatalf("settings after decline: %+v", s)
	}
}

func TestRailgunProxyAllowLists(t *testing.T) {
	allowRPC := func(m string) bool { return railgunRPCMethods[m] }
	for body, ok := range map[string]bool{
		`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[]}`:                                          true,
		`[{"jsonrpc":"2.0","id":1,"method":"eth_call"},{"jsonrpc":"2.0","id":2,"method":"eth_blockNumber"}]`:   true,
		`{"jsonrpc":"2.0","id":1,"method":"eth_sendTransaction","METHOD":"eth_call"}`:                          false,
		`{"jsonrpc":"2.0","id":1,"method":"eth_call","extra":1}`:                                               false,
		`{"jsonrpc":"2.0","id":1,"method":"eth_call"} {"jsonrpc":"2.0","id":2,"method":"eth_sendTransaction"}`: false,
		`[{"method":"eth_call"},{"method":"eth_blockNumber"}]`:                                                 false,
		`{"method":"eth_sendRawTransaction"}`:                                                                  false,
		`[{"method":"eth_call"},{"method":"eth_sign"}]`:                                                        false,
		`[]`:                         false,
		`not json`:                   false,
		`{"method":"personal_sign"}`: false,
		`[` + strings.Repeat(`{"method":"eth_call"},`, 100) + `{"method":"eth_call"}]`: false,
	} {
		if _, err := checkJSONRPC([]byte(body), allowRPC); (err == nil) != ok {
			t.Errorf("checkJSONRPC(%.60s) = %v, want ok=%v", body, err, ok)
		}
	}
	// What is forwarded is the canonical re-encoding of what was checked.
	out, err := checkJSONRPC([]byte(`{"id":7, "params":[] ,"jsonrpc":"2.0","method":"eth_chainId"}`), allowRPC)
	if err != nil || string(out) != `{"jsonrpc":"2.0","id":7,"method":"eth_chainId","params":[]}` {
		t.Fatalf("canonical body = %s, %v", out, err)
	}
	cid := railgunArtifactCIDs[0]
	for p, ok := range map[string]bool{
		"/ipfs/" + cid + "/transact/01x02/zkey.br": true,
		"/ipfs/" + cid + "/../evil":                false,
		"/ipfs/" + cid + "/a?b=1":                  false,
		"/ipfs/QmOther/zkey":                       false,
		"/ipns/" + cid + "/zkey":                   false,
	} {
		if railgunArtifactPath(p) != ok {
			t.Errorf("railgunArtifactPath(%s) != %v", p, ok)
		}
	}
	// Refusals happen before any network call.
	p := &railgunProxy{settings: store.RailgunSettings{}}
	ctx := context.Background()
	if _, err := p.POI(ctx, []byte(`{"method":"ppoi_health"}`)); !errors.Is(err, walletbridge.ErrRailgunDenied) {
		t.Errorf("POI without URL: %v", err)
	}
	denied := []struct{ method, host, path, body string }{
		{"POST", railgunIndexerHost, railgunIndexerPath, `{}`},  // indexer off
		{"GET", railgunIPFSHost, "/ipfs/" + cid + "/x", "body"}, // GET with body
		{"POST", railgunIPFSHost, "/ipfs/" + cid + "/x", ""},    // POST to IPFS
		{"GET", "evil.example", "/", ""},                        // unknown host
		{"GET", railgunIPFSHost, "/ipfs/QmOther/x", ""},         // unknown CID
	}
	for _, d := range denied {
		if _, _, err := p.External(ctx, d.method, d.host, d.path, []byte(d.body)); !errors.Is(err, walletbridge.ErrRailgunDenied) {
			t.Errorf("External(%s %s%s): %v", d.method, d.host, d.path, err)
		}
	}
	p.settings = store.RailgunSettings{POIURL: "https://poi.example", IndexerEnabled: true}
	if _, err := p.POI(ctx, []byte(`{"method":"eth_call"}`)); !errors.Is(err, walletbridge.ErrRailgunDenied) {
		t.Errorf("POI non-ppoi method: %v", err)
	}
	if _, _, err := p.External(ctx, "POST", railgunIndexerHost, "/other", []byte(`{}`)); !errors.Is(err, walletbridge.ErrRailgunDenied) {
		t.Errorf("indexer other path: %v", err)
	}
}

func TestCheckRailgunCallsShapes(t *testing.T) {
	usdc := mustAppAddr(t, "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238")
	amount := core.UnitsFromUint64(1_000_000)
	s := railgunSummary{action: walletbridge.RailgunShield, token: usdc, amount: amount}
	approve := walletbridge.RailgunCall{To: usdc, Data: railgun.ApproveCalldata(railgun.SepoliaProxy, amount)}
	cases := map[string][]walletbridge.RailgunCall{
		"one_call":        {approve},
		"approve_too_big": {{To: usdc, Data: railgun.ApproveCalldata(railgun.SepoliaProxy, core.UnitsFromUint64(2_000_000))}, {To: railgun.SepoliaProxy}},
		"approve_other":   {{To: usdc, Data: railgun.ApproveCalldata(railgun.SepoliaRelayAdapt, amount)}, {To: railgun.SepoliaProxy}},
		"shield_to_adapt": {approve, {To: railgun.SepoliaRelayAdapt}},
		"shield_value":    {approve, {To: railgun.SepoliaProxy, Value: core.UnitsFromUint64(1)}},
		"empty_shield":    {approve, {To: railgun.SepoliaProxy}},
	}
	for name, calls := range cases {
		if err := checkRailgunCalls(s, calls); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	base := railgunSummary{action: walletbridge.RailgunShield, base: true, amount: amount}
	if err := checkRailgunCalls(base, []walletbridge.RailgunCall{{To: railgun.SepoliaProxy, Value: amount}}); err == nil {
		t.Error("base shield to the proxy accepted")
	}
	tr := railgunSummary{action: walletbridge.RailgunTransfer}
	if err := checkRailgunCalls(tr, []walletbridge.RailgunCall{{To: railgun.SepoliaProxy, Value: core.UnitsFromUint64(1)}}); err == nil {
		t.Error("transfer with value accepted")
	}
	if err := checkRailgunCalls(tr, []walletbridge.RailgunCall{{To: railgun.SepoliaRelayAdapt}}); err == nil {
		t.Error("transfer through relay adapt accepted")
	}
	if railgunWalletID("a") == railgunWalletID("b") || len(railgunWalletID("a")) != 64 || hex.EncodeToString([]byte{}) != "" {
		t.Error("wallet id")
	}
	if railgunShieldKey([32]byte{1}) == railgunShieldKey([32]byte{2}) {
		t.Error("shield key does not depend on the viewing key")
	}
}

func mustAppAddr(t *testing.T, s string) core.Address {
	t.Helper()
	a, err := core.ParseAddress(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// A shield larger than the public balance stops before the wallet opens and names what
// the wallet holds; a shield within it goes on to the bridge.
func TestRailgunShieldRefusesShortBalance(t *testing.T) {
	f, fb := newRailgunOpsFixture(t)
	ctx := context.Background()
	if _, err := f.h.api.RailgunSync(ctx, RailgunWalletRequest{}); err != nil {
		t.Fatal(err)
	}
	keys, err := f.h.api.railgunKeys(ctx, core.Sepolia, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	defer keys.Zero()
	res := walletbridge.Result{Status: walletbridge.StatusOK, Kind: walletbridge.KindRailgun, Railgun: &walletbridge.RailgunResult{
		Action: walletbridge.RailgunSync, ZkAddress: core.EncodeZkAddress([32]byte{1}, [32]byte(keys.ViewingPublicKey()), 0),
		SpendingPublicKey: strings.Repeat("ab", 64), ScanComplete: true, ScanPercent: 100,
	}}
	if err := f.h.api.rememberRailgunResult(ctx, res); err != nil {
		t.Fatal(err)
	}
	// The fake chain reports 2.5 USDC and 1 ETH.
	srv, _ := newFakeBalanceRPC(t, core.Sepolia)
	f.h.useRPC(t, core.Sepolia, srv.URL)
	// Its block is from 1700000000; a fresh clock lets the read pass the head-age check.
	f.h.api.now = func() time.Time { return time.Unix(1700000010, 0) }

	sent := len(fb.got)
	for _, short := range []RailgunAmountRequest{{Asset: "USDC", Amount: "20"}, {Asset: "ETH", Amount: "2"}} {
		_, err := f.h.api.RailgunShield(ctx, short)
		wantAPIError(t, err, "insufficient_funds")
		if !strings.Contains(err.Error(), "Nothing was sent") {
			t.Errorf("shield %+v: message %q", short, err)
		}
	}
	_, err = f.h.api.RailgunShield(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "20"})
	if !strings.Contains(err.Error(), "2.5 USDC") {
		t.Errorf("message does not name the balance: %q", err)
	}
	if len(fb.got) != sent {
		t.Fatal("a short shield reached the wallet bridge")
	}
	if _, err := f.h.api.RailgunShield(ctx, RailgunAmountRequest{Asset: "USDC", Amount: "1"}); err != nil {
		t.Fatal(err)
	}
	if len(fb.got) != sent+1 {
		t.Fatal("a funded shield did not reach the wallet bridge")
	}
}
