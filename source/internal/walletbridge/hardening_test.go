package walletbridge

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// startSession runs StartConnect/StartSwitch plus /session and returns the session token.
func startSession(t *testing.T, b *Bridge, opened *string, start func() (Operation, error)) (Operation, string) {
	t.Helper()
	op, err := start()
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	boot := extractTokenFromURL(t, *opened)
	rec := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("/session = %d %s", rec.Code, rec.Body.String())
	}
	var sess sessionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}
	return op, sess.SessionToken
}

func TestCancelWaitsForInFlightResultDelivery(t *testing.T) {
	var opened string
	entered := make(chan struct{})
	release := make(chan struct{})
	b := newTestInProcessBridge(t, Config{
		OpenURL: func(_ context.Context, _, url string) error { opened = url; return nil },
		OnResult: func(context.Context, Result) error {
			close(entered)
			<-release
			return nil
		},
	})
	op, sess := startSession(t, b, &opened, func() (Operation, error) {
		return b.StartConnect(context.Background(), "com.google.Chrome")
	})

	resultDone := make(chan int, 1)
	go func() {
		body := `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7"}`
		resultDone <- doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess, body).Code
	}()
	<-entered

	cancelDone := make(chan struct{})
	go func() {
		_ = b.Cancel(context.Background())
		close(cancelDone)
	}()
	select {
	case <-cancelDone:
		t.Fatal("Cancel returned while OnResult was still delivering; ForgetWallet could be overwritten")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-cancelDone
	if code := <-resultDone; code != http.StatusOK {
		t.Fatalf("/result = %d", code)
	}
}

func TestCloseEndsInFlightResultContext(t *testing.T) {
	var opened string
	entered := make(chan struct{})
	ctxErr := make(chan error, 1)
	b := newTestInProcessBridge(t, Config{
		OpenURL: func(_ context.Context, _, url string) error { opened = url; return nil },
		OnResult: func(ctx context.Context, _ Result) error {
			close(entered)
			<-ctx.Done()
			ctxErr <- ctx.Err()
			return ctx.Err()
		},
	})
	op, sess := startSession(t, b, &opened, func() (Operation, error) {
		return b.StartConnect(context.Background(), "com.google.Chrome")
	})
	go func() {
		body := `{"operationId":"` + op.OperationID + `","status":"rejected","errorCode":"4001"}`
		doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess, body)
	}()
	<-entered
	if err := b.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-ctxErr:
		if err != context.Canceled {
			t.Fatalf("OnResult ctx err = %v, want context.Canceled", err)
		}
	default:
		t.Fatal("Close returned before the in-flight OnResult finished")
	}
}

func TestResultJSONRejectsCaseVariantAndDuplicateKeys(t *testing.T) {
	for _, body := range []string{
		`{"operationId":"OP","status":"ok","Status":"rejected"}`,
		`{"operationId":"OP","status":"rejected","status":"ok"}`,
		`{"OPERATIONID":"OP","status":"rejected"}`,
	} {
		var opened string
		var delivered int
		b := newTestInProcessBridge(t, Config{
			OpenURL:  func(_ context.Context, _, url string) error { opened = url; return nil },
			OnResult: func(context.Context, Result) error { delivered++; return nil },
		})
		op, sess := startSession(t, b, &opened, func() (Operation, error) {
			return b.StartConnect(context.Background(), "com.google.Chrome")
		})
		rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess, replaceOP(body, op.OperationID))
		if rec.Code != http.StatusBadRequest || delivered != 0 {
			t.Fatalf("body %s: status=%d delivered=%d, want 400 and no delivery", body, rec.Code, delivered)
		}
	}
	var opened string
	b := newTestInProcessBridge(t, Config{OpenURL: func(_ context.Context, _, url string) error { opened = url; return nil }})
	if _, err := b.StartConnect(context.Background(), "com.google.Chrome"); err != nil {
		t.Fatal(err)
	}
	boot := extractTokenFromURL(t, opened)
	rec := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"Token":"`+boot+`"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("case-variant /session key = %d, want 400", rec.Code)
	}
}

func replaceOP(body, opID string) string {
	out := []byte{}
	for i := 0; i < len(body); i++ {
		if i+4 <= len(body) && body[i:i+4] == `"OP"` {
			out = append(out, []byte(`"`+opID+`"`)...)
			i += 3
			continue
		}
		out = append(out, body[i])
	}
	return string(out)
}

func TestUnrecognizedChainOnlyAnswersSwitch(t *testing.T) {
	var opened string
	b := newTestInProcessBridge(t, Config{OpenURL: func(_ context.Context, _, url string) error { opened = url; return nil }})
	op, sess := startSession(t, b, &opened, func() (Operation, error) {
		return b.StartConnect(context.Background(), "com.google.Chrome")
	})
	body := `{"operationId":"` + op.OperationID + `","status":"unrecognized_chain","errorCode":"4902"}`
	if rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess, body); rec.Code != http.StatusBadRequest {
		t.Fatalf("unrecognized_chain on connect = %d, want 400", rec.Code)
	}
}

