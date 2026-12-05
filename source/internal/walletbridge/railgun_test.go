package walletbridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/core"
)

const (
	testZkAddr   = "0zk1qy9up60yxgcgpr55l0265f2z5qatklly50c2nncgpjz6wkcynqu22unpd9kx0h6c5aqtk9h699e7guzkt6529ur9wf87ktj86407pzdjygsjteyfzxcruyvk5x2"
	testSpendPub = "247fb74a2522435359fd14dddd4777901eaeaa238697b1f621e2296dced26ca929312493e14ec0daa3fc22648bee7f178938dbe556cbb51006b519c05a09f191"
	testWalletID = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
)

type fakeRailgunProxy struct {
	rpc, poi, ext atomic.Int32
	deny          bool
	extBlock      chan struct{} // when set, External waits on it
}

func (p *fakeRailgunProxy) RPC(context.Context, []byte) ([]byte, error) {
	p.rpc.Add(1)
	return []byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`), nil
}

func (p *fakeRailgunProxy) POI(context.Context, []byte) ([]byte, error) {
	p.poi.Add(1)
	if p.deny {
		return nil, ErrRailgunDenied
	}
	return []byte(`{}`), nil
}

func (p *fakeRailgunProxy) External(context.Context, string, string, string, []byte) (string, []byte, error) {
	p.ext.Add(1)
	if p.extBlock != nil {
		<-p.extBlock
	}
	if p.deny {
		return "", nil, ErrRailgunDenied
	}
	return "application/octet-stream", []byte{1, 2, 3}, nil
}

func railgunTestRequest(action RailgunAction, proxy RailgunProxy) RailgunRequest {
	req := RailgunRequest{
		Action: action, ChainID: core.Sepolia, WalletID: testWalletID,
		ViewingKey: [32]byte{7}, SpendingPublicKey: testSpendPub, Proxy: proxy,
		Tokens: []RailgunToken{{Symbol: "USDC", Address: mustAddr(testTokenUSDC), Decimals: 6}},
	}
	if action == RailgunSync {
		return req
	}
	req.From = testAddrValid
	req.Amount = core.UnitsFromUint64(1_500_000)
	req.Token = testTokenUSDC
	req.Review = func(context.Context, []RailgunCall) (bool, error) { return true, nil }
	if action == RailgunShield {
		req.ShieldKey = &[32]byte{9}
	} else {
		req.SpendingKey = &[32]byte{8}
		req.Recipient = testZkAddr
	}
	return req
}

func TestRailgunRequestValidation(t *testing.T) {
	proxy := &fakeRailgunProxy{}
	for _, a := range []RailgunAction{RailgunSync, RailgunShield, RailgunTransfer} {
		if _, err := validateRailgunRequest(railgunTestRequest(a, proxy)); err != nil {
			t.Fatalf("%s: %v", a, err)
		}
	}
	bad := map[string]func(*RailgunRequest){
		"mainnet":             func(r *RailgunRequest) { r.ChainID = core.Mainnet },
		"upper_wallet_id":     func(r *RailgunRequest) { r.WalletID = strings.ToUpper(testWalletID) },
		"zero_viewing_key":    func(r *RailgunRequest) { r.ViewingKey = [32]byte{} },
		"no_proxy":            func(r *RailgunRequest) { r.Proxy = nil },
		"short_spend_pub":     func(r *RailgunRequest) { r.SpendingPublicKey = testSpendPub[:126] },
		"no_pub_no_key":       func(r *RailgunRequest) { r.SpendingPublicKey, r.SpendingKey = "", nil },
		"bad_action":          func(r *RailgunRequest) { r.Action = "unshield" },
		"no_review":           func(r *RailgunRequest) { r.Review = nil },
		"zero_amount":         func(r *RailgunRequest) { r.Amount = core.Units{} },
		"lowercase_from":      func(r *RailgunRequest) { r.From = testAddrLower },
		"transfer_shield_key": func(r *RailgunRequest) { r.ShieldKey = &[32]byte{1} },
		"transfer_base_token": func(r *RailgunRequest) { r.BaseToken = true },
		"transfer_bad_zk":     func(r *RailgunRequest) { r.Recipient = testZkAddr[:len(testZkAddr)-1] + "x" },
		"transfer_0x_recip":   func(r *RailgunRequest) { r.Recipient = testRecipientValid },
		"bad_token_symbol":    func(r *RailgunRequest) { r.Tokens[0].Symbol = "<b>" },
	}
	for name, mutate := range bad {
		req := railgunTestRequest(RailgunTransfer, proxy)
		req.Tokens = append([]RailgunToken(nil), req.Tokens...)
		mutate(&req)
		if _, err := validateRailgunRequest(req); !errors.Is(err, ErrInvalidRailgunRequest) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	shieldBad := map[string]func(*RailgunRequest){
		"spending_key":        func(r *RailgunRequest) { r.SpendingKey = &[32]byte{1} },
		"no_shield_key":       func(r *RailgunRequest) { r.ShieldKey = nil },
		"recipient":           func(r *RailgunRequest) { r.Recipient = testZkAddr },
		"base_token_and_erc":  func(r *RailgunRequest) { r.BaseToken = true },
		"no_token_no_base":    func(r *RailgunRequest) { r.Token = "" },
		"sync_like_no_sender": func(r *RailgunRequest) { r.From = "" },
	}
	for name, mutate := range shieldBad {
		req := railgunTestRequest(RailgunShield, proxy)
		mutate(&req)
		if _, err := validateRailgunRequest(req); !errors.Is(err, ErrInvalidRailgunRequest) {
			t.Errorf("shield %s: err = %v", name, err)
		}
	}
	sync := railgunTestRequest(RailgunSync, proxy)
	sync.Review = func(context.Context, []RailgunCall) (bool, error) { return true, nil }
	if _, err := validateRailgunRequest(sync); !errors.Is(err, ErrInvalidRailgunRequest) {
		t.Errorf("sync with review: err = %v", err)
	}
}

type railgunSessionView struct {
	SessionToken string          `json:"sessionToken"`
	Railgun      *sessionRailgun `json:"railgun"`
}

func startRailgunSession(t *testing.T, b *Bridge, opened *string, req RailgunRequest) (Operation, railgunSessionView) {
	t.Helper()
	op, err := b.StartRailgun(context.Background(), "com.google.Chrome", req)
	if err != nil {
		t.Fatal(err)
	}
	boot := extractTokenFromURL(t, *opened)
	rec := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("/session = %d %s", rec.Code, rec.Body.String())
	}
	var sess railgunSessionView
	if err := json.Unmarshal(rec.Body.Bytes(), &sess); err != nil || sess.Railgun == nil {
		t.Fatalf("session: %v %s", err, rec.Body.String())
	}
	return op, sess
}

func TestRailgunSessionSendsKeysOnceAndWipesThem(t *testing.T) {
	var opened string
	b := newTestInProcessBridge(t, Config{OpenURL: func(_ context.Context, _, u string) error { opened = u; return nil }})
	req := railgunTestRequest(RailgunTransfer, &fakeRailgunProxy{})
	spend := req.SpendingKey
	op, err := b.StartRailgun(context.Background(), "com.google.Chrome", req)
	if err != nil {
		t.Fatal(err)
	}
	// Railgun operations get the bridge maximum, not the 5-minute default.
	if left := time.Until(op.ExpiresAt); left < RailgunOperationTTL-time.Minute || left > RailgunOperationTTL {
		t.Fatalf("railgun operation expires in %v", left)
	}
	// The caller clears its copies as soon as StartRailgun returns (as internal/app does);
	// the bridge must still hand the page the real keys.
	clear(spend[:])
	clear(req.ViewingKey[:])
	boot := extractTokenFromURL(t, opened)
	rec := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot+`"}`)
	var sess railgunSessionView
	if err := json.Unmarshal(rec.Body.Bytes(), &sess); err != nil || sess.Railgun == nil {
		t.Fatalf("session: %v %s", err, rec.Body.String())
	}
	r := sess.Railgun
	if r.ViewingKeyHex != "07"+strings.Repeat("00", 31) || r.SpendingKeyHex != "08"+strings.Repeat("00", 31) || r.ShieldKeyHex != "" {
		t.Fatalf("keys in session: %+v", r)
	}
	if r.Recipient != testZkAddr || r.AmountHex != "0x16e360" || len(r.ProxyToken) != 64 || len(r.Tokens) != 1 {
		t.Fatalf("session fields: %+v", r)
	}
	b.mu.Lock()
	st := b.active.railgun
	again := st.session(b.active.op.ExpiresAt)
	wiped := st.req.ViewingKey == ([32]byte{}) && *st.req.SpendingKey == ([32]byte{})
	b.mu.Unlock()
	if again.ViewingKeyHex != "" || again.SpendingKeyHex != "" {
		t.Fatal("keys sent twice")
	}
	if !wiped {
		t.Fatal("bridge kept its key copies after the session was issued")
	}
}

