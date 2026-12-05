package walletbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"accesslayer/internal/core"
)

const (
	testAddrValid   = "0x52908400098527886E0F7030069857D2E4169EE7"
	testAddrLower   = "0x52908400098527886e0f7030069857d2e4169ee7"
	testAddrBadCase = "0x52908400098527886e0F7030069857D2E4169EE7"
)

func extractTokenFromURL(t *testing.T, rawURL string) string {
	t.Helper()
	prefix := ExpectedOrigin + "/#"
	if !strings.HasPrefix(rawURL, prefix) {
		t.Fatalf("unexpected bridge URL %q, want prefix %q", rawURL, prefix)
	}
	tok := strings.TrimPrefix(rawURL, prefix)
	if len(tok) != 64 {
		t.Fatalf("unexpected bootstrap token length %d", len(tok))
	}
	return tok
}

func assertSecurityHeaders(t *testing.T, h http.Header) {
	t.Helper()
	if got := h.Get("Content-Security-Policy"); got != BridgeCSP {
		t.Errorf("CSP = %q, want %q", got, BridgeCSP)
	}
	if got := h.Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("X-Frame-Options = %q, want DENY", got)
	}
	if got := h.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := h.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if got := h.Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("Referrer-Policy = %q, want no-referrer", got)
	}
	if got := h.Values("Set-Cookie"); len(got) != 0 {
		t.Errorf("unexpected Set-Cookie header: %v", got)
	}
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "access-control-") {
			t.Errorf("unexpected CORS header %s=%v", k, h.Values(k))
		}
	}
}

func newTestInProcessBridge(t *testing.T, cfg Config) *Bridge {
	t.Helper()
	b := newBridge(cfg)
	b.available = true
	return b
}

func doHandlerReq(b *Bridge, method, path, host, origin, contentType, session string, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://"+ExpectedHost+path, strings.NewReader(body))
	req.Host = host
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if session != "" {
		req.Header.Set("X-Bridge-Session", session)
	}
	rec := httptest.NewRecorder()
	b.Handler().ServeHTTP(rec, req)
	return rec
}

func TestStartLiveListenerAndGracefulBindFailure(t *testing.T) {
	var openedURL string
	var gotResult Result
	var resultCount atomic.Int32

	b := Start(Config{
		OpenURL: func(_ context.Context, bundleID, bridgeURL string) error {
			if bundleID != "com.google.Chrome" {
				t.Errorf("bundleID = %q", bundleID)
			}
			openedURL = bridgeURL
			return nil
		},
		OnResult: func(_ context.Context, res Result) error {
			resultCount.Add(1)
			gotResult = res
			return nil
		},
	})
	if !b.Available() {
		// A running desktop app or Playwright harness owns the fixed port. That is itself the
		// bind-failure case: check the degraded bridge, then skip the live-listener part.
		if b.UnavailableReason() == "" {
			t.Fatal("degraded bridge must explain why it is unavailable")
		}
		if _, err := b.StartConnect(context.Background(), "com.google.Chrome"); !errors.Is(err, ErrBridgeUnavailable) {
			t.Fatalf("degraded StartConnect err = %v, want ErrBridgeUnavailable", err)
		}
		t.Skipf("fixed port %s is held by another process; degraded path verified", ListenAddr)
	}
	defer func() {
		if err := b.Close(context.Background()); err != nil {
			t.Errorf("Close failed: %v", err)
		}
	}()

	// Second bridge on the same fixed port must degrade cleanly without failing startup.
	degraded := Start(Config{})
	if degraded.Available() {
		_ = degraded.Close(context.Background())
		t.Fatal("expected second bridge on fixed port to degrade cleanly")
	}
	if !strings.Contains(degraded.UnavailableReason(), "Another app is using the wallet connection port") {
		t.Fatalf("port-in-use reason = %q", degraded.UnavailableReason())
	}
	if _, err := degraded.StartConnect(context.Background(), "com.google.Chrome"); !errors.Is(err, ErrBridgeUnavailable) {
		t.Fatalf("degraded StartConnect err = %v, want ErrBridgeUnavailable", err)
	}
	if _, err := degraded.StartSwitch(context.Background(), "com.google.Chrome", core.Sepolia, ""); !errors.Is(err, ErrBridgeUnavailable) {
		t.Fatalf("degraded StartSwitch err = %v, want ErrBridgeUnavailable", err)
	}

	// Start a connect operation and complete it over real TCP on 127.0.0.1:42871.
	op, err := b.StartConnect(context.Background(), "com.google.Chrome")
	if err != nil {
		t.Fatalf("StartConnect: %v", err)
	}
	bootstrapToken := extractTokenFromURL(t, openedURL)
	if len(op.MatchingCode) != 9 || op.MatchingCode[4] != '-' {
		t.Fatalf("unexpected matching code %q", op.MatchingCode)
	}

	client := &http.Client{Timeout: 5 * time.Second}

	// Verify GET /, /app.js, /app.css carry zero secrets and full security headers.
	for _, path := range []string{"/", "/app.js", "/app.css"} {
		resp, err := client.Get(ExpectedOrigin + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d", path, resp.StatusCode)
		}
		assertSecurityHeaders(t, resp.Header)
		if bytes.Contains(raw, []byte(bootstrapToken)) || bytes.Contains(raw, []byte(op.OperationID)) || bytes.Contains(raw, []byte(op.MatchingCode)) {
			t.Fatalf("GET %s leaked active operation secret or metadata", path)
		}
	}

	// Exchange bootstrap token via POST /session.
	sessReq, _ := http.NewRequest(http.MethodPost, ExpectedOrigin+"/session", strings.NewReader(`{"token":"`+bootstrapToken+`"}`))
	sessReq.Header.Set("Origin", ExpectedOrigin)
	sessReq.Header.Set("Content-Type", "application/json")
	sessResp, err := client.Do(sessReq)
	if err != nil {
		t.Fatalf("POST /session: %v", err)
	}
	assertSecurityHeaders(t, sessResp.Header)
	if sessResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /session status = %d", sessResp.StatusCode)
	}
	var session sessionResponse
	if err := json.NewDecoder(sessResp.Body).Decode(&session); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	_ = sessResp.Body.Close()
	if session.OperationID != op.OperationID || session.MatchingCode != op.MatchingCode || len(session.SessionToken) != 64 {
		t.Fatalf("unexpected session response: %+v", session)
	}

	// Submit connect result (including wrong chain 0x1 so UI can render wrong-chain display).
	resBody := `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrLower + `","chainIdHex":"0x1","providerName":"MetaMask"}`
	resReq, _ := http.NewRequest(http.MethodPost, ExpectedOrigin+"/result", strings.NewReader(resBody))
	resReq.Header.Set("Origin", ExpectedOrigin)
	resReq.Header.Set("Content-Type", "application/json")
	resReq.Header.Set("X-Bridge-Session", session.SessionToken)
	resResp, err := client.Do(resReq)
	if err != nil {
		t.Fatalf("POST /result: %v", err)
	}
	assertSecurityHeaders(t, resResp.Header)
	_ = resResp.Body.Close()
	if resResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /result status = %d", resResp.StatusCode)
	}

	if resultCount.Load() != 1 {
		t.Fatalf("resultCount = %d, want 1", resultCount.Load())
	}
	if gotResult.Status != StatusOK || gotResult.Address.Checksum() != testAddrValid || gotResult.ChainID != core.Mainnet {
		t.Fatalf("unexpected result: %+v", gotResult)
	}
	if b.ActiveOperation() != nil {
		t.Fatal("expected active operation to be cleared after result")
	}

	// Close must release 127.0.0.1:42871 cleanly.
	if err := b.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	ln, err := net.Listen("tcp", ListenAddr)
	if err != nil {
		t.Fatalf("port %s still bound after Close: %v", ListenAddr, err)
	}
	_ = ln.Close()
}

