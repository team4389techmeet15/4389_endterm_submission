package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"accesslayer/internal/app"
	"accesslayer/internal/appdeps"
	"accesslayer/internal/chain/relay"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

// shellPorts is the platform shell as seen by the core.
type shellPorts interface {
	app.Host
	app.Prompter
	app.BrowserLauncher
	app.Notifier
	app.DocumentPicker
}

// services owns the real app dependencies for one process lifetime.
type services struct {
	api    *app.API
	store  *store.Store
	bridge *walletbridge.Bridge
	relay  *relay.Server
}

// openServices opens storage, Keychain and the wallet bridge and builds app.API over them.
// A storage failure leaves the app running with a user-facing reason instead of exiting.
func openServices(lifetime context.Context, shell shellPorts) *services {
	deps := app.Dependencies{
		Host:           shell,
		Prompter:       shell,
		Browser:        shell,
		Notifier:       shell,
		DocumentPicker: shell,
		ChainReader:    appdeps.ChainReader(),
		Lifetime:       lifetime,
	}
	if saver, ok := shell.(app.ReceiptSaver); ok {
		deps.ReceiptSaver = saver
	}
	svc := &services{}

	if dataDir, err := shell.DataDir(); err != nil {
		deps.StorageUnavailable = "Access Layer could not locate its data folder."
	} else if st, err := store.Open(lifetime, dataDir); err != nil {
		// The UI shows only a safe summary; print the cause for whoever
		// started the app from a terminal. Store errors carry no secrets.
		fmt.Fprintf(os.Stderr, "storage open failed: %v\n", err)
		deps.StorageUnavailable = appdeps.StorageOpenReason(err)
	} else {
		app.SetDiagnosticsDir(dataDir)
		svc.store = st
		deps.Store = st
		if sec, err := secrets.NewPlatformStore(dataDir); err == nil {
			deps.Secrets = sec
		}
	}

	// Only the real macOS shell carries the helper host.
	if hs, ok := shell.(interface{ HelperHost() app.HelperHostPort }); ok {
		deps.HelperHost = hs.HelperHost()
	}
	// Only the macOS shell has native voice input (DA-58).
	if vs, ok := shell.(interface{ Voice() app.VoiceInput }); ok {
		deps.Voice = vs.Voice()
	}
	deps.Licenses = bundleLicenses()

	svc.relay = relay.Start()
	deps.SimRelay = svc.relay
	var record atomic.Pointer[func(context.Context, walletbridge.Result) error]
	var oauthCB atomic.Pointer[func(context.Context, string, string) error]
	var chatgptCB atomic.Pointer[func(context.Context, app.ChatGPTCallbackParams) error]
	var walletAPI atomic.Pointer[app.API]
	onResult, onOAuth, onChatGPT := newBridgeCallbacks(shell, &record, &oauthCB, &chatgptCB)
	svc.bridge = walletbridge.Start(walletbridge.Config{
		OnEngineLog: app.LogRailgunEngine,
		// The wallet browser goes through Tor when the user turned that on (DA-83): then
		// the helper host opens it, because the sandboxed app cannot pass the proxy to it.
		// With Tor not ready, or no helper host, nothing is opened.
		OpenURL: func(ctx context.Context, bundleID, bridgeURL string) error {
			api := walletAPI.Load()
			socks, err := app.WalletBrowserTorAddr(ctx, api)
			if err != nil {
				return err
			}
			if socks == "" {
				return shell.OpenBridgeURL(ctx, bundleID, bridgeURL)
			}
			return app.OpenTorWalletBrowser(ctx, api, bundleID, bridgeURL, socks)
		},
		OnResult:          onResult,
		OnOAuthCallback:   onOAuth,
		OnChatGPTCallback: onChatGPT,
		WalletRPC: func(ctx context.Context, chainID uint64, token string, body []byte) ([]byte, error) {
			return app.ServeWalletRPC(ctx, walletAPI.Load(), chainID, token, body)
		},
	})
	deps.WalletBridge = appdeps.WalletBridge(svc.bridge)
	deps.ActionBridge = svc.bridge
	deps.InputGuard = appdeps.InputGuard(lifetime, svc.store)

	svc.api = app.New(deps)
	walletAPI.Store(svc.api)
	app.PruneStartupOrphans(lifetime, svc.api)
	app.SyncStartupServices(lifetime, svc.api)
	fn := appdeps.WalletRecorder(svc.api)
	record.Store(&fn)
	oauthFn := app.NewOpenRouterOAuthHandler(svc.api)
	oauthCB.Store(&oauthFn)
	chatgptFn := app.NewChatGPTCallbackHandler(svc.api)
	chatgptCB.Store(&chatgptFn)
	app.StartExecutionTracking(svc.api)
	app.StartTradeEngine(svc.api)
	app.StartContractWatcher(svc.api)
	return svc
}

func newBridgeCallbacks(
	shell shellPorts,
	record *atomic.Pointer[func(context.Context, walletbridge.Result) error],
	oauthCB *atomic.Pointer[func(context.Context, string, string) error],
	chatgptCB *atomic.Pointer[func(context.Context, app.ChatGPTCallbackParams) error],
) (
	onResult func(context.Context, walletbridge.Result) error,
	onOAuth func(context.Context, string, string) error,
	onChatGPT func(context.Context, walletbridge.ChatGPTCallback) error,
) {
	focuser, _ := shell.(interface{ FocusWindow() })
	focusWindow := func() {
		if focuser != nil {
			focuser.FocusWindow()
		}
	}
	onResult = func(ctx context.Context, res walletbridge.Result) error {
		fn := record.Load()
		if fn == nil {
			return errors.New("wallet result recorder is not ready")
		}
		err := (*fn)(ctx, res)
		if err == nil {
			focusWindow()
		}
		return err
	}
	onOAuth = func(ctx context.Context, state, code string) error {
		fn := oauthCB.Load()
		if fn == nil {
			return errors.New("oauth handler is not ready")
		}
		err := (*fn)(ctx, state, code)
		if err == nil {
			focusWindow()
		}
		return err
	}
	onChatGPT = func(ctx context.Context, cb walletbridge.ChatGPTCallback) error {
		fn := chatgptCB.Load()
		if fn == nil {
			return errors.New("chatgpt handler is not ready")
		}
		err := (*fn)(ctx, app.ChatGPTCallbackParams{
			State: cb.State, Code: cb.Code, ClientID: cb.ClientID, Scope: cb.Scope, Error: cb.Error,
		})
		if err == nil {
			focusWindow()
		}
		return err
	}
	return onResult, onOAuth, onChatGPT
}

// close stops the bridge, ends in-flight turns, and closes storage, in that order.
func (s *services) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = s.bridge.Close(ctx)
	app.ShutdownAPI(s.api)
	_ = s.relay.Close()
	if s.store != nil {
		_ = s.store.Close()
	}
}

// bundleLicenses is the Resources folder of the app bundle when it holds the
// license notices that scripts/build-macos-app.sh writes, or nil for a build
// outside a bundle.
func bundleLicenses() fs.FS {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	resources := filepath.Join(filepath.Dir(exe), "..", "Resources")
	if _, err := os.Stat(filepath.Join(resources, "licenses", "index.json")); err != nil {
		return nil
	}
	return os.DirFS(resources)
}
