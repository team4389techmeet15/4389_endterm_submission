//go:build mobile

package walletbridge

// The mobile build has no Railgun (DA-120: the phone answers it unsupported_on_mobile), so it
// leaves out the 10 MB engine bundle.
var railgunJS []byte
