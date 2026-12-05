package app

import (
	"context"
	"io"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
)

// Host provides platform-specific environment details to the application core.
type Host interface {
	// DataDir returns the canonical directory for local SQLite storage and state.lock.
	DataDir() (string, error)
	// Platform returns the host OS identifier (for example "darwin").
	Platform() string
	// AppVersion returns the desktop application version string.
	AppVersion() string
}

// HelperHostPort opens and connects to the helper host bundled at
// Contents/Helpers/AccessLayer Helpers.app (design 5.1, 5.2). The app starts
// no process itself: OpenHelperHost asks macOS to open the helper app.
// ConnectHelperHost returns a connection to the host's socket only after macOS
// confirms that the peer runs exactly the bundled helper. It returns
// ErrHelperHostNotRunning when nothing listens and ErrHelperHostUnverified for
// any other peer, to which nothing is sent.
type HelperHostPort interface {
	OpenHelperHost() error
	ConnectHelperHost() (io.ReadWriteCloser, error)
}

// ConfirmRequest describes a native OS confirmation dialog (Cancel is always default).
type ConfirmRequest struct {
	Title        string
	Message      string
	Detail       string
	ConfirmLabel string
	CancelLabel  string
	Destructive  bool
	// Sensitive marks a dialog whose Detail holds a secret, such as a recovery phrase.
	// Shells show it natively and never log or print it.
	Sensitive bool
}

// SecretPromptRequest describes a native OS secure text entry prompt.
type SecretPromptRequest struct {
	Title        string
	Message      string
	Placeholder  string
	ConfirmLabel string
	CancelLabel  string
}

// Prompter presents native OS confirmation and secret-entry dialogs outside the WebView.
type Prompter interface {
	// Confirm displays a native confirmation dialog with Cancel as default.
	Confirm(ctx context.Context, req ConfirmRequest) (bool, error)
	// ReadSecret captures a secret via native secure input. Callers must zero the returned slice after use.
	ReadSecret(ctx context.Context, req SecretPromptRequest) (secret []byte, confirmed bool, err error)
}

// BrowserInfo holds safe metadata for an installed HTTP/HTTPS browser.
type BrowserInfo struct {
	BundleID    string `json:"bundleId"`
	DisplayName string `json:"displayName"`
	IsDefault   bool   `json:"isDefault,omitempty"`
}

// BrowserLauncher enumerates installed browsers and opens validated URLs natively.
type BrowserLauncher interface {
	// ListBrowsers returns installed browsers as safe {bundleId, displayName} pairs.
	ListBrowsers(ctx context.Context) ([]BrowserInfo, error)
	// OpenExternalURL opens a validated HTTPS URL in the system default browser.
	OpenExternalURL(ctx context.Context, rawURL string) error
	// OpenBridgeURL opens a fixed loopback wallet-bridge URL in the browser identified by bundleID.
	OpenBridgeURL(ctx context.Context, bundleID string, bridgeURL string) error
}

// EngineHost is an optional BrowserLauncher capability: a hidden in-app web view that
// runs the background Railgun engine page (DA-54). The URL is always the fixed loopback
// bridge origin's /engine page with a one-time token in the fragment.
type EngineHost interface {
	OpenEnginePage(ctx context.Context, url string) error
	CloseEnginePage()
}

// Notice is a typed Go-to-UI push notification delivered via callAsyncJavaScript.
type Notice struct {
	Kind    string `json:"kind"`
	Payload any    `json:"payload,omitempty"`
}

// Notifier delivers asynchronous typed notices from Go to the desktop UI.
type Notifier interface {
	Notify(notice Notice)
}

// RPCProbeResult summarizes a verified header + EIP-1898 RPC setup probe (Phase 3A).
type RPCProbeResult struct {
	ChainID             core.ChainID `json:"chainId"`
	BlockNumber         uint64       `json:"blockNumber"`
	BlockHash           string       `json:"blockHash"`
	BlockTimeUnix       uint64       `json:"blockTimeUnix"`
	EIP1898OK           bool         `json:"eip1898Ok"`
	LightClientFallback bool         `json:"lightClientFallback,omitempty"`
}