func TestHTTPBoundarySecurityHeadersHostOriginAndContentType(t *testing.T) {
	b := newTestInProcessBridge(t, Config{})

	// Bad Host headers rejected on every endpoint with security headers preserved.
	for _, host := range []string{"localhost:42871", "evil.example:42871", "127.0.0.1:9999", "127.0.0.1", ""} {
		rec := doHandlerReq(b, http.MethodGet, "/", host, "", "", "", "")
		if rec.Code != http.StatusForbidden {
			t.Errorf("GET / with Host=%q got %d, want 403", host, rec.Code)
		}
		assertSecurityHeaders(t, rec.Header())
	}

	// Foreign Origin on GET rejected.
	rec := doHandlerReq(b, http.MethodGet, "/", ExpectedHost, "https://evil.example", "", "", "")
	if rec.Code != http.StatusForbidden {
		t.Errorf("GET / with foreign Origin got %d, want 403", rec.Code)
	}
	assertSecurityHeaders(t, rec.Header())

	// OPTIONS preflight rejected with zero CORS headers.
	for _, path := range []string{"/", "/session", "/result"} {
		rec := doHandlerReq(b, http.MethodOptions, path, ExpectedHost, "https://evil.example", "", "", "")
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("OPTIONS %s got %d, want 405", path, rec.Code)
		}
		assertSecurityHeaders(t, rec.Header())
	}

	// Missing or foreign Origin on POST /session and /result rejected.
	for _, path := range []string{"/session", "/result"} {
		for _, origin := range []string{"", "http://localhost:42871", "https://127.0.0.1:42871", "https://evil.example"} {
			rec := doHandlerReq(b, http.MethodPost, path, ExpectedHost, origin, "application/json", "", `{}`)
			if rec.Code != http.StatusForbidden {
				t.Errorf("POST %s Origin=%q got %d, want 403", path, origin, rec.Code)
			}
			assertSecurityHeaders(t, rec.Header())
		}
	}

	// Wrong Content-Type rejected with 415.
	for _, path := range []string{"/session", "/result"} {
		for _, ct := range []string{"", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data"} {
			rec := doHandlerReq(b, http.MethodPost, path, ExpectedHost, ExpectedOrigin, ct, "", `{}`)
			if rec.Code != http.StatusUnsupportedMediaType {
				t.Errorf("POST %s Content-Type=%q got %d, want 415", path, ct, rec.Code)
			}
			assertSecurityHeaders(t, rec.Header())
		}
	}

	// Unknown route returns 404 with full security headers.
	rec = doHandlerReq(b, http.MethodGet, "/unknown", ExpectedHost, "", "", "", "")
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /unknown got %d, want 404", rec.Code)
	}
	assertSecurityHeaders(t, rec.Header())
}