func TestRailgunProxyAuthAndRoutes(t *testing.T) {
	var opened string
	proxy := &fakeRailgunProxy{}
	b := newTestInProcessBridge(t, Config{OpenURL: func(_ context.Context, _, u string) error { opened = u; return nil }})
	req := railgunTestRequest(RailgunSync, proxy)

	// Before the session is claimed the token does not work.
	if _, err := b.StartRailgun(context.Background(), "com.google.Chrome", req); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	early := b.active.railgun.proxyToken
	b.mu.Unlock()
	if rec := doHandlerReq(b, http.MethodPost, "/railgun/p/"+early+"/rpc", ExpectedHost, ExpectedOrigin, "application/json", "", `{}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unclaimed proxy = %d", rec.Code)
	}
	_ = b.Cancel(context.Background())

	op, sess := startRailgunSession(t, b, &opened, req)
	base := "/railgun/p/" + sess.Railgun.ProxyToken
	if rec := doHandlerReq(b, http.MethodPost, base+"/rpc", ExpectedHost, ExpectedOrigin, "application/json", "", `{}`); rec.Code != http.StatusOK || proxy.rpc.Load() != 1 {
		t.Fatalf("rpc = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doHandlerReq(b, http.MethodGet, base+"/x/ipfs-lb.com/ipfs/a", ExpectedHost, ExpectedOrigin, "", "", ""); rec.Code != http.StatusOK || proxy.ext.Load() != 1 {
		t.Fatalf("external = %d", rec.Code)
	}
	wrong := strings.Repeat("a", 64)
	cases := map[string]struct {
		method, path, origin, ctype string
		want                        int
	}{
		"wrong_token":   {http.MethodPost, "/railgun/p/" + wrong + "/rpc", ExpectedOrigin, "application/json", http.StatusUnauthorized},
		"short_token":   {http.MethodPost, "/railgun/p/abc/rpc", ExpectedOrigin, "application/json", http.StatusNotFound},
		"cross_origin":  {http.MethodPost, base + "/rpc", "https://evil.example", "application/json", http.StatusForbidden},
		"rpc_get":       {http.MethodGet, base + "/rpc", ExpectedOrigin, "", http.StatusMethodNotAllowed},
		"rpc_form":      {http.MethodPost, base + "/rpc", ExpectedOrigin, "text/plain", http.StatusMethodNotAllowed},
		"unknown_route": {http.MethodPost, base + "/other", ExpectedOrigin, "application/json", http.StatusNotFound},
		"review_get":    {http.MethodGet, base + "/review", ExpectedOrigin, "", http.StatusMethodNotAllowed},
	}
	for name, c := range cases {
		if rec := doHandlerReq(b, c.method, c.path, ExpectedHost, c.origin, c.ctype, "", `{}`); rec.Code != c.want {
			t.Errorf("%s = %d, want %d", name, rec.Code, c.want)
		}
	}
	proxy.deny = true
	if rec := doHandlerReq(b, http.MethodPost, base+"/poi", ExpectedHost, ExpectedOrigin, "application/json", "", `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("denied poi = %d", rec.Code)
	}

	// After the result, the token is dead.
	body := `{"operationId":"` + op.OperationID + `","status":"ok","zkAddress":"` + testZkAddr + `","spendingPublicKey":"` + testSpendPub + `","balances":[],"scanComplete":true}`
	if rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, body); rec.Code != http.StatusOK {
		t.Fatalf("result = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doHandlerReq(b, http.MethodPost, base+"/rpc", ExpectedHost, ExpectedOrigin, "application/json", "", `{}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("proxy after result = %d", rec.Code)
	}
}

