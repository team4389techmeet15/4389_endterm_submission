package main

import (
	"context"
	"errors"
	"net/url"
	"sync/atomic"

	"accesslayer/internal/app"
	"accesslayer/internal/appdeps"
	chain "accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
	"accesslayer/internal/walletbridge"
	"accesslayer/internal/walletconnect"
)

// The wallet on mobile (Proposal DA-120, docs/design/mobile.md, section 6). The desktop wallet
// bridge runs unchanged and checks every request and result. Where the desktop opens its page
// in a browser with a wallet extension, the phone hands the operation to walletconnect.Page,
// which asks the user's wallet app over WalletConnect.

// The mobile secrets outside the app's main Keychain service, whose unreferenced items
// startup prunes (app.PruneStartupOrphans). Each service holds one item, slotID: the
// WalletConnect session, and the user's LlamaParse key.
const (
	slotID            = "616363657373736c6f74000000000001"
	wcKeychainService = "org.accesslayer.mobile.walletconnect"
	parseKeyService   = "org.accesslayer.mobile.llamaparse"
)

var errNoProjectID = errors.New("this build has no WalletConnect project ID")

// wallet holds the mobile wallet parts.
type wallet struct {
	bridge    *walletbridge.Bridge
	client    *walletconnect.Client
	projectID string
}

// startWallet starts the bridge with walletconnect.Page as its browser. api is read when a
// relay socket opens, so it may be stored after New.
func (c *core) startWallet(projectID string, api *atomic.Pointer[app.API], record *atomic.Pointer[func(context.Context, walletbridge.Result) error]) *wallet {
	w := &wallet{projectID: projectID}
	var page atomic.Pointer[walletconnect.Page]
	w.bridge = walletbridge.Start(walletbridge.Config{
		OpenURL: func(ctx context.Context, walletID, bridgeURL string) error {
			p := page.Load()
			if p == nil {
				return errNoProjectID
			}
			return p.OpenBridgeURL(ctx, walletID, bridgeURL)
		},
		OnResult: func(ctx context.Context, res walletbridge.Result) error {
			fn := record.Load()
			if fn == nil {
				return errors.New("wallet result recorder is not ready")
			}
			return (*fn)(ctx, res)
		},
	})
	if !egress.ValidWalletConnectProjectID(projectID) {
		return w
	}
	store, err := keychainSlot(c.dataDir, wcKeychainService)
	if err != nil {
		return w
	}
	client, err := walletconnect.New(c.lifetime, walletconnect.Config{
		Dial: func(ctx context.Context, auth string) (walletconnect.Conn, error) {
			return app.DialWalletConnectRelay(ctx, api.Load(), projectID, auth)
		},
		Store: store,
		Metadata: walletconnect.Metadata{
			Name:        "Access Layer",
			Description: "Private Ethereum assistant. Every transaction is reviewed in the app first.",
			URL:         "https://verity.invalid",
			Icons:       []string{},
		},
	})
	if err != nil {
		return w
	}
	w.client = client
	page.Store(walletconnect.NewPage(walletconnect.PageConfig{
		Client: client, Bridge: w.bridge.Handler(), Lifetime: c.lifetime,
		Chains: []chain.ChainID{chain.Sepolia},
		Open:   c.openWalletLink,
	}))
	return w
}

// openWalletLink opens a wallet app: its custom scheme, or a wc: pairing link.
func (c *core) openWalletLink(link string) bool {
	u, err := url.Parse(link)
	if err != nil {
		return false
	}
	switch u.Scheme {
	case "wc":
	default:
		ok := false
		for _, w := range walletconnect.Wallets {
			if w.Scheme != "" && w.Scheme == u.Scheme {
				ok = true
			}
		}
		if !ok {
			return false
		}
	}
	return c.native.openURL(link)
}

func (w *wallet) close() {
	if w == nil {
		return
	}
	if w.client != nil {
		w.client.Close()
	}
	_ = w.bridge.Close(context.Background())
}

// wake brings the relay socket back after iOS suspended the app.
func (w *wallet) wake() {
	if w != nil && w.client != nil {
		w.client.Wake()
	}
}

// appBridge is app.WalletBridge, unavailable with a reason when the build has no project ID.
type appBridge struct {
	app.WalletBridge
	w *wallet
}

func (b appBridge) Available() bool { return b.w.client != nil && b.WalletBridge.Available() }

func (b appBridge) UnavailableReason() string {
	if b.w.client == nil {
		return "This build has no WalletConnect project ID, so it cannot connect a wallet app. Chat and watching an address still work."
	}
	return b.WalletBridge.UnavailableReason()
}

func (w *wallet) appWalletBridge() app.WalletBridge {
	return appBridge{WalletBridge: appdeps.WalletBridge(w.bridge), w: w}
}

// slot is one Keychain item: walletconnect.Store and app.SecretSlot.
type slot struct{ st secrets.SecretStore }

func (k slot) Load(ctx context.Context) ([]byte, error) {
	v, err := k.st.Get(ctx, slotID)
	if errors.Is(err, secrets.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer v.Zero()
	return v.Bytes(), nil
}

func (k slot) Save(ctx context.Context, data []byte) error {
	return k.st.Put(ctx, slotID, secrets.New(data))
}

func (k slot) Delete(ctx context.Context) error {
	err := k.st.Delete(ctx, slotID)
	if errors.Is(err, secrets.ErrNotFound) {
		return nil
	}
	return err
}

var (
	_ walletconnect.Store = slot{}
	_ app.SecretSlot      = slot{}
)