func TestTokenReplayExpiryCancelAndSupersede(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	var openedURL string
	var results []Result
	b := newTestInProcessBridge(t, Config{
		Clock: clock,
		TTL:   2 * time.Minute,
		OpenURL: func(_ context.Context, _, url string) error {
			openedURL = url
			return nil
		},
		OnResult: func(_ context.Context, res Result) error {
			results = append(results, res)
			return nil
		},
	})

	// 1. Bootstrap token is strictly single-use; session token is strictly single-use.
	op1, err := b.StartConnect(context.Background(), "com.google.Chrome")
	if err != nil {
		t.Fatalf("StartConnect: %v", err)
	}
	boot1 := extractTokenFromURL(t, openedURL)

	rec := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot1+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("first /session = %d", rec.Code)
	}
	var sess1 sessionResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &sess1)

	// Replay bootstrap token -> 401.
	rec = doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot1+`"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("replayed bootstrap token = %d, want 401", rec.Code)
	}

	// Valid result succeeds once.
	validRes := `{"operationId":"` + op1.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7"}`
	rec = doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess1.SessionToken, validRes)
	if rec.Code != http.StatusOK {
		t.Fatalf("first /result = %d (%s)", rec.Code, rec.Body.String())
	}

	// Replay session token -> 401 and does not fire OnResult again.
	rec = doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess1.SessionToken, validRes)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("replayed session token = %d, want 401", rec.Code)
	}
	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}

	// 2. Expiry before /session -> 401.
	_, err = b.StartConnect(context.Background(), "com.google.Chrome")
	if err != nil {
		t.Fatalf("StartConnect 2: %v", err)
	}
	boot2 := extractTokenFromURL(t, openedURL)
	advance(3 * time.Minute)
	if b.ActiveOperation() != nil {
		t.Fatal("expected expired ActiveOperation to return nil")
	}
	rec = doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot2+`"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired /session = %d, want 401", rec.Code)
	}

	// 3. Expiry between /session and /result -> 401.
	op3, err := b.StartConnect(context.Background(), "com.google.Chrome")
	if err != nil {
		t.Fatalf("StartConnect 3: %v", err)
	}
	boot3 := extractTokenFromURL(t, openedURL)
	rec = doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot3+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("op3 /session = %d", rec.Code)
	}
	var sess3 sessionResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &sess3)

	advance(3 * time.Minute)
	rec = doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess3.SessionToken,
		`{"operationId":"`+op3.OperationID+`","status":"ok","address":"`+testAddrValid+`","chainIdHex":"0xaa36a7"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired /result = %d, want 401", rec.Code)
	}

	// 4. Cancel invalidates active session so stale tab cannot mutate state.
	op4, err := b.StartConnect(context.Background(), "com.google.Chrome")
	if err != nil {
		t.Fatalf("StartConnect 4: %v", err)
	}
	boot4 := extractTokenFromURL(t, openedURL)
	rec = doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot4+`"}`)
	var sess4 sessionResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &sess4)

	if err := b.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	rec = doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess4.SessionToken,
		`{"operationId":"`+op4.OperationID+`","status":"ok","address":"`+testAddrValid+`","chainIdHex":"0xaa36a7"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("canceled /result = %d, want 401", rec.Code)
	}

	// 5. Competing superseding operation invalidates prior operation's session.
	op5, err := b.StartConnect(context.Background(), "com.google.Chrome")
	if err != nil {
		t.Fatalf("StartConnect 5: %v", err)
	}
	boot5 := extractTokenFromURL(t, openedURL)
	rec = doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot5+`"}`)
	var sess5 sessionResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &sess5)

	_, err = b.StartSwitch(context.Background(), "com.google.Chrome", core.Sepolia, "")
	if err != nil {
		t.Fatalf("StartSwitch superseding op5: %v", err)
	}
	rec = doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess5.SessionToken,
		`{"operationId":"`+op5.OperationID+`","status":"ok","address":"`+testAddrValid+`","chainIdHex":"0xaa36a7"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("superseded op5 /result = %d, want 401", rec.Code)
	}
	if len(results) != 1 {
		t.Fatalf("stale/canceled/expired/superseded ops mutated results: got %d, want 1", len(results))
	}
}

func TestSwitchValidationMainnetRefusedSchemaAndSanitization(t *testing.T) {
	var openedURL string
	var got Result
	b := newTestInProcessBridge(t, Config{
		OpenURL: func(_ context.Context, _, url string) error {
			openedURL = url
			return nil
		},
		OnResult: func(_ context.Context, res Result) error {
			got = res
			return nil
		},
	})

	// Mainnet (1) and unknown chains hard-refused.
	if _, err := b.StartSwitch(context.Background(), "com.google.Chrome", core.Mainnet, ""); !errors.Is(err, core.ErrMainnetRefused) {
		t.Fatalf("StartSwitch(Mainnet) err = %v, want ErrMainnetRefused", err)
	}
	if _, err := b.StartSwitch(context.Background(), "com.google.Chrome", core.ChainID(137), ""); !errors.Is(err, core.ErrUnsupportedChain) {
		t.Fatalf("StartSwitch(137) err = %v, want ErrUnsupportedChain", err)
	}
	if _, err := b.StartConnect(context.Background(), "   "); !errors.Is(err, ErrInvalidBrowser) {
		t.Fatalf("StartConnect(empty browser) err = %v, want ErrInvalidBrowser", err)
	}

	// Start valid Sepolia switch and test strict schema rejection.
	op, err := b.StartSwitch(context.Background(), "com.google.Chrome", core.Sepolia, "")
	if err != nil {
		t.Fatalf("StartSwitch(Sepolia): %v", err)
	}
	boot := extractTokenFromURL(t, openedURL)

	// Unknown JSON field on /session rejected with 400 (and bootstrap token remains usable until valid exchange).
	rec := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot+`","extra":1}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field on /session = %d, want 400", rec.Code)
	}
	// Trailing garbage on /session rejected with 400.
	rec = doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot+`"} {"extra":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing data on /session = %d, want 400", rec.Code)
	}
	// Oversized /session rejected with 413.
	rec = doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+strings.Repeat("a", maxSessionBodyBytes+100)+`"}`)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized /session = %d, want 413", rec.Code)
	}

	// Valid /session returns targetChain metadata.
	rec = doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid /session = %d", rec.Code)
	}
	var sess sessionResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &sess)
	if sess.Kind != KindSwitch || sess.TargetChainID != uint64(core.Sepolia) || sess.TargetChainHex != "0xaa36a7" || sess.TargetChainName != "Sepolia" {
		t.Fatalf("unexpected switch session payload: %+v", sess)
	}

	invalidPayloads := []struct {
		name string
		body string
		want int
	}{
		{"unknown_field", `{"operationId":"` + op.OperationID + `","status":"rejected","extra":"bad"}`, http.StatusBadRequest},
		{"trailing_json", `{"operationId":"` + op.OperationID + `","status":"rejected"} {}`, http.StatusBadRequest},
		{"wrong_op_id", `{"operationId":"deadbeef","status":"rejected"}`, http.StatusBadRequest},
		{"invalid_status", `{"operationId":"` + op.OperationID + `","status":"signed"}`, http.StatusBadRequest},
		{"bad_checksum", `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrBadCase + `","chainIdHex":"0xaa36a7"}`, http.StatusBadRequest},
		{"bad_address", `{"operationId":"` + op.OperationID + `","status":"ok","address":"not-an-address","chainIdHex":"0xaa36a7"}`, http.StatusBadRequest},
		{"bad_chain_zero", `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0x0"}`, http.StatusBadRequest},
		{"bad_chain_leading_zero", `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0x0aa36a7"}`, http.StatusBadRequest},
		{"switch_chain_mismatch", `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0x1"}`, http.StatusBadRequest},
		{"smuggled_addr_on_reject", `{"operationId":"` + op.OperationID + `","status":"rejected","address":"` + testAddrValid + `"}`, http.StatusBadRequest},
		{"oversized_result", `{"operationId":"` + op.OperationID + `","status":"rejected","providerName":"` + strings.Repeat("x", maxResultBodyBytes+100) + `"}`, http.StatusRequestEntityTooLarge},
	}

	for _, tc := range invalidPayloads {
		rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, tc.body)
		if rec.Code != tc.want {
			t.Errorf("%s: got %d (%s), want %d", tc.name, rec.Code, rec.Body.String(), tc.want)
		}
	}

	// Valid EIP-3326 4902 unrecognized_chain with hostile control/bidi chars in providerName and bad errorCode.
	rec = doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken,
		`{"operationId":"`+op.OperationID+`","status":"unrecognized_chain","providerName":"Evil\u202e\nWallet","errorCode":"4902; DROP TABLE"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("unrecognized_chain /result = %d (%s)", rec.Code, rec.Body.String())
	}
	if got.Status != StatusUnrecognizedChain || got.ProviderName != "EvilWallet" || got.ErrorCode != "provider_error" {
		t.Fatalf("unexpected sanitized result: %+v", got)
	}
}

func TestOpenURLFailureRollsBackActiveOperation(t *testing.T) {
	b := newTestInProcessBridge(t, Config{
		OpenURL: func(_ context.Context, _, _ string) error {
			return errors.New("browser launch failed")
		},
	})
	if _, err := b.StartConnect(context.Background(), "com.google.Chrome"); err == nil {
		t.Fatal("expected OpenURL error")
	}
	if b.ActiveOperation() != nil {
		t.Fatal("expected active operation rollback on OpenURL failure")
	}
}

func TestConcurrentResultSubmissionsAcceptAtMostOnce(t *testing.T) {
	var openedURL string
	var acceptCount atomic.Int32
	b := newTestInProcessBridge(t, Config{
		OpenURL: func(_ context.Context, _, url string) error {
			openedURL = url
			return nil
		},
		OnResult: func(_ context.Context, _ Result) error {
			acceptCount.Add(1)
			return nil
		},
	})

	op, err := b.StartSwitch(context.Background(), "com.google.Chrome", core.Anvil, "")
	if err != nil {
		t.Fatalf("StartSwitch(Anvil): %v", err)
	}
	boot := extractTokenFromURL(t, openedURL)
	rec := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot+`"}`)
	var sess sessionResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &sess)

	body := `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0x7a69","providerName":"MockWallet"}`
	const workers = 16
	var wg sync.WaitGroup
	var okCount atomic.Int32
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			r := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, body)
			if r.Code == http.StatusOK {
				okCount.Add(1)
			}
		}()
	}
	wg.Wait()

	if okCount.Load() != 1 || acceptCount.Load() != 1 {
		t.Fatalf("okCount=%d acceptCount=%d, want 1/1", okCount.Load(), acceptCount.Load())
	}
}

