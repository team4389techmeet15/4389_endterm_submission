// Command mobile is the Go core of the Access Layer mobile app (Proposal, docs/design/mobile.md).
// It builds with -buildmode=c-archive into a static library that the native iOS shell
// (mobile/ios) links, the way the macOS shell calls Go through cgo (cmd/desktop). The shell
// starts the core once, sends each message of the locked web view to al_mobile_dispatch, and
// answers the core's native dialogs. The core is the desktop's: the same app.API, router,
// privacy guard (internal/appdeps), store and Keychain.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"accesslayer/internal/app"
	"accesslayer/internal/appdeps"
	"accesslayer/internal/chain/relay"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
	"accesslayer/internal/walletconnect"
)

// maxConcurrentIPC bounds the router calls in flight, as on desktop.
const maxConcurrentIPC = 32

var errUnsupportedOnMobile = errors.New("not available on mobile yet")

// native is what the core needs from the shell. The cgo layer (bridge.go) implements it over
// the callbacks the shell registers; tests use a fake.
type native interface {
	reply(id uint64, body []byte)
	notify(body []byte)
	// confirm asks the shell to show a dialog; it answers through answerConfirm(id).
	confirm(id uint64, req []byte)
	// readSecret asks for a secure text field; it answers through answerSecret(id).
	readSecret(id uint64, req []byte)
	openURL(rawURL string) bool
	// pickDocument asks the shell for a file picker; it answers through answerDocument(id).
	pickDocument(id uint64)
}

// core is the one running mobile core of the process.
type core struct {
	native   native
	lifetime context.Context
	cancel   context.CancelFunc
	api      *app.API
	store    *store.Store
	router   *app.Router
	slots    chan struct{}
	dataDir  string
	platform string
	version  string
	voice    *mobileVoice
	wallet   *wallet
	relay    *relay.Server

	// askSim asks once, after the page first talks to the core, whether the network provider
	// may simulate (docs/design/mobile.md, section 4).
	askSim sync.Once

	nextID  atomic.Uint64
	mu      sync.Mutex
	confirm map[uint64]chan bool
	secret  map[uint64]chan secretAnswer
	picks   map[uint64]chan pickAnswer
}

type pickAnswer struct {
	doc    app.PickedDocument
	picked bool
}

type secretAnswer struct {
	value     []byte
	confirmed bool
}

var (
	activeMu sync.Mutex
	active   *core
)

// start opens storage and the Keychain and builds app.API with the shared dependencies.
func start(n native, dataDir, platform, version, walletConnectProjectID string) error {
	activeMu.Lock()
	defer activeMu.Unlock()
	if active != nil {
		return errors.New("mobile core already started")
	}
	if dataDir == "" {
		return errors.New("mobile core needs a data folder")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return fmt.Errorf("create data folder: %w", err)
	}
	lifetime, cancel := context.WithCancel(context.Background())
	c := &core{
		native: n, lifetime: lifetime, cancel: cancel, slots: make(chan struct{}, maxConcurrentIPC),
		dataDir: dataDir, platform: platform, version: version,
		confirm: map[uint64]chan bool{}, secret: map[uint64]chan secretAnswer{}, picks: map[uint64]chan pickAnswer{},
	}
	deps := app.Dependencies{
		Host: c, Prompter: c, Browser: c, Notifier: c, DocumentPicker: c,
		ChainReader: appdeps.ChainReader(),
		Lifetime:    lifetime,
		// The included Tor and Helios run in this process, behind the host protocol (host.go).
		HelperHost: newMobileHost(newTorEngine(), newHeliosEngine(), newDetectorEngine(), dataDir, bundledDetectorDir()),
	}
	if host, ok := n.(voiceNative); ok {
		c.voice = &mobileVoice{host: host, lifetime: lifetime, pending: map[uint64]chan voiceReply{}}
		deps.Voice = c.voice
	}
	if st, err := store.Open(lifetime, dataDir); err != nil {
		// Store errors carry no secrets.
		fmt.Fprintf(os.Stderr, "storage open failed: %v\n", err)
		deps.StorageUnavailable = appdeps.StorageOpenReason(err)
	} else {
		app.SetDiagnosticsDir(dataDir)
		c.store = st
		deps.Store = st
		if sec, err := secrets.NewPlatformStore(dataDir); err == nil {
			deps.Secrets = sec
		}
		// Documents are read by LlamaParse with the user's key (DA-121).
		if slot, err := keychainSlot(dataDir, parseKeyService); err == nil {
			deps.ParseKeys = slot
		}
	}
	// The same privacy guard as desktop.
	deps.InputGuard = appdeps.InputGuard(lifetime, c.store)
	// The loopback relay through which Helios reads, as on desktop: every request it forwards
	// goes through egress, the journal and Tor (DA-122).
	c.relay = relay.Start()
	deps.SimRelay = c.relay
	// The desktop wallet bridge, with the user's wallet app over WalletConnect in place of
	// the browser (wallet.go).
	var walletAPI atomic.Pointer[app.API]
	var record atomic.Pointer[func(context.Context, walletbridge.Result) error]
	c.wallet = c.startWallet(walletConnectProjectID, &walletAPI, &record)
	deps.WalletBridge = c.wallet.appWalletBridge()
	deps.ActionBridge = c.wallet.bridge

	c.api = app.New(deps)
	walletAPI.Store(c.api)
	fn := appdeps.WalletRecorder(c.api)
	record.Store(&fn)
	c.router = app.NewRouter(c.api)
	app.PruneStartupOrphans(lifetime, c.api)
	app.SyncStartupServices(lifetime, c.api)
	app.StartExecutionTracking(c.api)
	app.StartTradeEngine(c.api)
	app.StartContractWatcher(c.api)
	active = c
	drainPaymentLinks(c)
	return nil
}

