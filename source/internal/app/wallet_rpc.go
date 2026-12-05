package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// Wallet RPC relay (DA-79): the browser wallet's network RPC URL points at the bridge,
// http://127.0.0.1:42871/rpc/<chainId>/<token>, which hands each request here. It goes to
// the active RPC profile over the app's Tor route at the time of use (tor_route.go): with
// Tor on and not ready it is refused, never sent directly. The chain in the path must be
// the active profile's, and the server must answer eth_chainId with it. Only read methods
// and eth_sendRawTransaction pass. Reads share one endpoint and one Tor circuit per app
// run, apart from the app's own reads; a broadcast travels alone on a fresh circuit. Every
// request is journaled under the scope walletRelayScope.

const walletRPCMaxResponse = 4 << 20

// walletRelayScope files every relay request in the egress journal, so the Record view
// shows the relay's traffic as one unit of work (Settings, Network).
const walletRelayScope = "wallet_relay"

// walletRelayState keeps the relay's read endpoint for this app run.
type walletRelayState struct {
	mu sync.Mutex
	// ep serves reads while key (profile, Tor address and URL) is unchanged; its server
	// answered eth_chainId with the profile's chain when it was made.
	ep  *egress.RPCEndpoint
	key string
}

// walletRPCAllowed is the read set of the Railgun proxy plus the broadcast of a
// transaction the wallet signed.
func walletRPCAllowed(method string) bool {
	return railgunRPCMethods[method] || method == "eth_sendRawTransaction"
}

// WalletRPCRequest has no fields.
type WalletRPCRequest struct{}

// WalletRPCView is the address to paste into the browser wallet as its RPC URL, and the
// scope of the relay's record.
type WalletRPCView struct {
	URL   string `json:"url"`
	Scope string `json:"scope"`
}

// GetWalletRPC returns the wallet RPC relay address for Sepolia, creating its token on
// first use.
func (a *API) GetWalletRPC(ctx context.Context, _ WalletRPCRequest) (WalletRPCView, error) {
	if err := a.requireStore(); err != nil {
		return WalletRPCView{}, err
	}
	token, err := a.store.GetWalletRPCToken(ctx)
	if errors.Is(err, store.ErrNotFound) {
		var b [32]byte
		if _, err := rand.Read(b[:]); err != nil {
			return WalletRPCView{}, err
		}
		// Two first calls may race: the store keeps the first token, and both return it.
		token, err = a.store.CreateWalletRPCToken(ctx, hex.EncodeToString(b[:]))
		if err != nil {
			return WalletRPCView{}, err
		}
	} else if err != nil {
		return WalletRPCView{}, err
	}
	return WalletRPCView{URL: walletbridge.WalletRPCURL(uint64(core.Sepolia), token), Scope: walletRelayScope}, nil
}