const (
	testRecipientValid = "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC"
	testTokenUSDC      = "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238"
	testSessionValid   = "0x8617E340B3D01FA5F11F306F4090FD50E238070D"
	testTxHashHex      = "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func makeERC20TransferCalldata(t *testing.T, recipientHex string, amount core.Units) []byte {
	t.Helper()
	recipient, err := core.ParseAddress(recipientHex)
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 68)
	copy(data[:4], []byte{0xa9, 0x05, 0x9c, 0xbb})
	copy(data[16:36], recipient[:])
	amount.BigInt().FillBytes(data[36:68])
	return data
}

func TestKindSignTxValidationSessionAndResult(t *testing.T) {
	var openedURL string
	var got Result
	b := newTestInProcessBridge(t, Config{
		OpenURL:  func(_ context.Context, _, url string) error { openedURL = url; return nil },
		OnResult: func(_ context.Context, res Result) error { got = res; return nil },
	})

	ethAmt := core.UnitsFromUint64(250000000000000000)
	usdcAmt := core.UnitsFromUint64(32500000)
	erc20Data := makeERC20TransferCalldata(t, testRecipientValid, usdcAmt)

	// 1. Go-side request validation rejects Mainnet, non-EIP-55, wrong calldata, approve selector, summary mismatch.
	badReqs := map[string]SignTxRequest{
		"mainnet_refused": {
			From: testAddrValid, To: testRecipientValid, ChainID: core.Mainnet, ValueWei: ethAmt,
			Summary: CallSummary{Kind: "eth", Asset: "ETH", Recipient: testRecipientValid, Amount: ethAmt.String(), Decimals: 18},
		},
		"lowercase_from_not_eip55": {
			From: testAddrLower, To: testRecipientValid, ChainID: core.Sepolia, ValueWei: ethAmt,
			Summary: CallSummary{Kind: "eth", Asset: "ETH", Recipient: testRecipientValid, Amount: ethAmt.String(), Decimals: 18},
		},
		"eth_with_calldata": {
			From: testAddrValid, To: testRecipientValid, ChainID: core.Sepolia, ValueWei: ethAmt, Data: []byte{0x01},
			Summary: CallSummary{Kind: "eth", Asset: "ETH", Recipient: testRecipientValid, Amount: ethAmt.String(), Decimals: 18},
		},
		"erc20_approve_selector": {
			From: testAddrValid, To: testTokenUSDC, ChainID: core.Sepolia,
			Data: func() []byte {
				d := append([]byte(nil), erc20Data...)
				copy(d[:4], []byte{0x09, 0x5e, 0xa7, 0xb3}) // approve(address,uint256)
				return d
			}(),
			Summary: CallSummary{Kind: "erc20", Asset: "USDC", Recipient: testRecipientValid, Token: testTokenUSDC, Amount: usdcAmt.String(), Decimals: 6},
		},
		"erc20_dirty_padding": {
			From: testAddrValid, To: testTokenUSDC, ChainID: core.Sepolia,
			Data: func() []byte {
				d := append([]byte(nil), erc20Data...)
				d[4] = 0x01
				return d
			}(),
			Summary: CallSummary{Kind: "erc20", Asset: "USDC", Recipient: testRecipientValid, Token: testTokenUSDC, Amount: usdcAmt.String(), Decimals: 6},
		},
		"erc20_summary_amount_mismatch": {
			From: testAddrValid, To: testTokenUSDC, ChainID: core.Sepolia, Data: erc20Data,
			Summary: CallSummary{Kind: "erc20", Asset: "USDC", Recipient: testRecipientValid, Token: testTokenUSDC, Amount: "32500001", Decimals: 6},
		},
		"erc20_nonzero_eth_value": {
			From: testAddrValid, To: testTokenUSDC, ChainID: core.Sepolia, ValueWei: core.UnitsFromUint64(1), Data: erc20Data,
			Summary: CallSummary{Kind: "erc20", Asset: "USDC", Recipient: testRecipientValid, Token: testTokenUSDC, Amount: usdcAmt.String(), Decimals: 6},
		},
	}
	for name, req := range badReqs {
		if _, err := b.StartSignTx(context.Background(), "com.google.Chrome", req); !errors.Is(err, ErrInvalidSignRequest) {
			t.Errorf("StartSignTx(%s) err = %v, want ErrInvalidSignRequest", name, err)
		}
	}

	// 2. Valid ERC-20 SignTx operation: /session exposes typed signTx, GET / leaks nothing.
	validReq := SignTxRequest{
		From: testAddrValid, To: testTokenUSDC, ChainID: core.Sepolia, Data: erc20Data,
		Summary: CallSummary{Kind: "erc20", Asset: "USDC", Recipient: testRecipientValid, Token: testTokenUSDC, Amount: usdcAmt.String(), Decimals: 6},
	}
	op, err := b.StartSignTx(context.Background(), "com.google.Chrome", validReq)
	if err != nil {
		t.Fatalf("StartSignTx valid: %v", err)
	}
	if op.Kind != KindSignTx || op.TargetChainID != core.Sepolia {
		t.Fatalf("unexpected op: %+v", op)
	}
	// GET / must never leak transaction parameters or recipient.
	getRec := doHandlerReq(b, http.MethodGet, "/", ExpectedHost, "", "", "", "")
	if bytes.Contains(getRec.Body.Bytes(), []byte(testRecipientValid)) || bytes.Contains(getRec.Body.Bytes(), []byte(testTokenUSDC)) {
		t.Fatal("GET / leaked signing parameters")
	}

	boot := extractTokenFromURL(t, openedURL)
	sessRec := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot+`"}`)
	if sessRec.Code != http.StatusOK {
		t.Fatalf("/session = %d (%s)", sessRec.Code, sessRec.Body.String())
	}
	var sess sessionResponse
	_ = json.Unmarshal(sessRec.Body.Bytes(), &sess)
	if sess.Kind != KindSignTx || sess.SignTx == nil || sess.SignTx.From != testAddrValid || sess.SignTx.To != testTokenUSDC || sess.TargetChainHex != "0xaa36a7" {
		t.Fatalf("unexpected SignTx session response: %+v", sess)
	}

	// 3. Tampered/bad-key /result payloads must all be rejected with 400 without consuming session.
	badResults := map[string]string{
		"wrong_signer":        `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testRecipientValid + `","chainIdHex":"0xaa36a7","txHash":"` + testTxHashHex + `"}`,
		"wrong_chain":         `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0x7a69","txHash":"` + testTxHashHex + `"}`,
		"zero_tx_hash":        `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7","txHash":"0x0000000000000000000000000000000000000000000000000000000000000000"}`,
		"missing_tx_hash":     `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7"}`,
		"smuggled_batch_id":   `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7","txHash":"` + testTxHashHex + `","batchCallId":"b1"}`,
		"smuggled_grant_json": `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7","txHash":"` + testTxHashHex + `","rawGrantJson":{}}`,
		"case_variant_key":    `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7","TxHash":"` + testTxHashHex + `"}`,
		"duplicate_key":       `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7","txHash":"` + testTxHashHex + `","txHash":"` + testTxHashHex + `"}`,
		"atomic_unsupported":  `{"operationId":"` + op.OperationID + `","status":"atomic_unsupported"}`,
		"txhash_on_rejected":  `{"operationId":"` + op.OperationID + `","status":"rejected","txHash":"` + testTxHashHex + `"}`,
	}
	for name, body := range badResults {
		rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("SignTx bad result %s = %d (%s), want 400", name, rec.Code, rec.Body.String())
		}
	}

	// 4. Valid SignTx /result delivers SignTxResult and clears active session.
	okBody := `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7","txHash":"` + testTxHashHex + `","providerName":"MetaMask"}`
	rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, okBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("SignTx valid /result = %d (%s)", rec.Code, rec.Body.String())
	}
	if got.Kind != KindSignTx || got.Status != StatusOK || got.SignTx == nil ||
		got.SignTx.From.Checksum() != testAddrValid || got.SignTx.ChainID != core.Sepolia ||
		got.SignTx.TxHash[0] != 0xaa {
		t.Fatalf("unexpected SignTx result: %+v", got)
	}
}

