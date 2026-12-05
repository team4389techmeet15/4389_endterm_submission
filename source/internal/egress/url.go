package egress

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// DestinationClass classifies the transport security policy of an endpoint (DA-12).
type DestinationClass string

const (
	// ClassLoopbackHTTP allows plain HTTP strictly to literal 127.0.0.1 or [::1].
	ClassLoopbackHTTP DestinationClass = "loopback_http"
	// ClassPublicHTTPS requires HTTPS (TLS >= 1.2) to public unicast destinations only.
	ClassPublicHTTPS DestinationClass = "public_https"
)

var (
	// ErrInvalidURL indicates a malformed or disallowed destination URL.
	ErrInvalidURL = errors.New("egress: invalid destination URL")
)

var (
	ipv4Loopback = netip.MustParseAddr("127.0.0.1")
	ipv6Loopback = netip.MustParseAddr("::1")
)

// ParsedDestination holds validated destination metadata without exposing raw credentials.
type ParsedDestination struct {
	Class        DestinationClass
	SafeOrigin   string
	CanonicalURL string
	parsed       *url.URL
}

// ValidateModelBaseURL validates a model provider base URL according to DA-12:
// refuses userinfo, queries, fragments, control chars, non-literal loopback HTTP, and non-public HTTPS literals.
func ValidateModelBaseURL(raw string) (ParsedDestination, error) {
	return parseDestinationURL(raw, false)
}

// ValidateRPCURL validates an Ethereum RPC endpoint URL according to DA-12:
// allows path/query tokens (kept strictly in Keychain), refuses userinfo, fragments, and control chars.
func ValidateRPCURL(raw string) (ParsedDestination, error) {
	return parseDestinationURL(raw, true)
}

func parseDestinationURL(raw string, allowQuery bool) (ParsedDestination, error) {
	if raw == "" || len(raw) > 2048 || strings.Contains(raw, "#") {
		return ParsedDestination{}, ErrInvalidURL
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return ParsedDestination{}, ErrInvalidURL
		}
	}

	u, err := url.Parse(raw)
	if err != nil {
		return ParsedDestination{}, ErrInvalidURL
	}
	if u.User != nil || u.Fragment != "" {
		return ParsedDestination{}, ErrInvalidURL
	}
	if !allowQuery && (u.RawQuery != "" || u.ForceQuery) {
		return ParsedDestination{}, ErrInvalidURL
	}

	scheme := strings.ToLower(u.Scheme)
	hostname := u.Hostname()
	if hostname == "" {
		return ParsedDestination{}, ErrInvalidURL
	}

	portStr := u.Port()
	if portStr != "" {
		p, pErr := strconv.ParseUint(portStr, 10, 16)
		if pErr != nil || p == 0 {
			return ParsedDestination{}, ErrInvalidURL
		}
		portStr = strconv.FormatUint(p, 10)
	}

	var class DestinationClass
	switch scheme {
	case "http":
		ip, err := netip.ParseAddr(hostname)
		if err != nil || (ip != ipv4Loopback && ip != ipv6Loopback) {
			return ParsedDestination{}, fmt.Errorf("%w: plain HTTP requires literal 127.0.0.1 or [::1]", ErrInvalidURL)
		}
		class = ClassLoopbackHTTP
	case "https":
		if ip, err := netip.ParseAddr(hostname); err == nil {
			if !PublicIP(ip) {
				return ParsedDestination{}, ErrNonPublic
			}
		} else if numericLastLabel(hostname) {
			return ParsedDestination{}, fmt.Errorf("%w: non-canonical IP literal", ErrNonPublic)
		}
		class = ClassPublicHTTPS
	default:
		return ParsedDestination{}, fmt.Errorf("%w: unsupported scheme", ErrInvalidURL)
	}

	// Normalize canonical host/origin.
	normHost := strings.ToLower(hostname)
	if ip, err := netip.ParseAddr(hostname); err == nil {
		normHost = ip.Unmap().String()
	}
	hostPort := normHost
	if strings.Contains(normHost, ":") {
		hostPort = "[" + normHost + "]"
	}
	if portStr != "" {
		if !((scheme == "http" && portStr == "80") || (scheme == "https" && portStr == "443")) {
			hostPort = net.JoinHostPort(normHost, portStr)
		}
	}

	safeOrigin := scheme + "://" + hostPort

	cleanURL := *u
	cleanURL.Scheme = scheme
	cleanURL.Host = hostPort
	if !allowQuery {
		cleanURL.Path = strings.TrimRight(cleanURL.Path, "/")
	}

	return ParsedDestination{
		Class:        class,
		SafeOrigin:   safeOrigin,
		CanonicalURL: cleanURL.String(),
		parsed:       &cleanURL,
	}, nil
}

// joinModelRoute appends an allow-listed relative route to a validated model base URL.
func joinModelRoute(base *url.URL, relPath string) (*url.URL, error) {
	if base == nil || relPath == "" || !strings.HasPrefix(relPath, "/") {
		return nil, ErrUndeclaredRoute
	}
	if strings.Contains(relPath, "..") || strings.ContainsAny(relPath, "?#\\") {
		return nil, ErrUndeclaredRoute
	}
	for i := 0; i < len(relPath); i++ {
		if relPath[i] < 0x20 || relPath[i] == 0x7f {
			return nil, ErrUndeclaredRoute
		}
	}

	joined := *base
	basePath := strings.TrimRight(base.Path, "/")
	joined.Path = basePath + relPath
	joined.RawPath = ""
	joined.RawQuery = ""
	joined.Fragment = ""
	return &joined, nil
}