// ServeWalletRPC forwards one wallet JSON-RPC body for the bridge. chainID is the chain in
// the request path. It returns walletbridge.ErrWalletRPCDenied or ErrWalletRPCUnavailable
// when nothing of the wallet's request was sent.
func ServeWalletRPC(ctx context.Context, a *API, chainID uint64, token string, body []byte) ([]byte, error) {
	if a == nil || a.store == nil {
		return nil, walletbridge.ErrWalletRPCUnavailable
	}
	want, err := a.store.GetWalletRPCToken(ctx)
	if err != nil || subtle.ConstantTimeCompare([]byte(want), []byte(token)) != 1 {
		return nil, walletbridge.ErrWalletRPCDenied
	}
	// Proposal: Sepolia first; other chains follow the chain table of the expansion plan.
	if core.ChainID(chainID) != core.Sepolia {
		return nil, walletbridge.ErrWalletRPCDenied
	}
	canonical, err := checkJSONRPC(body, walletRPCAllowed)
	if err != nil {
		return nil, walletbridge.ErrWalletRPCDenied
	}
	purpose, ok := walletRPCPurpose(canonical)
	if !ok {
		return nil, walletbridge.ErrWalletRPCDenied
	}
	settings, err := a.store.GetSettings(ctx)
	if err != nil {
		return nil, walletbridge.ErrWalletRPCUnavailable
	}
	profile, err := a.store.GetRPCProfile(ctx, settings.ActiveRPCID)
	// The active network must be the one the wallet saved this address for.
	if err != nil || uint64(profile.ChainID) != chainID {
		return nil, walletbridge.ErrWalletRPCUnavailable
	}
	rawURL, err := a.loadChainURL(ctx, profile)
	if err != nil {
		return nil, walletbridge.ErrWalletRPCUnavailable
	}
	defer secrets.Wipe(rawURL)
	tor, err := a.torForRPC(ctx, a.snapshotAtUse(ctx), string(rawURL))
	if err != nil {
		// Tor is on but not ready: refuse instead of sending directly.
		return nil, walletbridge.ErrWalletRPCUnavailable
	}
	ctx = a.walletRelayContext(ctx)
	// A broadcast also needs the checked read endpoint: its eth_chainId check covers the
	// server the broadcast goes to.
	reads, err := a.walletRelayReads(ctx, profile, string(rawURL), tor)
	if err != nil {
		return nil, walletbridge.ErrWalletRPCUnavailable
	}
	ep := reads
	if purpose == egress.PurposeWalletRelayBroadcast {
		ep, err = egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
			RawURL: string(rawURL), DestinationLabel: profile.SafeOrigin, Journal: a.journal,
			TorSOCKS: tor, MaxResponseBytes: walletRPCMaxResponse,
		}, purpose)
		if err != nil {
			return nil, walletbridge.ErrWalletRPCUnavailable
		}
		defer ep.Close()
	}
	resp, err := ep.PostJSON(ctx, canonical)
	if err != nil {
		if ep == reads {
			a.dropWalletRelayReads(reads)
		}
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, errors.New("wallet rpc: upstream status")
	}
	return resp.Body, nil
}

// walletRelayContext files a relay request under walletRelayScope. Its Tor circuit
// comes from egress: one for the relay's reads in this run, and a fresh one for each
// broadcast (egress/tor.go).
func (a *API) walletRelayContext(ctx context.Context) context.Context {
	return core.WithScope(ctx, walletRelayScope)
}

// walletRelayReads returns the relay's read endpoint for profile, rawURL and tor. A new
// one is made when any of them changed, and is kept only after its server answered
// eth_chainId with the profile's chain.
func (a *API) walletRelayReads(ctx context.Context, profile store.RPCProfile, rawURL, tor string) (*egress.RPCEndpoint, error) {
	sum := sha256.Sum256([]byte(rawURL))
	key := profile.ID + "\x00" + tor + "\x00" + hex.EncodeToString(sum[:])
	r := &a.walletRelay
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ep != nil && r.key == key {
		return r.ep, nil
	}
	if r.ep != nil {
		r.ep.Close()
		r.ep, r.key = nil, ""
	}
	ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL: rawURL, DestinationLabel: profile.SafeOrigin, Journal: a.journal,
		TorSOCKS: tor, MaxResponseBytes: walletRPCMaxResponse,
	}, egress.PurposeWalletRelay)
	if err != nil {
		return nil, err
	}
	if err := checkRelayChain(ctx, ep, profile.ChainID); err != nil {
		ep.Close()
		return nil, err
	}
	r.ep, r.key = ep, key
	return ep, nil
}

// dropWalletRelayReads forgets ep after a failed request, so the next one checks the
// server's chain again.
func (a *API) dropWalletRelayReads(ep *egress.RPCEndpoint) {
	r := &a.walletRelay
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ep == ep {
		r.ep.Close()
		r.ep, r.key = nil, ""
	}
}

var errRelayChain = errors.New("wallet rpc: the server answers for another chain")

