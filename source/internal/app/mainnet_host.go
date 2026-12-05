package app

import (
	"net/url"
	"strings"
)

// Ported from PR #10 (internal/app/mainnet_host.go, commit e8e5905).

// knownMainnetHosts are public endpoints that serve only Ethereum mainnet.
var knownMainnetHosts = map[string]bool{
	"cloudflare-eth.com":          true,
	"eth.llamarpc.com":            true,
	"ethereum-rpc.publicnode.com": true,
	"ethereum.publicnode.com":     true,
	"eth.drpc.org":                true,
	"rpc.flashbots.net":           true,
	"eth.merkle.io":               true,
}

// mainnetHost reports whether an RPC origin plainly names Ethereum mainnet, such as
// mainnet.infura.io or eth-mainnet.g.alchemy.com, so capture can refuse it at once. It
// is a fast first check only: the RPC test still refuses any endpoint whose eth_chainId
// is 1 (read.ErrWrongChain wrapping core.ErrMainnetRefused).
func mainnetHost(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if knownMainnetHosts[host] {
		return true
	}
	if strings.Contains(host, "sepolia") || strings.Contains(host, "holesky") || strings.Contains(host, "hoodi") {
		return false
	}
	for _, part := range strings.FieldsFunc(host, func(r rune) bool { return r == '.' || r == '-' }) {
		if part == "mainnet" {
			return true
		}
	}
	return false
}
