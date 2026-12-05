package egress

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"accesslayer/internal/core"
)

var (
	// ErrTorDown indicates Tor's local SOCKS5 port could not be reached or failed handshake.
	// When Tor is configured on a PublicHTTPS capability, calls fail closed with zero direct fallback.
	ErrTorDown = errors.New("egress: tor is not reachable")
	// ErrInvalidTorSOCKS indicates a Tor SOCKS5 address is not empty or a strict literal loopback host:port.
	ErrInvalidTorSOCKS = errors.New("egress: tor SOCKS5 address must be literal 127.0.0.1:<port> or [::1]:<port>")
	// ErrInvalidPurpose indicates an egress purpose outside the Go allow-list.
	ErrInvalidPurpose = errors.New("egress: invalid egress purpose")
)

const loopbackProbeTimeout = 2 * time.Second

// ValidateLoopbackAddr checks that addr is strictly a canonical literal loopback
// host:port (127.0.0.1:<port> or [::1]:<port>) with port 1..65535.
func ValidateLoopbackAddr(addr string) error {
	if addr == "" || len(addr) > 64 || hasControlOrSpace(addr) {
		return ErrInvalidURL
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil || portStr == "" || portStr[0] == '0' {
		return ErrInvalidURL
	}
	for i := 0; i < len(portStr); i++ {
		if portStr[i] < '0' || portStr[i] > '9' {
			return ErrInvalidURL
		}
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || port == 0 {
		return ErrInvalidURL
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.Zone() != "" || (ip != ipv4Loopback && ip != ipv6Loopback) {
		return ErrInvalidURL
	}
	if net.JoinHostPort(ip.String(), portStr) != addr {
		return ErrInvalidURL
	}
	return nil
}

// ValidateTorSOCKSAddr allows an empty string (Tor disabled) or a strict literal
// loopback host:port (127.0.0.1:<port> or [::1]:<port>).
func ValidateTorSOCKSAddr(addr string) error {
	if addr == "" {
		return nil
	}
	if err := ValidateLoopbackAddr(addr); err != nil {
		return ErrInvalidTorSOCKS
	}
	return nil
}

// ProbeLoopbackTCP tests TCP reachability of a local companion service (such as user-run
// Anvil, Tor, or Helios) strictly on literal loopback 127.0.0.1:<port> or [::1]:<port>.
// Non-loopback addresses and hostnames are refused before dialing.
func ProbeLoopbackTCP(ctx context.Context, addr string) error {
	if err := ValidateLoopbackAddr(addr); err != nil {
		return ErrInvalidURL
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return sanitizeTransportError(err)
	}
	dialer := &net.Dialer{Timeout: loopbackProbeTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return sanitizeTransportError(err)
	}
	_ = conn.Close()
	return nil
}

// ProbeTorSOCKS checks that a SOCKS5 server on literal loopback addr accepts the
// username/password method that every Tor request here uses (IsolateSOCKSAuth). It sends
// only the method greeting, then closes: no credential and no destination leave this Mac.
func ProbeTorSOCKS(ctx context.Context, addr string) error {
	if err := ValidateLoopbackAddr(addr); err != nil {
		return ErrInvalidTorSOCKS
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dialer := &net.Dialer{Timeout: loopbackProbeTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return ErrTorDown
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(loopbackProbeTimeout)); err != nil {
		return ErrTorDown
	}
	var reply [2]byte
	if err := writeAll(conn, []byte{socks5Version, 0x01, socks5AuthUserPass}); err != nil {
		return ErrTorDown
	}
	if _, err := io.ReadFull(conn, reply[:]); err != nil || reply != [2]byte{socks5Version, socks5AuthUserPass} {
		return ErrTorDown
	}
	return nil
}

// checkTorTarget enforces local target safety before opening any SOCKS5 tunnel.
// Because Tor exits resolve hostnames remotely, private/loopback/reserved IP literals,
// non-canonical numeric literals, local-only DNS suffixes, single-label names, and
// .onion addresses are all refused locally before contacting Tor.
func checkTorTarget(addr string) error {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return ErrInvalidURL
	}
	if _, err := parsePort(portStr); err != nil {
		return ErrInvalidURL
	}
	if host == "" || len(host) > 255 || hasControlOrSpace(host) {
		return ErrInvalidURL
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !PublicIP(ip) {
			return ErrNonPublic
		}
		return nil
	}
	if numericLastLabel(host) {
		return ErrNonPublic
	}

	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "" || strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".") || strings.Contains(h, "..") {
		return ErrNonPublic
	}
	if strings.EqualFold(h, "onion") || strings.HasSuffix(h, ".onion") {
		return ErrNonPublic
	}
	if h == "localhost" ||
		strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") ||
		strings.HasSuffix(h, ".internal") ||
		strings.HasSuffix(h, ".lan") ||
		strings.HasSuffix(h, ".home.arpa") ||
		!strings.Contains(h, ".") {
		return ErrNonPublic
	}
	return nil
}

// walletRelayRunName is the Tor isolation username of every wallet relay read in this
// run of the app (DA-79). It is made once, so the relay's reads share one circuit, which
// no other purpose uses, and a new run takes a new circuit.
var walletRelayRunName = sync.OnceValues(func() (string, error) {
	tok, err := newRandomHex16()
	if err != nil {
		return "", err
	}
	return string(PurposeWalletRelay) + "-" + tok, nil
})

// torIsolationUsername builds the RFC 1929 SOCKS5 username used with Tor's
// IsolateSOCKSAuth option. Broadcasts, the wallet relay's included, always receive a fresh
// random username so every transaction broadcast uses a brand-new Tor circuit. Wallet
// relay reads use walletRelayRunName. Other purposes isolate by
// "<purpose>-<correlationID>", falling back to a fresh random hex token when empty.
func torIsolationUsername(purpose Purpose, ctx context.Context) (string, error) {
	if !purpose.Valid() {
		return "", ErrInvalidPurpose
	}
	if purpose == PurposeBroadcast || purpose == PurposeWalletRelayBroadcast {
		tok, err := newRandomHex16()
		if err != nil {
			return "", err
		}
		return string(purpose) + "-" + tok, nil
	}
	if purpose == PurposeWalletRelay {
		return walletRelayRunName()
	}
	corrID := core.RefOf(ctx)
	if corrID == "" || corrID.Validate() != nil {
		tok, err := newRandomHex16()
		if err != nil {
			return "", err
		}
		return string(purpose) + "-" + tok, nil
	}
	return string(purpose) + "-" + string(corrID), nil
}

func newRandomHex16() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}
