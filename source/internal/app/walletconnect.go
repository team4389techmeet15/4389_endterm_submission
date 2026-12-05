package app

import (
	"context"
	"errors"

	"accesslayer/internal/egress"
)

// DialWalletConnectRelay opens the mobile app's WalletConnect relay socket (Proposal
// DA-120). Like every egress handle in internal/app, it takes its Tor address from torSOCKS
// at the time of use, so with the included Tor on and not ready nothing is sent, and it
// journals the socket. Kept as a package function so *API exports only IPC methods.
func DialWalletConnectRelay(ctx context.Context, a *API, projectID, auth string) (*egress.WSConn, error) {
	if a == nil || a.store == nil || a.journal == nil {
		return nil, errors.New("storage is not available")
	}
	tor, err := a.torSOCKS(ctx, a.serviceSnapshot(ctx))
	if err != nil {
		return nil, err
	}
	return egress.DialWalletConnectRelay(ctx, egress.WalletConnectRelayConfig{
		Journal: a.journal, TorSOCKS: tor, ProjectID: projectID, Auth: auth,
	})
}
