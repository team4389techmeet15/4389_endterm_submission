package app

import (
	"context"
	"sync"

	"accesslayer/internal/egress"
	"accesslayer/internal/store"
)

// Every egress handle in internal/app takes its Tor address from torSOCKS at
// the time of use (design 3.3, 5.3, 6.1). With bundled Tor on and not ready,
// a public request fails before any egress handle exists, so nothing leaves
// the Mac. Loopback destinations never route through Tor (DA-12) and never
// wait for it. TestEgressSitesUseTorRoute keeps every other file from reading
// the saved address.

var errTorNotReady = NewError("tor_down", "Tor on this Mac is not ready yet, so nothing was sent. Wait a moment and try again.")

// torSOCKS is the Tor SOCKS5 address for a request to a public destination:
// the bundled Tor's address from snap once it is ready, the user's own Tor
// address, or "" when Tor is off.
func (a *API) torSOCKS(ctx context.Context, snap HostSnapshot) (string, error) {
	settings, err := a.store.GetSettings(ctx)
	if err != nil {
		return "", err
	}
	switch settings.TorMode {
	case store.ModeIncluded:
		st := snap.Services[ServiceTor]
		if st.State == "ready" && st.Addr != "" && egress.ValidateTorSOCKSAddr(st.Addr) == nil {
			return st.Addr, nil
		}
		return "", errTorNotReady
	case store.ModeOwn:
		return ownTorAddr(settings), nil
	default:
		return "", nil
	}
}

// torFor is the Tor address for a destination of class c. snap gives the
// operation's host snapshot, and torFor calls it only for a public
// destination, so a loopback request never reads the helper host.
func (a *API) torFor(ctx context.Context, snap func() HostSnapshot, c egress.DestinationClass) (string, error) {
	if c == egress.ClassLoopbackHTTP {
		return "", nil
	}
	return a.torSOCKS(ctx, snap())
}

// torForRPC is the Tor address for the RPC URL rawURL.
func (a *API) torForRPC(ctx context.Context, snap func() HostSnapshot, rawURL string) (string, error) {
	dest, err := egress.ValidateRPCURL(rawURL)
	if err != nil {
		return "", mapEgressAPIError(err)
	}
	return a.torFor(ctx, snap, dest.Class)
}

// snapshotAtUse gives an operation's one host snapshot. The first call reads
// it, and later calls return the same reply (design 5.3).
func (a *API) snapshotAtUse(ctx context.Context) func() HostSnapshot {
	return sync.OnceValue(func() HostSnapshot { return a.serviceSnapshot(ctx) })
}

// ownTorAddr is the user's own Tor address, shown in Settings.
func ownTorAddr(s store.Settings) string { return s.TorSOCKSAddr }
