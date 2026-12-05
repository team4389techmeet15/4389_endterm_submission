package executionstore

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"

	"accesslayer/internal/egress"
	"accesslayer/internal/store"
)

// ExecutionConfig is the execution_config row. SimAnvilURL is the address of the user's
// own simulator. HeliosConsensus names a consensus server from the app's list, or is empty
// while the user has not picked one. HeliosConsensusURL is the base URL of the user's own
// consensus server, a public https address, and is empty unless the app's custom ID is picked.
//
// LocalnetMode says whether the local test network is plain or a mainnet copy. The copy's
// archive endpoint lives in the Keychain under LocalnetForkSecretRef, which never leaves
// Go, and LocalnetForkOrigin is its HTTPS origin for display. The two are set together.
type ExecutionConfig struct {
	SimAnvilURL                string            `json:"simAnvilUrl"`
	AllowRPCSimulationFallback bool              `json:"allowRpcSimulationFallback"`
	SearchURL                  string            `json:"searchUrl"`
	SimMode                    store.ServiceMode `json:"simMode"`
	HeliosMode                 store.ServiceMode `json:"heliosMode"`
	HeliosConsensus            string            `json:"heliosConsensus"`
	HeliosConsensusURL         string            `json:"heliosConsensusUrl"`
	LocalnetPort               int               `json:"localnetPort"`
	LocalnetMode               LocalnetMode      `json:"localnetMode"`
	LocalnetForkSecretRef      string            `json:"-"`
	LocalnetForkOrigin         string            `json:"localnetForkOrigin"`
}

// LocalnetMode values equal the SQL CHECK of migration 13.
type LocalnetMode string

const (
	LocalnetPlain       LocalnetMode = "plain"
	LocalnetMainnetCopy LocalnetMode = "mainnet_copy"
)

var ErrExecutionConfig = errors.New("execution config: invalid setting")

var (
	consensusID   = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	forkSecretRef = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// GetExecutionConfig reads the row that migration 10 creates for every database.
func (s *Store) GetExecutionConfig(ctx context.Context) (ExecutionConfig, error) {
	var cfg ExecutionConfig
	err := s.db.QueryRowContext(ctx, `
		SELECT sim_anvil_url, allow_rpc_simulation_fallback, search_url,
		       sim_mode, helios_mode, helios_consensus, localnet_port,
		       localnet_mode, localnet_fork_secret_ref, localnet_fork_origin, helios_custom_consensus_url
		FROM execution_config WHERE id = 1
	`).Scan(&cfg.SimAnvilURL, &cfg.AllowRPCSimulationFallback, &cfg.SearchURL,
		&cfg.SimMode, &cfg.HeliosMode, &cfg.HeliosConsensus, &cfg.LocalnetPort,
		&cfg.LocalnetMode, &cfg.LocalnetForkSecretRef, &cfg.LocalnetForkOrigin, &cfg.HeliosConsensusURL)
	if err != nil {
		return ExecutionConfig{}, err
	}
	return normalizeExecutionConfig(cfg)
}

// SetExecutionConfig replaces every field of the row. A caller that changes some fields
// reads the row first.
func (s *Store) SetExecutionConfig(ctx context.Context, cfg ExecutionConfig) error {
	cfg, err := normalizeExecutionConfig(cfg)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE execution_config SET
		    sim_anvil_url = ?,
		    allow_rpc_simulation_fallback = ?,
		    search_url = ?,
		    sim_mode = ?,
		    helios_mode = ?,
		    helios_consensus = ?,
		    localnet_port = ?,
		    localnet_mode = ?,
		    localnet_fork_secret_ref = ?,
		    localnet_fork_origin = ?,
		    helios_custom_consensus_url = ?
		WHERE id = 1
	`, cfg.SimAnvilURL, cfg.AllowRPCSimulationFallback, cfg.SearchURL,
		string(cfg.SimMode), string(cfg.HeliosMode), cfg.HeliosConsensus, cfg.LocalnetPort,
		string(cfg.LocalnetMode), cfg.LocalnetForkSecretRef, cfg.LocalnetForkOrigin, cfg.HeliosConsensusURL)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func normalizeExecutionConfig(cfg ExecutionConfig) (ExecutionConfig, error) {
	if raw := strings.TrimSpace(cfg.SimAnvilURL); raw != "" {
		dest, err := egress.ValidateRPCURL(raw)
		if err != nil || dest.Class != egress.ClassLoopbackHTTP ||
			(dest.CanonicalURL != dest.SafeOrigin && dest.CanonicalURL != dest.SafeOrigin+"/") {
			return ExecutionConfig{}, ErrExecutionConfig
		}
		cfg.SimAnvilURL = dest.SafeOrigin
	} else {
		cfg.SimAnvilURL = ""
	}
	if raw := strings.TrimSpace(cfg.SearchURL); raw != "" {
		dest, err := egress.ValidateSearchBaseURL(raw)
		if err != nil || dest.CanonicalURL != dest.SafeOrigin {
			return ExecutionConfig{}, ErrExecutionConfig
		}
		cfg.SearchURL = dest.SafeOrigin
	} else {
		cfg.SearchURL = ""
	}
	if !cfg.SimMode.Valid() || !cfg.HeliosMode.Valid() {
		return ExecutionConfig{}, ErrExecutionConfig
	}
	if cfg.HeliosConsensus != "" && !consensusID.MatchString(cfg.HeliosConsensus) {
		return ExecutionConfig{}, ErrExecutionConfig
	}
	if raw := strings.TrimSpace(cfg.HeliosConsensusURL); raw != "" {
		// The rules of egress.NewBeaconEndpoint: public https, no user, no query or fragment.
		dest, err := egress.ValidateFetchURL(raw)
		if err != nil || strings.ContainsAny(raw, "?#") {
			return ExecutionConfig{}, ErrExecutionConfig
		}
		cfg.HeliosConsensusURL = strings.TrimRight(dest.CanonicalURL, "/")
	} else {
		cfg.HeliosConsensusURL = ""
	}
	if cfg.LocalnetPort != 0 && (cfg.LocalnetPort < 1024 || cfg.LocalnetPort > 65535) {
		return ExecutionConfig{}, ErrExecutionConfig
	}
	if cfg.LocalnetMode != LocalnetPlain && cfg.LocalnetMode != LocalnetMainnetCopy {
		return ExecutionConfig{}, ErrExecutionConfig
	}
	if (cfg.LocalnetForkSecretRef == "") != (cfg.LocalnetForkOrigin == "") ||
		(cfg.LocalnetMode == LocalnetMainnetCopy && cfg.LocalnetForkSecretRef == "") {
		return ExecutionConfig{}, ErrExecutionConfig
	}
	if cfg.LocalnetForkSecretRef != "" &&
		(!forkSecretRef.MatchString(cfg.LocalnetForkSecretRef) || !isHTTPSOrigin(cfg.LocalnetForkOrigin)) {
		return ExecutionConfig{}, ErrExecutionConfig
	}
	return cfg, nil
}

// isHTTPSOrigin reports whether raw is exactly scheme https, a lower-case host and an
// optional port, with no user, path, query or fragment.
func isHTTPSOrigin(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Path == "" &&
		u.RawQuery == "" && u.Fragment == "" && !u.ForceQuery && u.Opaque == "" &&
		u.Host == strings.ToLower(u.Host) && (u.Scheme+"://"+u.Host) == raw
}
