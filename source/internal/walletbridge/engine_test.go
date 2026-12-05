package walletbridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/core"
)

func engineTestRequest(proxy RailgunProxy, onReport func(context.Context, RailgunResult)) EngineRequest {
	return EngineRequest{
		ChainID: core.Sepolia, WalletID: testWalletID, ViewingKey: [32]byte{7}, SpendingPublicKey: testSpendPub,
		Tokens: []RailgunToken{{Symbol: "USDC", Address: mustAddr(testTokenUSDC), Decimals: 6}}, Proxy: proxy,
		OnReport: onReport,
	}
}

// claimEngine starts an engine and claims its session the way the page does.
func claimEngine(t *testing.T, b *Bridge, req EngineRequest) engineSessionResponse {
	t.Helper()
	url, err := b.StartEngine(req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(url, ExpectedOrigin+"/engine#") || len(url) != len(ExpectedOrigin+"/engine#")+64 {
		t.Fatalf("engine url %q", url)
	}
	boot := url[strings.Index(url, "#")+1:]
	if b.EngineRunning() {
		t.Fatal("running before the page claimed its session")
	}
	rec := doHandlerReq(b, http.MethodPost, "/engine/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("/engine/session = %d %s", rec.Code, rec.Body.String())
	}
	var sess engineSessionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}
	if again := doHandlerReq(b, http.MethodPost, "/engine/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot+`"}`); again.Code != http.StatusUnauthorized {
		t.Fatalf("second claim = %d", again.Code)
	}
	if !b.EngineRunning() {
		t.Fatal("not running after the claim")
	}
	return sess
}

func engineNext(t *testing.T, b *Bridge, session string) engineCommandWire {
	t.Helper()
	rec := doHandlerReq(b, http.MethodPost, "/engine/next", ExpectedHost, ExpectedOrigin, "application/json", session, `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("/engine/next = %d %s", rec.Code, rec.Body.String())
	}
	var cmd engineCommandWire
	if err := json.Unmarshal(rec.Body.Bytes(), &cmd); err != nil {
		t.Fatal(err)
	}
	return cmd
}

func engineReply(b *Bridge, session, body string) int {
	return doHandlerReq(b, http.MethodPost, "/engine/reply", ExpectedHost, ExpectedOrigin, "application/json", session, body).Code
}