func TestKindSendBatchValidationAtomicUnsupportedAndResult(t *testing.T) {
	var openedURL string
	var got Result
	b := newTestInProcessBridge(t, Config{
		OpenURL:  func(_ context.Context, _, url string) error { openedURL = url; return nil },
		OnResult: func(_ context.Context, res Result) error { got = res; return nil },
	})

	ethAmt := core.UnitsFromUint64(100000000000000000)
	usdcAmt := core.UnitsFromUint64(15000000)
	ethCall := BatchCallSpec{
		To: testRecipientValid, ValueWei: ethAmt,
		Summary: CallSummary{Kind: "eth", Asset: "ETH", Recipient: testRecipientValid, Amount: ethAmt.String(), Decimals: 18},
	}
	erc20Call := BatchCallSpec{
		To: testTokenUSDC, Data: makeERC20TransferCalldata(t, testSessionValid, usdcAmt),
		Summary: CallSummary{Kind: "erc20", Asset: "USDC", Recipient: testSessionValid, Token: testTokenUSDC, Amount: usdcAmt.String(), Decimals: 6},
	}

	// 1. Rejects < 2 calls, > 10 calls, Mainnet, bad call in batch.
	if _, err := b.StartSendBatch(context.Background(), "com.google.Chrome", SendBatchRequest{
		From: testAddrValid, ChainID: core.Sepolia, Calls: []BatchCallSpec{ethCall},
	}); !errors.Is(err, ErrInvalidBatchRequest) {
		t.Fatalf("1-call batch accepted: %v", err)
	}
	eleven := make([]BatchCallSpec, 11)
	for i := range eleven {
		eleven[i] = ethCall
	}
	if _, err := b.StartSendBatch(context.Background(), "com.google.Chrome", SendBatchRequest{
		From: testAddrValid, ChainID: core.Sepolia, Calls: eleven,
	}); !errors.Is(err, ErrInvalidBatchRequest) {
		t.Fatalf("11-call batch accepted: %v", err)
	}
	if _, err := b.StartSendBatch(context.Background(), "com.google.Chrome", SendBatchRequest{
		From: testAddrValid, ChainID: core.Mainnet, Calls: []BatchCallSpec{ethCall, erc20Call},
	}); !errors.Is(err, ErrInvalidBatchRequest) {
		t.Fatalf("mainnet batch accepted: %v", err)
	}

	// 2. Valid 2-call mixed ETH + ERC-20 batch succeeds and delivers SendBatchResult.
	op, err := b.StartSendBatch(context.Background(), "com.google.Chrome", SendBatchRequest{
		From: testAddrValid, ChainID: core.Sepolia, Calls: []BatchCallSpec{ethCall, erc20Call},
	})
	if err != nil {
		t.Fatalf("StartSendBatch valid: %v", err)
	}
	boot := extractTokenFromURL(t, openedURL)
	sessRec := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot+`"}`)
	var sess sessionResponse
	_ = json.Unmarshal(sessRec.Body.Bytes(), &sess)
	if sess.Kind != KindSendBatch || sess.SendBatch == nil || len(sess.SendBatch.Calls) != 2 {
		t.Fatalf("unexpected batch session: %+v", sess)
	}

	// Tampered batch results rejected.
	for name, body := range map[string]string{
		"missing_batch_call_id": `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7","txHash":"` + testTxHashHex + `"}`,
		"bad_batch_call_id":     `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7","batchCallId":"bad id\n","txHash":"` + testTxHashHex + `"}`,
		"wrong_signer":          `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testRecipientValid + `","chainIdHex":"0xaa36a7","batchCallId":"0xcall1","txHash":"` + testTxHashHex + `"}`,
		"smuggled_grant":        `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7","batchCallId":"0xcall1","txHash":"` + testTxHashHex + `","rawGrantJson":{}}`,
	} {
		rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("SendBatch bad result %s = %d, want 400", name, rec.Code)
		}
	}

	okBody := `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7","batchCallId":"0xbatch123","txHash":"` + testTxHashHex + `","providerName":"MetaMask"}`
	rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, okBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("SendBatch valid /result = %d (%s)", rec.Code, rec.Body.String())
	}
	if got.Kind != KindSendBatch || got.SendBatch == nil || got.SendBatch.BatchCallID != "0xbatch123" || got.SendBatch.TxHash[0] != 0xaa {
		t.Fatalf("unexpected SendBatch result: %+v", got)
	}

	// 3. atomic_unsupported cleanly reported on KindSendBatch.
	op2, err := b.StartSendBatch(context.Background(), "com.google.Chrome", SendBatchRequest{
		From: testAddrValid, ChainID: core.Anvil, Calls: []BatchCallSpec{ethCall, erc20Call},
	})
	if err != nil {
		t.Fatal(err)
	}
	boot2 := extractTokenFromURL(t, openedURL)
	sessRec2 := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot2+`"}`)
	var sess2 sessionResponse
	_ = json.Unmarshal(sessRec2.Body.Bytes(), &sess2)
	unsupBody := `{"operationId":"` + op2.OperationID + `","status":"atomic_unsupported","providerName":"MetaMask","errorCode":"atomic_unsupported"}`
	rec2 := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess2.SessionToken, unsupBody)
	if rec2.Code != http.StatusOK || got.Status != StatusAtomicUnsupported {
		t.Fatalf("atomic_unsupported = %d, got=%+v", rec2.Code, got)
	}
}