// checkRelayChain asks the server for eth_chainId and refuses any answer but want.
func checkRelayChain(ctx context.Context, ep *egress.RPCEndpoint, want core.ChainID) error {
	resp, err := ep.PostJSON(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`))
	if err != nil {
		return err
	}
	if resp.StatusCode != 200 {
		return errRelayChain
	}
	var out struct {
		Result string `json:"result"`
	}
	if json.Unmarshal(resp.Body, &out) != nil || !strings.HasPrefix(out.Result, "0x") {
		return errRelayChain
	}
	got, err := strconv.ParseUint(out.Result[2:], 16, 64)
	if err != nil || core.ChainID(got) != want {
		return errRelayChain
	}
	return nil
}

// walletRPCPurpose is PurposeWalletRelayBroadcast for a lone eth_sendRawTransaction and
// PurposeWalletRelay for reads, so the journal tells wallet traffic from the app's own. A
// batch that holds a broadcast is refused, so a broadcast always has its own request and
// a fresh circuit.
func walletRPCPurpose(canonical []byte) (egress.Purpose, bool) {
	var one jsonRPCRequest
	if json.Unmarshal(canonical, &one) == nil {
		if one.Method == "eth_sendRawTransaction" {
			return egress.PurposeWalletRelayBroadcast, true
		}
		return egress.PurposeWalletRelay, true
	}
	var batch []jsonRPCRequest
	if json.Unmarshal(canonical, &batch) != nil {
		return "", false
	}
	for _, r := range batch {
		if r.Method == "eth_sendRawTransaction" {
			return "", false
		}
	}
	return egress.PurposeWalletRelay, true
}

// Wallet browser through Tor (DA-83), separate from the app's own Tor switch: when on, the
// wallet browser opens as its own Chromium profile whose whole traffic, wallet extension
// included, uses the app's Tor SOCKS5 address.

// WalletBrowserTorView is the setting and whether the app's Tor is on.
type WalletBrowserTorView struct {
	Enabled bool `json:"enabled"`
	TorOn   bool `json:"torOn"`
}

// WalletBrowserTorRequest sets the switch.
type WalletBrowserTorRequest struct {
	Enabled bool `json:"enabled"`
}

// GetWalletBrowserTor reads the switch.
func (a *API) GetWalletBrowserTor(ctx context.Context, _ WalletRPCRequest) (WalletBrowserTorView, error) {
	if err := a.requireStore(); err != nil {
		return WalletBrowserTorView{}, err
	}
	on, err := a.store.WalletBrowserTor(ctx)
	if err != nil {
		return WalletBrowserTorView{}, err
	}
	settings, err := a.store.GetSettings(ctx)
	if err != nil {
		return WalletBrowserTorView{}, err
	}
	return WalletBrowserTorView{Enabled: on, TorOn: settings.TorMode != store.ModeOff}, nil
}

// SetWalletBrowserTor turns the switch on, which needs the app's Tor on, or off after a
// native confirmation, since that lowers privacy.
func (a *API) SetWalletBrowserTor(ctx context.Context, req WalletBrowserTorRequest) (WalletBrowserTorView, error) {
	view, err := a.GetWalletBrowserTor(ctx, WalletRPCRequest{})
	if err != nil {
		return view, err
	}
	switch {
	case req.Enabled == view.Enabled && (!req.Enabled || view.TorOn):
		return view, nil
	case req.Enabled && !view.TorOn:
		// The wallet browser through Tor needs the app's Tor, so turning it on turns
		// the app's Tor on too (the Tor that comes with the app). That raises privacy,
		// so it asks nothing. Turning the app's Tor on never turns this switch on.
		if err := a.setServiceMode(ctx, SetServiceModeRequest{Service: ServiceTor, Mode: store.ModeIncluded}); err != nil {
			return view, err
		}
		a.kickServices()
		view.TorOn = true
	case !req.Enabled:
		if err := a.requirePrompter(); err != nil {
			return view, err
		}
		ok, err := a.prompter.Confirm(ctx, ConfirmRequest{
			Title:        "Open the wallet browser without Tor?",
			Message:      "Your wallet and its browser will connect directly, so their servers see your IP address.",
			Detail:       "The app's own requests still use Tor while Tor is on.",
			ConfirmLabel: "Turn Off", CancelLabel: "Cancel",
		})
		if err != nil {
			return view, NewError("prompt_failed", "The confirmation dialog failed.")
		}
		if !ok {
			return view, nil
		}
	}
	if err := a.store.SetWalletBrowserTor(ctx, req.Enabled); err != nil {
		return view, err
	}
	view.Enabled = req.Enabled
	return view, nil
}

// WalletBrowserTorAddr is the Tor SOCKS5 address the wallet browser opens with: "" when
// the switch is off. With the switch on and Tor off or not ready it fails, so the browser
// is not opened without Tor.
func WalletBrowserTorAddr(ctx context.Context, a *API) (string, error) {
	if a == nil || a.store == nil {
		return "", nil
	}
	on, err := a.store.WalletBrowserTor(ctx)
	if err != nil || !on {
		return "", err
	}
	settings, err := a.store.GetSettings(ctx)
	if err != nil {
		return "", err
	}
	if settings.TorMode == store.ModeOff {
		// A saved state from before the switches were tied (Tor turned off while this
		// stayed on). Opening a browser never changes a setting: it refuses, and the
		// user turns Tor on, or this switch off, in Settings.
		return "", NewError("tor_down", "The wallet browser opens through Tor, and Tor is off. Turn on Tor in Settings, Network, or turn off \"Open the wallet browser through Tor\".")
	}
	addr, err := a.waitTorSOCKS(ctx, walletBrowserTorWait)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		return "", NewError("tor_addr_unsupported", "The wallet browser through Tor needs a Tor address of the form 127.0.0.1:port.")
	}
	return addr, nil
}

// walletBrowserTorWait bounds how long opening the wallet browser waits for Tor to be ready.
// A variable so tests can shorten it.
var walletBrowserTorWait = 60 * time.Second

// waitTorSOCKS returns the app's Tor SOCKS5 address, waiting up to wait while Tor starts.
// It never returns "" for a Tor that is on: the caller then opens nothing.
func (a *API) waitTorSOCKS(ctx context.Context, wait time.Duration) (string, error) {
	// Real time, not a.clock: this bounds an actual wait for a process to start.
	deadline := time.Now().Add(wait)
	for {
		addr, err := a.torSOCKS(ctx, a.serviceSnapshot(ctx))
		if err == nil && addr != "" {
			return addr, nil
		}
		if err != nil && !errors.Is(err, errTorNotReady) {
			return "", err
		}
		if !time.Now().Before(deadline) {
			return "", NewError("tor_down", "Tor is starting for the wallet browser. Try again in a moment.")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// torBrowsers are the Chromium browsers that honor a SOCKS5 proxy for the whole profile,
// as cmd/helperhost/browser.go lists them.
var torBrowsers = map[string]bool{
	"com.google.Chrome": true, "com.brave.Browser": true, "com.microsoft.edgemac": true,
	"org.chromium.Chromium": true, "com.vivaldi.Vivaldi": true, "com.operasoftware.Opera": true,
}

// OpenTorWalletBrowser opens bridgeURL in the wallet browser through Tor at socks, by
// asking the helper host, which runs outside the App Sandbox (DA-83). The app never opens
// the page another way: without the host, or when the host cannot start the browser, it
// fails. Kept as a package function so *API exports only golden IPC methods.
func OpenTorWalletBrowser(ctx context.Context, a *API, bundleID, bridgeURL, socks string) error {
	if !torBrowsers[bundleID] {
		return NewError("tor_browser_unsupported", "The wallet browser through Tor needs Chrome, Brave, Edge, Chromium, Vivaldi or Opera. Choose one in Settings, Wallet.")
	}
	if a == nil || a.helperHost == nil {
		return NewError("tor_browser_unavailable", "The wallet browser through Tor needs the helper host, which this build does not run. Nothing was opened.")
	}
	fragment, okURL := strings.CutPrefix(bridgeURL, walletbridge.ExpectedOrigin+"/#")
	port, okPort := strings.CutPrefix(socks, "127.0.0.1:")
	torPort, err := strconv.Atoi(port)
	if !okURL || !okPort || err != nil {
		return NewError("tor_browser_failed", "The wallet browser could not start through Tor, so it was not opened.")
	}
	if err := a.helperHost.OpenBrowser(ctx, HostBrowser{BundleID: bundleID, Fragment: fragment, TorPort: torPort}); err != nil {
		logCause("tor wallet browser", err)
		return NewError("tor_browser_failed", "The wallet browser could not start through Tor, so it was not opened. Check that the browser is installed, then try again.")
	}
	return nil
}