func TestRailgunReviewOnceAndResultRules(t *testing.T) {
	var opened string
	var got Result
	b := newTestInProcessBridge(t, Config{
		OpenURL:  func(_ context.Context, _, u string) error { opened = u; return nil },
		OnResult: func(_ context.Context, r Result) error { got = r; return nil },
	})
	var reviews atomic.Int32
	approve := true
	req := railgunTestRequest(RailgunShield, &fakeRailgunProxy{})
	req.Review = func(_ context.Context, calls []RailgunCall) (bool, error) {
		reviews.Add(1)
		if len(calls) != 2 || calls[1].To.Checksum() != testRecipientValid || calls[1].Value.String() != "16" || len(calls[1].Data) != 2 {
			t.Errorf("calls: %+v", calls)
		}
		return approve, nil
	}
	op, sess := startRailgunSession(t, b, &opened, req)
	base := "/railgun/p/" + sess.Railgun.ProxyToken
	result := func(extra string) int {
		body := `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7","zkAddress":"` + testZkAddr + `","spendingPublicKey":"` + testSpendPub + `"` + extra + `}`
		return doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, body).Code
	}
	// No transaction is accepted before the review.
	if code := result(`,"batchCallId":"b1"`); code != http.StatusBadRequest {
		t.Fatalf("unreviewed result = %d", code)
	}
	badReviews := []string{
		`{"calls":[]}`,
		`{"calls":[{"to":"0x1","data":"0x","valueHex":"0x0"}]}`,
		`{"calls":[{"to":"` + testTokenUSDC + `","data":"00","valueHex":"0x0"}]}`,
		`{"calls":[{"to":"` + testTokenUSDC + `","data":"0x","valueHex":"0x0"}],"extra":1}`,
	}
	for _, body := range badReviews {
		if rec := doHandlerReq(b, http.MethodPost, base+"/review", ExpectedHost, ExpectedOrigin, "application/json", "", body); rec.Code != http.StatusBadRequest {
			t.Errorf("bad review %s = %d", body, rec.Code)
		}
	}
	good := `{"calls":[{"to":"` + testTokenUSDC + `","data":"0x095ea7b3","valueHex":"0x0"},{"to":"` + testRecipientValid + `","data":"0xabcd","valueHex":"0x10"}]}`
	rec := doHandlerReq(b, http.MethodPost, base+"/review", ExpectedHost, ExpectedOrigin, "application/json", "", good)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"approved":true`) {
		t.Fatalf("review = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doHandlerReq(b, http.MethodPost, base+"/review", ExpectedHost, ExpectedOrigin, "application/json", "", good); rec.Code != http.StatusConflict || reviews.Load() != 1 {
		t.Fatalf("second review = %d, reviews %d", rec.Code, reviews.Load())
	}
	badResults := []string{
		`,"txHash":"0x12","batchCallId":""`,
		`,"batchCallId":"b 1"`,
		`,"txHash":"0x12","batchCallId":"b1"`,
		`,"batchCallId":"b1","balances":[{"token":"` + testRecipientValid + `","spendableHex":"0x1","totalHex":"0x1"}]`,
		`,"batchCallId":"b1","balances":[{"token":"` + testTokenUSDC + `","spendableHex":"0x2","totalHex":"0x1"}]`,
		``,
	}
	for _, extra := range badResults {
		if code := result(extra); code != http.StatusBadRequest {
			t.Errorf("bad result %q = %d", extra, code)
		}
	}
	mined := "0x" + strings.Repeat("cd", 32)
	if code := result(`,"batchCallId":"b1","txHash":"` + mined + `","scanComplete":true,"balances":[{"token":"` + testTokenUSDC + `","spendableHex":"0x1","totalHex":"0x2"}]`); code != http.StatusOK {
		t.Fatalf("good result = %d", code)
	}
	if got.Railgun == nil || got.Railgun.BatchCallID != "b1" || got.Railgun.TxHash != mined || !got.Railgun.ScanComplete ||
		got.Railgun.ScanPercent != 100 || got.Railgun.Balances[0].Total.String() != "2" || !got.HasAddress {
		t.Fatalf("result: %+v", got)
	}

	// A declined review leaves the operation without permission to report a transaction.
	approve = false
	op, sess = startRailgunSession(t, b, &opened, req)
	base = "/railgun/p/" + sess.Railgun.ProxyToken
	rec = doHandlerReq(b, http.MethodPost, base+"/review", ExpectedHost, ExpectedOrigin, "application/json", "", good)
	if !strings.Contains(rec.Body.String(), `"approved":false`) {
		t.Fatalf("declined review = %s", rec.Body.String())
	}
	if code := result(`,"batchCallId":"b1"`); code != http.StatusBadRequest {
		t.Fatalf("result after decline = %d", code)
	}
	// The page cannot ask again after a decline.
	approve = true
	if rec := doHandlerReq(b, http.MethodPost, base+"/review", ExpectedHost, ExpectedOrigin, "application/json", "", good); rec.Code != http.StatusConflict {
		t.Fatalf("review after decline = %d", rec.Code)
	}
}

func TestRailgunSyncResultRejectsWalletFields(t *testing.T) {
	var opened string
	b := newTestInProcessBridge(t, Config{OpenURL: func(_ context.Context, _, u string) error { opened = u; return nil }})
	req := railgunTestRequest(RailgunSync, &fakeRailgunProxy{})
	op, sess := startRailgunSession(t, b, &opened, req)
	pre := `{"operationId":"` + op.OperationID + `","status":"ok","zkAddress":"` + testZkAddr + `","spendingPublicKey":"`
	for name, body := range map[string]string{
		"address":      pre + testSpendPub + `","address":"` + testAddrValid + `"}`,
		"tx":           pre + testSpendPub + `","txHash":"0x` + strings.Repeat("ab", 32) + `"}`,
		"changed_pub":  pre + strings.Repeat("0", 128) + `"}`,
		"bad_zk":       `{"operationId":"` + op.OperationID + `","status":"ok","zkAddress":"0zk1abc","spendingPublicKey":"` + testSpendPub + `"}`,
		"percent_high": pre + testSpendPub + `","scanPercent":101}`,
		"percent_neg":  pre + testSpendPub + `","scanPercent":-1}`,
		"rejected_zk":  `{"operationId":"` + op.OperationID + `","status":"rejected","zkAddress":"` + testZkAddr + `"}`,
	} {
		if rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d", name, rec.Code)
		}
	}
}