// bundledDetectorDir is the detector model folder in the app bundle, next to the executable,
// or "" when the build has none (scripts/build-ios-detector.sh writes it).
func bundledDetectorDir() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	dir := filepath.Join(filepath.Dir(exe), "detector")
	for _, f := range []string{"detector-backbone.gguf", "detector-head.safetensors", "detector-meta.json"} {
		if st, err := os.Stat(filepath.Join(dir, f)); err != nil || !st.Mode().IsRegular() {
			return ""
		}
	}
	return dir
}

// stop ends in-flight work and closes storage.
func stop() {
	activeMu.Lock()
	c := active
	active = nil
	activeMu.Unlock()
	if c == nil {
		return
	}
	c.wallet.close()
	app.ShutdownAPI(c.api)
	if c.relay != nil {
		_ = c.relay.Close()
	}
	c.cancel()
	if c.store != nil {
		_ = c.store.Close()
	}
}

func current() *core {
	activeMu.Lock()
	defer activeMu.Unlock()
	return active
}

// dispatch runs one router message and replies through the shell.
func (c *core) dispatch(id uint64, raw []byte) {
	c.askSim.Do(func() { go c.askProviderSimulation() })
	select {
	case c.slots <- struct{}{}:
	default:
		c.native.reply(id, []byte(`{"ok":false,"error":{"code":"too_many_requests","message":"too many concurrent requests"}}`))
		return
	}
	go func() {
		defer func() { <-c.slots }()
		c.native.reply(id, c.router.Dispatch(c.lifetime, raw))
	}()
}

// simAskedFile marks that the user was asked about provider simulation, so the question
// comes once, whatever the answer.
const simAskedFile = "mobile-simulation-asked"

// askProviderSimulation turns on the provider simulation after the user approves it in the
// same native dialog as desktop (SetExecutionConfig). A phone has no local Anvil, so without
// it no payment or action can be checked before signing.
func (c *core) askProviderSimulation() {
	marker := filepath.Join(c.dataDir, simAskedFile)
	if _, err := os.Stat(marker); err == nil || c.store == nil {
		return
	}
	cfg, err := c.api.GetExecutionConfig(c.lifetime, app.ExecutionConfigRequest{})
	if err != nil {
		return
	}
	if !cfg.AllowRPCSimulationFallback {
		cfg.AllowRPCSimulationFallback = true
		if _, err := c.api.SetExecutionConfig(c.lifetime, cfg); err != nil && c.lifetime.Err() != nil {
			return
		}
	}
	_ = os.WriteFile(marker, []byte("asked\n"), 0o600)
}

// app.Host

func (c *core) DataDir() (string, error) { return c.dataDir, nil }
func (c *core) Platform() string         { return c.platform }
func (c *core) AppVersion() string       { return c.version }

// app.Notifier

func (c *core) Notify(n app.Notice) {
	body, err := json.Marshal(n)
	if err != nil {
		return
	}
	c.native.notify(body)
}

// app.Prompter