func TestSessionFailuresAreIndistinguishable(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	var opened string
	b := newTestInProcessBridge(t, Config{
		Clock:   func() time.Time { return now },
		OpenURL: func(_ context.Context, _, url string) error { opened = url; return nil },
	})
	wrong := `{"token":"` + string(make64('a')) + `"}`
	post := func(body string) (int, string) {
		rec := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", body)
		return rec.Code, rec.Body.String()
	}
	wantCode, wantBody := post(wrong) // no active operation
	if wantCode != http.StatusUnauthorized {
		t.Fatalf("no operation = %d", wantCode)
	}
	if _, err := b.StartConnect(context.Background(), "com.google.Chrome"); err != nil {
		t.Fatal(err)
	}
	boot := extractTokenFromURL(t, opened)
	if code, body := post(wrong); code != wantCode || body != wantBody {
		t.Fatalf("wrong token: %d %s", code, body)
	}
	if code, _ := post(`{"token":"` + boot + `"}`); code != http.StatusOK {
		t.Fatalf("valid token = %d", code)
	}
	if code, body := post(`{"token":"` + boot + `"}`); code != wantCode || body != wantBody {
		t.Fatalf("used token: %d %s", code, body)
	}
	if _, err := b.StartConnect(context.Background(), "com.google.Chrome"); err != nil {
		t.Fatal(err)
	}
	boot = extractTokenFromURL(t, opened)
	now = now.Add(DefaultOperationTTL + time.Second)
	if code, body := post(`{"token":"` + boot + `"}`); code != wantCode || body != wantBody {
		t.Fatalf("expired token: %d %s", code, body)
	}
}

func make64(c byte) []byte {
	out := make([]byte, 64)
	for i := range out {
		out[i] = c
	}
	return out
}

func TestStartWaitsForInFlightResultBeforeNewOperation(t *testing.T) {
	var opened string
	entered := make(chan struct{})
	release := make(chan struct{})
	b := newTestInProcessBridge(t, Config{
		OpenURL: func(_ context.Context, _, url string) error { opened = url; return nil },
		OnResult: func(context.Context, Result) error {
			close(entered)
			<-release
			return nil
		},
	})
	op, sess := startSession(t, b, &opened, func() (Operation, error) {
		return b.StartConnect(context.Background(), "com.google.Chrome")
	})
	go func() {
		body := `{"operationId":"` + op.OperationID + `","status":"rejected","errorCode":"4001"}`
		doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess, body)
	}()
	<-entered
	started := make(chan struct{})
	go func() {
		_, _ = b.StartConnect(context.Background(), "com.google.Chrome")
		close(started)
	}()
	select {
	case <-started:
		t.Fatal("a new operation started while the previous result was still being delivered")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-started
}

func TestCloseOverRealListenerWithInFlightResult(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var opened string
	entered := make(chan struct{})
	b := serveOn(Config{
		OpenURL: func(_ context.Context, _, url string) error { opened = url; return nil },
		OnResult: func(ctx context.Context, _ Result) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		},
	}, ln)
	addr := ln.Addr().String()
	client := &http.Client{Timeout: 5 * time.Second}
	post := func(path, session, body string) (*http.Response, error) {
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+path, strings.NewReader(body))
		req.Host = ExpectedHost
		req.Header.Set("Origin", ExpectedOrigin)
		req.Header.Set("Content-Type", "application/json")
		if session != "" {
			req.Header.Set("X-Bridge-Session", session)
		}
		return client.Do(req)
	}
	op, err := b.StartConnect(context.Background(), "com.google.Chrome")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := post("/session", "", `{"token":"`+extractTokenFromURL(t, opened)+`"}`)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("/session over TCP: %v %v", resp, err)
	}
	var sess sessionResponse
	_ = json.NewDecoder(resp.Body).Decode(&sess)
	_ = resp.Body.Close()

	resultStatus := make(chan int, 1)
	go func() {
		r, err := post("/result", sess.SessionToken, `{"operationId":"`+op.OperationID+`","status":"rejected","errorCode":"4001"}`)
		if err != nil {
			resultStatus <- -1
			return
		}
		_ = r.Body.Close()
		resultStatus <- r.StatusCode
	}()
	<-entered
	closeStart := time.Now()
	if err := b.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if d := time.Since(closeStart); d > 2*time.Second {
		t.Fatalf("Close took %v with a result in flight", d)
	}
	if code := <-resultStatus; code != http.StatusInternalServerError {
		t.Fatalf("in-flight /result = %d, want 500 after Close cancelled delivery", code)
	}
	if _, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
		t.Fatal("listener still accepting after Close")
	}
}

func TestResultAuthFailuresAreIndistinguishable(t *testing.T) {
	var opened string
	b := newTestInProcessBridge(t, Config{OpenURL: func(_ context.Context, _, url string) error { opened = url; return nil }})
	random := string(make64('b'))
	post := func() string {
		return doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", random, `{}`).Body.String()
	}
	none := post()
	if _, err := b.StartConnect(context.Background(), "com.google.Chrome"); err != nil {
		t.Fatal(err)
	}
	notReady := post()
	boot := extractTokenFromURL(t, opened)
	doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot+`"}`)
	wrong := post()
	if none != notReady || notReady != wrong {
		t.Fatalf("result auth failures differ: %q %q %q", none, notReady, wrong)
	}
}