// BalanceResult is a header-verified, EIP-1898 pinned native ETH balance observation (Phase 3A).
type BalanceResult struct {
	Address       string       `json:"address"`
	ChainID       core.ChainID `json:"chainId"`
	Wei           string       `json:"wei"`
	FormattedETH  string       `json:"formattedEth"`
	BlockNumber   uint64       `json:"blockNumber"`
	BlockHash     string       `json:"blockHash"`
	BlockTimeUnix uint64       `json:"blockTimeUnix"`
	HeaderAgeSec  int64        `json:"headerAgeSec"`
	ProfileLabel  string       `json:"profileLabel"`
	SafeOrigin    string       `json:"safeOrigin"`
	SourceLabel   string       `json:"sourceLabel"`
}

// ChainReader is the narrow port implemented by Phase 3A's internal/chain/read + rpc packages.
type ChainReader interface {
	ProbeRPC(ctx context.Context, ep *egress.RPCEndpoint, expectedChain core.ChainID) (RPCProbeResult, error)
	ReadBalance(ctx context.Context, ep *egress.RPCEndpoint, expectedChain core.ChainID, addr core.Address) (BalanceResult, error)
}

// LightClientChainReader is optionally implemented by ChainReader adapters that support
// the opt-in Helios light-client profile on loopback Sepolia RPCs (DA-13).
type LightClientChainReader interface {
	ProbeRPCWithOptions(ctx context.Context, ep *egress.RPCEndpoint, expectedChain core.ChainID, lightClient bool) (RPCProbeResult, error)
	ReadBalanceWithOptions(ctx context.Context, ep *egress.RPCEndpoint, expectedChain core.ChainID, addr core.Address, lightClient bool) (BalanceResult, error)
}

// ChainHead is the locally hash-verified latest header of the active RPC's chain.
type ChainHead struct {
	ChainID       core.ChainID
	BlockNumber   uint64
	BlockTimeUnix uint64
	BaseFeeWei    string
}

// HeadReader is optionally implemented by ChainReader adapters that read the latest verified header.
type HeadReader interface {
	ReadHead(ctx context.Context, ep *egress.RPCEndpoint, expectedChain core.ChainID) (ChainHead, error)
}

// GuardDecision is the role-aware privacy gate verdict for user input (Phase 3B).
type GuardDecision struct {
	Blocked  bool
	Category string
	Message  string
}

// GuardCategoryAddress is the category of a decision whose only finding is an Ethereum
// address literal. SendChat does not block it: the turn screen replaces the address with
// a handle, so the literal never reaches the model.
const GuardCategoryAddress = "ethereum_address"

// InputGuard is the narrow port implemented by Phase 3B's internal/privacy/guard package.
type InputGuard interface {
	CheckUserInput(ctx context.Context, text string) (GuardDecision, error)
	SanitizeOutput(text string) string
}

// WalletOperationInfo describes an active loopback wallet-bridge operation (Milestone 2C).
type WalletOperationInfo struct {
	OperationID   string `json:"operationId"`
	Kind          string `json:"kind"` // "connect" | "switch"
	MatchingCode  string `json:"matchingCode"`
	TargetChainID uint64 `json:"targetChainId,omitempty"`
	ExpiresAtMs   int64  `json:"expiresAtMs"`
}

// WalletBridge is the narrow port implemented by Milestone 2C's internal/walletbridge package.
type WalletBridge interface {
	Available() bool
	UnavailableReason() string
	StartConnect(ctx context.Context, browserBundleID string) (WalletOperationInfo, error)
	// StartSwitch takes the local test network's address as localRPC for a switch to
	// chain 31337 while that network is active, else "". The bridge page shows it when
	// the wallet does not know the chain (4902), because DA-14 forbids wallet_addEthereumChain.
	StartSwitch(ctx context.Context, browserBundleID string, targetChain core.ChainID, localRPC string) (WalletOperationInfo, error)
	Cancel(ctx context.Context) error
	ActiveOperation() *WalletOperationInfo
}