func (c *core) Confirm(ctx context.Context, req app.ConfirmRequest) (bool, error) {
	body, err := json.Marshal(struct {
		Title        string `json:"title"`
		Message      string `json:"message"`
		Detail       string `json:"detail"`
		ConfirmLabel string `json:"confirmLabel"`
		CancelLabel  string `json:"cancelLabel"`
		Destructive  bool   `json:"destructive"`
		Sensitive    bool   `json:"sensitive"`
	}{req.Title, req.Message, req.Detail, req.ConfirmLabel, req.CancelLabel, req.Destructive, req.Sensitive})
	if err != nil {
		return false, err
	}
	id := c.nextID.Add(1)
	ch := make(chan bool, 1)
	c.mu.Lock()
	c.confirm[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.confirm, id)
		c.mu.Unlock()
	}()
	c.native.confirm(id, body)
	select {
	case ok := <-ch:
		return ok, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (c *core) answerConfirm(id uint64, ok bool) {
	c.mu.Lock()
	ch := c.confirm[id]
	c.mu.Unlock()
	if ch != nil {
		select {
		case ch <- ok:
		default:
		}
	}
}

func (c *core) ReadSecret(ctx context.Context, req app.SecretPromptRequest) ([]byte, bool, error) {
	body, err := json.Marshal(struct {
		Title        string `json:"title"`
		Message      string `json:"message"`
		Placeholder  string `json:"placeholder"`
		ConfirmLabel string `json:"confirmLabel"`
		CancelLabel  string `json:"cancelLabel"`
	}{req.Title, req.Message, req.Placeholder, req.ConfirmLabel, req.CancelLabel})
	if err != nil {
		return nil, false, err
	}
	id := c.nextID.Add(1)
	ch := make(chan secretAnswer, 1)
	c.mu.Lock()
	c.secret[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.secret, id)
		c.mu.Unlock()
	}()
	c.native.readSecret(id, body)
	select {
	case a := <-ch:
		return a.value, a.confirmed, nil
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
}

func (c *core) answerSecret(id uint64, value []byte, confirmed bool) {
	c.mu.Lock()
	ch := c.secret[id]
	c.mu.Unlock()
	if ch == nil {
		secrets.Wipe(value)
		return
	}
	select {
	case ch <- secretAnswer{value: value, confirmed: confirmed}:
	default:
		secrets.Wipe(value)
	}
}

// app.BrowserLauncher

// ListBrowsers lists the wallet apps: the setting that picks the desktop's wallet browser
// picks the wallet app on the phone.
func (c *core) ListBrowsers(context.Context) ([]app.BrowserInfo, error) {
	out := make([]app.BrowserInfo, 0, len(walletconnect.Wallets))
	for i, w := range walletconnect.Wallets {
		out = append(out, app.BrowserInfo{BundleID: w.ID, DisplayName: w.Name, IsDefault: i == 0})
	}
	return out, nil
}

// OpenExternalURL opens an https URL in the system browser. Anything else is refused here,
// before the shell sees it.
func (c *core) OpenExternalURL(_ context.Context, rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errors.New("only https links open in the browser")
	}
	if !c.native.openURL(u.String()) {
		return errors.New("the browser could not open the link")
	}
	return nil
}

// OpenBridgeURL fails: the bridge on mobile hands its operations to walletconnect.Page
// itself (wallet.go), and nothing opens a browser.
func (c *core) OpenBridgeURL(context.Context, string, string) error { return errUnsupportedOnMobile }

// maxPickedBytes bounds a picked file. The reader takes at most docread.MaxBytes; the
// margin lets the app say the file is too large instead of losing it here.
const maxPickedBytes = 32 << 20

// PickDocument shows the native picker for a PDF or an image (app.DocumentPicker). The
// shell reads the file; Go never opens a user path.
func (c *core) PickDocument(ctx context.Context) (app.PickedDocument, bool, error) {
	id := c.nextID.Add(1)
	ch := make(chan pickAnswer, 1)
	c.mu.Lock()
	c.picks[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.picks, id)
		c.mu.Unlock()
	}()
	c.native.pickDocument(id)
	select {
	case a := <-ch:
		if a.picked && len(a.doc.Data) == 0 {
			return app.PickedDocument{}, false, errors.New("the file could not be read")
		}
		return a.doc, a.picked, nil
	case <-ctx.Done():
		return app.PickedDocument{}, false, ctx.Err()
	}
}

func (c *core) answerDocument(id uint64, doc app.PickedDocument, picked bool) {
	c.mu.Lock()
	ch := c.picks[id]
	c.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- pickAnswer{doc: doc, picked: picked}:
	default:
	}
}

var (
	_ app.Host            = (*core)(nil)
	_ app.Prompter        = (*core)(nil)
	_ app.BrowserLauncher = (*core)(nil)
	_ app.Notifier        = (*core)(nil)
	_ app.DocumentPicker  = (*core)(nil)
)
