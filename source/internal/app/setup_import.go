package app

// Setup file import (Proposal DA-78 in docs/decisions.md).
//
// scripts/setup-linux.sh starts the user's own services on this computer and writes a setup
// file that names their loopback addresses. At start, cmd/desktop reads that file and passes
// it to ApplySetup. ApplySetup shows one native dialog that lists every change, and only after
// the user confirms does it save them through the same checks that the Settings page uses.
// The WebView cannot call ApplySetup: it is not a method of *API, so the router cannot hold it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/store"
)

// SetupFileVersion is the only version that ParseSetupFile accepts.
const SetupFileVersion = 1

// MaxSetupFileBytes bounds the setup file that cmd/desktop reads.
const MaxSetupFileBytes = 16 << 10

// SetupFile is the JSON file that scripts/setup-linux.sh writes. Every address is a
// literal loopback address. An empty field leaves that setting as it is.
type SetupFile struct {
	Version   int            `json:"version"`
	Network   *SetupNetwork  `json:"network,omitempty"`
	Simulator string         `json:"simulator,omitempty"`
	Tor       string         `json:"tor,omitempty"`
	Helios    bool           `json:"helios,omitempty"`
	Detector  *SetupDetector `json:"detector,omitempty"`
	SearchURL string         `json:"searchUrl,omitempty"`
}

// SetupNetwork is the network that becomes active: a local Anvil chain, or Sepolia through
// a local Helios.
type SetupNetwork struct {
	RPCURL  string `json:"rpcUrl"`
	ChainID uint64 `json:"chainId"`
	Label   string `json:"label"`
}

// SetupDetector is the user's own privacy detector. cmd/desktop reads TokenFile and passes
// the token to ApplySetup; internal/app never opens the file.
type SetupDetector struct {
	Port      int    `json:"port"`
	TokenFile string `json:"tokenFile"`
}

// SetupFailure is one setting that ApplySetup could not save.
type SetupFailure struct {
	Item    string `json:"item"`
	Message string `json:"message"`
}

// SetupReport says what ApplySetup did.
type SetupReport struct {
	Declined bool           `json:"declined"`
	Applied  []string       `json:"applied"`
	Failed   []SetupFailure `json:"failed"`
}

var errSetupFile = errors.New("setup file")

func setupErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errSetupFile, fmt.Sprintf(format, args...))
}