func TestKindRequestGrantValidationAndResult(t *testing.T) {
	var openedURL string
	var got Result
	b := newTestInProcessBridge(t, Config{
		OpenURL:  func(_ context.Context, _, url string) error { openedURL = url; return nil },
		OnResult: func(_ context.Context, res Result) error { got = res; return nil },
	})

	validGrant := RequestGrantRequest{
		From:           testAddrValid,
		SessionSigner:  testSessionValid,
		ChainID:        core.Sepolia,
		PermissionType: GrantERC20Periodic,
		Asset:          "USDC",
		Token:          testTokenUSDC,
		Decimals:       6,
		Recipients:     []string{testRecipientValid},
		PeriodAmount:   core.UnitsFromUint64(50_000_000),
		PeriodSeconds:  86400,
		StartTime:      1790000000,
		Expiry:         1792592000,
		Justification:  "Daily 50 USDC allowance\u202e\n",
	}

	// 1. Invalid grant requests rejected in Go.
	badGrants := map[string]func(*RequestGrantRequest){
		"mainnet":             func(r *RequestGrantRequest) { r.ChainID = core.Mainnet },
		"same_owner_session":  func(r *RequestGrantRequest) { r.SessionSigner = r.From },
		"lowercase_session":   func(r *RequestGrantRequest) { r.SessionSigner = strings.ToLower(r.SessionSigner) },
		"expiry_before_start": func(r *RequestGrantRequest) { r.Expiry = r.StartTime },
		"zero_period_amount":  func(r *RequestGrantRequest) { r.PeriodAmount = core.ZeroUnits() },
		"zero_period_seconds": func(r *RequestGrantRequest) { r.PeriodSeconds = 0 },
		"missing_payee":       func(r *RequestGrantRequest) { r.Recipients = nil },
		"erc20_missing_token": func(r *RequestGrantRequest) { r.Token = "" },
		"native_with_token":   func(r *RequestGrantRequest) { r.PermissionType = GrantNativePeriodic; r.Asset = "ETH"; r.Decimals = 18 },
		"unknown_perm_type":   func(r *RequestGrantRequest) { r.PermissionType = "arbitrary-permission" },
	}
	for name, mut := range badGrants {
		cp := validGrant
		mut(&cp)
		if _, err := b.StartRequestGrant(context.Background(), "com.google.Chrome", cp); !errors.Is(err, ErrInvalidGrantRequest) {
			t.Errorf("StartRequestGrant(%s) err = %v, want ErrInvalidGrantRequest", name, err)
		}
	}

	// 2. Valid ERC-7715 grant succeeds and sanitizes justification.
	op, err := b.StartRequestGrant(context.Background(), "com.google.Chrome", validGrant)
	if err != nil {
		t.Fatalf("StartRequestGrant valid: %v", err)
	}
	boot := extractTokenFromURL(t, openedURL)
	sessRec := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot+`"}`)
	var sess sessionResponse
	_ = json.Unmarshal(sessRec.Body.Bytes(), &sess)
	if sess.Kind != KindRequestGrant || sess.RequestGrant == nil || sess.RequestGrant.Justification != "Daily 50 USDC allowance" {
		t.Fatalf("unexpected grant session: %+v", sess)
	}

	// Tampered grant results rejected.
	for name, body := range map[string]string{
		"null_grant":        `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7","rawGrantJson":null}`,
		"primitive_grant":   `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7","rawGrantJson":"not-json-obj"}`,
		"smuggled_txhash":   `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7","txHash":"` + testTxHashHex + `","rawGrantJson":[{"context":"0x01"}]}`,
		"wrong_signer":      `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testRecipientValid + `","chainIdHex":"0xaa36a7","rawGrantJson":[{"context":"0x01"}]}`,
		"grant_on_rejected": `{"operationId":"` + op.OperationID + `","status":"rejected","rawGrantJson":[{"context":"0x01"}]}`,
	} {
		rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("RequestGrant bad result %s = %d (%s), want 400", name, rec.Code, rec.Body.String())
		}
	}

	okBody := `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7","rawGrantJson":[{"context":"0xdeadbeef","signerMeta":{"delegationManager":"0xdb9B1e94B5b69Df7e401DDbedE43491141047dB3"}}],"providerName":"MetaMask"}`
	rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, okBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("RequestGrant valid /result = %d (%s)", rec.Code, rec.Body.String())
	}
	if got.Kind != KindRequestGrant || got.RequestGrant == nil || got.RequestGrant.From.Checksum() != testAddrValid ||
		got.RequestGrant.ChainID != core.Sepolia || !strings.Contains(string(got.RequestGrant.RawGrantJSON), `"0xdeadbeef"`) {
		t.Fatalf("unexpected RequestGrant result: %+v", got)
	}
}

