package walletbridge

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Wallet RPC relay (DA-79). A browser wallet broadcasts the transactions it signs through
// its own RPC, which bypasses the app's Tor. The user sets the wallet's network RPC URL to
// http://127.0.0.1:42871/rpc/<chainId>/<token>; the app forwards each request to its
// active RPC profile of that chain over its Tor route, so wallet reads and broadcasts
// leave through Tor too.

const (
	// WalletRPCPathPrefix is the path of the wallet RPC relay, followed by
	// <chainId>/<token>.
	WalletRPCPathPrefix = "/rpc/"
	walletRPCMaxBody    = 1 << 20
	walletRPCTimeout    = 55 * time.Second
)

var (
	// ErrWalletRPCDenied refuses a request: a wrong token, or a method or shape the relay
	// does not forward. Nothing is sent upstream.
	ErrWalletRPCDenied = errors.New("walletbridge: wallet rpc request refused")
	// ErrWalletRPCUnavailable means nothing could be sent safely now, such as Tor not ready
	// or no RPC profile. The relay never falls back to a direct connection.
	ErrWalletRPCUnavailable = errors.New("walletbridge: wallet rpc unavailable")
)

func (b *Bridge) handleWalletRPC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	// A web page in any browser can POST to loopback. Only a wallet extension (an
	// extension origin, or none from a background worker) may use the relay.
	if !walletRelayOrigin(r.Header.Get("Origin")) {
		writeJSONError(w, http.StatusForbidden, "forbidden_origin")
		return
	}
	chainID, token, ok := parseWalletRPCPath(r.URL.Path)
	fn := b.cfg.WalletRPC
	if fn == nil || !ok {
		writeJSONError(w, http.StatusNotFound, "not_found")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, walletRPCMaxBody+1))
	if err != nil || len(body) > walletRPCMaxBody {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "too_large")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), walletRPCTimeout)
	defer cancel()
	out, err := fn(ctx, chainID, token, body)
	switch {
	case errors.Is(err, ErrWalletRPCDenied):
		writeJSONError(w, http.StatusForbidden, "wallet_rpc_refused")
	case errors.Is(err, ErrWalletRPCUnavailable):
		writeJSONError(w, http.StatusServiceUnavailable, "wallet_rpc_unavailable")
	case err != nil:
		writeJSONError(w, http.StatusBadGateway, "wallet_rpc_upstream")
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
	}
}

// WalletRPCURL is the relay address the user pastes into the wallet for chainID.
func WalletRPCURL(chainID uint64, token string) string {
	return ExpectedOrigin + WalletRPCPathPrefix + strconv.FormatUint(chainID, 10) + "/" + token
}

// parseWalletRPCPath reads /rpc/<chainId>/<token>: a decimal chain id from 1 with no
// leading zero, and a 64-character lowercase hex token.
func parseWalletRPCPath(path string) (uint64, string, bool) {
	chain, token, ok := strings.Cut(strings.TrimPrefix(path, WalletRPCPathPrefix), "/")
	if !ok || chain == "" || len(chain) > 20 || chain[0] == '0' || len(token) != 64 || !isLowerHex(token) {
		return 0, "", false
	}
	for _, c := range chain {
		if c < '0' || c > '9' {
			return 0, "", false
		}
	}
	id, err := strconv.ParseUint(chain, 10, 64)
	return id, token, err == nil
}

// walletRelayOrigin allows no Origin (an extension's background worker) or a browser
// extension's own scheme. Every other scheme, including app:// and file:// pages, is refused.
func walletRelayOrigin(origin string) bool {
	o := strings.ToLower(origin)
	for _, scheme := range []string{"chrome-extension://", "moz-extension://", "safari-web-extension://", "brave-extension://"} {
		if strings.HasPrefix(o, scheme) && len(o) > len(scheme) {
			return true
		}
	}
	return o == ""
}
