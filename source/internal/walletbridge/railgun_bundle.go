//go:build !mobile

package walletbridge

import _ "embed"

// railgunJS is the Railgun engine bundle the bridge page loads (DA-52).
//
//go:embed embedded/railgun.js
var railgunJS []byte