func TestEngineValidation(t *testing.T) {
	b := newTestInProcessBridge(t, Config{})
	good := engineTestRequest(&fakeRailgunProxy{}, func(context.Context, RailgunResult) {})
	bad := map[string]func(*EngineRequest){
		"mainnet":        func(r *EngineRequest) { r.ChainID = core.Mainnet },
		"wallet_id":      func(r *EngineRequest) { r.WalletID = "x" },
		"viewing_key":    func(r *EngineRequest) { r.ViewingKey = [32]byte{} },
		"no_proxy":       func(r *EngineRequest) { r.Proxy = nil },
		"no_report":      func(r *EngineRequest) { r.OnReport = nil },
		"no_spend_pub":   func(r *EngineRequest) { r.SpendingPublicKey = "" },
		"short_pub":      func(r *EngineRequest) { r.SpendingPublicKey = "ab" },
		"bad_token_name": func(r *EngineRequest) { r.Tokens = []RailgunToken{{Symbol: "<x>", Address: mustAddr(testTokenUSDC)}} },
	}
	for name, mutate := range bad {
		req := good
		mutate(&req)
		if _, err := b.StartEngine(req); !errors.Is(err, ErrInvalidRailgunRequest) {
			t.Errorf("%s: %v", name, err)
		}
	}
	cmds := map[string]EngineCommand{
		"sync_with_key":      {Kind: EngineSync, ShieldKey: &[32]byte{1}},
		"shield_no_key":      {Kind: EngineShield, Token: testTokenUSDC, Amount: core.UnitsFromUint64(1)},
		"shield_zero":        {Kind: EngineShield, Token: testTokenUSDC, ShieldKey: &[32]byte{1}},
		"transfer_no_key":    {Kind: EngineTransfer, Token: testTokenUSDC, Amount: core.UnitsFromUint64(1), Recipient: testZkAddr, From: testAddrValid},
		"transfer_bad_recip": {Kind: EngineTransfer, Token: testTokenUSDC, Amount: core.UnitsFromUint64(1), Recipient: testRecipientValid, From: testAddrValid, SpendingKey: &[32]byte{1}},
		"unknown":            {Kind: "unshield"},
	}
	for name, c := range cmds {
		if _, err := b.RunEngine(context.Background(), c); !errors.Is(err, ErrInvalidRailgunRequest) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := b.RunEngine(context.Background(), EngineCommand{Kind: EngineSync}); !errors.Is(err, ErrEngineUnavailable) {
		t.Errorf("no engine: %v", err)
	}
}

func TestEngineSessionCommandsAndReports(t *testing.T) {
	b := newTestInProcessBridge(t, Config{})
	proxy := &fakeRailgunProxy{}
	var mu sync.Mutex
	var reports []RailgunResult
	req := engineTestRequest(proxy, func(_ context.Context, r RailgunResult) {
		mu.Lock()
		reports = append(reports, r)
		mu.Unlock()
	})
	sess := claimEngine(t, b, req)
	if sess.ViewingKeyHex != "07"+strings.Repeat("00", 31) || sess.SpendingKeyHex != "" || sess.WalletID != testWalletID || len(sess.Tokens) != 1 {
		t.Fatalf("session: %+v", sess)
	}
	if req.ViewingKey != [32]byte{7} {
		t.Fatal("StartEngine changed the caller's key")
	}
	b.mu.Lock()
	wiped := b.engine.req.ViewingKey == [32]byte{}
	b.mu.Unlock()
	if !wiped {
		t.Fatal("bridge kept the viewing key after the session")
	}
	// Wrong session tokens get nothing.
	if rec := doHandlerReq(b, http.MethodPost, "/engine/next", ExpectedHost, ExpectedOrigin, "application/json", strings.Repeat("a", 64), `{}`); rec.Code != http.StatusGone {
		t.Fatalf("wrong session = %d", rec.Code)
	}
	if rec := doHandlerReq(b, http.MethodPost, "/engine/next", ExpectedHost, "https://evil.example", "application/json", sess.SessionToken, `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("cross origin = %d", rec.Code)
	}

	// The engine's proxy token reaches the proxy, but not the review route.
	base := "/railgun/p/" + sess.ProxyToken
	if rec := doHandlerReq(b, http.MethodPost, base+"/rpc", ExpectedHost, ExpectedOrigin, "application/json", "", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("engine rpc = %d", rec.Code)
	}
	if rec := doHandlerReq(b, http.MethodPost, base+"/review", ExpectedHost, ExpectedOrigin, "application/json", "", `{"calls":[]}`); rec.Code != http.StatusNotFound {
		t.Fatalf("engine review = %d", rec.Code)
	}

	// First poll: a periodic sync is due at once. Its reply goes to OnReport.
	cmd := engineNext(t, b, sess.SessionToken)
	if cmd.Kind != "sync" || cmd.ID == "" {
		t.Fatalf("first command: %+v", cmd)
	}
	syncBody := `{"id":"` + cmd.ID + `","status":"ok","zkAddress":"` + testZkAddr + `","spendingPublicKey":"` + testSpendPub +
		`","scanComplete":true,"scanPercent":100,"balances":[{"token":"` + testTokenUSDC + `","spendableHex":"0x0","totalHex":"0xf"}]}`
	if code := engineReply(b, sess.SessionToken, syncBody); code != http.StatusOK {
		t.Fatalf("sync reply = %d", code)
	}
	mu.Lock()
	if len(reports) != 1 || reports[0].Balances[0].Total.String() != "15" || !reports[0].ScanComplete {
		t.Fatalf("reports: %+v", reports)
	}
	mu.Unlock()
	if code := engineReply(b, sess.SessionToken, syncBody); code != http.StatusNotFound {
		t.Fatalf("replayed reply = %d", code)
	}
	if st := b.EngineStatus(); !st.Running || st.Syncing || st.LastSync.IsZero() || st.Percent != 100 {
		t.Fatalf("status: %+v", st)
	}

	// A shield command carries the shield key once; the reply's calls come back to Go.
	shieldKey := [32]byte{9}
	type result struct {
		reply EngineReply
		err   error
	}
	done := make(chan result, 1)
	go func() {
		r, err := b.RunEngine(context.Background(), EngineCommand{Kind: EngineShield, Token: testTokenUSDC, Amount: core.UnitsFromUint64(5), ShieldKey: &shieldKey})
		done <- result{r, err}
	}()
	cmd = engineNext(t, b, sess.SessionToken)
	if cmd.Kind != "shield" || cmd.ShieldKeyHex != "09"+strings.Repeat("00", 31) || cmd.AmountHex != "0x5" || cmd.Token != testTokenUSDC {
		t.Fatalf("shield command: %+v", cmd)
	}
	if code := engineReply(b, sess.SessionToken, `{"id":"`+cmd.ID+`","status":"ok","calls":[{"to":"`+testTokenUSDC+`","data":"0x095ea7b3","valueHex":"0x0"},{"to":"`+testRecipientValid+`","data":"0x044a40c3","valueHex":"0x0"}]}`); code != http.StatusOK {
		t.Fatalf("shield reply = %d", code)
	}
	r := <-done
	if r.err != nil || len(r.reply.Calls) != 2 || r.reply.Calls[1].To.Checksum() != testRecipientValid {
		t.Fatalf("shield result: %+v %v", r.reply, r.err)
	}

	// A failed command and a malformed reply both surface as errors.
	go func() {
		r, err := b.RunEngine(context.Background(), EngineCommand{Kind: EngineShield, BaseToken: true, Amount: core.UnitsFromUint64(5), ShieldKey: &shieldKey})
		done <- result{r, err}
	}()
	cmd = engineNext(t, b, sess.SessionToken)
	engineReply(b, sess.SessionToken, `{"id":"`+cmd.ID+`","status":"error","errorCode":"railgun_failed"}`)
	var cmdErr *ErrEngineCommand
	if r := <-done; !errors.As(r.err, &cmdErr) || cmdErr.Code != "railgun_failed" {
		t.Fatalf("failed command: %v", r.err)
	}
	go func() {
		r, err := b.RunEngine(context.Background(), EngineCommand{Kind: EngineShield, BaseToken: true, Amount: core.UnitsFromUint64(5), ShieldKey: &shieldKey})
		done <- result{r, err}
	}()
	cmd = engineNext(t, b, sess.SessionToken)
	engineReply(b, sess.SessionToken, `{"id":"`+cmd.ID+`","status":"ok","calls":[]}`)
	if r := <-done; !errors.As(r.err, &cmdErr) || cmdErr.Code != "invalid_reply" {
		t.Fatalf("empty calls: %v", r.err)
	}

	// A sync reply with a foreign spending public key is refused.
	go func() {
		r, err := b.RunEngine(context.Background(), EngineCommand{Kind: EngineSync})
		done <- result{r, err}
	}()
	cmd = engineNext(t, b, sess.SessionToken)
	engineReply(b, sess.SessionToken, `{"id":"`+cmd.ID+`","status":"ok","zkAddress":"`+testZkAddr+`","spendingPublicKey":"`+strings.Repeat("0", 128)+`"}`)
	if r := <-done; !errors.As(r.err, &cmdErr) {
		t.Fatalf("foreign key sync: %v", r.err)
	}

	// Stopping ends polls and pending commands.
	go func() {
		r, err := b.RunEngine(context.Background(), EngineCommand{Kind: EngineSync})
		done <- result{r, err}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		b.mu.Lock()
		n := len(b.engine.pending)
		b.mu.Unlock()
		if n > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	b.StopEngine()
	if r := <-done; !errors.Is(r.err, ErrEngineUnavailable) {
		t.Fatalf("pending after stop: %v", r.err)
	}
	if rec := doHandlerReq(b, http.MethodPost, "/engine/next", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, `{}`); rec.Code != http.StatusGone {
		t.Fatalf("next after stop = %d", rec.Code)
	}
	if rec := doHandlerReq(b, http.MethodPost, base+"/rpc", ExpectedHost, ExpectedOrigin, "application/json", "", `{}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("proxy after stop = %d", rec.Code)
	}
}

func TestEngineTransferCommandSendsSpendingKeyOnce(t *testing.T) {
	b := newTestInProcessBridge(t, Config{})
	sess := claimEngine(t, b, engineTestRequest(&fakeRailgunProxy{}, func(context.Context, RailgunResult) {}))
	// Consume the first periodic sync.
	first := engineNext(t, b, sess.SessionToken)
	engineReply(b, sess.SessionToken, `{"id":"`+first.ID+`","status":"error","errorCode":"x"}`)
	key := [32]byte{8}
	go func() {
		_, _ = b.RunEngine(context.Background(), EngineCommand{Kind: EngineTransfer, Token: testTokenUSDC, Amount: core.UnitsFromUint64(1),
			Recipient: testZkAddr, From: testAddrValid, SpendingKey: &key})
	}()
	cmd := engineNext(t, b, sess.SessionToken)
	if cmd.Kind != "transfer" || cmd.SpendingKeyHex != "08"+strings.Repeat("00", 31) || cmd.Recipient != testZkAddr {
		t.Fatalf("transfer command: %+v", cmd)
	}
	if key != [32]byte{8} {
		t.Fatal("RunEngine changed the caller's key")
	}
	b.mu.Lock()
	c := b.engine.pending[cmd.ID]
	wiped := c != nil && *c.cmd.SpendingKey == [32]byte{}
	b.mu.Unlock()
	if !wiped {
		t.Fatal("bridge kept the spending key after handing it out")
	}
}

func TestRailgunSendRequestAndResult(t *testing.T) {
	var opened string
	var got Result
	b := newTestInProcessBridge(t, Config{
		OpenURL:  func(_ context.Context, _, u string) error { opened = u; return nil },
		OnResult: func(_ context.Context, r Result) error { got = r; return nil },
	})
	calls := []RailgunCall{{To: mustAddr(testTokenUSDC), Data: []byte{9, 0x5e, 0xa7, 0xb3}}, {To: mustAddr(testRecipientValid), Data: []byte{4, 0x4a, 0x40, 0xc3}}}
	send := RailgunRequest{Action: RailgunSend, ChainID: core.Sepolia, From: testAddrValid, Calls: calls, Proxy: &fakeRailgunProxy{}}
	for name, mutate := range map[string]func(*RailgunRequest){
		"no_calls":    func(r *RailgunRequest) { r.Calls = nil },
		"three_calls": func(r *RailgunRequest) { r.Calls = append(append([]RailgunCall{}, calls...), calls[0]) },
		"with_key":    func(r *RailgunRequest) { r.ViewingKey = [32]byte{1} },
		"with_review": func(r *RailgunRequest) {
			r.Review = func(context.Context, []RailgunCall) (bool, error) { return true, nil }
		},
		"no_proxy":   func(r *RailgunRequest) { r.Proxy = nil },
		"short_data": func(r *RailgunRequest) { r.Calls = []RailgunCall{{To: mustAddr(testTokenUSDC), Data: []byte{1}}} },
	} {
		req := send
		mutate(&req)
		if _, err := b.StartRailgun(context.Background(), "com.google.Chrome", req); !errors.Is(err, ErrInvalidRailgunRequest) {
			t.Errorf("%s: %v", name, err)
		}
	}
	shield := railgunTestRequest(RailgunShield, &fakeRailgunProxy{})
	shield.Calls = calls
	if _, err := b.StartRailgun(context.Background(), "com.google.Chrome", shield); !errors.Is(err, ErrInvalidRailgunRequest) {
		t.Errorf("calls on a shield: %v", err)
	}

	op, sess := startRailgunSession(t, b, &opened, send)
	r := sess.Railgun
	if r.Action != RailgunSend || len(r.Calls) != 2 || r.Calls[0].Data != "0x095ea7b3" || r.ViewingKeyHex != "" || r.SpendingKeyHex != "" {
		t.Fatalf("send session: %+v", r)
	}
	result := func(extra string) int {
		body := `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7"` + extra + `}`
		return doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, body).Code
	}
	for _, extra := range []string{
		``,
		`,"txHash":"0x12"`,
		`,"batchCallId":"b1","zkAddress":"` + testZkAddr + `"`,
		`,"batchCallId":"b1","scanComplete":true`,
	} {
		if code := result(extra); code != http.StatusBadRequest {
			t.Errorf("send result %q = %d", extra, code)
		}
	}
	mined := "0x" + strings.Repeat("cd", 32)
	if code := result(`,"batchCallId":"b1","txHash":"` + mined + `"`); code != http.StatusOK {
		t.Fatalf("good send result = %d", code)
	}
	if got.Railgun == nil || got.Railgun.Action != RailgunSend || got.Railgun.TxHash != mined || got.Railgun.BatchCallID != "b1" {
		t.Fatalf("send result: %+v", got)
	}
}

// A command the page does not take in time fails as busy and leaves no key behind.
func TestEngineCommandPickupTimeout(t *testing.T) {
	b := newTestInProcessBridge(t, Config{})
	b.enginePickup = 100 * time.Millisecond
	sess := claimEngine(t, b, engineTestRequest(&fakeRailgunProxy{}, func(context.Context, RailgunResult) {}))
	// The page takes the periodic sync and stays busy with it.
	if cmd := engineNext(t, b, sess.SessionToken); cmd.Kind != "sync" {
		t.Fatalf("first command: %+v", cmd)
	}
	key := [32]byte{9}
	_, err := b.RunEngine(context.Background(), EngineCommand{Kind: EngineShield, BaseToken: true, Amount: core.UnitsFromUint64(1), ShieldKey: &key})
	if !errors.Is(err, ErrEngineBusy) {
		t.Fatalf("busy engine: %v", err)
	}
	b.mu.Lock()
	queued, pending := len(b.engine.queue), len(b.engine.pending)
	b.mu.Unlock()
	if queued != 0 || pending != 1 { // only the periodic sync stays pending
		t.Fatalf("queue %d, pending %d", queued, pending)
	}
}

// A send operation's proxy token reaches only the RPC route, for its receipt.
func TestRailgunSendProxyIsRPCOnly(t *testing.T) {
	var opened string
	proxy := &fakeRailgunProxy{}
	b := newTestInProcessBridge(t, Config{OpenURL: func(_ context.Context, _, u string) error { opened = u; return nil }})
	send := RailgunRequest{Action: RailgunSend, ChainID: core.Sepolia, From: testAddrValid,
		Calls: []RailgunCall{{To: mustAddr(testRecipientValid), Data: []byte{1, 2, 3, 4}}}, Proxy: proxy}
	_, sess := startRailgunSession(t, b, &opened, send)
	base := "/railgun/p/" + sess.Railgun.ProxyToken
	if rec := doHandlerReq(b, http.MethodPost, base+"/rpc", ExpectedHost, ExpectedOrigin, "application/json", "", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("rpc = %d", rec.Code)
	}
	for _, path := range []string{"/poi", "/x/ipfs-lb.com/ipfs/a", "/review"} {
		method := http.MethodPost
		if strings.HasPrefix(path, "/x/") {
			method = http.MethodGet
		}
		if rec := doHandlerReq(b, method, base+path, ExpectedHost, ExpectedOrigin, "application/json", "", `{}`); rec.Code != http.StatusForbidden {
			t.Errorf("%s = %d", path, rec.Code)
		}
	}
}

func TestEngineStatusForwardsCleanLogLine(t *testing.T) {
	var got []string
	b := newTestInProcessBridge(t, Config{OnEngineLog: func(line string) { got = append(got, line) }})
	sess := claimEngine(t, b, engineTestRequest(&fakeRailgunProxy{}, func(context.Context, RailgunResult) {}))
	post := func(body string) int {
		return doHandlerReq(b, http.MethodPost, "/engine/status", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, body).Code
	}
	if code := post(`{"scanPercent":5,"detail":"Syncing"}`); code != http.StatusOK {
		t.Fatalf("status without log = %d", code)
	}
	if code := post(`{"scanPercent":5,"detail":"Syncing","log":"error: bad\nhash` + strings.Repeat("x", 500) + `"}`); code != http.StatusOK {
		t.Fatalf("status with log = %d", code)
	}
	if len(got) != 1 || !strings.HasPrefix(got[0], "error: badhash") || len(got[0]) != maxEngineStatusDetail {
		t.Fatalf("forwarded lines = %q", got)
	}
}