func TestRailgunBundleServedUnderCSP(t *testing.T) {
	b := newTestInProcessBridge(t, Config{})
	rec := doHandlerReq(b, http.MethodGet, "/railgun.js", ExpectedHost, "", "", "", "")
	if rec.Code != http.StatusOK || rec.Body.Len() < 1<<20 {
		t.Fatalf("/railgun.js = %d, %d bytes", rec.Code, rec.Body.Len())
	}
	assertSecurityHeaders(t, rec.Header())
	if !strings.Contains(BridgeCSP, "'wasm-unsafe-eval'") || strings.Contains(BridgeCSP, "'unsafe-eval'") {
		t.Fatalf("CSP = %s", BridgeCSP)
	}
}

func mustAddr(s string) core.Address {
	a, err := core.ParseAddress(s)
	if err != nil {
		panic(err)
	}
	return a
}

// Slow downloads on the external route never hold up the engine's block reads.
func TestRailgunProxyRoutesHaveSeparatePools(t *testing.T) {
	var opened string
	proxy := &fakeRailgunProxy{extBlock: make(chan struct{})}
	b := newTestInProcessBridge(t, Config{OpenURL: func(_ context.Context, _, u string) error { opened = u; return nil }})
	_, sess := startRailgunSession(t, b, &opened, railgunTestRequest(RailgunSync, proxy))
	base := "/railgun/p/" + sess.Railgun.ProxyToken
	done := make(chan int, maxRailgunExternalInFlight+1)
	for i := 0; i < maxRailgunExternalInFlight+1; i++ {
		go func() {
			done <- doHandlerReq(b, http.MethodGet, base+"/x/ipfs-lb.com/ipfs/a", ExpectedHost, ExpectedOrigin, "", "", "").Code
		}()
	}
	deadline := time.Now().Add(2 * time.Second)
	for proxy.ext.Load() < maxRailgunExternalInFlight && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := proxy.ext.Load(); got != maxRailgunExternalInFlight {
		t.Fatalf("external requests running = %d, want the pool size %d", got, maxRailgunExternalInFlight)
	}
	rpcDone := make(chan int, 1)
	go func() {
		rpcDone <- doHandlerReq(b, http.MethodPost, base+"/rpc", ExpectedHost, ExpectedOrigin, "application/json", "", `{}`).Code
	}()
	select {
	case code := <-rpcDone:
		if code != http.StatusOK {
			t.Fatalf("rpc = %d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("an RPC request waited behind external downloads")
	}
	close(proxy.extBlock)
	for i := 0; i < maxRailgunExternalInFlight+1; i++ {
		<-done
	}
}