// ParseSetupFile decodes and checks a setup file. It refuses unknown fields, any other
// version, mainnet, and every address that is not a literal loopback address.
func ParseSetupFile(data []byte) (SetupFile, error) {
	if len(data) > MaxSetupFileBytes {
		return SetupFile{}, setupErr("larger than %d bytes", MaxSetupFileBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var f SetupFile
	if err := dec.Decode(&f); err != nil {
		return SetupFile{}, setupErr("invalid JSON: %v", err)
	}
	if dec.More() {
		return SetupFile{}, setupErr("more than one JSON value")
	}
	if f.Version != SetupFileVersion {
		return SetupFile{}, setupErr("version %d, want %d", f.Version, SetupFileVersion)
	}
	if n := f.Network; n != nil {
		chain := core.ChainID(n.ChainID)
		if err := chain.Validate(); err != nil {
			return SetupFile{}, setupErr("network chain %d: %v", n.ChainID, err)
		}
		if _, err := setupLoopbackOrigin(n.RPCURL); err != nil {
			return SetupFile{}, setupErr("network address: %v", err)
		}
		n.Label = strings.TrimSpace(n.Label)
		if n.Label == "" {
			n.Label = "Network on this computer"
		}
		if len(n.Label) > 60 || strings.IndexFunc(n.Label, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
			return SetupFile{}, setupErr("network label must be at most 60 printable characters")
		}
	}
	if f.Simulator != "" {
		if _, err := setupLoopbackOrigin(f.Simulator); err != nil {
			return SetupFile{}, setupErr("simulator address: %v", err)
		}
	}
	if f.Tor != "" && store.ValidateTorSOCKSAddr(f.Tor) != nil {
		return SetupFile{}, setupErr("Tor address must be 127.0.0.1 or [::1] and a port")
	}
	if f.Helios && (f.Network == nil || core.ChainID(f.Network.ChainID) != core.Sepolia) {
		return SetupFile{}, setupErr("Helios needs a Sepolia network on this computer")
	}
	if d := f.Detector; d != nil && (d.Port < 1024 || d.Port > 65535) {
		return SetupFile{}, setupErr("detector port must be between 1024 and 65535")
	}
	if f.SearchURL != "" {
		dest, err := egress.ValidateSearchBaseURL(f.SearchURL)
		if err != nil || dest.Class != egress.ClassLoopbackHTTP {
			return SetupFile{}, setupErr("search address must be http://127.0.0.1 and a port")
		}
	}
	return f, nil
}

// setupLoopbackOrigin accepts only http://<literal loopback IP>:<port> with no path.
func setupLoopbackOrigin(raw string) (string, error) {
	dest, err := egress.ValidateRPCURL(raw)
	if err != nil {
		return "", err
	}
	if dest.Class != egress.ClassLoopbackHTTP || (dest.CanonicalURL != dest.SafeOrigin && dest.CanonicalURL != dest.SafeOrigin+"/") {
		return "", errors.New("must be http://127.0.0.1 and a port, with no path")
	}
	return dest.SafeOrigin, nil
}

// setupLines lists the changes of f in the words of the dialog, one per line.
func setupLines(f SetupFile) []string {
	var lines []string
	if n := f.Network; n != nil {
		lines = append(lines, fmt.Sprintf("Network: %s at %s (chain %d)", n.Label, n.RPCURL, n.ChainID))
	}
	if f.Helios {
		lines = append(lines, "Chain data verification: Helios on this computer")
	}
	if f.Simulator != "" {
		lines = append(lines, "Payment simulator: "+f.Simulator)
	}
	if f.Tor != "" {
		lines = append(lines, "Tor: "+f.Tor)
	}
	if d := f.Detector; d != nil {
		lines = append(lines, fmt.Sprintf("Privacy detector: 127.0.0.1:%d, paired with the token that the setup script wrote", d.Port))
	}
	if f.SearchURL != "" {
		lines = append(lines, "Web search: "+f.SearchURL)
	}
	return lines
}

// ApplySetup asks once in a native dialog, then saves each setting of f. A setting that
// fails does not stop the others; the report names it. token is the detector pairing token
// that cmd/desktop read from f.Detector.TokenFile; the caller wipes it.
//
// It is a function and not a method, because the exported methods of *API are exactly the
// router's methods (DA-03, TestAPIAllowListMatchesGolden), and the WebView must not reach it.
func ApplySetup(ctx context.Context, a *API, f SetupFile, token []byte) (SetupReport, error) {
	return a.applySetup(ctx, f, token)
}

func (a *API) applySetup(ctx context.Context, f SetupFile, token []byte) (SetupReport, error) {
	if err := a.requireStore(); err != nil {
		return SetupReport{}, err
	}
	if err := a.requirePrompter(); err != nil {
		return SetupReport{}, err
	}
	lines := setupLines(f)
	if len(lines) == 0 {
		return SetupReport{}, nil
	}
	confirmed, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:        "Use the services from the setup script?",
		Message:      "The setup script started these services on this computer. Verity will connect to them and save these settings. You can change them later in Settings.",
		Detail:       strings.Join(lines, "\n"),
		ConfirmLabel: "Use them",
		CancelLabel:  "Not now",
	})
	if err != nil {
		return SetupReport{}, NewError("prompt_failed", "confirmation dialog failed")
	}
	if !confirmed {
		return SetupReport{Declined: true}, nil
	}

	var rep SetupReport
	record := func(item string, err error) {
		if err == nil {
			rep.Applied = append(rep.Applied, item)
			return
		}
		msg := err.Error()
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			msg = apiErr.Message
		}
		rep.Failed = append(rep.Failed, SetupFailure{Item: item, Message: msg})
	}

	// Tor goes first, so later checks already use the saved route.
	if f.Tor != "" {
		record("tor", a.setServiceMode(ctx, SetServiceModeRequest{Service: ServiceTor, Mode: store.ModeOwn, OwnAddr: f.Tor}))
	}
	if n := f.Network; n != nil {
		_, err := a.activateRPCPreset(ctx, networkPreset{url: n.RPCURL, chainID: core.ChainID(n.ChainID), label: n.Label}, false)
		record("network", err)
	}
	if f.Helios {
		record("helios", a.setServiceMode(ctx, SetServiceModeRequest{Service: ServiceHelios, Mode: store.ModeOwn}))
	}
	if f.Simulator != "" {
		record("simulator", a.setServiceMode(ctx, SetServiceModeRequest{Service: ServiceSim, Mode: store.ModeOwn, OwnAddr: f.Simulator}))
	}
	if f.SearchURL != "" {
		cur, err := a.GetExecutionConfig(ctx, ExecutionConfigRequest{})
		if err == nil {
			cur.SearchURL = f.SearchURL
			_, err = a.SetExecutionConfig(ctx, cur)
		}
		record("search", err)
	}
	if d := f.Detector; d != nil {
		err := a.setServiceMode(ctx, SetServiceModeRequest{Service: ServiceDetector, Mode: store.ModeOwn, OwnAddr: fmt.Sprintf("127.0.0.1:%d", d.Port)})
		if err == nil && len(token) > 0 {
			_, err = a.pairDetector(ctx, d.Port, token)
		}
		record("detector", err)
	}
	a.kickServices()
	return rep, nil
}