func TestEmbeddedBridgeBundleAllowListAndNoViemOrSourcemap(t *testing.T) {
	raw, err := embeddedAssets.ReadFile("embedded/app.js")
	if err != nil {
		t.Fatalf("read embedded/app.js: %v", err)
	}
	js := string(raw)

	// Zero sourcemaps, zero viem, zero banned legacy signing methods.
	for _, banned := range []string{"sourceMappingURL", "viem", "eth_sign", "personal_sign", "eth_signTypedData"} {
		if strings.Contains(js, banned) {
			t.Errorf("embedded/app.js contains prohibited token %q", banned)
		}
	}

	// Verify exact ALLOWED_RPC_METHODS set contains the 9 permitted methods and excludes wallet_addEthereumChain.
	start := strings.Index(js, "var ALLOWED_RPC_METHODS =")
	if start < 0 {
		t.Fatal("missing ALLOWED_RPC_METHODS in embedded/app.js")
	}
	end := strings.Index(js[start:], "]);")
	if end < 0 {
		t.Fatal("unterminated ALLOWED_RPC_METHODS in embedded/app.js")
	}
	allowBlock := js[start : start+end+3]
	wantMethods := []string{
		`"eth_requestAccounts"`,
		`"eth_accounts"`,
		`"eth_chainId"`,
		`"wallet_switchEthereumChain"`,
		`"eth_sendTransaction"`,
		`"wallet_getCapabilities"`,
		`"wallet_sendCalls"`,
		`"wallet_getCallsStatus"`,
		`"wallet_requestExecutionPermissions"`,
	}
	for _, m := range wantMethods {
		if !strings.Contains(allowBlock, m) {
			t.Errorf("ALLOWED_RPC_METHODS missing required method %s", m)
		}
	}
	if strings.Contains(allowBlock, "wallet_addEthereumChain") {
		t.Fatal("ALLOWED_RPC_METHODS must never contain wallet_addEthereumChain")
	}
}

