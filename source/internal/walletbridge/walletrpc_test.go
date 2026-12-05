package walletbridge

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestWalletRPCRoute(t *testing.T) {
	token := strings.Repeat("ab", 32)
	var calls int
	var gotToken, gotBody string
	var gotChain uint64
	b := newTestInProcessBridge(t, Config{WalletRPC: func(_ context.Context, chain uint64, tok string, body []byte) ([]byte, error) {
		calls++
		gotChain, gotToken, gotBody = chain, tok, string(body)
		switch {
		case strings.Contains(string(body), "eth_sign"):
			return nil, ErrWalletRPCDenied
		case strings.Contains(string(body), "torDown"):
			return nil, ErrWalletRPCUnavailable
		}
		return []byte(`{"jsonrpc":"2.0","id":1,"result":"0xaa36a7"}`), nil
	}})
	path := WalletRPCPathPrefix + "11155111/" + token
	if got := WalletRPCURL(11155111, token); got != ExpectedOrigin+path {
		t.Fatalf("WalletRPCURL = %q", got)
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`

	for _, origin := range []string{"", "chrome-extension://nkbihfbeogaeaoehlefnkodbefgpgknn", "moz-extension://4f7a0c1e-0000-4000-8000-000000000001", "brave-extension://nkbihfbeogaeaoehlefnkodbefgpgknn"} {
		rec := doHandlerReq(b, http.MethodPost, path, ExpectedHost, origin, "application/json", "", body)
		if rec.Code != http.StatusOK || rec.Body.String() != `{"jsonrpc":"2.0","id":1,"result":"0xaa36a7"}` || gotChain != 11155111 || gotToken != token || gotBody != body {
			t.Fatalf("origin %q: %d %s", origin, rec.Code, rec.Body.String())
		}
	}
	before := calls
	for name, tc := range map[string]struct {
		method, path, host, origin, body string
		want                             int
	}{
		"web page origin":  {http.MethodPost, path, ExpectedHost, "https://evil.example", body, http.StatusForbidden},
		"the bridge page":  {http.MethodPost, path, ExpectedHost, ExpectedOrigin, body, http.StatusForbidden},
		"opaque origin":    {http.MethodPost, path, ExpectedHost, "null", body, http.StatusForbidden},
		"file page":        {http.MethodPost, path, ExpectedHost, "file://", body, http.StatusForbidden},
		"app scheme":       {http.MethodPost, path, ExpectedHost, "app://wallet", body, http.StatusForbidden},
		"rebinding host":   {http.MethodPost, path, "evil.example:42871", "", body, http.StatusForbidden},
		"GET":              {http.MethodGet, path, ExpectedHost, "", "", http.StatusMethodNotAllowed},
		"short token":      {http.MethodPost, WalletRPCPathPrefix + "11155111/abc", ExpectedHost, "", body, http.StatusNotFound},
		"upper-case token": {http.MethodPost, WalletRPCPathPrefix + "11155111/" + strings.ToUpper(token), ExpectedHost, "", body, http.StatusNotFound},
		"no chain":         {http.MethodPost, WalletRPCPathPrefix + token, ExpectedHost, "", body, http.StatusNotFound},
		"empty chain":      {http.MethodPost, WalletRPCPathPrefix + "/" + token, ExpectedHost, "", body, http.StatusNotFound},
		"leading zero":     {http.MethodPost, WalletRPCPathPrefix + "011155111/" + token, ExpectedHost, "", body, http.StatusNotFound},
		"hex chain":        {http.MethodPost, WalletRPCPathPrefix + "0xaa36a7/" + token, ExpectedHost, "", body, http.StatusNotFound},
		"chain overflow":   {http.MethodPost, WalletRPCPathPrefix + "99999999999999999999/" + token, ExpectedHost, "", body, http.StatusNotFound},
		"extra segment":    {http.MethodPost, path + "/x", ExpectedHost, "", body, http.StatusNotFound},
		"oversized body":   {http.MethodPost, path, ExpectedHost, "", strings.Repeat("x", walletRPCMaxBody+1), http.StatusRequestEntityTooLarge},
	} {
		rec := doHandlerReq(b, tc.method, tc.path, tc.host, tc.origin, "application/json", "", tc.body)
		if rec.Code != tc.want {
			t.Errorf("%s: status %d, want %d", name, rec.Code, tc.want)
		}
	}
	if calls != before {
		t.Fatalf("refused requests reached the app %d times", calls-before)
	}
	if rec := doHandlerReq(b, http.MethodPost, path, ExpectedHost, "", "application/json", "", `{"method":"eth_sign"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("app refusal: %d", rec.Code)
	}
	if rec := doHandlerReq(b, http.MethodPost, path, ExpectedHost, "", "application/json", "", `{"method":"torDown"}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable: %d", rec.Code)
	}
	// No callback: no relay.
	off := newTestInProcessBridge(t, Config{})
	if rec := doHandlerReq(off, http.MethodPost, path, ExpectedHost, "", "application/json", "", body); rec.Code != http.StatusNotFound {
		t.Fatalf("without WalletRPC: %d", rec.Code)
	}
}
