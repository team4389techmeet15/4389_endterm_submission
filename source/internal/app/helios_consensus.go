package app

import "accesslayer/internal/store/executionstore"

// ConsensusServer is a Sepolia beacon API server that bundled Helios can sync
// from. The user picks one from heliosConsensusServers, and nothing is picked
// for the user (design 3.3, 6.3).
type ConsensusServer struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url"`
}

// heliosConsensusServers is the named list. Which servers belong on it is open
// question 2 of the design. Until the team answers, it holds only the server
// that PR #10 used (refs/pr/10:internal/store/executionstore/config.go:46).
// Each ID matches the stored form ^[a-z0-9-]{1,32}$.
var heliosConsensusServers = []ConsensusServer{
	{ID: "chainsafe-lodestar", Name: "Lodestar Sepolia by ChainSafe", URL: "https://lodestar-sepolia.chainsafe.io"},
}

// customConsensusID picks the user's own server, whose base URL is
// ExecutionConfig.HeliosConsensusURL (audit gap UC1). The beacon endpoint
// still reaches it only over public HTTPS, through Tor when Tor is on, and
// only for the light-client reads that egress.BeaconPathAllowed permits.
const customConsensusID = "custom"

// ValidConsensus reports whether id names a server on the list.
func ValidConsensus(id string) bool {
	_, ok := consensusServer(id)
	return ok
}

// heliosServer is the consensus server cfg picks: one from the list, or the
// user's own when the custom ID is picked and a URL is saved.
func heliosServer(cfg executionstore.ExecutionConfig) (ConsensusServer, bool) {
	if cfg.HeliosConsensus == customConsensusID {
		return ConsensusServer{ID: customConsensusID, Name: "Your consensus server", URL: cfg.HeliosConsensusURL}, cfg.HeliosConsensusURL != ""
	}
	return consensusServer(cfg.HeliosConsensus)
}

// consensusKey names the picked server in a Helios session key, so a new
// custom URL opens new sessions.
func consensusKey(cfg executionstore.ExecutionConfig) string {
	return cfg.HeliosConsensus + " " + cfg.HeliosConsensusURL
}

func consensusServer(id string) (ConsensusServer, bool) {
	for _, s := range heliosConsensusServers {
		if s.ID == id {
			return s, true
		}
	}
	return ConsensusServer{}, false
}
