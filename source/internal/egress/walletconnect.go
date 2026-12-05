package egress

import (
	"context"
	"net/url"
	"regexp"
)

// WalletConnect relay (Proposal DA-120). The mobile app reaches the user's wallet app through
// the WalletConnect relay. The socket goes to one fixed host, through Tor when it is on, and
// is journaled as one attempt for as long as it is open. Everything the app sends on it is
// end-to-end encrypted to the wallet (internal/walletconnect); the relay sees topics, sizes
// and timing, and the IP address unless Tor is on.

// WalletConnectRelayOrigin is the only host DialWalletConnectRelay reaches.
const WalletConnectRelayOrigin = "https://relay.walletconnect.org"

// walletConnectRelayLabel is the journal's destination label. It never carries the query,
// which holds the project ID and the client's signed token.
const walletConnectRelayLabel = "relay.walletconnect.org"

var walletConnectProjectID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// WalletConnectRelayConfig configures DialWalletConnectRelay.
type WalletConnectRelayConfig struct {
	Journal  Journal
	TorSOCKS string
	// ProjectID is the app's WalletConnect Cloud project ID: 32 lowercase hex digits.
	ProjectID string
	// Auth is the client's signed relay token (a JWT).
	Auth string
}

// ValidWalletConnectProjectID reports whether id has the form of a project ID.
func ValidWalletConnectProjectID(id string) bool { return walletConnectProjectID.MatchString(id) }

// DialWalletConnectRelay opens the relay WebSocket. The socket closes when ctx ends.
func DialWalletConnectRelay(ctx context.Context, cfg WalletConnectRelayConfig) (*WSConn, error) {
	if !ValidWalletConnectProjectID(cfg.ProjectID) || cfg.Auth == "" || len(cfg.Auth) > 1024 {
		return nil, ErrInvalidURL
	}
	q := url.Values{}
	q.Set("auth", cfg.Auth)
	q.Set("projectId", cfg.ProjectID)
	opts := defaultTransportOptions()
	opts.purpose = PurposeWalletConnect
	opts.walletConnectRelay = true
	ep, err := newRPCEndpointWithOpts(RPCEndpointConfig{
		RawURL:           WalletConnectRelayOrigin + "/?" + q.Encode(),
		DestinationLabel: walletConnectRelayLabel,
		Journal:          cfg.Journal,
		TorSOCKS:         cfg.TorSOCKS,
	}, opts)
	if err != nil {
		return nil, err
	}
	return ep.DialWebSocket(ctx)
}
