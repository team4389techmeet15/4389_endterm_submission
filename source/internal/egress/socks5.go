package egress

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"time"
)

const (
	socks5Version         byte = 0x05
	socks5AuthUserPass    byte = 0x02
	socks5UserPassVersion byte = 0x01
	socks5CmdConnect      byte = 0x01
	socks5AtypIPv4        byte = 0x01
	socks5AtypDomain      byte = 0x03
	socks5AtypIPv6        byte = 0x04
	socks5RepSucceeded    byte = 0x00
	socks5RepTTLExpired   byte = 0x06

	torGreetingTimeout = 5 * time.Second
	torConnectTimeout  = 30 * time.Second
)

// dialSOCKS5 connects to targetAddr through a local RFC 1928 + RFC 1929 SOCKS5 proxy
// (such as Tor with IsolateSOCKSAuth). Hostnames are sent verbatim with ATYP=0x03 so
// DNS resolution happens strictly at the Tor exit, never locally.
func dialSOCKS5(ctx context.Context, dialer *net.Dialer, socksAddr, username, password, targetAddr string) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, sanitizeTransportError(err)
	}
	if err := ValidateLoopbackAddr(socksAddr); err != nil {
		return nil, ErrInvalidTorSOCKS
	}
	if !validSOCKS5Credential(username) || !validSOCKS5Credential(password) {
		return nil, ErrTorDown
	}

	host, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return nil, ErrInvalidURL
	}
	port, err := parsePort(portStr)
	if err != nil {
		return nil, ErrInvalidURL
	}
	if len(host) == 0 || len(host) > 255 || hasControlOrSpace(host) {
		return nil, ErrInvalidURL
	}

	if dialer == nil {
		dialer = &net.Dialer{Timeout: 8 * time.Second}
	}
	conn, err := dialer.DialContext(ctx, "tcp", socksAddr)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ErrCanceled
		}
		return nil, ErrTorDown
	}

	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Unix(1, 0))
	})

	fail := func(outErr error) (net.Conn, error) {
		stopCancel()
		_ = conn.Close()
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ErrCanceled
		}
		return nil, outErr
	}

	setPhaseDeadline := func(phaseTimeout time.Duration) error {
		dl := time.Now().Add(phaseTimeout)
		if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
			dl = ctxDL
		}
		return conn.SetDeadline(dl)
	}

	// Phase 1: RFC 1928 method negotiation (strictly require 0x02 Username/Password for IsolateSOCKSAuth).
	if err := setPhaseDeadline(torGreetingTimeout); err != nil {
		return fail(ErrTorDown)
	}
	if err := writeAll(conn, []byte{socks5Version, 0x01, socks5AuthUserPass}); err != nil {
		return fail(ErrTorDown)
	}
	var methodReply [2]byte
	if _, err := io.ReadFull(conn, methodReply[:]); err != nil {
		return fail(ErrTorDown)
	}
	if methodReply[0] != socks5Version || methodReply[1] != socks5AuthUserPass {
		return fail(ErrTorDown)
	}

	// Phase 2: RFC 1929 Username/Password subnegotiation.
	authBuf := make([]byte, 0, 3+len(username)+len(password))
	authBuf = append(authBuf, socks5UserPassVersion, byte(len(username)))
	authBuf = append(authBuf, username...)
	authBuf = append(authBuf, byte(len(password)))
	authBuf = append(authBuf, password...)
	if err := writeAll(conn, authBuf); err != nil {
		return fail(ErrTorDown)
	}
	var authReply [2]byte
	if _, err := io.ReadFull(conn, authReply[:]); err != nil {
		return fail(ErrTorDown)
	}
	if authReply[0] != socks5UserPassVersion || authReply[1] != 0x00 {
		return fail(ErrTorDown)
	}

	// Phase 3: RFC 1928 CONNECT request (remote DNS via ATYP=0x03 for all hostnames).
	if err := setPhaseDeadline(torConnectTimeout); err != nil {
		return fail(ErrTorDown)
	}
	reqBuf := make([]byte, 0, 7+len(host))
	reqBuf = append(reqBuf, socks5Version, socks5CmdConnect, 0x00)
	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		ip = ip.Unmap()
		if ip.Is4() {
			a4 := ip.As4()
			reqBuf = append(reqBuf, socks5AtypIPv4)
			reqBuf = append(reqBuf, a4[:]...)
		} else {
			a16 := ip.As16()
			reqBuf = append(reqBuf, socks5AtypIPv6)
			reqBuf = append(reqBuf, a16[:]...)
		}
	} else {
		reqBuf = append(reqBuf, socks5AtypDomain, byte(len(host)))
		reqBuf = append(reqBuf, host...)
	}
	reqBuf = binary.BigEndian.AppendUint16(reqBuf, port)
	if err := writeAll(conn, reqBuf); err != nil {
		return fail(ErrTorDown)
	}

	var repHdr [4]byte
	if _, err := io.ReadFull(conn, repHdr[:]); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fail(ErrTimeout)
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return fail(ErrTimeout)
		}
		return fail(ErrTorDown)
	}
	if repHdr[0] != socks5Version || repHdr[2] != 0x00 {
		return fail(ErrTorDown)
	}

	// Consume BND.ADDR and BND.PORT according to ATYP.
	switch repHdr[3] {
	case socks5AtypIPv4:
		var discard [4 + 2]byte
		if _, err := io.ReadFull(conn, discard[:]); err != nil {
			return fail(ErrTorDown)
		}
	case socks5AtypIPv6:
		var discard [16 + 2]byte
		if _, err := io.ReadFull(conn, discard[:]); err != nil {
			return fail(ErrTorDown)
		}
	case socks5AtypDomain:
		var lenBuf [1]byte
		if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
			return fail(ErrTorDown)
		}
		discard := make([]byte, int(lenBuf[0])+2)
		if _, err := io.ReadFull(conn, discard); err != nil {
			return fail(ErrTorDown)
		}
	default:
		return fail(ErrTorDown)
	}

	if repHdr[1] != socks5RepSucceeded {
		if repHdr[1] == socks5RepTTLExpired {
			return fail(ErrTimeout)
		}
		return fail(ErrDialFailed)
	}

	// Clear handshake deadline and cancel hook before handing conn to http.Transport.
	if !stopCancel() {
		_ = conn.Close()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, ErrTimeout
		}
		return nil, ErrCanceled
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, ErrTorDown
	}
	return conn, nil
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func validSOCKS5Credential(s string) bool {
	if len(s) == 0 || len(s) > 255 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return false
		}
	}
	return true
}

func hasControlOrSpace(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