// The local test network's address reaches the bridge page only for a switch
// to chain 31337, and only as http://127.0.0.1 with a port from 1024. The page
// shows it in the 4902 guidance; DA-14 still forbids wallet_addEthereumChain.
func TestSwitchLocalRPCValidated(t *testing.T) {
	var openedURL string
	b := newTestInProcessBridge(t, Config{
		OpenURL: func(_ context.Context, _, url string) error {
			openedURL = url
			return nil
		},
		OnResult: func(context.Context, Result) error { return nil },
	})
	for _, tc := range []struct {
		chain core.ChainID
		url   string
	}{
		{core.Anvil, "http://10.0.0.1:8545"},
		{core.Anvil, "https://127.0.0.1:1"},
		{core.Sepolia, "http://127.0.0.1:8545"},
		{core.Anvil, "http://127.0.0.1:80"},
		{core.Anvil, "http://127.0.0.1:65536"},
		{core.Anvil, "http://127.0.0.1:08545"},
		{core.Anvil, "http://127.0.0.1:8545/"},
		{core.Anvil, "http://127.0.0.1:8545/rpc"},
		{core.Anvil, "http://localhost:8545"},
		{core.Anvil, "http://[::1]:8545"},
		{core.Anvil, "http://user@127.0.0.1:8545"},
		{core.Anvil, " http://127.0.0.1:8545"},
	} {
		if _, err := b.StartSwitch(context.Background(), "com.google.Chrome", tc.chain, tc.url); !errors.Is(err, ErrInvalidLocalRPC) {
			t.Errorf("StartSwitch(%d, %q) err = %v, want ErrInvalidLocalRPC", tc.chain, tc.url, err)
		}
	}
	if openedURL != "" || b.ActiveOperation() != nil {
		t.Fatal("a refused local address opened the bridge")
	}

	session := func(chain core.ChainID, localRPC string) map[string]any {
		t.Helper()
		if _, err := b.StartSwitch(context.Background(), "com.google.Chrome", chain, localRPC); err != nil {
			t.Fatalf("StartSwitch(%d, %q): %v", chain, localRPC, err)
		}
		rec := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+extractTokenFromURL(t, openedURL)+`"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("/session = %d", rec.Code)
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := session(core.Anvil, "http://127.0.0.1:8545"); got["localRpcUrl"] != "http://127.0.0.1:8545" || got["targetChainId"] != float64(31337) {
		t.Fatalf("session = %v, want the local address for chain 31337", got)
	}
	if got := session(core.Anvil, ""); got["localRpcUrl"] != nil {
		t.Fatalf("session without a local address = %v", got)
	}
	if got := session(core.Sepolia, ""); got["localRpcUrl"] != nil {
		t.Fatalf("Sepolia session = %v", got)
	}
}

func TestX402GrantRequestHasNoRecipients(t *testing.T) {
	base := RequestGrantRequest{
		From: testAddrValid, SessionSigner: testSessionValid, ChainID: core.Sepolia, PermissionType: GrantERC20Periodic,
		Asset: "USDC", Token: testTokenUSDC, Decimals: 6, PeriodAmount: core.UnitsFromUint64(5_000_000),
		PeriodSeconds: 86400, StartTime: 1790000000, Expiry: 1792592000, X402: true,
	}
	if _, sess, err := validateRequestGrantRequest(base); err != nil || !sess.X402 || len(sess.Recipients) != 0 {
		t.Fatalf("x402 budget: %+v, %v", sess, err)
	}
	withPayee := base
	withPayee.Recipients = []string{testRecipientValid}
	allowance := base
	allowance.PermissionType, allowance.PeriodAmount, allowance.PeriodSeconds, allowance.AllowanceAmount = GrantERC20Allowance, core.ZeroUnits(), 0, core.UnitsFromUint64(1)
	for name, r := range map[string]RequestGrantRequest{"payee": withPayee, "allowance": allowance} {
		if _, _, err := validateRequestGrantRequest(r); !errors.Is(err, ErrInvalidGrantRequest) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
}

// TestSignTxOnL2 proves a payment signs on each L2 test network through the same typed
// path, with its own chain in the session, while each listed mainnet is refused.
func TestSignTxOnL2(t *testing.T) {
	var openedURL string
	b := newTestInProcessBridge(t, Config{OpenURL: func(_ context.Context, _, url string) error { openedURL = url; return nil }})
	ethAmt := core.UnitsFromUint64(1000)
	for chain, hex := range map[core.ChainID]string{core.BaseSepolia: "0x14a34", core.OPSepolia: "0xaa37dc", core.ArbitrumSepolia: "0x66eee"} {
		op, err := b.StartSignTx(context.Background(), "com.google.Chrome", SignTxRequest{
			From: testAddrValid, To: testRecipientValid, ChainID: chain, ValueWei: ethAmt,
			Summary: CallSummary{Kind: "eth", Asset: "ETH", Recipient: testRecipientValid, Amount: ethAmt.String(), Decimals: 18},
		})
		if err != nil || op.TargetChainID != chain {
			t.Fatalf("StartSignTx on %d: %+v %v", chain, op, err)
		}
		boot := extractTokenFromURL(t, openedURL)
		rec := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot+`"}`)
		var sess sessionResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &sess) != nil || sess.TargetChainHex != hex {
			t.Fatalf("session on %d = %d %+v", chain, rec.Code, sess)
		}
	}
	for _, chain := range []core.ChainID{10, 8453, 42161, 42170} {
		if _, err := b.StartSignTx(context.Background(), "com.google.Chrome", SignTxRequest{
			From: testAddrValid, To: testRecipientValid, ChainID: chain, ValueWei: ethAmt,
			Summary: CallSummary{Kind: "eth", Asset: "ETH", Recipient: testRecipientValid, Amount: ethAmt.String(), Decimals: 18},
		}); !errors.Is(err, core.ErrMainnetRefused) {
			t.Fatalf("StartSignTx on mainnet %d: %v", chain, err)
		}
	}
}
